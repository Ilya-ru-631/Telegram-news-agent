package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	mu          sync.Mutex
	calls       []fakeCall
	nextID      int64
	failChannel bool // sendMessage в канал отвечает 403
}

type fakeCall struct {
	method string
	body   map[string]any
	failed bool
}

func (f *fakeTelegram) record(method string, body map[string]any, failed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{method: method, body: body, failed: failed})
}

func (f *fakeTelegram) setFailChannel(fail bool) {
	f.mu.Lock()
	f.failChannel = fail
	f.mu.Unlock()
}

// find возвращает только успешные вызовы метода.
func (f *fakeTelegram) find(method string, match func(body map[string]any) bool) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, c := range f.calls {
		if c.method == method && !c.failed && (match == nil || match(c.body)) {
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

		f.mu.Lock()
		failed := method == "sendMessage" && f.failChannel && chatIDOf(body) == testChannel
		f.mu.Unlock()
		f.record(method, body, failed)
		if failed {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the channel chat"}`))
			return
		}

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
	for _, action := range []string{actionPublish, actionRegenerate, actionReject, actionLater} {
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

func TestEditDraftByReply(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	a := newTestAgent(t, srv, filepath.Join(t.TempDir(), "state.json"))
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a)

	reply := func(text string, to int64) *telegram.Message {
		return &telegram.Message{
			From:           admin,
			Chat:           telegram.Chat{ID: testAdminID},
			Date:           time.Now().Unix(),
			Text:           text,
			ReplyToMessage: &telegram.Message{MessageID: to, Chat: telegram.Chat{ID: testAdminID}},
		}
	}

	// Правка текста ответом на сообщение черновика.
	a.handleMessage(ctx, reply("Мой отредактированный пост", d.MessageID))
	updated, ok := a.store.Draft(d.ID)
	if !ok || updated.Post != "Мой отредактированный пост" {
		t.Fatalf("правка не сохранилась: ok=%v post=%q", ok, updated.Post)
	}
	edits := fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if len(edits) == 0 {
		t.Fatal("сообщение черновика не обновлено")
	}
	last := edits[len(edits)-1]
	if text, _ := last["text"].(string); !strings.Contains(text, "Мой отредактированный пост") {
		t.Errorf("в обновлённом сообщении нет нового текста: %q", text)
	}
	rawKeys, _ := json.Marshal(last["reply_markup"])
	if !strings.Contains(string(rawKeys), actionPublish+":"+d.ID) {
		t.Errorf("после правки пропала клавиатура черновика: %s", rawKeys)
	}

	// Слишком длинный текст отклоняется, черновик не меняется.
	a.handleMessage(ctx, reply(strings.Repeat("я", maxEditedPostRunes+1), d.MessageID))
	if after, _ := a.store.Draft(d.ID); after.Post != "Мой отредактированный пост" {
		t.Error("слишком длинный текст изменил черновик")
	}
	warnings := fake.find("sendMessage", func(b map[string]any) bool {
		text, _ := b["text"].(string)
		return chatIDOf(b) == testAdminID && strings.Contains(text, "слишком длинный")
	})
	if len(warnings) != 1 {
		t.Errorf("ожидалось одно предупреждение о длине, получено %d", len(warnings))
	}

	// Ответ на постороннее сообщение ничего не меняет.
	a.handleMessage(ctx, reply("Не трогай это", 9999))
	if after, _ := a.store.Draft(d.ID); after.Post != "Мой отредактированный пост" {
		t.Error("ответ на постороннее сообщение изменил черновик")
	}
}

func TestSnoozeAndScheduledPublish(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	a := newTestAgent(t, srv, filepath.Join(t.TempDir(), "state.json"))
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a)
	draftMessage := &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}}
	click := func(id, data string) {
		a.handleCallback(ctx, &telegram.CallbackQuery{ID: id, From: *admin, Message: draftMessage, Data: data})
	}

	// Кнопка «Отложить» показывает варианты времени, черновик не меняется.
	click("cb-later", actionLater+":"+d.ID)
	if afterMenu, _ := a.store.Draft(d.ID); !afterMenu.PublishAt.IsZero() {
		t.Fatal("меню отложенной публикации не должно менять расписание")
	}
	edits := fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if len(edits) == 0 {
		t.Fatal("меню выбора времени не отправлено")
	}
	menu := edits[len(edits)-1]
	if text, _ := menu["text"].(string); !strings.Contains(text, "Когда опубликовать") {
		t.Errorf("нет меню выбора времени: %q", text)
	}
	rawMenu, _ := json.Marshal(menu["reply_markup"])
	for _, opt := range snoozeOptions {
		want := fmt.Sprintf(`%s:%s:%d`, actionSnooze, d.ID, opt.minutes)
		if !strings.Contains(string(rawMenu), want) {
			t.Errorf("в меню нет кнопки %s: %s", want, rawMenu)
		}
	}

	// Недопустимый вариант времени отклоняется.
	click("cb-bad", actionSnooze+":"+d.ID+":17")
	if afterBad, _ := a.store.Draft(d.ID); !afterBad.PublishAt.IsZero() {
		t.Fatal("произвольное время из callback_data было принято")
	}

	// Откладываем на час.
	click("cb-snooze", fmt.Sprintf("%s:%s:%d", actionSnooze, d.ID, 60))
	scheduled, _ := a.store.Draft(d.ID)
	if in := time.Until(scheduled.PublishAt); in < 55*time.Minute || in > 61*time.Minute {
		t.Fatalf("неожиданное время публикации: %s", scheduled.PublishAt)
	}
	edits = fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if text, _ := edits[len(edits)-1]["text"].(string); !strings.Contains(text, "Отложено до") {
		t.Errorf("в сообщении нет пометки об отложенной публикации: %q", text)
	}

	// До назначенного времени планировщик ничего не публикует.
	a.publishDue(ctx, time.Now())
	if got := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(got) != 0 {
		t.Fatal("пост опубликован раньше времени")
	}

	// В назначенное время — ровно одна публикация, повторный тик ничего не делает.
	due := scheduled.PublishAt.Add(time.Second)
	a.publishDue(ctx, due)
	a.publishDue(ctx, due.Add(time.Minute))
	published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel })
	if len(published) != 1 {
		t.Fatalf("опубликовано %d сообщений, ожидалось 1", len(published))
	}
	if _, ok := a.store.Draft(d.ID); ok {
		t.Error("черновик не закрыт после отложенной публикации")
	}
	edits = fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if text, _ := edits[len(edits)-1]["text"].(string); !strings.Contains(text, "по расписанию") {
		t.Errorf("в сообщении нет пометки о публикации по расписанию: %q", text)
	}
}

