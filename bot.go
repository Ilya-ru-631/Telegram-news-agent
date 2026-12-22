package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	actionPublish    = "pub"
	actionRegenerate = "regen"
	actionReject     = "rej"

	pollTimeout   = 30 // секунд, long polling getUpdates
	draftTTL      = 24 * time.Hour
	seenTTL       = 7 * 24 * time.Hour
	maxSeenMemory = 1000
)

const helpText = `🤖 Я собираю новости по теме, пишу черновик поста и присылаю его вам на одобрение.

/run — собрать свежие новости по теме по умолчанию
/run <тема> — собрать по другой теме, например: /run нейросети
/help — эта справка

Черновик придёт с кнопками:
✅ Опубликовать — отправить пост в канал (или в этот чат, если канал не задан)
🔄 Переписать — сгенерировать другой вариант по тем же новостям
❌ Отклонить — закрыть черновик без публикации`

// ---------- Telegram Bot API: только то, что нужно агенту ----------

type telegram struct {
	token  string
	base   string
	client *http.Client
}

func newTelegram(token string) *telegram {
	return &telegram{
		token:  token,
		base:   "https://api.telegram.org",
		client: &http.Client{Timeout: pollTimeout*time.Second + 30*time.Second},
	}
}

func (t *telegram) call(ctx context.Context, method string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	url := t.base + "/bot" + t.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	var apiResp struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &apiResp); err != nil {
		return fmt.Errorf("%s: неожиданный ответ сервера (%s)", method, truncate(string(raw), 200))
	}
	if !apiResp.OK {
		return fmt.Errorf("%s: %s", method, apiResp.Description)
	}
	if out != nil && len(apiResp.Result) > 0 {
		if err := json.Unmarshal(apiResp.Result, out); err != nil {
			return fmt.Errorf("%s: разбор результата: %w", method, err)
		}
	}
	return nil
}

type tgUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type tgMessage struct {
	MessageID int64   `json:"message_id"`
	From      *tgUser `json:"from"`
	Chat      tgChat  `json:"chat"`
	Date      int64   `json:"date"`
	Text      string  `json:"text"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type inlineKeyboard struct {
	InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
}

type linkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled"`
}

type sendMessageReq struct {
	ChatID             int64               `json:"chat_id"`
	Text               string              `json:"text"`
	LinkPreviewOptions *linkPreviewOptions `json:"link_preview_options,omitempty"`
	ReplyMarkup        *inlineKeyboard     `json:"reply_markup,omitempty"`
}

type editMessageTextReq struct {
	ChatID      int64           `json:"chat_id"`
	MessageID   int64           `json:"message_id"`
	Text        string          `json:"text"`
	ReplyMarkup *inlineKeyboard `json:"reply_markup,omitempty"`
}

type answerCallbackQueryReq struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
	ShowAlert       bool   `json:"show_alert,omitempty"`
}

