// Package agent — сценарий работы бота: команды администратора, генерация
// черновиков, правка текста, отложенная публикация и одобрение.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	actionLater      = "later"
	actionSnooze     = "snooze"
	actionBack       = "back"

	commandMaxAge      = 2 * time.Minute  // команды старше этого возраста игнорируем
	scheduleTick       = 15 * time.Second // как часто проверяем отложенные черновики
	maxEditedPostRunes = 3500             // ручная правка: запас под заголовок и пометки Telegram
	maxStatusDrafts    = 20               // сколько черновиков показывать в /status
)

// snoozeOption — допустимые варианты отложенной публикации. Список фиксирован,
// чтобы callback_data нельзя было подменить произвольным временем.
type snoozeOption struct {
	label   string
	minutes int
}

var snoozeOptions = []snoozeOption{
	{"Через 1 час", 60},
	{"Через 3 часа", 180},
	{"Через 12 часов", 720},
	{"Через 24 часа", 1440},
}

const helpText = `🤖 Я собираю новости по теме, пишу черновик поста и присылаю его вам на одобрение.

/run — собрать свежие новости по теме по умолчанию
/run <тема> — собрать по другой теме, например: /run нейросети
/status — активные черновики и время отложенной публикации
/cancel <id> — отменить черновик
/help — эта справка

Черновик приходит с кнопками:
✅ Опубликовать — отправить пост в канал (или в этот чат, если канал не задан)
🔄 Переписать — сгенерировать другой вариант по тем же новостям
🕒 Отложить — опубликовать автоматически через 1, 3, 12 или 24 часа
❌ Отклонить — закрыть черновик без публикации

Чтобы поправить текст, ответьте (reply) на сообщение черновика новым текстом.`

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
	temperature := cfg.LLMTemperature
	rewriteTemperature := cfg.LLMRewriteTemperature
	return &Agent{
		cfg:   cfg,
		tg:    telegram.New(cfg.BotToken),
		feeds: &http.Client{Timeout: 20 * time.Second},
		writer: writer.New(writer.Options{
			BaseURL:            cfg.LLMBaseURL,
			APIKey:             cfg.LLMAPIKey,
			Model:              cfg.LLMModel,
			RewriteModel:       cfg.LLMRewriteModel,
			Temperature:        &temperature,
			RewriteTemperature: &rewriteTemperature,
			SystemPrompt:       cfg.Prompt,
			Timeout:            cfg.LLMTimeout,
			MaxAttempts:        cfg.LLMRetries + 1,
			PriceInput:         cfg.LLMPriceInput,
			PriceOutput:        cfg.LLMPriceOutput,
		}),
		store:  store,
		offset: store.Offset(),
	}
}