func TestPublishFailureKeepsDraft(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	a := newTestAgent(t, srv, filepath.Join(t.TempDir(), "state.json"))
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a)
	draftMessage := &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}}

	// Telegram отвечает 403: пост не уходит, черновик остаётся активным.
	fake.setFailChannel(true)
	a.handleCallback(ctx, &telegram.CallbackQuery{ID: "cb-fail", From: *admin, Message: draftMessage, Data: actionPublish + ":" + d.ID})

	if published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(published) != 0 {
		t.Fatal("неудачная отправка засчитана как публикация")
	}
	still, ok := a.store.Draft(d.ID)
	if !ok {
		t.Fatal("черновик пропал после неудачной публикации")
	}
	if still.Status != storage.StatusActive {
		t.Errorf("статус после неудачной публикации = %q, ожидался активный", still.Status)
	}
	alerts := fake.find("answerCallbackQuery", nil)
	if len(alerts) == 0 {
		t.Fatal("администратор не получил ответ на нажатие")
	}
	lastAlert := alerts[len(alerts)-1]
	if lastAlert["show_alert"] != true {
		t.Errorf("ошибка публикации должна показываться всплывающим окном: %v", lastAlert)
	}
	if text, _ := lastAlert["text"].(string); !strings.Contains(text, "403") || !strings.Contains(text, "администратором") {
		t.Errorf("неожиданный текст ошибки: %q", text)
	}

	// Повторная попытка после устранения проблемы проходит.
	fake.setFailChannel(false)
	a.handleCallback(ctx, &telegram.CallbackQuery{ID: "cb-ok", From: *admin, Message: draftMessage, Data: actionPublish + ":" + d.ID})
	published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel })
	if len(published) != 1 {
		t.Fatalf("после повтора опубликовано %d сообщений, ожидалось 1", len(published))
	}
	if _, ok := a.store.Draft(d.ID); ok {
		t.Error("черновик не удалён после успешной публикации")
	}
}

