package livechat_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

type wsMsg struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

func dialWS(t *testing.T, srv *httptest.Server, user string, hdr http.Header) *websocket.Conn {
	t.Helper()
	if hdr == nil {
		hdr = http.Header{}
	}
	if user != "" {
		hdr.Set("X-Test-User", user)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/api/support/ws"), hdr)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial ws: %v status=%d", err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func readWS(t *testing.T, conn *websocket.Conn) wsMsg {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws: %v", err)
	}
	var f wsMsg
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("frame %s: %v", data, err)
	}
	return f
}

func TestHandlerWSUnauthorized(t *testing.T) {
	_, srv := newServer(t)
	_, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/api/support/ws"), nil)
	if err == nil {
		t.Fatal("anonymous dial must fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: resp=%v err=%v", resp, err)
	}
}

func TestHandlerWSReadyAndMessage(t *testing.T) {
	e, srv := newServer(t)
	call(t, srv, "POST", "/api/support/messages", "carol", "application/json", []byte(`{"text":"hi"}`))

	conn := dialWS(t, srv, "carol", nil)
	if f := readWS(t, conn); f.Type != "ready" {
		t.Fatalf("first frame %+v", f)
	}

	root := e.conv(t, "carol").RootMessageID
	go func() {
		_ = e.bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
			RemoteID: "om_ws", AgentID: "ou_7", RootMessageID: root, Parts: []livechat.Part{{Text: "实时回复"}},
		})
	}()
	f := readWS(t, conn)
	var v livechat.MessageView
	_ = json.Unmarshal(f.Data, &v)
	if f.Type != "message" || v.Sender != livechat.SenderAgent || len(v.Blocks) == 0 || v.Blocks[0].Text != "实时回复" || v.Agent != "客服 ou_7" {
		t.Fatalf("event %s %s", f.Type, f.Data)
	}
}

func TestHandlerWSRecall(t *testing.T) {
	e, srv := newServer(t)
	call(t, srv, "POST", "/api/support/messages", "dana", "application/json", []byte(`{"text":"hi"}`))
	root := e.conv(t, "dana").RootMessageID
	if err := e.bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
		RemoteID: "om_ws_r", RootMessageID: root, Parts: []livechat.Part{{Text: "oops"}},
	}); err != nil {
		t.Fatal(err)
	}

	conn := dialWS(t, srv, "dana", nil)
	if f := readWS(t, conn); f.Type != "ready" {
		t.Fatalf("first frame %+v", f)
	}
	if err := e.bridge.HandleRecall(context.Background(), "om_ws_r"); err != nil {
		t.Fatal(err)
	}
	f := readWS(t, conn)
	var v livechat.MessageView
	_ = json.Unmarshal(f.Data, &v)
	if f.Type != "message" || !v.Recalled || len(v.Blocks) != 0 {
		t.Fatalf("recall frame %s %s", f.Type, f.Data)
	}
}

func TestHandlerWSConcurrentSubscribers(t *testing.T) {
	e, srv := newServer(t)
	call(t, srv, "POST", "/api/support/messages", "erin", "application/json", []byte(`{"text":"hi"}`))

	a := dialWS(t, srv, "erin", nil)
	b := dialWS(t, srv, "erin", nil)
	if f := readWS(t, a); f.Type != "ready" {
		t.Fatalf("a ready %+v", f)
	}
	if f := readWS(t, b); f.Type != "ready" {
		t.Fatalf("b ready %+v", f)
	}

	root := e.conv(t, "erin").RootMessageID
	if err := e.bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
		RemoteID: "om_ws_fan", RootMessageID: root, Parts: []livechat.Part{{Text: "both"}},
	}); err != nil {
		t.Fatal(err)
	}
	for i, conn := range []*websocket.Conn{a, b} {
		f := readWS(t, conn)
		var v livechat.MessageView
		_ = json.Unmarshal(f.Data, &v)
		if f.Type != "message" || len(v.Blocks) == 0 || v.Blocks[0].Text != "both" {
			t.Fatalf("subscriber %d: %s %s", i, f.Type, f.Data)
		}
	}
}

