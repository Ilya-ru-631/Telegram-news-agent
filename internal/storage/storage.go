// Package storage хранит состояние агента (черновики, увиденные ссылки,
// offset long polling) в JSON-файле. Состояние переживает перезапуск,
// а каждое изменение сразу сохраняется на диск атомарно.
package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"newsbot/internal/news"
)

const (
	// DraftTTL — сколько живёт черновик без расписания (или после назначенного
	// времени публикации, если черновик отложен).
	DraftTTL = 24 * time.Hour
	// SeenTTL — сколько помним использованную ссылку, если записей больше MaxSeen.
	SeenTTL = 7 * 24 * time.Hour
	// MaxSeen — сколько ссылок держим в памяти максимум.
	MaxSeen = 1000
)

const (
	// StatusActive — обычный черновик: его можно редактировать, откладывать, публиковать.
	StatusActive = ""
	// StatusPublishing — отправка уже начата. Такой черновик нельзя редактировать
	// или отменить, и он не будет отправлен повторно, пока попытка не завершится.
	StatusPublishing = "publishing"
)

var (
	// ErrNotFound — черновика с таким id нет (уже опубликован, отклонён или истёк).
	ErrNotFound = errors.New("черновик не найден")
	// ErrBusy — черновик прямо сейчас публикуется.
	ErrBusy = errors.New("черновик уже публикуется")
)

// Draft — черновик поста, отправленный администратору и ожидающий решения.
type Draft struct {
	ID        string      `json:"id"`
	Topic     string      `json:"topic"`
	Items     []news.Item `json:"items"`
	Post      string      `json:"post"`
	CreatedAt time.Time   `json:"created_at"`
	ChatID    int64       `json:"chat_id"`
	MessageID int64       `json:"message_id"`
	// PublishAt — время отложенной публикации; нулевое значение — без расписания.
	PublishAt time.Time `json:"publish_at"`
	// Status — StatusActive или StatusPublishing.
	Status string `json:"status,omitempty"`
}

type state struct {
	Offset int64                `json:"offset"`
	Seen   map[string]time.Time `json:"seen"`
	Drafts map[string]*Draft    `json:"drafts"`
}

// Store — потокобезопасное хранилище состояния.
type Store struct {
	mu    sync.Mutex
	path  string
	state state
}

// Open читает состояние из файла. Если файла ещё нет, создаётся пустое
// состояние; повреждённый файл считается ошибкой, чтобы не потерять данные молча.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("не задан путь к файлу состояния")
	}
	s := &Store{
		path: path,
		state: state{
			Seen:   make(map[string]time.Time),
			Drafts: make(map[string]*Draft),
		},
	}

	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Первый запуск — состояние пустое.
	case err != nil:
		return nil, fmt.Errorf("прочитать %s: %w", path, err)
	case len(bytes.TrimSpace(data)) > 0:
		if err := json.Unmarshal(data, &s.state); err != nil {
			return nil, fmt.Errorf("разобрать %s: %w", path, err)
		}
	}
	if s.state.Seen == nil {
		s.state.Seen = make(map[string]time.Time)
	}
	if s.state.Drafts == nil {
		s.state.Drafts = make(map[string]*Draft)
	}
	s.pruneLocked(time.Now())
	return s, nil
}

func (s *Store) Offset() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Offset
}

func (s *Store) SetOffset(offset int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Offset == offset {
		return nil
	}
	s.state.Offset = offset
	return s.saveLocked()
}

// IsSeen сообщает, попадала ли ссылка в предыдущие черновики. Проверяются
// и канонический вид ссылки, и исходный — чтобы старые записи состояния,
// сохранённые до очистки utm-меток, продолжали работать.
func (s *Store) IsSeen(link string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Seen[seenKey(link)]; ok {
		return true
	}
	_, ok := s.state.Seen[strings.ToLower(strings.TrimSpace(link))]
	return ok
}

// MarkSeen запоминает ссылки, отправленные в черновик.
func (s *Store) MarkSeen(links []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, link := range links {
		if key := seenKey(link); key != "" {
			s.state.Seen[key] = now
		}
	}
	s.pruneLocked(now)
	return s.saveLocked()
}

// PutDraft сохраняет черновик, вытесняя просроченные.
func (s *Store) PutDraft(d Draft) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneDraft(d)
	s.state.Drafts[d.ID] = &cp
	s.pruneLocked(time.Now())
	return s.saveLocked()
}

// Draft возвращает копию черновика по id.
func (s *Store) Draft(id string) (Draft, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.state.Drafts[id]
	if !ok {
		return Draft{}, false
	}
	return cloneDraft(*d), true
}