func TestScheduledPublishFailureNotifiesAdmin(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	a := newTestAgent(t, srv, filepath.Join(t.TempDir(), "state.json"))
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	a.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a)
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID: "cb-snooze", From: *admin,
		Message: &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    fmt.Sprintf("%s:%s:%d", actionSnooze, d.ID, 60),
	})
	scheduled, _ := a.store.Draft(d.ID)

	// В момент публикации Telegram недоступен.
	fake.setFailChannel(true)
	a.publishDue(ctx, scheduled.PublishAt.Add(time.Second))

	still, ok := a.store.Draft(d.ID)
	if !ok || still.Status != storage.StatusActive || !still.PublishAt.IsZero() {
		t.Fatalf("после сбоя черновик должен стать активным без расписания: ok=%v %+v", ok, still)
	}
	warn := fake.find("sendMessage", func(b map[string]any) bool {
		text, _ := b["text"].(string)
		return chatIDOf(b) == testAdminID && strings.Contains(text, "Не удалось опубликовать по расписанию")
	})
	if len(warn) != 1 {
		t.Fatalf("администратор не уведомлён о сбое: %d сообщений", len(warn))
	}
	// Планировщик не повторяет попытку бесконечно.
	a.publishDue(ctx, scheduled.PublishAt.Add(2*time.Second))
	if published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(published) != 0 {
		t.Error("после сбоя планировщик повторил отправку")
	}
}

func TestStuckPublishingRecoveredOnStart(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()
	statePath := filepath.Join(t.TempDir(), "state.json")

	// Имитируем падение посреди отправки: в состоянии черновик помечен как публикуемый.
	seed, err := storage.Open(statePath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	const id = "5tuck001"
	if err := seed.PutDraft(storage.Draft{
		ID:        id,
		Topic:     "технологии",
		Post:      "Готовый пост",
		CreatedAt: time.Now(),
		ChatID:    testAdminID,
		MessageID: 500,
		PublishAt: time.Now().Add(-time.Minute),
		Status:    storage.StatusPublishing,
	}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}

	a := newTestAgent(t, srv, statePath)
	ctx := context.Background()

	// Запуск: черновик возвращается в активные, расписание снято, администратор предупреждён.
	a.recoverStuck(ctx)
	recovered, ok := a.store.Draft(id)
	if !ok || recovered.Status != storage.StatusActive || !recovered.PublishAt.IsZero() {
		t.Fatalf("черновик не восстановлен: ok=%v %+v", ok, recovered)
	}
	warnings := fake.find("sendMessage", func(b map[string]any) bool {
		text, _ := b["text"].(string)
		return chatIDOf(b) == testAdminID && strings.Contains(text, "Проверьте канал")
	})
	if len(warnings) != 1 {
		t.Fatalf("ожидалось предупреждение администратору, получено %d", len(warnings))
	}

	// Планировщик не отправляет восстановленный черновик сам.
	a.publishDue(ctx, time.Now().Add(time.Hour))
	if published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(published) != 0 {
		t.Fatal("после перезапуска пост опубликован автоматически")
	}

	// Решение за администратором: явное нажатие «Опубликовать» отправляет пост.
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID: "cb-retry", From: *admin,
		Message: &telegram.Message{MessageID: recovered.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    actionPublish + ":" + id,
	})
	if published := fake.find("sendMessage", func(b map[string]any) bool { return chatIDOf(b) == testChannel }); len(published) != 1 {
		t.Fatalf("после подтверждения опубликовано %d сообщений, ожидалось 1", len(published))
	}
}

