package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"newsbot/internal/news"
)

func floatPtr(v float64) *float64 { return &v }

type recordedRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
}

func TestWriteUsesLLM(t *testing.T) {
	var gotAuth string
	var gotReq recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("неожиданный путь запроса: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("декодирование запроса: %v", err)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"  Готовый пост  "}}]}`))
	}))
	defer srv.Close()

	w := &Writer{baseURL: srv.URL + "/v1", apiKey: "secret", model: "test-model", client: srv.Client()}
	items := []news.Item{{Title: "Заголовок", Link: "https://example.com/1", Summary: "Суть"}}

	if got := w.Write(context.Background(), "технологии", items); got != "Готовый пост" {
		t.Fatalf("Write = %q", got)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotReq.Model != "test-model" || len(gotReq.Messages) != 2 {
		t.Fatalf("неожиданный запрос: %+v", gotReq)
	}
	if !strings.Contains(gotReq.Messages[1].Content, "https://example.com/1") {
		t.Errorf("в промпте нет ссылки на материал: %q", gotReq.Messages[1].Content)
	}
}

func TestBuildPromptPrefersArticle(t *testing.T) {
	_, user := buildPrompt("технологии", []news.Item{
		{
			Title:   "Заголовок",
			Link:    "https://example.com/1",
			Summary: "Короткое описание",
			Article: "Полный текст статьи.\n\nВторой абзац с подробностями.",
		},
		{
			Title:   "Без статьи",
			Link:    "https://example.com/2",
			Summary: "Описание из ленты",
		},
	})
	if !strings.Contains(user, "Полный текст статьи. Второй абзац") {
		t.Errorf("в промпте нет текста статьи: %s", user)
	}
	if strings.Contains(user, "Короткое описание") {
		t.Errorf("вместо статьи подставлено краткое описание: %s", user)
	}
	if !strings.Contains(user, "Описание из ленты") {
		t.Errorf("без статьи должно использоваться описание из ленты: %s", user)
	}
}

func TestWriteFallsBackToDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	w := &Writer{baseURL: srv.URL, apiKey: "key", model: "m", client: srv.Client(), maxAttempts: 1}
	got := w.Write(context.Background(), "технологии", []news.Item{
		{Title: "Заголовок", Link: "https://example.com/1", Summary: "Кратко о главном."},
	})
	for _, want := range []string{"Дайджест: технологии", "Заголовок", "Кратко о главном.", "https://example.com/1"} {
		if !strings.Contains(got, want) {
			t.Errorf("в запасном дайджесте нет %q:\n%s", want, got)
		}
	}
}

func TestWriteWithoutKeyUsesDigest(t *testing.T) {
	w := New(Options{})
	got := w.Write(context.Background(), "", []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}})
	if !strings.Contains(got, "Дайджест новостей") || !strings.Contains(got, "Заголовок") {
		t.Errorf("неожиданный дайджест:\n%s", got)
	}
}

func TestWriteWithoutKeyNeverCallsNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("сеть не должна вызываться без ключа: %s", r.URL.Path)
	}))
	defer srv.Close()

	w := &Writer{baseURL: srv.URL, model: "m", client: srv.Client()}
	_ = w.Write(context.Background(), "тема", []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}})
}

func TestWriteUsesPromptModelAndRecordsCost(t *testing.T) {
	var gotReq recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("декодирование запроса: %v", err)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Пост https://example.com/1"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prev) })

	w := New(Options{
		BaseURL:      srv.URL,
		APIKey:       "k",
		Model:        "main-model",
		Temperature:  floatPtr(0.2),
		SystemPrompt: "Ты тестовый редактор.",
		Timeout:      5 * time.Second,
		MaxAttempts:  2,
		PriceInput:   2.0,
		PriceOutput:  4.0,
	})
	w.client = srv.Client()
	items := []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}}

	if got := w.Write(context.Background(), "технологии", items); got != "Пост https://example.com/1" {
		t.Fatalf("Write = %q", got)
	}
	if gotReq.Model != "main-model" || gotReq.Temperature != 0.2 {
		t.Errorf("неожиданные модель/температура: %+v", gotReq)
	}
	if gotReq.Messages[0].Content != "Ты тестовый редактор." {
		t.Errorf("системный промпт не передан: %q", gotReq.Messages[0].Content)
	}

	stats := w.Stats()
	if stats.Requests != 1 || stats.PromptTokens != 1000 || stats.CompletionTokens != 500 || stats.TotalTokens != 1500 {
		t.Errorf("неожиданная статистика токенов: %+v", stats)
	}
	const wantCost = 1000.0/1e6*2.0 + 500.0/1e6*4.0
	if math.Abs(stats.CostUSD-wantCost) > 1e-9 {
		t.Errorf("стоимость = %f, ожидалось %f", stats.CostUSD, wantCost)
	}
	logs := logBuf.String()
	for _, want := range []string{"модель=main-model", "токены=1000+500", "стоимость=$0.004000"} {
		if !strings.Contains(logs, want) {
			t.Errorf("в логе нет %q:\n%s", want, logs)
		}
	}
}

