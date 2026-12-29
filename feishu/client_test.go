package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

func cardEvent(chatID, messageID string, value map[string]any) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		Event: &callback.CardActionTriggerRequest{
			Action:  &callback.CallBackAction{Value: value, Tag: "button"},
			Context: &callback.Context{OpenChatID: chatID, OpenMessageID: messageID},
		},
	}
}

func TestReadEmojiDefault(t *testing.T) {
	c, err := New(Config{AppID: "cli", AppSecret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	if c.ReadEmoji() != "Get" {
		t.Fatalf("ReadEmoji = %q, want Get", c.ReadEmoji())
	}
	custom, err := New(Config{AppID: "cli", AppSecret: "sec", ReadEmoji: "OK"})
	if err != nil {
		t.Fatal(err)
	}
	if custom.ReadEmoji() != "OK" {
		t.Fatalf("ReadEmoji = %q, want OK", custom.ReadEmoji())
	}
}

func TestRuntimeReadEmojiFollowsTheConnectedApp(t *testing.T) {
	r, err := NewRuntime(RuntimeConfig{Settings: KVSettings(&memKV{}, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.ReadEmoji(); got != "" {
		t.Fatalf("unconfigured ReadEmoji = %q", got)
	}
	c, err := New(Config{AppID: "cli", AppSecret: "sec", ReadEmoji: "OK"})
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
	if got := r.ReadEmoji(); got != "OK" {
		t.Fatalf("ReadEmoji = %q", got)
	}
}

type reactionHit struct {
	messageID string
	emoji     string
}

func TestReactAndAck(t *testing.T) {
	var mu sync.Mutex
	var hits []reactionHit
	status := http.StatusOK
	body := `{"code":0,"msg":"ok","data":{"reaction_id":"r1"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-1","expire":7200}`)
		case strings.Contains(r.URL.Path, "/reactions") && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("reaction body: %v %s", err, raw)
			}
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			messageID := ""
			for i, p := range parts {
				if p == "messages" && i+1 < len(parts) {
					messageID = parts[i+1]
				}
			}
			mu.Lock()
			hits = append(hits, reactionHit{messageID, req.ReactionType.EmojiType})
			code, payload := status, body
			mu.Unlock()
			w.WriteHeader(code)
			_, _ = io.WriteString(w, payload)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{AppID: "cli", AppSecret: "sec", OpenBaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Ack(ctx, "om_ok", true); err != nil {
		t.Fatal(err)
	}
	if err := c.Ack(ctx, "om_bad", false); err != nil {
		t.Fatal(err)
	}
	if err := c.React(ctx, "om_read", c.ReadEmoji()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	status, body = http.StatusBadRequest, `{"code":231003,"msg":"The message is not found, maybe not exist or deleted."}`
	mu.Unlock()
	err = c.React(ctx, "om_recalled", "Get")
	if !errors.Is(err, livechat.ErrMessageGone) {
		t.Fatalf("231003: %v", err)
	}

	mu.Lock()
	body = `{"code":230110,"msg":"Action unavailable as the message has been deleted."}`
	mu.Unlock()
	err = c.React(ctx, "om_deleted", "Get")
	if !errors.Is(err, livechat.ErrMessageGone) {
		t.Fatalf("230110: %v", err)
	}

	mu.Lock()
	body = `{"code":231015,"msg":"repeated request is processing"}`
	mu.Unlock()
	err = c.React(ctx, "om_busy", "Get")
	if err == nil || errors.Is(err, livechat.ErrMessageGone) {
		t.Fatalf("temporary feishu error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []reactionHit{
		{"om_ok", "DONE"},
		{"om_bad", "CrossMark"},
		{"om_read", "Get"},
		{"om_recalled", "Get"},
		{"om_deleted", "Get"},
		{"om_busy", "Get"},
	}
	if len(hits) != len(want) {
		t.Fatalf("reactions = %+v", hits)
	}
	for i, hit := range hits {
		if hit != want[i] {
			t.Fatalf("reaction %d = %+v, want %+v", i, hit, want[i])
		}
	}
}

func TestPostAndUpdateAIReplyCard(t *testing.T) {
	var mu sync.Mutex
	var posted, patched string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-1","expire":7200}`)
		case strings.Contains(r.URL.Path, "/reply") && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			posted = string(raw)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"message_id":"om_ai_card"}}`)
		case strings.Contains(r.URL.Path, "/messages/om_ai_card") && r.Method == http.MethodPatch:
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			patched = string(raw)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{}}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{AppID: "cli", AppSecret: "sec", ChatID: "oc_group", OpenBaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.PostAIReplyCard(context.Background(), livechat.Topic{RootMessageID: "om_root"}, livechat.AIReplyCard{
		ConversationID: "conv-1",
		Text:           "自动回复",
	}, "dedupe")
	if err != nil || id != "om_ai_card" {
		t.Fatalf("post card: %s %v", id, err)
	}
	mu.Lock()
	if !strings.Contains(posted, "AI 自动回复") || !strings.Contains(posted, "interactive") {
		t.Fatalf("posted body: %s", posted)
	}
	mu.Unlock()

	if err := c.UpdateAIReplyCard(context.Background(), "om_ai_card", livechat.AIReplyCard{
		ConversationID: "conv-1",
		Text:           "自动回复",
		Recalled:       true,
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(patched, "已撤回") {
		t.Fatalf("patched body: %s", patched)
	}
}

type cardSink struct {
	nopSink
	last livechat.CardAction
	res  *livechat.CardActionResult
	err  error
}

func (s *cardSink) HandleCardAction(_ context.Context, a livechat.CardAction) (*livechat.CardActionResult, error) {
	s.last = a
	return s.res, s.err
}

func TestHandleCardActionUpdatesCard(t *testing.T) {
	patched := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-1","expire":7200}`)
		case r.Method == http.MethodPatch:
			select {
			case patched <- struct{}{}:
			default:
			}
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{}}`)
		default:
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{}}`)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{AppID: "cli", AppSecret: "sec", ChatID: "oc_group", OpenBaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	sink := &cardSink{res: &livechat.CardActionResult{ConversationID: "conv-1", Text: "hello", Recalled: true}}
	resp := c.handleCardAction(context.Background(), sink, cardEvent("oc_group", "om_ai", map[string]any{
		"action": "recall", "conversation_id": "conv-1",
	}))
	if sink.last.Action != "recall" || sink.last.RemoteID != "om_ai" {
		t.Fatalf("action: %+v", sink.last)
	}
	if resp == nil || resp.Card == nil || resp.Card.Type != "raw" {
		t.Fatalf("response: %+v", resp)
	}
	raw, _ := json.Marshal(resp.Card.Data)
	if !strings.Contains(string(raw), "已撤回") {
		t.Fatalf("updated card: %s", raw)
	}

	if c.handleCardAction(context.Background(), sink, cardEvent("oc_other", "om_ai", map[string]any{"action": "recall"})) != nil {
		t.Fatal("other chat must be ignored")
	}
	select {
	case <-patched:
	case <-time.After(2 * time.Second):
		t.Fatal("card was not patched")
	}
}
