package telegram

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestSendRichMessageUsesLegacyRenderingOnFallback(t *testing.T) {
	var richPayload, legacyPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
			if err := json.NewDecoder(r.Body).Decode(&richPayload); err != nil {
				t.Errorf("decode rich request: %v", err)
			}
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&legacyPayload); err != nil {
			t.Errorf("decode legacy request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	keyboard := InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "Open", CallbackData: "open"}}}}
	if err := client.sendRichMessage(context.Background(), 123, "<h1>Title</h1>", "<b>Title</b>", keyboard); err != nil {
		t.Fatalf("sendRichMessage: %v", err)
	}
	rich, ok := richPayload["rich_message"].(map[string]any)
	if !ok || rich["html"] != "<h1>Title</h1>" {
		t.Fatalf("rich_message = %#v", richPayload["rich_message"])
	}
	if legacyPayload["text"] != "<b>Title</b>" {
		t.Fatalf("legacy text = %#v, want simplified rendering", legacyPayload["text"])
	}
	if _, ok := legacyPayload["reply_markup"]; !ok {
		t.Fatal("reply_markup was not preserved on fallback")
	}
}

func TestSendRichMessageTrackedReturnsIDAndCanDeleteMessage(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":456}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	messageID, err := client.sendRichMessageTracked(context.Background(), 123, "<h1>Library</h1>", "Library", InlineKeyboardMarkup{})
	if err != nil {
		t.Fatalf("sendRichMessageTracked: %v", err)
	}
	if messageID != 456 {
		t.Fatalf("message ID = %d, want 456", messageID)
	}
	if err := client.deleteMessage(context.Background(), 123, messageID); err != nil {
		t.Fatalf("deleteMessage: %v", err)
	}
	if len(methods) != 2 || !strings.HasSuffix(methods[1], "/deleteMessage") {
		t.Fatalf("methods = %v, want sendRichMessage then deleteMessage", methods)
	}
}

func TestNewBotMessageDeletesPreviousBotMessageInSameChat(t *testing.T) {
	var methods []string
	var deletedMessageID int64
	var nextMessageID int64 = 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			var payload map[string]int64
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode delete request: %v", err)
			}
			deletedMessageID = payload["message_id"]
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			id := nextMessageID
			nextMessageID++
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
		}
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	if err := client.sendMessage(context.Background(), 123, "First", InlineKeyboardMarkup{}); err != nil {
		t.Fatalf("first sendMessage: %v", err)
	}
	if err := client.sendAndReplace(context.Background(), "sendAudio", map[string]any{"chat_id": int64(123), "audio": "file-id"}, &Message{}); err != nil {
		t.Fatalf("second bot message: %v", err)
	}
	if deletedMessageID != 100 {
		t.Fatalf("deleted message ID = %d, want 100", deletedMessageID)
	}
	if len(methods) != 3 || !strings.HasSuffix(methods[2], "/deleteMessage") {
		t.Fatalf("methods = %v, want send, send, delete", methods)
	}
}

func TestPersistentAnimeOfferSurvivesLaterBotMessages(t *testing.T) {
	var methods []string
	var nextMessageID int64 = 200
	deleted := make([]int64, 0, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/deleteMessage") {
			var payload map[string]int64
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode delete request: %v", err)
			}
			deleted = append(deleted, payload["message_id"])
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		id := nextMessageID
		nextMessageID++
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
	}))
	defer server.Close()

	client := newAPIClient(server.URL, "test-token", "", "", "")
	if err := client.sendMessage(context.Background(), 123, "Menu", InlineKeyboardMarkup{}); err != nil {
		t.Fatal(err)
	}
	messageID, err := client.sendPersistentMessage(context.Background(), 123, "New episode", InlineKeyboardMarkup{})
	if err != nil || messageID != 201 {
		t.Fatalf("persistent message ID=%d err=%v", messageID, err)
	}
	if err := client.sendMessage(context.Background(), 123, "Later status", InlineKeyboardMarkup{}); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != 200 {
		t.Fatalf("deleted message IDs = %v; want only earlier replaceable message 200", deleted)
	}
}
