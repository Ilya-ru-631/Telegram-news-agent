package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleRSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<title>Пример Новостей</title>
<item>
  <title><![CDATA[Вышел Go 1.30]]></title>
  <link>https://example.com/go?utm=1&amp;x=2</link>
  <description><![CDATA[<p>Команда Go &laquo;выпустила&raquo; релиз.</p>]]></description>
  <pubDate>Tue, 22 Dec 2026 10:00:00 +0300</pubDate>
</item>
<item>
  <title>Без ссылки</title>
  <description>Такой элемент должен быть отброшен.</description>
</item>
</channel></rss>`

func TestParseFeedRSS(t *testing.T) {
	items, err := parseFeed([]byte(sampleRSS))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("получено %d элементов, ожидался 1", len(items))
	}
	it := items[0]
	if it.Title != "Вышел Go 1.30" {
		t.Errorf("Title = %q", it.Title)
	}
	if it.Link != "https://example.com/go?utm=1&x=2" {
		t.Errorf("Link = %q", it.Link)
	}
	if it.Summary != "Команда Go «выпустила» релиз." {
		t.Errorf("Summary = %q", it.Summary)
	}
	if it.Source != "Пример Новостей" {
		t.Errorf("Source = %q", it.Source)
	}
	want := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	if !it.Published.Equal(want) {
		t.Errorf("Published = %s, ожидалось %s", it.Published, want)
	}
}

const sampleAtom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Atom Example</title>
  <entry>
    <title>Новость из Atom</title>
    <link rel="self" href="https://example.com/self/1"/>
    <link rel="alternate" href="https://example.com/news/1"/>
    <summary>Коротко о главном.</summary>
    <updated>2026-12-22T09:30:00Z</updated>
  </entry>
</feed>`

func TestParseFeedAtom(t *testing.T) {
	items, err := parseFeed([]byte(sampleAtom))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("получено %d элементов, ожидался 1", len(items))
	}
	it := items[0]
	if it.Title != "Новость из Atom" || it.Link != "https://example.com/news/1" {
		t.Errorf("неожиданная запись: %+v", it)
	}
	if it.Summary != "Коротко о главном." || it.Source != "Atom Example" {
		t.Errorf("неожиданные Summary/Source: %+v", it)
	}
	want := time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC)
	if !it.Published.Equal(want) {
		t.Errorf("Published = %s, ожидалось %s", it.Published, want)
	}
}

func TestSelectNews(t *testing.T) {
	now := time.Now()
	items := []NewsItem{
		{Title: "Курс доллара снизился", Link: "https://e/1", Published: now},
		{Title: "Нейросети научились рисовать", Link: "https://e/2", Published: now.Add(-time.Hour)},
		{Title: "Нейросети научились рисовать", Link: "https://e/2", Published: now.Add(-time.Hour)}, // дубль
		{Title: "Старое про нейросети", Link: "https://e/3", Published: now.Add(-48 * time.Hour)},
		{Title: "Пропущенная новость про нейросети", Link: "https://e/4", Published: now},
	}
	got := SelectNews(items, "нейросети", 2, func(it NewsItem) bool { return it.Link == "https://e/4" })

	if len(got) != 2 {
		t.Fatalf("получено %d новостей, ожидалось 2", len(got))
	}
	if got[0].Link != "https://e/2" || got[1].Link != "https://e/3" {
		t.Errorf("неверный порядок или состав: %q, %q", got[0].Link, got[1].Link)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("ADMIN_CHAT_ID", "")
	_, err := LoadConfig()
	if err == nil {
		t.Fatal("ожидалась ошибка из-за пустых обязательных настроек")
	}
	if !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKEN") || !strings.Contains(err.Error(), "ADMIN_CHAT_ID") {
		t.Errorf("в ошибке нет имён обязательных переменных: %v", err)
	}

	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	t.Setenv("TELEGRAM_CHANNEL_ID", "-100777")
	t.Setenv("TOPIC", "наука")
	t.Setenv("RSS_FEEDS", "https://a.example/rss, https://b.example/atom")
	t.Setenv("MAX_NEWS", "3")
	t.Setenv("RUN_INTERVAL", "30m")
	t.Setenv("LLM_API_KEY", "   ")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.AdminID != 42 || cfg.ChannelID != -100777 || cfg.Topic != "наука" || cfg.MaxNews != 3 {
		t.Errorf("неожиданные значения: %+v", cfg)
	}
	if len(cfg.Feeds) != 2 || cfg.Feeds[1] != "https://b.example/atom" {
		t.Errorf("Feeds = %q", cfg.Feeds)
	}
	if cfg.Interval != 30*time.Minute {
		t.Errorf("Interval = %s", cfg.Interval)
	}
	if cfg.LLMAPIKey != "" || cfg.LLMModel != "gpt-4o-mini" || cfg.LLMBaseURL != "https://api.openai.com/v1" {
		t.Errorf("настройки LLM по умолчанию неверны: %+v", cfg)
	}
}

func TestWriterUsesLLM(t *testing.T) {
	var gotAuth string
	var gotReq chatRequest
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
	items := []NewsItem{{Title: "Заголовок", Link: "https://example.com/1", Summary: "Суть"}}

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

func TestWriterFallsBackToDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	w := &Writer{baseURL: srv.URL, apiKey: "key", model: "m", client: srv.Client()}
	got := w.Write(context.Background(), "технологии", []NewsItem{
		{Title: "Заголовок", Link: "https://example.com/1"},
	})
	for _, want := range []string{"Дайджест: технологии", "Заголовок", "https://example.com/1"} {
		if !strings.Contains(got, want) {
			t.Errorf("в запасном дайджесте нет %q:\n%s", want, got)
		}
	}
}