// Run крутит long polling до отмены контекста.
func (a *Agent) Run(ctx context.Context) error {
	a.recoverStuck(ctx)
	if a.cfg.Interval > 0 {
		go a.autoRun(ctx)
	}
	go a.autoPublish(ctx)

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

// recoverStuck сообщает администратору о черновиках, чья отправка прервалась
// из-за перезапуска: автоматически публиковать их повторно нельзя.
func (a *Agent) recoverStuck(ctx context.Context) {
	stuck, err := a.store.RecoverStuck()
	if err != nil {
		log.Printf("восстановление прерванных публикаций: %v", err)
	}
	for _, d := range stuck {
		log.Printf("черновик %s: прерванная публикация возвращена в активные", d.ID)
		a.reply(ctx, d.ChatID, fmt.Sprintf(
			"⚠️ Прошлая отправка черновика по теме «%s» прервалась (перезапуск бота). Проверьте канал: если пост уже там — нажмите «Отклонить», иначе — «Опубликовать» ещё раз.",
			d.Topic,
		))
	}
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

// autoPublish — планировщик отложенных публикаций.
func (a *Agent) autoPublish(ctx context.Context) {
	ticker := time.NewTicker(scheduleTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.publishDue(ctx, time.Now())
		}
	}
}

// publishDue публикует отложенные черновики, время которых наступило.
func (a *Agent) publishDue(ctx context.Context, now time.Time) {
	for _, d := range a.store.DueDrafts(now) {
		err := a.publishDraft(ctx, d.ID, true)
		switch {
		case err == nil, errors.Is(err, storage.ErrBusy), errors.Is(err, storage.ErrNotFound):
			// Опубликовано либо черновик уже обрабатывается вручную/удалён.
			continue
		}

		log.Printf("отложенная публикация черновика %s: %v", d.ID, err)
		// publishDraft уже вернул черновик в активные и снял расписание.
		cur, ok := a.store.Draft(d.ID)
		if !ok {
			continue
		}
		a.edit(ctx, cur.ChatID, cur.MessageID, draftText(cur), draftKeyboard(cur.ID))
		a.reply(ctx, cur.ChatID, fmt.Sprintf(
			"⚠️ Не удалось опубликовать по расписанию черновик «%s»: %s\nОн снова активен — опубликуйте вручную или отложите заново.",
			cur.Topic, friendlyTelegramError(err),
		))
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
	if len(fields) > 0 && strings.HasPrefix(fields[0], "/") {
		a.handleCommand(ctx, msg, fields)
		return
	}
	// Обычный текст — это правка черновика, если сообщение является ответом на него.
	if msg.ReplyToMessage != nil {
		a.handleReplyEdit(ctx, msg)
	}
}

func (a *Agent) handleCommand(ctx context.Context, msg *telegram.Message, fields []string) {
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
	case "/status":
		a.reply(ctx, msg.Chat.ID, statusText(a.store.Drafts()))
	case "/cancel":
		a.cancelCommand(ctx, msg.Chat.ID, fields)
	default:
		a.reply(ctx, msg.Chat.ID, "Не знаю такой команды. Доступно: /run, /run <тема>, /status, /cancel <id>, /help")
	}
}

// handleReplyEdit обновляет текст черновика, когда администратор отвечает
// (reply) на сообщение с черновиком.
func (a *Agent) handleReplyEdit(ctx context.Context, msg *telegram.Message) {
	d, ok := a.store.DraftByMessage(msg.Chat.ID, msg.ReplyToMessage.MessageID)
	if !ok {
		return
	}

	text := strings.TrimSpace(msg.Text)
	if text == "" {
		a.reply(ctx, msg.Chat.ID, "⚠️ Пришлите новый текст поста обычным сообщением (без вложений).")
		return
	}
	if n := utf8.RuneCountInString(text); n > maxEditedPostRunes {
		a.reply(ctx, msg.Chat.ID, fmt.Sprintf(
			"⚠️ Текст слишком длинный: %d символов, максимум %d. Черновик не изменён.",
			n, maxEditedPostRunes,
		))
		return
	}

	updated, err := a.store.SetDraftPost(d.ID, text)
	switch {
	case errors.Is(err, storage.ErrBusy):
		a.reply(ctx, msg.Chat.ID, "⏳ Черновик уже публикуется — редактировать поздно.")
	case errors.Is(err, storage.ErrNotFound):
		// Черновик успели обработать между проверкой и сохранением.
	case err != nil:
		log.Printf("сохранение правки черновика %s: %v", d.ID, err)
		a.reply(ctx, msg.Chat.ID, "⚠️ Не удалось сохранить правку, попробуйте ещё раз.")
	default:
		a.edit(ctx, updated.ChatID, updated.MessageID, draftText(updated), draftKeyboard(updated.ID))
		log.Printf("черновик %s отредактирован администратором", updated.ID)
	}
}

func (a *Agent) cancelCommand(ctx context.Context, chatID int64, fields []string) {
	if len(fields) < 2 {
		a.reply(ctx, chatID, "Использование: /cancel <id>. Список активных черновиков — /status.")
		return
	}
	id := strings.TrimSpace(fields[1])

	removed, err := a.store.CancelDraft(id)
	switch {
	case errors.Is(err, storage.ErrBusy):
		a.reply(ctx, chatID, "⏳ Черновик "+id+" уже публикуется — отменить нельзя.")
	case errors.Is(err, storage.ErrNotFound):
		a.reply(ctx, chatID, "Черновик "+id+" не найден.")
	case err != nil:
		log.Printf("отмена черновика %s: %v", id, err)
		a.reply(ctx, chatID, "⚠️ Не удалось отменить черновик, попробуйте ещё раз.")
	default:
		a.edit(ctx, removed.ChatID, removed.MessageID, removed.Post+"\n\n❌ Отменено командой /cancel.", emptyKeyboard())
		a.reply(ctx, chatID, "Черновик "+id+" отменён.")
		log.Printf("черновик %s отменён командой /cancel", id)
	}
}

func statusText(drafts []storage.Draft) string {
	if len(drafts) == 0 {
		return "📋 Активных черновиков нет."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "📋 Активные черновики (%d):\n", len(drafts))
	for i, d := range drafts {
		if i == maxStatusDrafts {
			fmt.Fprintf(&b, "\n…и ещё %d.", len(drafts)-maxStatusDrafts)
			break
		}
		fmt.Fprintf(&b, "\n• %s · «%s» · создан %s · ", d.ID, d.Topic, d.CreatedAt.Local().Format("02.01 в 15:04"))
		switch {
		case d.Status == storage.StatusPublishing:
			b.WriteString("⏳ публикуется")
		case !d.PublishAt.IsZero():
			fmt.Fprintf(&b, "🕒 публикация %s", d.PublishAt.Local().Format("02.01 в 15:04"))
		default:
			b.WriteString("без расписания")
		}
	}
	b.WriteString("\n\nОтменить черновик: /cancel <id>")
	return b.String()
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

	raw, err := news.Fetch(ctx, a.feeds, news.FetchOptions{
		Feeds:       a.cfg.Feeds,
		SearchFeeds: a.cfg.SearchFeeds,
		Topic:       topic,
	})
	if err != nil {
		fail("Не удалось собрать новости: %v", err)
		return
	}
	items := news.Select(raw, news.Options{
		Topic:   topic,
		Limit:   a.cfg.MaxNews,
		MaxAge:  a.cfg.MaxAge,
		Weights: a.cfg.SourceWeights,
		Skip:    func(it news.Item) bool { return a.store.IsSeen(it.Link) },
	})
	if len(items) == 0 {
		fail("Новых новостей по теме «%s» нет. Попробуйте позже или смените тему: /run <тема>", topic)
		return
	}
	if a.cfg.FetchArticles {
		items = news.EnrichArticles(ctx, a.feeds, items)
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
		fail("Не удалось отправить черновик: %v", friendlyTelegramError(err))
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
	parts := strings.Split(cq.Data, ":")
	if len(parts) < 2 || parts[1] == "" {
		a.answer(ctx, cq.ID, "Непонятная кнопка.", false)
		return
	}
	action, id := parts[0], parts[1]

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
	case actionLater:
		a.showSnoozeMenu(ctx, cq, d)
	case actionBack:
		a.showDraft(ctx, cq, d)
	case actionSnooze:
		a.snooze(ctx, cq, d, parts)
	default:
		a.answer(ctx, cq.ID, "Неизвестное действие.", false)
	}
}

// publishDraft отправляет пост в канал (или чат администратора) и закрывает
// черновик. Перед отправкой черновик атомарно помечается как «публикуется»,
// поэтому планировщик и повторные нажатия не отправят пост дважды.
func (a *Agent) publishDraft(ctx context.Context, id string, scheduled bool) error {
	d, err := a.store.ClaimDraft(id)
	if err != nil {
		return err
	}

	target := a.cfg.ChannelID
	if target == 0 {
		target = a.cfg.AdminID
	}
	if _, err := a.send(ctx, target, d.Post, nil); err != nil {
		log.Printf("публикация черновика %s: %v", id, err)
		if rerr := a.store.ReleaseDraft(id); rerr != nil {
			log.Printf("возврат черновика %s в активные: %v", id, rerr)
		}
		return err
	}

	if err := a.store.FinishDraft(id); err != nil {
		log.Printf("удаление черновика %s: %v", id, err)
	}
	where := "в этот чат"
	if a.cfg.ChannelID != 0 {
		where = "в канал"
	}
	footer := "✅ Опубликовано " + where + "."
	if scheduled {
		footer = "✅ Опубликовано " + where + " (по расписанию)."
	}
	a.edit(ctx, d.ChatID, d.MessageID, d.Post+"\n\n"+footer, emptyKeyboard())
	log.Printf("черновик %s опубликован (%s)", id, where)
	return nil
}

func (a *Agent) publish(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	err := a.publishDraft(ctx, d.ID, false)
	switch {
	case err == nil:
		a.answer(ctx, cq.ID, "Опубликовано ✅", false)
	case errors.Is(err, storage.ErrBusy):
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется, подождите.", false)
	case errors.Is(err, storage.ErrNotFound):
		a.answer(ctx, cq.ID, "Черновик уже обработан или устарел.", true)
	default:
		// publishDraft вернул черновик в активные и снял расписание — показываем это в сообщении.
		if cur, ok := a.store.Draft(d.ID); ok {
			a.edit(ctx, cur.ChatID, cur.MessageID, draftText(cur), draftKeyboard(cur.ID))
		}
		a.answer(ctx, cq.ID, "Не удалось опубликовать: "+friendlyTelegramError(err), true)
	}
}

func (a *Agent) reject(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	removed, err := a.store.CancelDraft(d.ID)
	switch {
	case errors.Is(err, storage.ErrBusy):
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется — отклонить нельзя.", true)
	case errors.Is(err, storage.ErrNotFound):
		a.answer(ctx, cq.ID, "Черновик уже обработан или устарел.", true)
	case err != nil:
		log.Printf("отклонение черновика %s: %v", d.ID, err)
		a.answer(ctx, cq.ID, "Не удалось отклонить черновик, попробуйте ещё раз.", true)
	default:
		a.edit(ctx, removed.ChatID, removed.MessageID, removed.Post+"\n\n❌ Отклонено.", emptyKeyboard())
		a.answer(ctx, cq.ID, "Отклонено", false)
		log.Printf("черновик %s отклонён", removed.ID)
	}
}

func (a *Agent) regenerate(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	if d.Status != storage.StatusActive {
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется.", true)
		return
	}
	// Сначала отвечаем на нажатие, иначе Telegram покажет «часики» ожидания.
	a.answer(ctx, cq.ID, "🔄 Пишу новый вариант…", false)

	post := a.writer.Rewrite(ctx, d.Topic, d.Items, d.Post)
	updated, err := a.store.SetDraftPost(d.ID, post)
	switch {
	case errors.Is(err, storage.ErrBusy), errors.Is(err, storage.ErrNotFound):
		// Пока писали вариант, черновик ушёл в публикацию или был обработан — не трогаем его.
		return
	case err != nil:
		log.Printf("сохранение черновика %s: %v", d.ID, err)
		return
	}
	a.edit(ctx, updated.ChatID, updated.MessageID, draftText(updated), draftKeyboard(updated.ID))
}

// showSnoozeMenu заменяет клавиатуру черновика на выбор времени публикации.
func (a *Agent) showSnoozeMenu(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	if d.Status != storage.StatusActive {
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется.", true)
		return
	}
	a.edit(ctx, d.ChatID, d.MessageID, draftText(d)+"\n\n🕒 Когда опубликовать?", snoozeKeyboard(d.ID))
	a.answer(ctx, cq.ID, "Выберите время публикации", false)
}

// showDraft возвращает основную клавиатуру черновика (кнопка «← Назад»).
func (a *Agent) showDraft(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft) {
	if d.Status != storage.StatusActive {
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется.", true)
		return
	}
	a.edit(ctx, d.ChatID, d.MessageID, draftText(d), draftKeyboard(d.ID))
	a.answer(ctx, cq.ID, "", false)
}

// snooze назначает время отложенной публикации из фиксированного списка.
func (a *Agent) snooze(ctx context.Context, cq *telegram.CallbackQuery, d storage.Draft, parts []string) {
	if len(parts) != 3 {
		a.answer(ctx, cq.ID, "Непонятная кнопка.", false)
		return
	}
	minutes, err := strconv.Atoi(parts[2])
	valid := false
	for _, opt := range snoozeOptions {
		if opt.minutes == minutes {
			valid = true
			break
		}
	}
	if err != nil || !valid {
		a.answer(ctx, cq.ID, "Неизвестный вариант времени.", true)
		return
	}

	at := time.Now().Add(time.Duration(minutes) * time.Minute)
	updated, err := a.store.ScheduleDraft(d.ID, at)
	switch {
	case errors.Is(err, storage.ErrBusy):
		a.answer(ctx, cq.ID, "⏳ Черновик уже публикуется.", true)
	case errors.Is(err, storage.ErrNotFound):
		a.answer(ctx, cq.ID, "Черновик уже обработан или устарел.", true)
	case err != nil:
		log.Printf("планирование черновика %s: %v", d.ID, err)
		a.answer(ctx, cq.ID, "Не удалось отложить черновик, попробуйте ещё раз.", true)
	default:
		a.edit(ctx, updated.ChatID, updated.MessageID, draftText(updated), draftKeyboard(updated.ID))
		a.answer(ctx, cq.ID, "Отложено до "+at.Local().Format("02.01 в 15:04"), false)
		log.Printf("черновик %s отложен до %s", updated.ID, at.Local().Format("02.01 15:04"))
	}
}

// ---------- Вспомогательные методы ----------

func draftText(d storage.Draft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "📝 Черновик · тема «%s»\n", d.Topic)
	if !d.PublishAt.IsZero() {
		fmt.Fprintf(&b, "🕒 Отложено до %s\n", d.PublishAt.Local().Format("02.01 в 15:04"))
	}
	fmt.Fprintf(&b, "\n%s", d.Post)
	return b.String()
}

