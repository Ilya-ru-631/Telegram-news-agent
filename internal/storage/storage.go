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
	// DraftTTL — сколько живёт необработанный черновик.
	DraftTTL = 24 * time.Hour
	// SeenTTL — сколько помним использованную ссылку, если записей больше MaxSeen.
	SeenTTL = 7 * 24 * time.Hour
	// MaxSeen — сколько ссылок держим в памяти максимум.
	MaxSeen = 1000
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

// IsSeen сообщает, попадала ли ссылка в предыдущие черновики.
func (s *Store) IsSeen(link string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.state.Seen[seenKey(link)]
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

// SetDraftPost заменяет текст черновика (например, после «Переписать»).
func (s *Store) SetDraftPost(id, post string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.state.Drafts[id]
	if !ok {
		return nil
	}
	d.Post = post
	return s.saveLocked()
}

// DeleteDraft удаляет черновик после публикации или отклонения.
func (s *Store) DeleteDraft(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Drafts[id]; !ok {
		return nil
	}
	delete(s.state.Drafts, id)
	return s.saveLocked()
}

// Stats возвращает число черновиков и запомненных ссылок — для логов и диагностики.
func (s *Store) Stats() (drafts, seen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.state.Drafts), len(s.state.Seen)
}

// pruneLocked убирает просроченные черновики и старые ссылки.
func (s *Store) pruneLocked(now time.Time) {
	draftCutoff := now.Add(-DraftTTL)
	for id, d := range s.state.Drafts {
		if d.CreatedAt.Before(draftCutoff) {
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
	return strings.ToLower(strings.TrimSpace(link))
}

func cloneDraft(d Draft) Draft {
	d.Items = append([]news.Item(nil), d.Items...)
	return d
}
