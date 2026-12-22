package writer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"newsbot/internal/news"
)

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

	w := &Writer{baseURL: srv.URL, apiKey: "key", model: "m", client: srv.Client()}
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