func TestHandlerWSDisconnectCleanup(t *testing.T) {
	e, srv := newServer(t)
	conn := dialWS(t, srv, "finn", nil)
	if f := readWS(t, conn); f.Type != "ready" {
		t.Fatalf("first frame %+v", f)
	}
	if !e.bridge.Online("finn") {
		t.Fatal("subscriber should be online")
	}
	_ = conn.Close()
	waitUntil(t, func() bool { return !e.bridge.Online("finn") })
}

func TestHandlerWSAndSSESameEvents(t *testing.T) {
	e, srv := newServer(t)
	call(t, srv, "POST", "/api/support/messages", "gia", "application/json", []byte(`{"text":"hi"}`))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/support/events", nil)
	req.Header.Set("X-Test-User", "gia")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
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
		t.Fatalf("sse first event %q", name)
	}

	conn := dialWS(t, srv, "gia", nil)
	if f := readWS(t, conn); f.Type != "ready" {
		t.Fatalf("ws first frame %+v", f)
	}

	root := e.conv(t, "gia").RootMessageID
	if err := e.bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
		RemoteID: "om_both", RootMessageID: root, Parts: []livechat.Part{{Text: "双通道"}},
	}); err != nil {
		t.Fatal(err)
	}
	name, data := readSSE()
	var sseView livechat.MessageView
	_ = json.Unmarshal([]byte(data), &sseView)
	if name != "message" || sseView.Blocks[0].Text != "双通道" {
		t.Fatalf("sse %q %s", name, data)
	}
	f := readWS(t, conn)
	var wsView livechat.MessageView
	_ = json.Unmarshal(f.Data, &wsView)
	if f.Type != "message" || wsView.ID != sseView.ID || wsView.Blocks[0].Text != "双通道" {
		t.Fatalf("ws %s %s", f.Type, f.Data)
	}
}

func TestHandlerWSOrigin(t *testing.T) {
	e, srv := newServer(t)
	_ = e

	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		hdr := http.Header{}
		hdr.Set("X-Test-User", "hank")
		if origin != "" {
			hdr.Set("Origin", origin)
		}
		return websocket.DefaultDialer.Dial(wsURL(srv, "/api/support/ws"), hdr)
	}

	conn, _, err := dial("https://servicewechat.com")
	if err != nil {
		t.Fatalf("wechat origin: %v", err)
	}
	_ = conn.Close()

	conn, _, err = dial(srv.URL)
	if err != nil {
		t.Fatalf("same origin: %v", err)
	}
	_ = conn.Close()

	_, resp, err := dial("https://evil.example")
	if err == nil {
		t.Fatal("foreign origin must be rejected")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: resp=%v err=%v", resp, err)
	}

	if err := handshakeNoOrigin(t, srv, "hank"); err != nil {
		t.Fatalf("missing origin: %v", err)
	}
}

func TestHandlerWSAllowedOrigins(t *testing.T) {
	e := newEnv(t)
	h := e.bridge.Handler(livechat.HandlerOptions{
		BasePath:       "/api/support",
		SigningKey:     []byte("test-key"),
		AllowedOrigins: []string{"https://www.example.com"},
		Authenticate: func(r *http.Request) (livechat.User, error) {
			id := r.Header.Get("X-Test-User")
			if id == "" {
				return livechat.User{}, errNoUser
			}
			return livechat.User{ID: id, Name: id}, nil
		},
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	hdr := http.Header{}
	hdr.Set("X-Test-User", "ivy")
	hdr.Set("Origin", "https://www.example.com")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/api/support/ws"), hdr)
	if err != nil {
		t.Fatalf("allowed origin: %v", err)
	}
	_ = conn.Close()
}

func handshakeNoOrigin(t *testing.T, srv *httptest.Server, user string) error {
	t.Helper()
	host := strings.TrimPrefix(srv.URL, "http://")
	c, err := net.Dial("tcp", host)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	req := fmt.Sprintf("GET /api/support/ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nX-Test-User: %s\r\n\r\n", host, user)
	if _, err := io.WriteString(c, req); err != nil {
		return err
	}
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.Contains(status, "101") {
		rest, _ := io.ReadAll(br)
		return fmt.Errorf("status %q %s", strings.TrimSpace(status), rest)
	}
	return nil
}
