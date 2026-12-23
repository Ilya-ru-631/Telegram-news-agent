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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"newsbot/internal/news"
)

const (
	// maxPostRunes — запас под лимит Telegram в 4096 символов: остаётся место
	// для заголовка черновика и пометки «Опубликовано».
	maxPostRunes = 3000
	// maxSummaryForLLM ограничивает описание новости в промпте.
	maxSummaryForLLM = 400
	// maxPreviousForLLM ограничивает прошлый вариант поста в промпте «Переписать».
	maxPreviousForLLM = 1200

	defaultBaseURL            = "https://api.openai.com/v1"
	defaultModel              = "gpt-4o-mini"
	defaultTemperature        = 0.4
	defaultRewriteTemperature = 0.8
	defaultTimeout            = 60 * time.Second
	defaultMaxAttempts        = 3
	defaultRetryDelay         = 500 * time.Millisecond
	maxRetryDelay             = 10 * time.Second
	maxResponseBytes          = 2 << 20
	maxErrorBodyForLog        = 200
	rewriteInstruction        = "Это повторная генерация («Переписать»): предложи заметно другой вариант поста — другой заголовок, структуру и акценты, но те же факты и те же источники. Не повторяй прошлый вариант дословно."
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

// Action — вид генерации: обычный черновик или «Переписать».
type Action string

const (
	ActionWrite   Action = "write"
	ActionRewrite Action = "rewrite"
)

// Options — параметры LLM. APIKey может быть пустым: тогда Writer всегда
// отвечает шаблонным дайджестом.
type Options struct {
	BaseURL            string
	APIKey             string
	Model              string
	RewriteModel       string   // модель для «Переписать»; пусто — Model
	Temperature        *float64 // температура обычной генерации; nil — 0.4
	RewriteTemperature *float64 // температура «Переписать»; nil — 0.8
	SystemPrompt       string   // системный промпт стиля; пусто — встроенный
	Timeout            time.Duration
	MaxAttempts        int     // всего попыток, включая первую; 0 — 3
	PriceInput         float64 // USD за 1M входных токенов
	PriceOutput        float64 // USD за 1M выходных токенов
}

// Usage — расход токенов из ответа API.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Stats — накопленные за время работы Writer запросы, токены и стоимость.
type Stats struct {
	Requests         int
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CostUSD          float64
}

// Writer превращает набор новостей в текст поста.
type Writer struct {
	baseURL      string
	apiKey       string
	model        string
	rewriteModel string
	temperature  float64
	rewriteTemp  float64
	systemPrompt string
	timeout      time.Duration
	maxAttempts  int
	retryDelay   time.Duration
	client       *http.Client
	priceInput   float64
	priceOutput  float64

	mu    sync.Mutex
	stats Stats
}

func New(opts Options) *Writer {
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = defaultModel
	}
	rewriteModel := strings.TrimSpace(opts.RewriteModel)
	if rewriteModel == "" {
		rewriteModel = model
	}
	temperature := defaultTemperature
	if opts.Temperature != nil {
		temperature = *opts.Temperature
	}
	rewriteTemp := defaultRewriteTemperature
	if opts.RewriteTemperature != nil {
		rewriteTemp = *opts.RewriteTemperature
	}
	systemPrompt := strings.TrimSpace(opts.SystemPrompt)
	if systemPrompt == "" {
		systemPrompt = defaultSystemPrompt
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	attempts := opts.MaxAttempts
	if attempts <= 0 {
		attempts = defaultMaxAttempts
	}
	return &Writer{
		baseURL:      base,
		apiKey:       strings.TrimSpace(opts.APIKey),
		model:        model,
		rewriteModel: rewriteModel,
		temperature:  temperature,
		rewriteTemp:  rewriteTemp,
		systemPrompt: systemPrompt,
		timeout:      timeout,
		maxAttempts:  attempts,
		retryDelay:   defaultRetryDelay,
		client:       &http.Client{},
		priceInput:   opts.PriceInput,
		priceOutput:  opts.PriceOutput,
	}
}

// Write генерирует пост для нового черновика. Всегда возвращает непустой
// текст: LLM — основной вариант, шаблонный дайджест — страховка.
func (w *Writer) Write(ctx context.Context, topic string, items []news.Item) string {
	return w.generate(ctx, ActionWrite, topic, items, "")
}

// Rewrite генерирует другой вариант поста по тем же материалам («Переписать»):
// отдельные модель и температура, в промпт передаётся прошлый вариант.
func (w *Writer) Rewrite(ctx context.Context, topic string, items []news.Item, previous string) string {
	return w.generate(ctx, ActionRewrite, topic, items, previous)
}

func (w *Writer) generate(ctx context.Context, action Action, topic string, items []news.Item, previous string) string {
	if strings.TrimSpace(w.apiKey) == "" {
		return Digest(topic, items)
	}
	post, err := w.generateWithLLM(ctx, action, topic, items, previous)
	if err != nil {
		log.Printf("LLM: действие=%s, использую шаблон: %v", action, err)
		return Digest(topic, items)
	}
	return post
}

// Stats возвращает накопленные за сессию запросы, токены и оценку стоимости.
func (w *Writer) Stats() Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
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
	Usage Usage `json:"usage"`
}

// httpError — неуспешный HTTP-ответ LLM API.
type httpError struct {
	StatusCode int
	Status     string
	Body       string
	RetryAfter time.Duration
}

func (e *httpError) Error() string {
	status := e.Status
	if status == "" {
		status = strconv.Itoa(e.StatusCode)
	}
	if e.Body == "" {
		return "HTTP " + status
	}
	return fmt.Sprintf("HTTP %s: %s", status, e.Body)
}

