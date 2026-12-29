package livechat_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

func botServer(t *testing.T, token string) (*env, *httptest.Server, *httptest.Server) {
	t.Helper()
	e, user := newServer(t)
	bot := httptest.NewServer(e.bridge.BotHandler(livechat.BotHandlerOptions{Token: token}))
	t.Cleanup(bot.Close)
	return e, user, bot
}

func botCall(t *testing.T, srv *httptest.Server, method, path, token string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestBotAPIAuthAndReply(t *testing.T) {
	e, user, bot := botServer(t, "bot-secret")
	call(t, user, "POST", "/api/support/messages", "alice", "application/json", []byte(`{"text":"在吗"}`))
	conv := e.conv(t, "alice")

	if resp, _ := botCall(t, bot, "GET", "/sessions/"+conv.ID, "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token: %d", resp.StatusCode)
	}
	if resp, _ := botCall(t, bot, "GET", "/sessions/"+conv.ID, "wrong", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}

	resp, body := botCall(t, bot, "GET", "/sessions/"+conv.ID, "bot-secret", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("history: %d %s", resp.StatusCode, body)
	}
	var hist struct {
		Session  livechat.SessionView   `json:"session"`
		Messages []livechat.MessageView `json:"messages"`
	}
	if err := json.Unmarshal(body, &hist); err != nil {
		t.Fatal(err)
	}
	if hist.Session.ID != conv.ID || hist.Session.UserID != "alice" || hist.Session.AIPaused || len(hist.Messages) != 1 {
		t.Fatalf("history payload: %s", body)
	}

	resp, body = botCall(t, bot, "POST", "/sessions/"+conv.ID+"/replies", "bot-secret", []byte(`{"text":"在的"}`))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("reply: %d %s", resp.StatusCode, body)
	}
	var reply livechat.MessageView
	_ = json.Unmarshal(body, &reply)
	if reply.Sender != livechat.SenderAgent || reply.Status != livechat.StatusSent || reply.Blocks[0].Text != "在的" || reply.Agent != "AI" {
		t.Fatalf("reply view: %s", body)
	}
	stored, err := e.store.MessageByRemoteID(context.Background(), messageRemote(t, e, reply.ID))
	if err != nil || stored.RemoteID == "" {
		t.Fatalf("card remote_id: %+v %v", stored, err)
	}

	if err := e.bridge.SetAIPaused(context.Background(), conv.ID, true); err != nil {
		t.Fatal(err)
	}
	resp, body = botCall(t, bot, "POST", "/sessions/"+conv.ID+"/replies", "bot-secret", []byte(`{"text":"还回"}`))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "ai paused") {
		t.Fatalf("paused reply: %d %s", resp.StatusCode, body)
	}
}

func TestBotAPIDisabledWithoutToken(t *testing.T) {
	_, user, bot := botServer(t, "")
	call(t, user, "POST", "/api/support/messages", "alice", "application/json", []byte(`{"text":"hi"}`))
	if resp, _ := botCall(t, bot, "GET", "/sessions/alice", "anything", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unset token must reject: %d", resp.StatusCode)
	}
}

func TestBotReplyPushesSSEAndWS(t *testing.T) {
	e, user, bot := botServer(t, "bot-secret")
	call(t, user, "POST", "/api/support/messages", "carol", "application/json", []byte(`{"text":"hi"}`))
	conv := e.conv(t, "carol")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", user.URL+"/api/support/events", nil)
	req.Header.Set("X-Test-User", "carol")
	sse, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sse.Body.Close()
	rd := bufio.NewReader(sse.Body)
	readSSE := func() (string, string) {
		var name, data string
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				t.Fatalf("sse ended: %v", err)
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case line == "" && name != "":
				return name, data
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			}
		}
	}
	if name, _ := readSSE(); name != "ready" {
		t.Fatalf("sse ready")
	}

	ws := dialWS(t, user, "carol", nil)
	if f := readWS(t, ws); f.Type != "ready" {
		t.Fatalf("ws ready: %+v", f)
	}

	resp, body := botCall(t, bot, "POST", "/sessions/"+conv.UserID+"/replies", "bot-secret", []byte(`{"text":"实时 AI"}`))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("reply: %d %s", resp.StatusCode, body)
	}

	name, data := readSSE()
	var v livechat.MessageView
	_ = json.Unmarshal([]byte(data), &v)
	if name != "message" || v.Blocks[0].Text != "实时 AI" {
		// first push may be "sending"
		if v.Blocks[0].Text != "实时 AI" {
			name, data = readSSE()
			_ = json.Unmarshal([]byte(data), &v)
		}
	}
	if v.Sender != livechat.SenderAgent || v.Blocks[0].Text != "实时 AI" {
		t.Fatalf("sse AI reply: %s %s", name, data)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f := readWS(t, ws)
		if f.Type != "message" {
			continue
		}
		_ = json.Unmarshal(f.Data, &v)
		if v.Sender == livechat.SenderAgent && len(v.Blocks) > 0 && v.Blocks[0].Text == "实时 AI" && v.Status == livechat.StatusSent {
			return
		}
	}
	t.Fatal("ws did not receive the AI reply")
}

func messageRemote(t *testing.T, e *env, id string) string {
	t.Helper()
	msgs, _, err := e.bridge.History(context.Background(), "alice", livechat.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ID == id {
			return m.RemoteID
		}
	}
	t.Fatalf("message %s not found", id)
	return ""
}
