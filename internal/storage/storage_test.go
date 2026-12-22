package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"newsbot/internal/news"
)

func TestStorePersistsState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested")
	path := filepath.Join(dir, "state.json")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if drafts, seen := s.Stats(); drafts != 0 || seen != 0 {
		t.Fatalf("новое хранилище не пустое: drafts=%d seen=%d", drafts, seen)
	}

	created := time.Now().Truncate(time.Second)
	d := Draft{
		ID:        "a1b2c3d4",
		Topic:     "технологии",
		Items:     []news.Item{{Title: "Заголовок", Link: "https://example.com/1"}},
		Post:      "Текст поста",
		CreatedAt: created,
		ChatID:    42,
		MessageID: 100,
	}
	if err := s.PutDraft(d); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if err := s.MarkSeen([]string{"https://Example.com/1", "  "}); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	if err := s.SetOffset(555); err != nil {
		t.Fatalf("SetOffset: %v", err)
	}

	// «Перезапуск»: новое хранилище читает тот же файл.
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("повторный Open: %v", err)
	}
	got, ok := s2.Draft(d.ID)
	if !ok {
		t.Fatal("черновик не пережил перезапуск")
	}
	if got.Post != d.Post || got.Topic != d.Topic || got.ChatID != d.ChatID || got.MessageID != d.MessageID {
		t.Errorf("черновик восстановился не полностью: %+v", got)
	}
	if !got.CreatedAt.Equal(created) {
		t.Errorf("CreatedAt = %s, ожидалось %s", got.CreatedAt, created)
	}
	if len(got.Items) != 1 || got.Items[0].Title != "Заголовок" {
		t.Errorf("Items = %+v", got.Items)
	}

	// Draft возвращает копию: правка результата не меняет хранилище.
	got.Items[0].Title = "испорчено"
	if again, _ := s2.Draft(d.ID); again.Items[0].Title != "Заголовок" {
		t.Error("Draft вернул ссылку на внутренние данные хранилища")
	}

	if !s2.IsSeen("https://example.com/1") {
		t.Error("ссылка не запомнилась")
	}
	if !s2.IsSeen("https://www.example.com/1/?utm_source=tg") {
		t.Error("каноническая форма запомненной ссылки не распознана")
	}
	if s2.IsSeen("https://example.com/2") {
		t.Error("лишняя ссылка попала в список увиденных")
	}
	if s2.Offset() != 555 {
		t.Errorf("Offset = %d, ожидалось 555", s2.Offset())
	}

	updated, err := s2.SetDraftPost(d.ID, "Новый текст")
	if err != nil {
		t.Fatalf("SetDraftPost: %v", err)
	}
	if updated.Post != "Новый текст" {
		t.Errorf("SetDraftPost вернул Post = %q", updated.Post)
	}
	if again, _ := s2.Draft(d.ID); again.Post != "Новый текст" {
		t.Errorf("Post = %q, ожидался новый текст", again.Post)
	}
	removed, err := s2.CancelDraft(d.ID)
	if err != nil {
		t.Fatalf("CancelDraft: %v", err)
	}
	if removed.ID != d.ID {
		t.Errorf("CancelDraft вернул чужой черновик: %+v", removed)
	}
	if _, ok := s2.Draft(d.ID); ok {
		t.Error("черновик не удалён")
	}

	s3, err := Open(path)
	if err != nil {
		t.Fatalf("третий Open: %v", err)
	}
	if _, ok := s3.Draft(d.ID); ok {
		t.Error("удаление черновика не сохранилось")
	}
	if s3.Offset() != 555 || !s3.IsSeen("https://example.com/1") {
		t.Error("offset или увиденные ссылки потерялись")
	}

	// Временные файлы не должны оставаться рядом с основным.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Errorf("в каталоге состояния лишние файлы: %v", entries)
	}
}