func TestStatusAndCancel(t *testing.T) {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	a := newTestAgent(t, srv, filepath.Join(t.TempDir(), "state.json"))
	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}

	send := func(text string) {
		a.handleMessage(ctx, &telegram.Message{
			From: admin, Chat: telegram.Chat{ID: testAdminID}, Date: time.Now().Unix(), Text: text,
		})
	}
	hasReply := func(substr string) bool {
		msgs := fake.find("sendMessage", func(b map[string]any) bool {
			text, _ := b["text"].(string)
			return chatIDOf(b) == testAdminID && strings.Contains(text, substr)
		})
		return len(msgs) > 0
	}

	send("/status")
	if !hasReply("Активных черновиков нет") {
		t.Fatal("пустой /status не сообщил об отсутствии черновиков")
	}

	send("/run")
	d, _ := waitDraft(t, fake, a)

	send("/status")
	statusMsgs := fake.find("sendMessage", func(b map[string]any) bool {
		text, _ := b["text"].(string)
		return chatIDOf(b) == testAdminID && strings.Contains(text, "Активные черновики (1)")
	})
	if len(statusMsgs) != 1 {
		t.Fatalf("ожидался один ответ /status, получено %d", len(statusMsgs))
	}
	status, _ := statusMsgs[0]["text"].(string)
	for _, want := range []string{d.ID, "технологии", "без расписания"} {
		if !strings.Contains(status, want) {
			t.Errorf("в /status нет %q:\n%s", want, status)
		}
	}

	// Откладываем и проверяем, что /status показывает время публикации.
	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID: "cb-snooze", From: *admin,
		Message: &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    fmt.Sprintf("%s:%s:%d", actionSnooze, d.ID, 180),
	})
	send("/status")
	if !hasReply("публикация") {
		t.Fatal("/status не показал отложенную публикацию")
	}

	// /cancel: подсказка, ненайденный id, затем отмена.
	send("/cancel")
	if !hasReply("Использование: /cancel") {
		t.Error("нет подсказки по /cancel")
	}
	send("/cancel нет-такого")
	if !hasReply("не найден") {
		t.Error("нет сообщения о ненайденном черновике")
	}
	send("/cancel " + d.ID)
	if !hasReply("отменён") {
		t.Error("нет подтверждения отмены")
	}
	if _, ok := a.store.Draft(d.ID); ok {
		t.Error("/cancel не удалил черновик")
	}
	edits := fake.find("editMessageText", func(b map[string]any) bool { return chatIDOf(b) == testAdminID })
	if len(edits) == 0 {
		t.Fatal("сообщение черновика не отредактировано")
	}
	if last, _ := edits[len(edits)-1]["text"].(string); !strings.Contains(last, "Отменено командой /cancel") {
		t.Errorf("сообщение черновика не помечено отменённым: %q", last)
	}
}

func TestProposeUsesSearchFeedAndFullArticle(t *testing.T) {
	fake := &fakeTelegram{}
	tgHandler := fake.handler(t)
	var gotQuery string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Фиксированная лента</title>
<item>
  <title>Технологии: новый релиз</title>
  <link>` + srv.URL + `/article?utm_source=rss</link>
  <description>Коротко о релизе.</description>
  <pubDate>Tue, 22 Dec 2026 10:00:00 +0300</pubDate>
</item>
</channel></rss>`))
		case "/search":
			gotQuery = r.URL.Query().Get("q")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Поиск по теме</title>
<item>
  <title>Новые технологии связи</title>
  <link>` + srv.URL + `/search-article</link>
  <description>Кратко о связи.</description>
</item>
</channel></rss>`))
		case "/article", "/search-article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body><article><p>Полный текст статьи с подробностями, которого нет в кратком описании из ленты.</p></article></body></html>`))
		default:
			tgHandler.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := storage.Open(statePath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	cfg := config.Config{
		BotToken:      testToken,
		AdminID:       testAdminID,
		ChannelID:     testChannel,
		Topic:         "технологии",
		Feeds:         []string{srv.URL + "/rss"},
		SearchFeeds:   []string{srv.URL + "/search?q={query}&hl=ru"},
		MaxNews:       2,
		MaxAge:        72 * time.Hour,
		FetchArticles: true,
		LLMBaseURL:    "http://unused.invalid",
		StateFile:     statePath,
	}
	a := New(cfg, store)
	a.tg = telegram.New(testToken, telegram.WithBaseURL(srv.URL))
	a.feeds = srv.Client()

	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}
	a.handleMessage(context.Background(), runCmd(admin))
	d, _ := waitDraft(t, fake, a)

	if gotQuery != "технологии" {
		t.Errorf("поисковая лента получила q=%q", gotQuery)
	}
	if len(d.Items) != 2 {
		t.Fatalf("в черновике %d новостей, ожидалось 2 (лента + поиск): %+v", len(d.Items), d.Items)
	}
	links := map[string]bool{}
	for _, it := range d.Items {
		links[it.Link] = true
		if !strings.Contains(it.Article, "Полный текст статьи с подробностями") {
			t.Errorf("для %s не извлечён текст статьи: %q", it.Link, it.Article)
		}
	}
	if !links[srv.URL+"/article"] || !links[srv.URL+"/search-article"] {
		t.Errorf("ссылки не канонизированы или новость из поиска потеряна: %v", links)
	}
	if strings.Contains(d.Post, "utm_source") {
		t.Errorf("в посте осталась tracking-метка: %s", d.Post)
	}
}

