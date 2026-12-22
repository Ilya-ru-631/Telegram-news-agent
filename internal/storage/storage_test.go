package storage

import (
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
	if s2.IsSeen("https://example.com/2") {
		t.Error("лишняя ссылка попала в список увиденных")
	}
	if s2.Offset() != 555 {
		t.Errorf("Offset = %d, ожидалось 555", s2.Offset())
	}

	if err := s2.SetDraftPost(d.ID, "Новый текст"); err != nil {
		t.Fatalf("SetDraftPost: %v", err)
	}
	if updated, _ := s2.Draft(d.ID); updated.Post != "Новый текст" {
		t.Errorf("Post = %q, ожидался новый текст", updated.Post)
	}
	if err := s2.DeleteDraft(d.ID); err != nil {
		t.Fatalf("DeleteDraft: %v", err)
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
