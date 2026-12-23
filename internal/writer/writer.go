// Package writer превращает набор новостей в текст поста: через
// OpenAI-совместимый LLM API или шаблонный дайджест как запасной вариант.
package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"newsbot/internal/news"
)

const (
	// maxPostRunes — запас под лимит Telegram в 4096 символов: остаётся место
	// для заголовка черновика и пометки «Опубликовано».
	maxPostRunes = 3000
	// maxSummaryForLLM ограничивает описание новости в промпте.
	maxSummaryForLLM = 400
)

const defaultSystemPrompt = `Ты редактор новостного Telegram-канала. По присланным материалам напиши готовый пост на русском языке.

Требования:
- Опирайся только на факты из материалов, ничего не выдумывай и не додумывай.
- Начни с цепляющего заголовка без слов «Заголовок:» и без Markdown-разметки.
- Дальше — 2–4 коротких абзаца или список; объём поста 600–1000 знаков.
- В конце добавь блок «Источники:» со ссылками из материалов.
- Указывай только те ссылки, которые есть в поле «Ссылка» материалов.
- Только обычный текст: без Markdown, HTML, хештегов и нумерации в начале.
- Уместно 1–3 эмодзи, не больше.
- Не упоминай, что материалы тебе прислали, и не пиши пояснений к заданию.`

// Options — параметры LLM. APIKey может быть пустым: тогда Writer всегда
// отвечает шаблонным дайджестом.
type Options struct {
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string // системный промпт стиля; пусто — встроенный
}

// Writer превращает набор новостей в текст поста.
type Writer struct {
	baseURL      string
	apiKey       string
	model        string
	systemPrompt string
	client       *http.Client
}

func New(opts Options) *Writer {
	base := strings.TrimRight(opts.BaseURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	model := opts.Model
	if model == "" {
		model = "gpt-4o-mini"
	}
	systemPrompt := strings.TrimSpace(opts.SystemPrompt)
	if systemPrompt == "" {
		systemPrompt = defaultSystemPrompt
	}
	return &Writer{
		baseURL:      base,
		apiKey:       opts.APIKey,
		model:        model,
		systemPrompt: systemPrompt,
		client:       &http.Client{Timeout: 90 * time.Second},
	}
}

// Write всегда возвращает непустой текст: LLM — лучший вариант, шаблон — страховка.
func (w *Writer) Write(ctx context.Context, topic string, items []news.Item) string {
	if w.apiKey == "" {
		return Digest(topic, items)
	}
	post, err := w.writeWithLLM(ctx, topic, items)
	if err != nil {
		log.Printf("LLM недоступна, использую шаблон: %v", err)
		return Digest(topic, items)
	}
	return post
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

func (w *Writer) writeWithLLM(ctx context.Context, topic string, items []news.Item) (string, error) {
	_, user := buildPrompt(topic, items)
	system := strings.TrimSpace(w.systemPrompt)
	if system == "" {
		system = defaultSystemPrompt
	}
	body, err := json.Marshal(chatRequest{
		Model: w.model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: 0.4,
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+w.apiKey)

	resp, err := w.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %s: %s", resp.Status, truncate(strings.TrimSpace(string(raw)), 200))
	}

	var out chatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("разбор ответа: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("пустой ответ модели")
	}
	post := strings.TrimSpace(out.Choices[0].Message.Content)
	if post == "" {
		return "", errors.New("модель вернула пустой текст")
	}
	return truncate(post, maxPostRunes), nil
}

func buildPrompt(topic string, items []news.Item) (system, user string) {
	var b strings.Builder
	fmt.Fprintf(&b, "Тема: %s\n\nМатериалы:\n", topic)
	for i, it := range items {
		fmt.Fprintf(&b, "\n%d. %s\n", i+1, it.Title)
		if it.Source != "" {
			fmt.Fprintf(&b, "Источник: %s\n", it.Source)
		}
		if !it.Published.IsZero() {
			fmt.Fprintf(&b, "Опубликовано: %s\n", it.Published.Format("02.01.2006 15:04"))
		}
		if body := itemBody(it); body != "" {
			fmt.Fprintf(&b, "Суть: %s\n", truncate(body, maxSummaryForLLM))
		}
		fmt.Fprintf(&b, "Ссылка: %s\n", it.Link)
	}
	return defaultSystemPrompt, b.String()
}

// itemBody выбирает, что показать LLM: полный текст статьи, если он есть,
// иначе краткое описание из ленты. Переводы строк схлопываются в пробелы.
func itemBody(it news.Item) string {
	text := strings.TrimSpace(it.Article)
	if text == "" {
		text = strings.TrimSpace(it.Summary)
	}
	return strings.Join(strings.Fields(text), " ")
}

// Digest — предсказуемый запасной вариант поста, когда LLM не настроена или недоступна.
func Digest(topic string, items []news.Item) string {
	var b strings.Builder
	if topic != "" {
		fmt.Fprintf(&b, "📰 Дайджест: %s\n", topic)
	} else {
		b.WriteString("📰 Дайджест новостей\n")
	}
	for i, it := range items {
		fmt.Fprintf(&b, "\n%d. %s\n", i+1, it.Title)
		if it.Summary != "" {
			fmt.Fprintf(&b, "%s\n", it.Summary)
		}
		fmt.Fprintf(&b, "%s\n", it.Link)
	}
	return truncate(strings.TrimSpace(b.String()), maxPostRunes)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}