func draftKeyboard(id string) *telegram.InlineKeyboard {
	return &telegram.InlineKeyboard{InlineKeyboard: [][]telegram.InlineButton{
		{
			{Text: "✅ Опубликовать", CallbackData: actionPublish + ":" + id},
			{Text: "🔄 Переписать", CallbackData: actionRegenerate + ":" + id},
		},
		{
			{Text: "🕒 Отложить", CallbackData: actionLater + ":" + id},
			{Text: "❌ Отклонить", CallbackData: actionReject + ":" + id},
		},
	}}
}

func snoozeKeyboard(id string) *telegram.InlineKeyboard {
	var rows [][]telegram.InlineButton
	for i := 0; i < len(snoozeOptions); i += 2 {
		row := make([]telegram.InlineButton, 0, 2)
		for _, opt := range snoozeOptions[i:min(i+2, len(snoozeOptions))] {
			row = append(row, telegram.InlineButton{
				Text:         opt.label,
				CallbackData: fmt.Sprintf("%s:%s:%d", actionSnooze, id, opt.minutes),
			})
		}
		rows = append(rows, row)
	}
	rows = append(rows, []telegram.InlineButton{{Text: "← Назад", CallbackData: actionBack + ":" + id}})
	return &telegram.InlineKeyboard{InlineKeyboard: rows}
}

func emptyKeyboard() *telegram.InlineKeyboard {
	return &telegram.InlineKeyboard{InlineKeyboard: [][]telegram.InlineButton{}}
}

// friendlyTelegramError переводит типовые ошибки Bot API на понятный язык.
func friendlyTelegramError(err error) string {
	var apiErr *telegram.APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	switch {
	case apiErr.Code == 403:
		return "Telegram запретил отправку (403). Проверьте, что бот добавлен администратором в канал с правом публикации и не заблокирован."
	case apiErr.Code == 429:
		return "Telegram просит подождать (429): слишком много запросов. Попробуйте позже."
	case strings.Contains(strings.ToLower(apiErr.Description), "too long"):
		return "Текст длиннее, чем допускает Telegram (лимит 4096 символов)."
	default:
		return apiErr.Error()
	}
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
		// «message is not modified» — не ошибка: текст и клавиатура уже такие.
		if strings.Contains(err.Error(), "message is not modified") {
			return
		}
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