// transientError помечает ошибку, которую имеет смысл повторить
// (например, некорректный JSON или пустой ответ модели).
type transientError struct {
	err error
}

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func (w *Writer) generateWithLLM(ctx context.Context, action Action, topic string, items []news.Item, previous string) (string, error) {
	system, user := w.buildRequestPrompt(action, topic, items, previous)
	model := w.modelFor(action)
	body, err := json.Marshal(chatRequest{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: w.temperatureFor(action),
	})
	if err != nil {
		return "", err
	}

	attempts := w.attempts()
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		raw, usage, err := w.doRequest(ctx, body)
		if usage.PromptTokens > 0 || usage.CompletionTokens > 0 || usage.TotalTokens > 0 || err == nil {
			w.recordUsage(action, model, attempt, usage)
		}
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if !isRetryable(err) || attempt == attempts {
				return "", err
			}
			wait := w.retryDelayFor(attempt, err)
			log.Printf("LLM: действие=%s попытка %d/%d не удалась (%v), повтор через %s",
				action, attempt, attempts, err, wait.Round(time.Millisecond))
			if !sleep(ctx, wait) {
				return "", ctx.Err()
			}
			continue
		}

		post := cleanPost(raw, items)
		if problems := validatePost(post, items); len(problems) > 0 {
			return "", fmt.Errorf("пост не прошёл проверку: %s", strings.Join(problems, "; "))
		}
		return post, nil
	}
	return "", lastErr
}

func (w *Writer) doRequest(ctx context.Context, body []byte) (string, Usage, error) {
	timeout := w.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, w.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+w.apiKey)

	client := w.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", Usage{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", Usage{}, &httpError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       truncate(strings.TrimSpace(string(raw)), maxErrorBodyForLog),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	var out chatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", Usage{}, &transientError{fmt.Errorf("разбор ответа: %w", err)}
	}
	usage := out.Usage
	if usage.TotalTokens == 0 && (usage.PromptTokens > 0 || usage.CompletionTokens > 0) {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	if len(out.Choices) == 0 {
		return "", usage, &transientError{errors.New("пустой ответ модели")}
	}
	post := strings.TrimSpace(out.Choices[0].Message.Content)
	if post == "" {
		return "", usage, &transientError{errors.New("модель вернула пустой текст")}
	}
	return post, usage, nil
}

func (w *Writer) recordUsage(action Action, model string, attempt int, usage Usage) {
	cost := float64(usage.PromptTokens)/1e6*w.priceInput + float64(usage.CompletionTokens)/1e6*w.priceOutput

	w.mu.Lock()
	w.stats.Requests++
	w.stats.PromptTokens += int64(usage.PromptTokens)
	w.stats.CompletionTokens += int64(usage.CompletionTokens)
	w.stats.TotalTokens += int64(usage.TotalTokens)
	w.stats.CostUSD += cost
	total := w.stats
	w.mu.Unlock()

	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.TotalTokens == 0 {
		log.Printf("LLM: действие=%s модель=%s попытка=%d: API не вернул usage, расход токенов неизвестен; всего запросов=%d",
			action, model, attempt, total.Requests)
		return
	}
	log.Printf("LLM: действие=%s модель=%s попытка=%d токены=%d+%d (всего %d), стоимость=$%.6f; за сессию: запросов=%d, токенов=%d, стоимость=$%.6f",
		action, model, attempt, usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, cost,
		total.Requests, total.TotalTokens, total.CostUSD)
}

func isRetryable(err error) bool {
	var herr *httpError
	if errors.As(err, &herr) {
		switch herr.StatusCode {
		case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
			return true
		}
		return herr.StatusCode >= 500
	}
	var terr *transientError
	if errors.As(err, &terr) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func (w *Writer) attempts() int {
	if w.maxAttempts > 0 {
		return w.maxAttempts
	}
	return defaultMaxAttempts
}

func (w *Writer) retryDelayFor(attempt int, err error) time.Duration {
	base := w.retryDelay
	if base <= 0 {
		base = defaultRetryDelay
	}
	d := base
	for i := 1; i < attempt && d < maxRetryDelay; i++ {
		d *= 2
	}
	if d > maxRetryDelay {
		d = maxRetryDelay
	}
	var herr *httpError
	if errors.As(err, &herr) && herr.RetryAfter > d {
		d = herr.RetryAfter
		if d > maxRetryDelay {
			d = maxRetryDelay
		}
	}
	return d
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *Writer) modelFor(action Action) string {
	if action == ActionRewrite {
		if m := strings.TrimSpace(w.rewriteModel); m != "" {
			return m
		}
	}
	if m := strings.TrimSpace(w.model); m != "" {
		return m
	}
	return defaultModel
}

func (w *Writer) temperatureFor(action Action) float64 {
	if action == ActionRewrite {
		return w.rewriteTemp
	}
	return w.temperature
}

func (w *Writer) buildRequestPrompt(action Action, topic string, items []news.Item, previous string) (string, string) {
	_, user := buildPrompt(topic, items)
	system := strings.TrimSpace(w.systemPrompt)
	if system == "" {
		system = defaultSystemPrompt
	}
	if action == ActionRewrite {
		system += "\n\n" + rewriteInstruction
		if prev := strings.TrimSpace(previous); prev != "" {
			user += "\n\nПредыдущий вариант поста (напиши заметно другой, не повторяй его дословно):\n" +
				truncate(prev, maxPreviousForLLM)
		}
	}
	return system, user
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