func (t *telegram) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	req := struct {
		Offset         int64    `json:"offset"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{
		Offset:         offset,
		Timeout:        pollTimeout,
		AllowedUpdates: []string{"message", "callback_query"},
	}
	var updates []tgUpdate
	if err := t.call(ctx, "getUpdates", req, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

// ---------- Агент: черновики и цикл одобрения ----------

// draft — черновик поста, отправленный администратору и ожидающий решения.
type draft struct {
	id        string
	topic     string
	items     []NewsItem
	post      string
	createdAt time.Time
	chatID    int64
	messageID int64
}

type Agent struct {
	cfg    Config
	tg     *telegram
	feeds  *http.Client
	writer *Writer

	offset int64 // следующий update_id для getUpdates

	mu     sync.Mutex
	drafts map[string]*draft
	seen   map[string]time.Time // ссылки, уже отправленные в черновики
	busy   bool
}

func NewAgent(cfg Config) *Agent {
	return &Agent{
		cfg:    cfg,
		tg:     newTelegram(cfg.BotToken),
		feeds:  &http.Client{Timeout: 20 * time.Second},
		writer: NewWriter(cfg),
		drafts: make(map[string]*draft),
		seen:   make(map[string]time.Time),
	}
}

// Run крутит long polling до отмены контекста.
func (a *Agent) Run(ctx context.Context) error {
	if a.cfg.Interval > 0 {
		go a.autoRun(ctx)
	}

	backoff := time.Second
	for ctx.Err() == nil {
		updates, err := a.tg.getUpdates(ctx, a.offset)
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

		for i := range updates {
			u := &updates[i]
			if u.UpdateID >= a.offset {
				a.offset = u.UpdateID + 1
			}
			a.handleUpdate(ctx, u)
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

func (a *Agent) handleUpdate(ctx context.Context, u *tgUpdate) {
	switch {
	case u.Message != nil:
		a.handleMessage(ctx, u.Message)
	case u.CallbackQuery != nil:
		a.handleCallback(ctx, u.CallbackQuery)
	}
}

func (a *Agent) handleMessage(ctx context.Context, msg *tgMessage) {
	// Бот обслуживает одного администратора; остальных молча игнорируем.
	if msg.From == nil || msg.From.ID != a.cfg.AdminID {
		return
	}
	// Команды, накопившиеся в очереди, пока бот был выключен, не выполняем.
	if msg.Date > 0 && time.Since(time.Unix(msg.Date, 0)) > 2*time.Minute {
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

	raw, err := FetchNews(ctx, a.feeds, a.cfg.Feeds)
	if err != nil {
		fail("Не удалось собрать новости: %v", err)
		return
	}
	items := SelectNews(raw, topic, a.cfg.MaxNews, func(it NewsItem) bool { return a.isSeen(it.Link) })
	if len(items) == 0 {
		fail("Новых новостей по теме «%s» нет. Попробуйте позже или смените тему: /run <тема>", topic)
		return
	}

	d := &draft{
		id:        newDraftID(),
		topic:     topic,
		items:     items,
		post:      a.writer.Write(ctx, topic, items),
		createdAt: time.Now(),
		chatID:    a.cfg.AdminID,
	}
	sent, err := a.send(ctx, d.chatID, draftText(d), draftKeyboard(d.id))
	if err != nil {
		fail("Не удалось отправить черновик: %v", err)
		return
	}
	d.messageID = sent.MessageID

	a.putDraft(d)
	a.markSeen(items)
	log.Printf("черновик %s отправлен: тема «%s», новостей %d", d.id, topic, len(items))
}

func (a *Agent) handleCallback(ctx context.Context, cq *tgCallbackQuery) {
	if cq.From.ID != a.cfg.AdminID {
		a.answer(ctx, cq.ID, "Этот бот принимает решения только от администратора.", true)
		return
	}
	action, id, ok := strings.Cut(cq.Data, ":")
	if !ok {
		a.answer(ctx, cq.ID, "Непонятная кнопка.", false)
		return
	}

	d, ok := a.getDraft(id)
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

func (a *Agent) publish(ctx context.Context, cq *tgCallbackQuery, d draft) {
	target := a.cfg.ChannelID
	if target == 0 {
		target = a.cfg.AdminID
	}
	if _, err := a.send(ctx, target, d.post, nil); err != nil {
		log.Printf("публикация черновика %s: %v", d.id, err)
		// Черновик и кнопки остаются: администратор может повторить попытку.
		a.answer(ctx, cq.ID, "Не удалось опубликовать: "+err.Error(), true)
		return
	}

	a.deleteDraft(d.id)
	where := "в этот чат"
	if a.cfg.ChannelID != 0 {
		where = "в канал"
	}
	a.edit(ctx, d.chatID, d.messageID, d.post+"\n\n✅ Опубликовано "+where+".", emptyKeyboard())
	a.answer(ctx, cq.ID, "Опубликовано ✅", false)
	log.Printf("черновик %s опубликован (%s)", d.id, where)
}

func (a *Agent) reject(ctx context.Context, cq *tgCallbackQuery, d draft) {
	a.deleteDraft(d.id)
	a.edit(ctx, d.chatID, d.messageID, d.post+"\n\n❌ Отклонено.", emptyKeyboard())
	a.answer(ctx, cq.ID, "Отклонено", false)
	log.Printf("черновик %s отклонён", d.id)
}

func (a *Agent) regenerate(ctx context.Context, cq *tgCallbackQuery, d draft) {
	// Сначала отвечаем на нажатие, иначе Telegram покажет «часики» ожидания.
	a.answer(ctx, cq.ID, "🔄 Пишу новый вариант…", false)
	post := a.writer.Write(ctx, d.topic, d.items)
	a.setDraftPost(d.id, post)
	d.post = post
	a.edit(ctx, d.chatID, d.messageID, draftText(&d), draftKeyboard(d.id))
}

// ---------- Вспомогательные методы ----------

func draftText(d *draft) string {
	return fmt.Sprintf("📝 Черновик · тема «%s»\n\n%s", d.topic, d.post)
}

func draftKeyboard(id string) *inlineKeyboard {
	return &inlineKeyboard{InlineKeyboard: [][]inlineButton{
		{
			{Text: "✅ Опубликовать", CallbackData: actionPublish + ":" + id},
			{Text: "🔄 Переписать", CallbackData: actionRegenerate + ":" + id},
		},
		{
			{Text: "❌ Отклонить", CallbackData: actionReject + ":" + id},
		},
	}}
}

func emptyKeyboard() *inlineKeyboard {
	return &inlineKeyboard{InlineKeyboard: [][]inlineButton{}}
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

func (a *Agent) putDraft(d *draft) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := time.Now().Add(-draftTTL)
	for id, old := range a.drafts {
		if old.createdAt.Before(cutoff) {
			delete(a.drafts, id)
		}
	}
	cp := *d
	a.drafts[d.id] = &cp
}

func (a *Agent) getDraft(id string) (draft, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d, ok := a.drafts[id]
	if !ok {
		return draft{}, false
	}
	return *d, true
}

func (a *Agent) setDraftPost(id, post string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d, ok := a.drafts[id]; ok {
		d.post = post
	}
}

func (a *Agent) deleteDraft(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.drafts, id)
}

func (a *Agent) isSeen(link string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.seen[seenKey(link)]
	return ok
}

func (a *Agent) markSeen(items []NewsItem) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.seen) >= maxSeenMemory {
		cutoff := now.Add(-seenTTL)
		for key, at := range a.seen {
			if at.Before(cutoff) {
				delete(a.seen, key)
			}
		}
	}
	for _, it := range items {
		a.seen[seenKey(it.Link)] = now
	}
}

func (a *Agent) send(ctx context.Context, chatID int64, text string, keyboard *inlineKeyboard) (tgMessage, error) {
	req := sendMessageReq{ChatID: chatID, Text: text, ReplyMarkup: keyboard}
	if keyboard != nil {
		// В черновике несколько ссылок — превью только мешает читать текст.
		req.LinkPreviewOptions = &linkPreviewOptions{IsDisabled: true}
	}
	var msg tgMessage
	if err := a.tg.call(ctx, "sendMessage", req, &msg); err != nil {
		return tgMessage{}, err
	}
	return msg, nil
}

func (a *Agent) edit(ctx context.Context, chatID, messageID int64, text string, keyboard *inlineKeyboard) {
	req := editMessageTextReq{ChatID: chatID, MessageID: messageID, Text: text, ReplyMarkup: keyboard}
	if err := a.tg.call(ctx, "editMessageText", req, nil); err != nil {
		log.Printf("editMessageText: %v", err)
	}
}

func (a *Agent) answer(ctx context.Context, callbackID, text string, alert bool) {
	req := answerCallbackQueryReq{CallbackQueryID: callbackID, Text: text, ShowAlert: alert}
	if err := a.tg.call(ctx, "answerCallbackQuery", req, nil); err != nil {
		log.Printf("answerCallbackQuery: %v", err)
	}
}

func (a *Agent) reply(ctx context.Context, chatID int64, text string) {
	if _, err := a.send(ctx, chatID, text, nil); err != nil {
		log.Printf("sendMessage в %d: %v", chatID, err)
	}
}
