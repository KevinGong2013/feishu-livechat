package livechat

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket heartbeat and payload limits. pingPeriod is shorter than
// pongWait so a live peer is probed before the read deadline fires.
const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 25 * time.Second
	wsMaxMsgSize = 4 << 10
)

// wsFrame is one server-to-client WebSocket text frame. Type matches the
// SSE event name ("ready", "message"); Data is the same JSON SSE puts on
// the data line.
type wsFrame struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

func (h *handler) wsUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin:     h.checkWSOrigin,
	}
}

// checkWSOrigin accepts the handshake when:
//   - Origin is missing or "null" (WeChat Mini Program wx.connectSocket,
//     non-browser clients)
//   - Origin is a WeChat Mini Program host (servicewechat.com)
//   - Origin host matches the request Host (same-origin browsers)
//   - Origin is listed in HandlerOptions.AllowedOrigins, or that list
//     contains "*"
//
// Auth is still required: Origin is not a substitute for the JWT / host
// Authenticate callback. Cookies are not used.
func (h *handler) checkWSOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" || strings.EqualFold(origin, "null") {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return wechatMiniProgramOrigin(origin)
	}
	if wechatMiniProgramHost(u.Hostname()) {
		return true
	}
	if originHostMatches(u, r.Host) {
		return true
	}
	for _, allowed := range h.opts.AllowedOrigins {
		allowed = strings.TrimSpace(strings.TrimSuffix(allowed, "/"))
		if allowed == "" {
			continue
		}
		if allowed == "*" || strings.EqualFold(allowed, strings.TrimSuffix(origin, "/")) {
			return true
		}
	}
	return false
}

func originHostMatches(origin *url.URL, reqHost string) bool {
	if strings.EqualFold(origin.Host, reqHost) {
		return true
	}
	oh, op := splitHostPort(origin.Host, origin.Scheme)
	rh, rp := splitHostPort(reqHost, "")
	return strings.EqualFold(oh, rh) && (op == rp || op == "" || rp == "")
}

func splitHostPort(hostport, scheme string) (host, port string) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
		switch strings.ToLower(scheme) {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	return host, port
}

func wechatMiniProgramOrigin(origin string) bool {
	o := strings.ToLower(strings.TrimSpace(origin))
	o = strings.TrimPrefix(o, "https://")
	o = strings.TrimPrefix(o, "http://")
	o = strings.TrimSuffix(o, "/")
	host, _, _ := strings.Cut(o, "/")
	host, _, _ = strings.Cut(host, ":")
	return wechatMiniProgramHost(host)
}

func wechatMiniProgramHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "servicewechat.com" || strings.HasSuffix(host, ".servicewechat.com")
}

func (h *handler) websocket(w http.ResponseWriter, r *http.Request, u User) {
	upgrader := h.wsUpgrader()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	ch, cancel := h.b.Subscribe(u.ID)
	defer cancel()

	conn.SetReadLimit(wsMaxMsgSize)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	ctx, stop := context.WithCancel(r.Context())
	defer stop()

	// Read pump: drain client frames, honour pong, notice disconnect.
	// Only this goroutine reads; only the handler goroutine writes.
	go func() {
		defer stop()
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		}
	}()

	if err := writeWS(conn, wsFrame{Type: "ready", Data: map[string]any{}}); err != nil {
		return
	}

	tick := time.NewTicker(wsPingPeriod)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
				time.Now().Add(wsWriteWait))
			return
		case <-tick.C:
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case m, ok := <-ch:
			if !ok {
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseGoingAway, "resync"),
					time.Now().Add(wsWriteWait))
				return
			}
			if err := writeWS(conn, wsFrame{Type: "message", Data: h.view(r.Context(), m)}); err != nil {
				return
			}
		}
	}
}

func writeWS(conn *websocket.Conn, frame wsFrame) error {
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, data)
}
