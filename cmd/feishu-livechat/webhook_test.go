package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

func TestSignWebhook(t *testing.T) {
	body := []byte(`{"event":"user.message"}`)
	got := SignWebhook("s3cret", body)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("signature %q want %q", got, want)
	}
}

func TestGrokWebhookPostsSignedPayload(t *testing.T) {
	var gotSig, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotSig = r.Header.Get("X-Livechat-Signature")
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	fn := grokWebhook(srv.URL, "hook-secret", slog.Default())
	fn(context.Background(), livechat.UserMessageEvent{
		User: livechat.User{ID: "u1", Name: "张三"},
		Conversation: &livechat.Conversation{
			ID:     "conv-1",
			UserID: "u1",
		},
		Message: &livechat.Message{
			ID:        "msg-1",
			Sender:    livechat.SenderUser,
			Status:    livechat.StatusSent,
			Blocks:    []livechat.Block{{Type: livechat.BlockText, Text: "你好"}},
			CreatedAt: time.UnixMilli(1760000000000).UTC(),
		},
	})
	if gotSig != SignWebhook("hook-secret", []byte(gotBody)) {
		t.Fatalf("signature %q body %s", gotSig, gotBody)
	}
	var payload webhookPayload
	if err := json.Unmarshal([]byte(gotBody), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Event != "user.message" || payload.ConversationID != "conv-1" || payload.UserID != "u1" || payload.Message.Blocks[0].Text != "你好" {
		t.Fatalf("payload: %+v", payload)
	}
}

func TestWebhookConfigRequiresSecret(t *testing.T) {
	t.Setenv("LIVECHAT_GROK_WEBHOOK_URL", "https://example.invalid/hook")
	t.Setenv("LIVECHAT_WEBHOOK_SECRET", "")
	t.Setenv("LIVECHAT_WEBHOOK_URL", "")
	if _, err := webhookConfig(slog.Default()); err == nil {
		t.Fatal("expected error when secret is missing")
	}
}
