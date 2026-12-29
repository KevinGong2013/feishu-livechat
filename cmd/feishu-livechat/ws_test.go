package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"

	livechat "github.com/KevinGong2013/feishu-livechat"
	"github.com/KevinGong2013/feishu-livechat/localblob"
	"github.com/KevinGong2013/feishu-livechat/sqlstore"
)

type stubBackend struct{}

func (stubBackend) Group() string { return "oc_test" }
func (stubBackend) CreateTopic(context.Context, livechat.User, string) (livechat.Topic, error) {
	return livechat.Topic{Group: "oc_test", RootMessageID: "om_root", ThreadID: "omt_1"}, nil
}
func (stubBackend) PostText(context.Context, livechat.Topic, string, string) (string, error) {
	return "om_post", nil
}
func (stubBackend) PostImage(context.Context, livechat.Topic, []byte, string) (string, error) {
	return "om_img", nil
}
func (stubBackend) TopicGone(context.Context, livechat.Topic) (bool, error) { return false, nil }
func (stubBackend) FetchImage(context.Context, string, string) ([]byte, error) {
	return nil, nil
}
func (stubBackend) Ack(context.Context, string, bool) error { return nil }

func jwtWSServer(t *testing.T) (*livechat.Bridge, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlstore.OpenSQLite(filepath.Join(dir, "livechat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := sqlstore.New(db, sqlstore.SQLite)
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	blobs, err := localblob.New(filepath.Join(dir, "images"))
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := livechat.New(livechat.Config{Store: store, Blobs: blobs, Backend: stubBackend{}})
	if err != nil {
		t.Fatal(err)
	}
	api := bridge.Handler(livechat.HandlerOptions{
		BasePath:     "/api",
		SigningKey:   []byte("test-key"),
		Authenticate: jwtAuthenticator(testSecret),
	})
	mux := http.NewServeMux()
	mux.Handle("/api/", cors(api, "https://www.example.com"))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return bridge, srv
}

func wsDialURL(srv *httptest.Server, query string) string {
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws"
	if query != "" {
		u += "?" + query
	}
	return u
}

func TestWSJWTAuth(t *testing.T) {
	bridge, srv := jwtWSServer(t)
	valid := sign(t, jwt.SigningMethodHS256, testSecret, claimsFor("u1", time.Hour))
	expired := sign(t, jwt.SigningMethodHS256, testSecret, claimsFor("u1", -time.Minute))

	reject := func(name, url string, hdr http.Header) {
		t.Helper()
		conn, resp, err := websocket.DefaultDialer.Dial(url, hdr)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("%s: must be rejected", name)
		}
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: resp=%v err=%v", name, resp, err)
		}
	}
	reject("missing", wsDialURL(srv, ""), nil)
	reject("bad header", wsDialURL(srv, ""), http.Header{"Authorization": {"Bearer not-a-jwt"}})
	reject("expired header", wsDialURL(srv, ""), http.Header{"Authorization": {"Bearer " + expired}})
	reject("expired query", wsDialURL(srv, "token="+expired), nil)
	reject("wrong secret query", wsDialURL(srv, "token="+sign(t, jwt.SigningMethodHS256, []byte("another-secret-another-secret-xx"), claimsFor("u1", time.Hour))), nil)

	accept := func(name, url string, hdr http.Header) *websocket.Conn {
		t.Helper()
		conn, resp, err := websocket.DefaultDialer.Dial(url, hdr)
		if err != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			t.Fatalf("%s: %v status=%d", name, err, status)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("%s ready: %v", name, err)
		}
		var f struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(data, &f)
		if f.Type != "ready" {
			t.Fatalf("%s first frame %s", name, data)
		}
		return conn
	}

	// Open a conversation so an agent reply has a topic.
	req, _ := http.NewRequest("POST", srv.URL+"/api/messages", strings.NewReader(`{"text":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+valid)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d", resp.StatusCode)
	}

	qConn := accept("query", wsDialURL(srv, "token="+valid), nil)
	if err := bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
		RemoteID: "om_jwt_q", RootMessageID: "om_root", Parts: []livechat.Part{{Text: "jwt-query"}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = qConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := qConn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Type string `json:"type"`
		Data struct {
			Blocks []struct {
				Text string `json:"text"`
			} `json:"blocks"`
		} `json:"data"`
	}
	_ = json.Unmarshal(data, &frame)
	if frame.Type != "message" || len(frame.Data.Blocks) == 0 || frame.Data.Blocks[0].Text != "jwt-query" {
		t.Fatalf("query delivery: %s", data)
	}

	hConn := accept("header delivery", wsDialURL(srv, ""), http.Header{"Authorization": {"Bearer " + valid}})
	if err := bridge.HandleAgentMessage(context.Background(), livechat.AgentMessage{
		RemoteID: "om_jwt_h", RootMessageID: "om_root", Parts: []livechat.Part{{Text: "jwt-header-2"}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = hConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err = hConn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(data, &frame)
	if frame.Type != "message" || len(frame.Data.Blocks) == 0 || frame.Data.Blocks[0].Text != "jwt-header-2" {
		t.Fatalf("header delivery: %s", data)
	}
}

func TestJWTQueryRejected(t *testing.T) {
	auth := jwtAuthenticator(testSecret)
	r := httptest.NewRequest("GET", "/api/ws?token=not-a-jwt", nil)
	if _, err := auth(r); err == nil {
		t.Fatal("garbage query token must be rejected")
	}
}