func TestRewriteUsesSeparateModelTemperatureAndPrevious(t *testing.T) {
	var reqs []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req recordedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("декодирование запроса: %v", err)
		}
		reqs = append(reqs, req)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Другой вариант https://example.com/1"}}]}`))
	}))
	defer srv.Close()

	w := New(Options{
		BaseURL:            srv.URL,
		APIKey:             "k",
		Model:              "main-model",
		RewriteModel:       "rewrite-model",
		Temperature:        floatPtr(0.3),
		RewriteTemperature: floatPtr(0.95),
		SystemPrompt:       "Промпт стиля.",
		MaxAttempts:        1,
	})
	w.client = srv.Client()
	items := []news.Item{{Title: "Новость", Link: "https://example.com/1"}}

	_ = w.Write(context.Background(), "технологии", items)
	if got := w.Rewrite(context.Background(), "технологии", items, "Старый вариант поста"); got != "Другой вариант https://example.com/1" {
		t.Fatalf("Rewrite = %q", got)
	}
	if len(reqs) != 2 {
		t.Fatalf("запросов к LLM: %d, ожидалось 2", len(reqs))
	}
	if reqs[0].Model != "main-model" || reqs[0].Temperature != 0.3 {
		t.Errorf("неожиданные параметры обычной генерации: %+v", reqs[0])
	}
	if reqs[1].Model != "rewrite-model" || reqs[1].Temperature != 0.95 {
		t.Errorf("неожиданные параметры «Переписать»: %+v", reqs[1])
	}
	if !strings.Contains(reqs[1].Messages[0].Content, "повторная генерация") {
		t.Errorf("в системном промпте нет указания на повторную генерацию: %q", reqs[1].Messages[0].Content)
	}
	if !strings.Contains(reqs[1].Messages[1].Content, "Старый вариант поста") {
		t.Errorf("в промпте нет прошлого варианта: %q", reqs[1].Messages[1].Content)
	}
}

func TestWriteRetriesTransientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, `{"error":"busy"}`, http.StatusServiceUnavailable)
		case 2:
			http.Error(w, `{"error":"slow down"}`, http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Готовый пост"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		}
	}))
	defer srv.Close()

	w := New(Options{BaseURL: srv.URL, APIKey: "k", Model: "m", MaxAttempts: 3})
	w.client = srv.Client()
	w.retryDelay = time.Millisecond
	items := []news.Item{{Title: "Новость", Link: "https://example.com/1"}}

	if got := w.Write(context.Background(), "технологии", items); got != "Готовый пост" {
		t.Fatalf("Write = %q", got)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("запросов к LLM: %d, ожидалось 3", got)
	}
	if stats := w.Stats(); stats.Requests != 1 || stats.TotalTokens != 15 {
		t.Errorf("учтены не все токены: %+v", stats)
	}
}

func TestWriteDoesNotRetryClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"bad key"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	w := New(Options{BaseURL: srv.URL, APIKey: "k", Model: "m", MaxAttempts: 3})
	w.client = srv.Client()
	w.retryDelay = time.Millisecond
	items := []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}}

	got := w.Write(context.Background(), "технологии", items)
	if !strings.Contains(got, "Дайджест: технологии") {
		t.Errorf("при 401 ожидался шаблонный дайджест, получено: %q", got)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("запросов к LLM: %d, ожидался 1 без повторов", n)
	}
}

func TestWriteRetriesTimeout(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Готовый пост"}}]}`))
	}))
	defer srv.Close()

	w := New(Options{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: 30 * time.Millisecond, MaxAttempts: 2})
	w.client = srv.Client()
	w.retryDelay = time.Millisecond
	items := []news.Item{{Title: "Новость", Link: "https://example.com/1"}}

	if got := w.Write(context.Background(), "технологии", items); got != "Готовый пост" {
		t.Fatalf("Write = %q", got)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("запросов к LLM: %d, ожидалось 2", n)
	}
}

func TestWriteSanitizesModelOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"# **Заголовок**\n\nТекст [источник](https://example.com/1) и https://evil.example/x.\n\n**жирный**"}}]}`))
	}))
	defer srv.Close()

	w := New(Options{BaseURL: srv.URL, APIKey: "k", Model: "m", MaxAttempts: 1})
	w.client = srv.Client()
	items := []news.Item{{Title: "Новость", Link: "https://example.com/1"}}

	got := w.Write(context.Background(), "технологии", items)
	for _, want := range []string{"Заголовок", "источник (https://example.com/1)", "жирный"} {
		if !strings.Contains(got, want) {
			t.Errorf("в посте нет %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"Дайджест", "evil.example", "**", "# "} {
		if strings.Contains(got, bad) {
			t.Errorf("в посте осталось %q:\n%s", bad, got)
		}
	}
}

func TestWriteFallsBackWhenModelOutputInvalid(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// После очистки Markdown и чужой ссылки не остаётся текста — пост невалиден.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"**https://evil.example/x**"}}]}`))
	}))
	defer srv.Close()

	w := New(Options{BaseURL: srv.URL, APIKey: "k", Model: "m", MaxAttempts: 3})
	w.client = srv.Client()
	w.retryDelay = time.Millisecond
	items := []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}}

	got := w.Write(context.Background(), "технологии", items)
	if !strings.Contains(got, "Дайджест: технологии") || !strings.Contains(got, "https://example.com/1") {
		t.Errorf("при невалидном ответе модели ожидался дайджест: %q", got)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("невалидный ответ не должен повторяться: запросов %d", n)
	}
}