func TestStorePrunesExpiredDrafts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := s.PutDraft(Draft{ID: "old", CreatedAt: time.Now().Add(-DraftTTL - time.Minute)}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if _, ok := s.Draft("old"); ok {
		t.Error("просроченный черновик не удалён")
	}
	if err := s.PutDraft(Draft{ID: "fresh", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if _, ok := s.Draft("fresh"); !ok {
		t.Error("свежий черновик пропал")
	}
}

func TestStoreCapsSeenLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	links := make([]string, MaxSeen+7)
	for i := range links {
		links[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	if err := s.MarkSeen(links); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	if _, seen := s.Stats(); seen != MaxSeen {
		t.Fatalf("хранится %d ссылок, ожидалось %d", seen, MaxSeen)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, seen := reopened.Stats(); seen != MaxSeen {
		t.Errorf("после перезапуска хранится %d ссылок, ожидалось %d", seen, MaxSeen)
	}
}

func TestStoreDraftLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	d := Draft{ID: "d1", Topic: "технологии", Post: "Текст", CreatedAt: time.Now(), ChatID: 42, MessageID: 7}
	if err := s.PutDraft(d); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}

	// Планирование.
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	scheduled, err := s.ScheduleDraft(d.ID, at)
	if err != nil {
		t.Fatalf("ScheduleDraft: %v", err)
	}
	if !scheduled.PublishAt.Equal(at) {
		t.Errorf("PublishAt = %s, ожидалось %s", scheduled.PublishAt, at)
	}
	if due := s.DueDrafts(at.Add(-time.Second)); len(due) != 0 {
		t.Errorf("черновик попал в due раньше времени: %+v", due)
	}
	if due := s.DueDrafts(at); len(due) != 1 || due[0].ID != d.ID {
		t.Errorf("DueDrafts = %+v", due)
	}

	// Захват на публикацию: второй захват и любые правки заблокированы.
	claimed, err := s.ClaimDraft(d.ID)
	if err != nil {
		t.Fatalf("ClaimDraft: %v", err)
	}
	if claimed.Status != StatusPublishing {
		t.Errorf("Status = %q, ожидался %q", claimed.Status, StatusPublishing)
	}
	if _, err := s.ClaimDraft(d.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("повторный ClaimDraft: %v, ожидалась ErrBusy", err)
	}
	if _, err := s.SetDraftPost(d.ID, "правка"); !errors.Is(err, ErrBusy) {
		t.Errorf("SetDraftPost во время публикации: %v, ожидалась ErrBusy", err)
	}
	if _, err := s.ScheduleDraft(d.ID, at.Add(time.Hour)); !errors.Is(err, ErrBusy) {
		t.Errorf("ScheduleDraft во время публикации: %v, ожидалась ErrBusy", err)
	}
	if _, err := s.CancelDraft(d.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("CancelDraft во время публикации: %v, ожидалась ErrBusy", err)
	}
	if due := s.DueDrafts(at.Add(time.Hour)); len(due) != 0 {
		t.Errorf("публикуемый черновик не должен попадать в DueDrafts: %+v", due)
	}

	// Неудачная публикация: черновик возвращается в активные без расписания.
	if err := s.ReleaseDraft(d.ID); err != nil {
		t.Fatalf("ReleaseDraft: %v", err)
	}
	released, _ := s.Draft(d.ID)
	if released.Status != StatusActive || !released.PublishAt.IsZero() {
		t.Errorf("после ReleaseDraft: status=%q publishAt=%s", released.Status, released.PublishAt)
	}
	if due := s.DueDrafts(at.Add(time.Hour)); len(due) != 0 {
		t.Errorf("после ReleaseDraft расписание должно быть снято: %+v", due)
	}

	// Успешная публикация удаляет черновик.
	if _, err := s.ClaimDraft(d.ID); err != nil {
		t.Fatalf("ClaimDraft: %v", err)
	}
	if err := s.FinishDraft(d.ID); err != nil {
		t.Fatalf("FinishDraft: %v", err)
	}
	if _, ok := s.Draft(d.ID); ok {
		t.Error("после FinishDraft черновик остался")
	}

	for _, err := range []error{
		func() error { _, err := s.ClaimDraft("нет"); return err }(),
		func() error { _, err := s.CancelDraft("нет"); return err }(),
		func() error { _, err := s.SetDraftPost("нет", "x"); return err }(),
		func() error { _, err := s.ScheduleDraft("нет", at); return err }(),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("ожидалась ErrNotFound, получено %v", err)
		}
	}
}

func TestStoreRecoverStuck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Now()
	if err := s.PutDraft(Draft{ID: "active", CreatedAt: now, PublishAt: now.Add(-time.Minute)}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if err := s.PutDraft(Draft{ID: "stuck", CreatedAt: now, PublishAt: now.Add(-time.Minute), Status: StatusPublishing}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}

	if due := s.DueDrafts(now); len(due) != 1 || due[0].ID != "active" {
		t.Fatalf("DueDrafts = %+v, ожидался только active", due)
	}

	stuck, err := s.RecoverStuck()
	if err != nil {
		t.Fatalf("RecoverStuck: %v", err)
	}
	if len(stuck) != 1 || stuck[0].ID != "stuck" {
		t.Fatalf("RecoverStuck вернул %+v", stuck)
	}
	if stuck[0].Status != StatusActive || !stuck[0].PublishAt.IsZero() {
		t.Errorf("застрявший черновик не сброшен: %+v", stuck[0])
	}

	// После перезапуска состояние сохраняется: застрявший черновик не опубликуется сам.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, ok := reopened.Draft("stuck")
	if !ok || got.Status != StatusActive || !got.PublishAt.IsZero() {
		t.Errorf("после перезапуска: ok=%v draft=%+v", ok, got)
	}
	if due := reopened.DueDrafts(now); len(due) != 1 || due[0].ID != "active" {
		t.Errorf("после восстановления DueDrafts = %+v", due)
	}
	if stuck, err := reopened.RecoverStuck(); err != nil || len(stuck) != 0 {
		t.Errorf("повторный RecoverStuck: %+v, %v", stuck, err)
	}
}

func TestStoreQueries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Now()
	older := Draft{ID: "older", CreatedAt: now.Add(-time.Minute), ChatID: 42, MessageID: 10}
	newer := Draft{ID: "newer", CreatedAt: now, ChatID: 42, MessageID: 11}
	for _, d := range []Draft{newer, older} {
		if err := s.PutDraft(d); err != nil {
			t.Fatalf("PutDraft: %v", err)
		}
	}

	drafts := s.Drafts()
	if len(drafts) != 2 || drafts[0].ID != "older" || drafts[1].ID != "newer" {
		t.Errorf("Drafts() = %+v, ожидались older, newer", drafts)
	}
	if d, ok := s.DraftByMessage(42, 11); !ok || d.ID != "newer" {
		t.Errorf("DraftByMessage = %+v, %v", d, ok)
	}
	if _, ok := s.DraftByMessage(42, 999); ok {
		t.Error("DraftByMessage нашёл несуществующее сообщение")
	}
	if _, ok := s.DraftByMessage(7, 11); ok {
		t.Error("DraftByMessage не проверил chatID")
	}
}

func TestStoreScheduledDraftOutlivesTTL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Now()
	if err := s.PutDraft(Draft{
		ID:        "scheduled",
		CreatedAt: now.Add(-23 * time.Hour),
		PublishAt: now.Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if _, ok := s.Draft("scheduled"); !ok {
		t.Error("отложенный черновик удалён раньше времени публикации")
	}
	if err := s.PutDraft(Draft{ID: "expired", CreatedAt: now.Add(-DraftTTL - time.Minute)}); err != nil {
		t.Fatalf("PutDraft: %v", err)
	}
	if _, ok := s.Draft("expired"); ok {
		t.Error("просроченный черновик без расписания не удалён")
	}
}

func TestStoreRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{это не json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := Open(path)
	if err == nil || !strings.Contains(err.Error(), "разобрать") {
		t.Fatalf("ожидалась ошибка разбора, получено: %v", err)
	}
	if _, err := Open("   "); err == nil {
		t.Error("ожидалась ошибка для пустого пути")
	}
}