// Drafts возвращает копии всех черновиков, старые первыми.
func (s *Store) Drafts() []Draft {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Draft, 0, len(s.state.Drafts))
	for _, d := range s.state.Drafts {
		out = append(out, cloneDraft(*d))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// DraftByMessage находит черновик по сообщению, на которое ответил администратор.
func (s *Store) DraftByMessage(chatID, messageID int64) (Draft, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.state.Drafts {
		if d.ChatID == chatID && d.MessageID == messageID {
			return cloneDraft(*d), true
		}
	}
	return Draft{}, false
}

// DueDrafts возвращает активные черновики, время публикации которых наступило.
func (s *Store) DueDrafts(now time.Time) []Draft {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Draft
	for _, d := range s.state.Drafts {
		if d.Status == StatusActive && !d.PublishAt.IsZero() && !d.PublishAt.After(now) {
			out = append(out, cloneDraft(*d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PublishAt.Before(out[j].PublishAt) })
	return out
}

// SetDraftPost заменяет текст активного черновика (правка ответом или «Переписать»).
func (s *Store) SetDraftPost(id, post string) (Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.activeLocked(id)
	if err != nil {
		return Draft{}, err
	}
	prev := d.Post
	d.Post = post
	if err := s.saveLocked(); err != nil {
		d.Post = prev
		return Draft{}, err
	}
	return cloneDraft(*d), nil
}

// ScheduleDraft назначает время публикации активного черновика.
func (s *Store) ScheduleDraft(id string, at time.Time) (Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.activeLocked(id)
	if err != nil {
		return Draft{}, err
	}
	prev := d.PublishAt
	d.PublishAt = at
	if err := s.saveLocked(); err != nil {
		d.PublishAt = prev
		return Draft{}, err
	}
	return cloneDraft(*d), nil
}

// ClaimDraft атомарно помечает активный черновик как публикуемый. Если черновик
// уже публикуется, возвращается ErrBusy — это защищает от двойной отправки.
func (s *Store) ClaimDraft(id string) (Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.activeLocked(id)
	if err != nil {
		return Draft{}, err
	}
	d.Status = StatusPublishing
	if err := s.saveLocked(); err != nil {
		d.Status = StatusActive
		return Draft{}, err
	}
	return cloneDraft(*d), nil
}

// ReleaseDraft возвращает черновик в активные после неудачной публикации и
// снимает расписание, чтобы планировщик не повторял попытку бесконечно.
func (s *Store) ReleaseDraft(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.state.Drafts[id]
	if !ok {
		return nil
	}
	if d.Status == StatusActive && d.PublishAt.IsZero() {
		return nil
	}
	prevStatus, prevAt := d.Status, d.PublishAt
	d.Status = StatusActive
	d.PublishAt = time.Time{}
	if err := s.saveLocked(); err != nil {
		d.Status, d.PublishAt = prevStatus, prevAt
		return err
	}
	return nil
}

// CancelDraft удаляет активный черновик (кнопка «Отклонить» или /cancel).
func (s *Store) CancelDraft(id string) (Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.activeLocked(id)
	if err != nil {
		return Draft{}, err
	}
	cp := cloneDraft(*d)
	delete(s.state.Drafts, id)
	if err := s.saveLocked(); err != nil {
		s.state.Drafts[id] = d
		return Draft{}, err
	}
	return cp, nil
}

// FinishDraft удаляет черновик после успешной публикации.
func (s *Store) FinishDraft(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Drafts[id]; !ok {
		return nil
	}
	delete(s.state.Drafts, id)
	return s.saveLocked()
}

// RecoverStuck возвращает в активные черновики, застрявшие в статусе
// «публикуется» (например, из-за перезапуска посреди отправки), и снимает с них
// расписание: решать, публиковать ли повторно, должен администратор.
func (s *Store) RecoverStuck() ([]Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var stuck []Draft
	for _, d := range s.state.Drafts {
		if d.Status != StatusPublishing {
			continue
		}
		d.Status = StatusActive
		d.PublishAt = time.Time{}
		stuck = append(stuck, cloneDraft(*d))
	}
	if len(stuck) == 0 {
		return nil, nil
	}
	sort.Slice(stuck, func(i, j int) bool { return stuck[i].CreatedAt.Before(stuck[j].CreatedAt) })
	return stuck, s.saveLocked()
}

// Stats возвращает число черновиков и запомненных ссылок — для логов и диагностики.
func (s *Store) Stats() (drafts, seen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.state.Drafts), len(s.state.Seen)
}

func (s *Store) activeLocked(id string) (*Draft, error) {
	d, ok := s.state.Drafts[id]
	if !ok {
		return nil, ErrNotFound
	}
	if d.Status == StatusPublishing {
		return nil, ErrBusy
	}
	return d, nil
}

// pruneLocked убирает просроченные черновики и старые ссылки.
func (s *Store) pruneLocked(now time.Time) {
	for id, d := range s.state.Drafts {
		deadline := d.CreatedAt.Add(DraftTTL)
		// Отложенный черновик живёт до назначенного времени плюс обычный TTL.
		if !d.PublishAt.IsZero() {
			if scheduled := d.PublishAt.Add(DraftTTL); scheduled.After(deadline) {
				deadline = scheduled
			}
		}
		if now.After(deadline) {
			delete(s.state.Drafts, id)
		}
	}

	if len(s.state.Seen) == 0 {
		return
	}
	seenCutoff := now.Add(-SeenTTL)
	for key, at := range s.state.Seen {
		if at.Before(seenCutoff) {
			delete(s.state.Seen, key)
		}
	}
	if len(s.state.Seen) <= MaxSeen {
		return
	}

	// Если свежих ссылок всё равно больше лимита, вытесняем самые старые.
	type entry struct {
		key string
		at  time.Time
	}
	entries := make([]entry, 0, len(s.state.Seen))
	for key, at := range s.state.Seen {
		entries = append(entries, entry{key: key, at: at})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	for _, e := range entries[:len(entries)-MaxSeen] {
		delete(s.state.Seen, e.key)
	}
}

// saveLocked пишет состояние во временный файл рядом с целевым и атомарно
// заменяет им основной файл, чтобы сбой записи не оставил полфайла.
func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("сериализовать состояние: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("создать каталог %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("создать временный файл: %w", err)
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}

	if _, err := tmp.Write(data); err != nil {
		return fail(fmt.Errorf("записать состояние: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("сбросить состояние на диск: %w", err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("закрыть файл состояния: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("заменить %s: %w", s.path, err)
	}
	return nil
}

func seenKey(link string) string {
	return strings.ToLower(strings.TrimSpace(news.CanonicalLink(link)))
}

func cloneDraft(d Draft) Draft {
	d.Items = append([]news.Item(nil), d.Items...)
	return d
}
