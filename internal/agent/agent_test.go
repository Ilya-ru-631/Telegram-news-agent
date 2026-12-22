package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"newsbot/internal/config"
	"newsbot/internal/storage"
	"newsbot/internal/telegram"
)

const (
	testToken   = "TEST"
	testAdminID = int64(42)
	testChannel = int64(-100777)
)

const testRSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<title>Тестовая лента</title>
<item>
  <title>Вышел Go 1.30</title>
  <link>https://example.com/go?utm=1&amp;x=2</link>
  <description><![CDATA[<p>Команда Go выпустила релиз.</p>]]></description>
  <pubDate>Tue, 22 Dec 2026 10:00:00 +0300</pubDate>
</item>
</channel></rss>`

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
			_, _ = w.Write([]byte(testRSS))
			return
		}
		prefix := "/bot" + testToken + "/"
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

func newTestAgent(t *testing.T, srv *httptest.Server, statePath string) *Agent {
	t.Helper()
	store, err := storage.Open(statePath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	cfg := config.Config{
		BotToken:   testToken,
		AdminID:    testAdminID,
		ChannelID:  testChannel,
		Topic:      "технологии",
		Feeds:      []string{srv.URL + "/rss"},
		MaxNews:    2,
		LLMBaseURL: "http://unused.invalid",
		StateFile:  statePath,
	}
	a := New(cfg, store)
	a.tg = telegram.New(testToken, telegram.WithBaseURL(srv.URL))
	a.feeds = srv.Client()
	return a
}

var draftIDRe = regexp.MustCompile(`"` + actionPublish + `:([0-9a-f]+)"`)

// waitDraft ждёт, пока фоновая генерация отправит черновик и сохранит его
// вместе со списком использованных ссылок.
func waitDraft(t *testing.T, fake *fakeTelegram, a *Agent) (storage.Draft, map[string]any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msgs := fake.find("sendMessage", func(b map[string]any) bool {
			return chatIDOf(b) == testAdminID && b["reply_markup"] != nil
		})
		if len(msgs) == 1 {
			raw, _ := json.Marshal(msgs[0]["reply_markup"])
			if m := draftIDRe.FindSubmatch(raw); m != nil {
				if d, ok := a.store.Draft(string(m[1])); ok && len(d.Items) > 0 && a.store.IsSeen(d.Items[0].Link) {
					return d, msgs[0]
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("черновик так и не появился")
	return storage.Draft{}, nil
}

func runCmd(admin *telegram.User) *telegram.Message {
	return &telegram.Message{
		From: admin,
		Chat: telegram.Chat{ID: testAdminID},
		Date: time.Now().Unix(),
		Text: "/run",
	}
}

func TestApprovalFlow(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	a := newTestAgent(t, srv, statePath)
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	// 1. Администратор запускает сбор новостей командой /run.
	a.handleMessage(ctx, runCmd(admin))
	d, draftMsg := waitDraft(t, fake, a)

	rawKeyboard, _ := json.Marshal(draftMsg["reply_markup"])
	for _, action := range []string{actionPublish, actionRegenerate, actionReject} {
		if !strings.Contains(string(rawKeyboard), `"`+action+":"+d.ID+`"`) {
			t.Errorf("в клавиатуре нет кнопки %s:%s: %s", action, d.ID, rawKeyboard)
		}
	}
	if text, _ := draftMsg["text"].(string); !strings.Contains(text, "Дайджест: технологии") || !strings.Contains(text, "Вышел Go 1.30") {
		t.Errorf("неожиданный текст черновика: %v", draftMsg["text"])
	}
	if preview, _ := draftMsg["link_preview_options"].(map[string]any); preview["is_disabled"] != true {
		t.Errorf("в черновике не отключено превью ссылок: %v", draftMsg["link_preview_options"])
	}

	// 2. Чужой пользователь не может публиковать.
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID:   "cb-stranger",
		From: telegram.User{ID: 99},
		Data: actionPublish + ":" + d.ID,
	})
	if got := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(got) != 0 {
		t.Fatal("пост опубликован посторонним пользователем")
	}

	// 3. Администратор нажимает «Опубликовать».
	draftMessage := &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}}
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID:      "cb-publish",
		From:    *admin,
		Message: draftMessage,
		Data:    actionPublish + ":" + d.ID,
	})

	published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel })
	if len(published) != 1 {
		t.Fatalf("в канал отправлено %d сообщений, ожидалось 1", len(published))
	}
	if published[0]["reply_markup"] != nil {
		t.Errorf("опубликованный пост не должен содержать клавиатуру")
	}
	if text, _ := published[0]["text"].(string); !strings.Contains(text, "https://example.com/go?utm=1&x=2") {
		t.Errorf("в опубликованном посте нет ссылки: %q", text)
	}

	edits := fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if len(edits) != 1 || !strings.Contains(edits[0]["text"].(string), "Опубликовано") {
		t.Fatalf("сообщение с черновиком не отмечено как опубликованное: %v", edits)
	}
	rawMarkup, _ := json.Marshal(edits[0]["reply_markup"])
	if string(rawMarkup) != `{"inline_keyboard":[]}` {
		t.Errorf("клавиатура не убрана после публикации: %s", rawMarkup)
	}

	if _, ok := a.store.Draft(d.ID); ok {
		t.Errorf("черновик остался в хранилище после публикации")
	}

	// 4. Повторное нажатие старой кнопки не публикует пост ещё раз.
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID:      "cb-again",
		From:    *admin,
		Message: draftMessage,
		Data:    actionPublish + ":" + d.ID,
	})
	if again := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(again) != 1 {
		t.Fatalf("повторное нажатие опубликовало пост ещё раз")
	}
	answers := fake.find("answerCallbackQuery", nil)
	if len(answers) != 3 {
		t.Errorf("ожидалось 3 ответа на нажатия, получено %d", len(answers))
	}
}

func TestDraftSurvivesRestart(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a1 := newTestAgent(t, srv, statePath)
	a1.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a1)

	// «Перезапуск»: новый экземпляр агента читает то же состояние с диска.
	a2 := newTestAgent(t, srv, statePath)
	a2.handleCallback(ctx, &telegram.CallbackQuery{
		ID:      "cb-publish",
		From:    *admin,
		Message: &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    actionPublish + ":" + d.ID,
	})

	published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel })
	if len(published) != 1 {
		t.Fatalf("после перезапуска опубликовано %d сообщений, ожидалось 1", len(published))
	}
	if _, ok := a2.store.Draft(d.ID); ok {
		t.Error("черновик не удалён после публикации")
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("файл состояния не создан: %v", err)
	}
}

func TestSeenLinksSurviveRestart(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a1 := newTestAgent(t, srv, statePath)
	a1.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a1)

	// Отклоняем черновик: ссылка из него уже считается использованной.
	a1.handleCallback(ctx, &telegram.CallbackQuery{
		ID:      "cb-reject",
		From:    *admin,
		Message: &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    actionReject + ":" + d.ID,
	})

	// После перезапуска та же новость не должна попасть в новый черновик.
	a2 := newTestAgent(t, srv, statePath)
	a2.handleMessage(ctx, runCmd(admin))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		noNews := fake.find("sendMessage", func(b map[string]any) bool {
			text, _ := b["text"].(string)
			return chatIDOf(b) == testAdminID && strings.Contains(text, "Новых новостей")
		})
		if len(noNews) == 1 {
			drafts, _ := a2.store.Stats()
			if drafts != 0 {
				t.Errorf("после перезапуска создан лишний черновик")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("после перезапуска бот предложил уже использованную новость")
}
