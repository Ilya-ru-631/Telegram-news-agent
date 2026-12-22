// Package agent — сценарий работы бота: команды администратора, генерация
// черновиков, кнопки одобрения и публикация в канал.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"newsbot/internal/config"
	"newsbot/internal/news"
	"newsbot/internal/storage"
	"newsbot/internal/telegram"
	"newsbot/internal/writer"
)

const (
	actionPublish    = "pub"
	actionRegenerate = "regen"
	actionReject     = "rej"

	commandMaxAge = 2 * time.Minute // команды старше этого возраста игнорируем
)

const helpText = `🤖 Я собираю новости по теме, пишу черновик поста и присылаю его вам на одобрение.

/run — собрать свежие новости по теме по умолчанию
/run <тема> — собрать по другой теме, например: /run нейросети
/help — эта справка

Черновик придёт с кнопками:
✅ Опубликовать — отправить пост в канал (или в этот чат, если канал не задан)
🔄 Переписать — сгенерировать другой вариант по тем же новостям
❌ Отклонить — закрыть черновик без публикации`

// Agent связывает Telegram, источники новостей, генератор и хранилище.
type Agent struct {
	cfg    config.Config
	tg     *telegram.Client
	feeds  *http.Client
	writer *writer.Writer
	store  *storage.Store

	offset int64 // следующий update_id для getUpdates

	mu   sync.Mutex
	busy bool // идёт сбор новостей и генерация черновика
}

func New(cfg config.Config, store *storage.Store) *Agent {
	return &Agent{
		cfg:   cfg,
		tg:    telegram.New(cfg.BotToken),
		feeds: &http.Client{Timeout: 20 * time.Second},
		writer: writer.New(writer.Options{
			BaseURL: cfg.LLMBaseURL,
			APIKey:  cfg.LLMAPIKey,
			Model:   cfg.LLMModel,
		}),
		store:  store,
		offset: store.Offset(),
	}
}

// Run крутит long polling до отмены контекста.
func (a *Agent) Run(ctx context.Context) error {
	if a.cfg.Interval > 0 {
		go a.autoRun(ctx)
	}

	backoff := time.Second
	for ctx.Err() == nil {
		updates, err := a.tg.GetUpdates(ctx, a.offset)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("getUpdates: %v (повтор через %s)", err, backoff)
			if !sleep(ctx, backoff) {
				break
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second

		// Offset фиксируем на диске до обработки пачки: при падении посреди
		// обработки команда не выполнится повторно после перезапуска.
		next := a.offset
		for _, u := range updates {
			if u.UpdateID >= next {
				next = u.UpdateID + 1
			}
		}
		if next != a.offset {
			a.offset = next
			if err := a.store.SetOffset(next); err != nil {
				log.Printf("сохранение offset: %v", err)
			}
		}

		for i := range updates {
			a.handleUpdate(ctx, &updates[i])
		}
	}
	return nil
}

func (a *Agent) autoRun(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.propose(ctx, a.cfg.Topic, false)
		}
	}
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

func (a *Agent) handleUpdate(ctx context.Context, u *telegram.Update) {
	switch {
	case u.Message != nil:
		a.handleMessage(ctx, u.Message)
	case u.CallbackQuery != nil:
		a.handleCallback(ctx, u.CallbackQuery)
	}
}

func (a *Agent) handleMessage(ctx context.Context, msg *telegram.Message) {
	// Бот обслуживает одного администратора; остальных молча игнорируем.
	if msg.From == nil || msg.From.ID != a.cfg.AdminID {
		return
	}
	// Команды, накопившиеся в очереди, пока бот был выключен, не выполняем.
	if msg.Date > 0 && time.Since(time.Unix(msg.Date, 0)) > commandMaxAge {
		return
	}

	fields := strings.Fields(msg.Text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return
	}
	cmd := fields[0]
	if i := strings.IndexByte(cmd, '@'); i > 0 {
		cmd = cmd[:i] // /run@my_bot → /run
	}

	switch cmd {
	case "/start", "/help":
		a.reply(ctx, msg.Chat.ID, helpText)
	case "/run":
		topic := a.cfg.Topic
		if len(fields) > 1 {
			topic = strings.Join(fields[1:], " ")
		}
		a.reply(ctx, msg.Chat.ID, fmt.Sprintf("🔎 Собираю новости по теме «%s»…", topic))
		go a.propose(ctx, topic, true)
	default:
		a.reply(ctx, msg.Chat.ID, "Не знаю такой команды. Доступно: /run, /run <тема>, /help")
	}
}