// fakeTelegram изображает Telegram Bot API и RSS-ленту, записывая все вызовы.
type fakeTelegram struct {
	mu     sync.Mutex
	calls  []fakeCall
	nextID int64
}

type fakeCall struct {
	method string
	body   map[string]any
}

func (f *fakeTelegram) record(method string, body map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{method: method, body: body})
}

func (f *fakeTelegram) find(method string, match func(body map[string]any) bool) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, c := range f.calls {
		if c.method == method && (match == nil || match(c.body)) {
			out = append(out, c.body)
		}
	}
	return out
}

func (f *fakeTelegram) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rss" {
			_, _ = w.Write([]byte(sampleRSS))
			return
		}
		const prefix = "/botTEST/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		method := strings.TrimPrefix(r.URL.Path, prefix)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("декодирование вызова %s: %v", method, err)
		}
		f.record(method, body)

		switch method {
		case "sendMessage":
			f.mu.Lock()
			f.nextID++
			id := f.nextID
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"result": map[string]any{
					"message_id": id,
					"chat":       map[string]any{"id": body["chat_id"]},
				},
			})
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}
}

func chatIDOf(body map[string]any) int64 {
	if v, ok := body["chat_id"].(float64); ok {
		return int64(v)
	}
	return 0
}

func TestApprovalFlow(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	cfg := Config{
		AdminID:    42,
		ChannelID:  -100777,
		Topic:      "технологии",
		Feeds:      []string{srv.URL + "/rss"},
		MaxNews:    2,
		LLMBaseURL: "http://unused.invalid",
	}
	a := NewAgent(cfg)
	a.tg.base = srv.URL
	a.tg.token = "TEST"
	a.feeds = srv.Client()

	ctx := context.Background()
	admin := &tgUser{ID: cfg.AdminID, FirstName: "Admin"}

	// 1. Администратор запускает сбор новостей командой /run.
	a.handleMessage(ctx, &tgMessage{
		From: admin,
		Chat: tgChat{ID: cfg.AdminID},
		Date: time.Now().Unix(),
		Text: "/run",
	})

	// Ждём, пока фоновая генерация положит черновик в хранилище.
	var d draft
	deadline := time.Now().Add(5 * time.Second)
	for d.id == "" && time.Now().Before(deadline) {
		a.mu.Lock()
		for _, dr := range a.drafts {
			d = *dr
		}
		a.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if d.id == "" {
		t.Fatal("черновик так и не появился")
	}

	draftMsgs := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == cfg.AdminID && b["reply_markup"] != nil })
	if len(draftMsgs) != 1 {
		t.Fatalf("ожидалось 1 сообщение с черновиком, получено %d", len(draftMsgs))
	}
	rawKeyboard, _ := json.Marshal(draftMsgs[0]["reply_markup"])
	for _, action := range []string{actionPublish, actionRegenerate, actionReject} {
		if !strings.Contains(string(rawKeyboard), `"`+action+":"+d.id+`"`) {
			t.Errorf("в клавиатуре нет кнопки %s:%s: %s", action, d.id, rawKeyboard)
		}
	}
	if !strings.Contains(draftMsgs[0]["text"].(string), "Дайджест: технологии") {
		t.Errorf("неожиданный текст черновика: %v", draftMsgs[0]["text"])
	}

	// 2. Чужой пользователь не может публиковать.
	a.handleCallback(ctx, &tgCallbackQuery{
		ID:   "cb-stranger",
		From: tgUser{ID: 99},
		Data: actionPublish + ":" + d.id,
	})
	if got := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == cfg.ChannelID }); len(got) != 0 {
		t.Fatalf("пост опубликован посторонним пользователем")
	}

	// 3. Администратор нажимает «Опубликовать».
	draftMessage := &tgMessage{MessageID: d.messageID, Chat: tgChat{ID: cfg.AdminID}}
	a.handleCallback(ctx, &tgCallbackQuery{
		ID:      "cb-publish",
		From:    *admin,
		Message: draftMessage,
		Data:    actionPublish + ":" + d.id,
	})

	published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == cfg.ChannelID })
	if len(published) != 1 {
		t.Fatalf("в канал отправлено %d сообщений, ожидалось 1", len(published))
	}
	if published[0]["reply_markup"] != nil {
		t.Errorf("опубликованный пост не должен содержать клавиатуру")
	}
	if text, _ := published[0]["text"].(string); !strings.Contains(text, "https://example.com/go") {
		t.Errorf("в опубликованном посте нет ссылки: %q", text)
	}

	edits := fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == cfg.AdminID })
	if len(edits) != 1 || !strings.Contains(edits[0]["text"].(string), "Опубликовано") {
		t.Fatalf("сообщение с черновиком не отмечено как опубликованное: %v", edits)
	}
	rawMarkup, _ := json.Marshal(edits[0]["reply_markup"])
	if string(rawMarkup) != `{"inline_keyboard":[]}` {
		t.Errorf("клавиатура не убрана после публикации: %s", rawMarkup)
	}

	if _, ok := a.getDraft(d.id); ok {
		t.Errorf("черновик остался в хранилище после публикации")
	}

	// 4. Повторное нажатие старой кнопки не публикует пост ещё раз.
	a.handleCallback(ctx, &tgCallbackQuery{
		ID:      "cb-again",
		From:    *admin,
		Message: draftMessage,
		Data:    actionPublish + ":" + d.id,
	})
	if again := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == cfg.ChannelID }); len(again) != 1 {
		t.Fatalf("повторное нажатие опубликовало пост ещё раз")
	}
	answers := fake.find("answerCallbackQuery", nil)
	if len(answers) != 3 {
		t.Errorf("ожидалось 3 ответа на нажатия, получено %d", len(answers))
	}
}
