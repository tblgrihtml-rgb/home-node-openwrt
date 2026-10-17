package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSendMessageUsesRichMessagesWhenAvailable(t *testing.T) {
	var method string
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	keyboard := InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "Open", CallbackData: "open"}}}}
	if err := client.sendMessage(context.Background(), 123, "<b>Hello</b>", keyboard); err != nil {
		t.Fatalf("sendMessage: %v", err)
	}
	if !strings.HasSuffix(method, "/sendRichMessage") {
		t.Fatalf("method = %q, want sendRichMessage", method)
	}
	rich, ok := payload["rich_message"].(map[string]any)
	if !ok || rich["html"] != "<b>Hello</b>" {
		t.Fatalf("rich_message = %#v", payload["rich_message"])
	}
	if _, ok := payload["reply_markup"]; !ok {
		t.Fatal("reply_markup was not preserved")
	}
}

func TestSendMessageFallsBackWhenRichMessagesUnavailable(t *testing.T) {
	var richCalls, legacyCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
			richCalls++
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			legacyCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	for range 2 {
		if err := client.sendMessage(context.Background(), 123, "Hello", InlineKeyboardMarkup{}); err != nil {
			t.Fatalf("sendMessage: %v", err)
		}
	}
	if richCalls != 1 || legacyCalls != 2 {
		t.Fatalf("rich calls=%d legacy calls=%d; want 1 and 2", richCalls, legacyCalls)
	}
}