// propose — полный цикл: собрать новости, написать пост и отправить черновик.
// interactive=true — запуск по команде (обо всех проблемах сообщаем в чат),
// interactive=false — автосбор по таймеру (проблемы только в лог).
func (a *Agent) propose(ctx context.Context, topic string, interactive bool) {
	if !a.tryLockBusy() {
		if interactive {
			a.reply(ctx, a.cfg.AdminID, "⏳ Уже собираю новости — дождитесь черновика.")
		}
		return
	}
	defer a.unlockBusy()

	fail := func(format string, args ...any) {
		text := fmt.Sprintf(format, args...)
		if interactive {
			a.reply(ctx, a.cfg.AdminID, "⚠️ "+text)
		} else {
			log.Printf("автосбор: %s", text)
		}
	}

	raw, err := news.Fetch(ctx, a.feeds, a.cfg.Feeds)
	if err != nil {
		fail("Не удалось собрать новости: %v", err)
		return
	}
	items := news.Select(raw, topic, a.cfg.MaxNews, func(it news.Item) bool {
		return a.store.IsSeen(it.Link)
	})
	if len(items) == 0 {
		fail("Новых новостей по теме «%s» нет. Попробуйте позже или смените тему: /run <тема>", topic)
		return
	}

	d := storage.Draft{
		ID:        newDraftID(),
		Topic:     topic,
		Items:     items,
		Post:      a.writer.Write(ctx, topic, items),
		CreatedAt: time.Now(),
		ChatID:    a.cfg.AdminID,
	}
	sent, err := a.send(ctx, d.ChatID, draftText(d), draftKeyboard(d.ID))
	if err != nil {
		fail("Не удалось отправить черновик: %v", err)
		return
	}
	d.MessageID = sent.MessageID

	if err := a.store.PutDraft(d); err != nil {
		log.Printf("сохранение черновика %s: %v", d.ID, err)
	}
	links := make([]string, len(items))
	for i, it := range items {
		links[i] = it.Link
	}
	if err := a.store.MarkSeen(links); err != nil {
		log.Printf("сохранение списка ссылок: %v", err)
	}
	log.Printf("черновик %s отправлен: тема «%s», новостей %d", d.ID, topic, len(items))
}

func (a *Agent) handleCallback(ctx context.Context, cq *telegram.CallbackQuery) {
	if cq.From.ID != a.cfg.AdminID {
		a.answer(ctx, cq.ID, "Этот бот принимает решения только от администратора.", true)
		return
	}
	action, id, ok := strings.Cut(cq.Data, ":")
	if !ok {
		a.answer(ctx, cq.ID, "Непонятная кнопка.", false)
		return
	}

	d, ok := a.store.Draft(id)
	if !ok {
		// Сообщение не трогаем: оно уже помечено как опубликованное или отклонённое.
		a.answer(ctx, cq.ID, "Черновик уже обработан или устарел.", true)
		return
	}

	switch action {
	case actionPublish:
		a.publish(ctx, cq, d)
	case actionRegenerate:
		a.regenerate(ctx, cq, d)
	case actionReject:
		a.reject(ctx, cq, d)
	default:
		a.answer(ctx, cq.ID, "Неизвестное действие.", false)
	}
}

func (a *Agent) publish(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	target := a.cfg.ChannelID
	if target == 0 {
		target = a.cfg.AdminID
	}
	if _, err := a.send(ctx, target, d.Post, nil); err != nil {
		log.Printf("публикация черновика %s: %v", d.ID, err)
		// Черновик и кнопки остаются: администратор может повторить попытку.
		a.answer(ctx, cq.ID, "Не удалось опубликовать: "+err.Error(), true)
		return
	}

	if err := a.store.DeleteDraft(d.ID); err != nil {
		log.Printf("удаление черновика %s: %v", d.ID, err)
	}
	where := "в этот чат"
	if a.cfg.ChannelID != 0 {
		where = "в канал"
	}
	a.edit(ctx, d.ChatID, d.MessageID, d.Post+"\n\n✅ Опубликовано "+where+".", emptyKeyboard())
	a.answer(ctx, cq.ID, "Опубликовано ✅", false)
	log.Printf("черновик %s опубликован (%s)", d.ID, where)
}