func TestRegenerateUsesRewriteModelAndPrompt(t *testing.T) {
	fake := &fakeTelegram{}
	tgHandler := fake.handler(t)

	type llmMessage struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	type llmRequest struct {
		Model       string       `json:"model"`
		Temperature float64      `json:"temperature"`
		Messages    []llmMessage `json:"messages"`
	}
	var mu sync.Mutex
	var reqs []llmRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Тестовая лента</title>
<item>
  <title>Новость дня</title>
  <link>https://example.com/news</link>
  <description>Подробности.</description>
</item>
</channel></rss>`))
		case "/v1/chat/completions":
			var req llmRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("декодирование запроса LLM: %v", err)
			}
			mu.Lock()
			reqs = append(reqs, req)
			n := len(reqs)
			mu.Unlock()
			content := "Первый вариант https://example.com/news"
			if n > 1 {
				content = "Второй вариант https://example.com/news"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}}},
				"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150},
			})
		default:
			tgHandler.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := storage.Open(statePath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	cfg := config.Config{
		BotToken:              testToken,
		AdminID:               testAdminID,
		ChannelID:             testChannel,
		Topic:                 "технологии",
		Feeds:                 []string{srv.URL + "/rss"},
		MaxNews:               1,
		LLMBaseURL:            srv.URL + "/v1",
		LLMAPIKey:             "key",
		LLMModel:              "main-model",
		LLMRewriteModel:       "rewrite-model",
		LLMTemperature:        0.35,
		LLMRewriteTemperature: 0.85,
		Prompt:                "Ты тестовый редактор.",
		LLMTimeout:            5 * time.Second,
		StateFile:             statePath,
	}
	a := New(cfg, store)
	a.tg = telegram.New(testToken, telegram.WithBaseURL(srv.URL))
	a.feeds = srv.Client()

	ctx := context.Background()
	admin := &telegram.User{ID: testAdminID, FirstName: "Admin"}
	a.handleMessage(ctx, runCmd(admin))
	d, _ := waitDraft(t, fake, a)
	if d.Post != "Первый вариант https://example.com/news" {
		t.Fatalf("первый пост = %q", d.Post)
	}

	a.handleCallback(ctx, &telegram.CallbackQuery{
		ID:      "cb-regen",
		From:    *admin,
		Message: &telegram.Message{MessageID: d.MessageID, Chat: telegram.Chat{ID: testAdminID}},
		Data:    actionRegenerate + ":" + d.ID,
	})
	updated, ok := a.store.Draft(d.ID)
	if !ok || updated.Post != "Второй вариант https://example.com/news" {
		t.Fatalf("после «Переписать» пост = %q (ok=%v)", updated.Post, ok)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("запросов к LLM: %d, ожидалось 2", len(reqs))
	}
	if reqs[0].Model != "main-model" || reqs[0].Temperature != 0.35 {
		t.Errorf("неожиданные параметры первой генерации: %+v", reqs[0])
	}
	if reqs[1].Model != "rewrite-model" || reqs[1].Temperature != 0.85 {
		t.Errorf("неожиданные параметры «Переписать»: %+v", reqs[1])
	}
	if len(reqs[1].Messages) != 2 || !strings.Contains(reqs[1].Messages[0].Content, "повторная генерация") {
		t.Errorf("в запросе «Переписать» нет указания на новый вариант: %+v", reqs[1].Messages)
	}
	if !strings.Contains(reqs[1].Messages[1].Content, "Первый вариант https://example.com/news") {
		t.Errorf("в запросе «Переписать» нет прошлого варианта: %q", reqs[1].Messages[1].Content)
	}
}

func TestFriendlyTelegramError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&telegram.APIError{Method: "sendMessage", Code: 403, Description: "Forbidden: bot was blocked by the user"}, "403"},
		{&telegram.APIError{Method: "sendMessage", Code: 429, Description: "Too Many Requests"}, "429"},
		{&telegram.APIError{Method: "sendMessage", Code: 400, Description: "Bad Request: message is too long"}, "4096"},
		{errors.New("сеть недоступна"), "сеть недоступна"},
	}
	for _, tc := range cases {
		if got := friendlyTelegramError(tc.err); !strings.Contains(got, tc.want) {
			t.Errorf("friendlyTelegramError(%v) = %q, ожидалось вхождение %q", tc.err, got, tc.want)
		}
	}
}
