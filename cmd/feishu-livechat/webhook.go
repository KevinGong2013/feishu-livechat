package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

const webhookSignatureHeader = "X-Livechat-Signature"

// webhookPayload is the JSON body POSTed to the Grok Bot webhook after a
// user message reaches Feishu.
type webhookPayload struct {
	Event          string                `json:"event"`
	ConversationID string                `json:"conversation_id"`
	UserID         string                `json:"user_id"`
	UserName       string                `json:"user_name,omitempty"`
	AIPaused       bool                  `json:"ai_paused"`
	Online         bool                  `json:"online"`
	Message        webhookMessagePayload `json:"message"`
}

type webhookMessagePayload struct {
	ID        string           `json:"id"`
	Sender    livechat.Sender  `json:"sender"`
	Status    livechat.Status  `json:"status"`
	Blocks    []livechat.Block `json:"blocks"`
	CreatedAt int64            `json:"created_at"`
}

// SignWebhook returns the X-Livechat-Signature value for body:
// sha256=<hex HMAC-SHA256 of the raw body>.
func SignWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func webhookURL() string {
	if u := env("LIVECHAT_GROK_WEBHOOK_URL", ""); u != "" {
		return u
	}
	return env("LIVECHAT_WEBHOOK_URL", "")
}

func grokWebhook(url, secret string, log *slog.Logger) func(context.Context, livechat.UserMessageEvent) {
	client := &http.Client{Timeout: 10 * time.Second}
	return func(ctx context.Context, ev livechat.UserMessageEvent) {
		if ev.Conversation == nil || ev.Message == nil {
			return
		}
		payload := webhookPayload{
			Event:          "user.message",
			ConversationID: ev.Conversation.ID,
			UserID:         ev.User.ID,
			UserName:       ev.User.Name,
			AIPaused:       ev.Conversation.AIPaused,
			Online:         ev.Online,
			Message: webhookMessagePayload{
				ID:        ev.Message.ID,
				Sender:    ev.Message.Sender,
				Status:    ev.Message.Status,
				Blocks:    ev.Message.Blocks,
				CreatedAt: ev.Message.CreatedAt.UnixMilli(),
			},
		}
		body, err := json.Marshal(payload)
		if err != nil {
			log.Error("webhook: encode", "err", err)
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			log.Error("webhook: request", "err", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set(webhookSignatureHeader, SignWebhook(secret, body))
		}
		resp, err := client.Do(req)
		if err != nil {
			log.Error("webhook: post", "err", err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Error("webhook: unexpected status", "status", resp.StatusCode)
		}
	}
}

func webhookConfig(log *slog.Logger) (func(context.Context, livechat.UserMessageEvent), error) {
	url := webhookURL()
	if url == "" {
		return nil, nil
	}
	secret := env("LIVECHAT_WEBHOOK_SECRET", "")
	if secret == "" {
		return nil, fmt.Errorf("LIVECHAT_WEBHOOK_SECRET is required when a webhook URL is set")
	}
	log.Info("grok webhook enabled", "url", url)
	return grokWebhook(url, secret, log), nil
}