func (a *Agent) reject(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	if err := a.store.DeleteDraft(d.ID); err != nil {
		log.Printf("удаление черновика %s: %v", d.ID, err)
	}
	a.edit(ctx, d.ChatID, d.MessageID, d.Post+"\n\n❌ Отклонено.", emptyKeyboard())
	a.answer(ctx, cq.ID, "Отклонено", false)
	log.Printf("черновик %s отклонён", d.ID)
}

func (a *Agent) regenerate(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	// Сначала отвечаем на нажатие, иначе Telegram покажет «часики» ожидания.
	a.answer(ctx, cq.ID, "🔄 Пишу новый вариант…", false)
	d.Post = a.writer.Write(ctx, d.Topic, d.Items)
	if err := a.store.SetDraftPost(d.ID, d.Post); err != nil {
		log.Printf("сохранение черновика %s: %v", d.ID, err)
	}
	a.edit(ctx, d.ChatID, d.MessageID, draftText(d), draftKeyboard(d.ID))
}

// ---------- Вспомогательные методы ----------

func draftText(d storage.Draft) string {
	return fmt.Sprintf("📝 Черновик · тема «%s»\n\n%s", d.Topic, d.Post)
}

func draftKeyboard(id string) *telegram.InlineKeyboard {
	return &telegram.InlineKeyboard{InlineKeyboard: [][]telegram.InlineButton{
		{
			{Text: "✅ Опубликовать", CallbackData: actionPublish + ":" + id},
			{Text: "🔄 Переписать", CallbackData: actionRegenerate + ":" + id},
		},
		{
			{Text: "❌ Отклонить", CallbackData: actionReject + ":" + id},
		},
	}}
}

func emptyKeyboard() *telegram.InlineKeyboard {
	return &telegram.InlineKeyboard{InlineKeyboard: [][]telegram.InlineButton{}}
}

func newDraftID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", uint32(time.Now().UnixNano()))
	}
	return hex.EncodeToString(b[:])
}

func (a *Agent) tryLockBusy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy {
		return false
	}
	a.busy = true
	return true
}

func (a *Agent) unlockBusy() {
	a.mu.Lock()
	a.busy = false
	a.mu.Unlock()
}

func (a *Agent) send(ctx context.Context, chatID int64, text string, keyboard *telegram.InlineKeyboard) (telegram.Message, error) {
	req := telegram.SendMessageRequest{ChatID: chatID, Text: text, ReplyMarkup: keyboard}
	if keyboard != nil {
		// В черновике несколько ссылок — превью только мешает читать текст.
		req.LinkPreviewOptions = &telegram.LinkPreviewOptions{IsDisabled: true}
	}
	return a.tg.SendMessage(ctx, req)
}

func (a *Agent) edit(ctx context.Context, chatID, messageID int64, text string, keyboard *telegram.InlineKeyboard) {
	req := telegram.EditMessageTextRequest{ChatID: chatID, MessageID: messageID, Text: text, ReplyMarkup: keyboard}
	if err := a.tg.EditMessageText(ctx, req); err != nil {
		log.Printf("editMessageText: %v", err)
	}
}

func (a *Agent) answer(ctx context.Context, callbackID, text string, alert bool) {
	req := telegram.AnswerCallbackQueryRequest{CallbackQueryID: callbackID, Text: text, ShowAlert: alert}
	if err := a.tg.AnswerCallbackQuery(ctx, req); err != nil {
		log.Printf("answerCallbackQuery: %v", err)
	}
}

func (a *Agent) reply(ctx context.Context, chatID int64, text string) {
	if _, err := a.send(ctx, chatID, text, nil); err != nil {
		log.Printf("sendMessage в %d: %v", chatID, err)
	}
}
