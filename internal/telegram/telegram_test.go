package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientSendMessage(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botTOKEN/sendMessage" {
			t.Errorf("неожиданный путь: %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("декодирование запроса: %v", err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":15,"chat":{"id":42}}}`))
	}))
	defer srv.Close()

	c := New("TOKEN", WithBaseURL(srv.URL+"/"))
	msg, err := c.SendMessage(context.Background(), SendMessageRequest{ChatID: 42, Text: "привет"})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if msg.MessageID != 15 || msg.Chat.ID != 42 {
		t.Errorf("неожиданный ответ: %+v", msg)
	}
	if got["chat_id"] != float64(42) || got["text"] != "привет" {
		t.Errorf("неожиданный запрос: %v", got)
	}
}

func TestClientAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member of the channel chat"}`))
	}))
	defer srv.Close()

	c := New("TOKEN", WithBaseURL(srv.URL))
	_, err := c.SendMessage(context.Background(), SendMessageRequest{ChatID: 1, Text: "привет"})

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("ожидалась *APIError, получено %v", err)
	}
	if apiErr.Code != 403 || apiErr.Method != "sendMessage" || !strings.Contains(apiErr.Description, "channel") {
		t.Errorf("неожиданная ошибка: %+v", apiErr)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("текст ошибки без кода: %v", err)
	}
}

func TestClientRejectsGarbage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>не JSON</html>`))
	}))
	defer srv.Close()

	c := New("TOKEN", WithBaseURL(srv.URL))
	_, err := c.SendMessage(context.Background(), SendMessageRequest{ChatID: 1, Text: "привет"})
	if err == nil || !strings.Contains(err.Error(), "неожиданный ответ") {
		t.Fatalf("ожидалась ошибка разбора ответа, получено %v", err)
	}
}
