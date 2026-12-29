package livechat

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// BotHandlerOptions configures the authenticated Bot API used by an AI
// auto-reply worker.
type BotHandlerOptions struct {
	// Token is the shared secret expected in Authorization: Bearer <token>.
	// When empty, every request is rejected with 401.
	Token string
	// BasePath is where the handler is mounted, e.g. "/bot". The handler
	// strips it itself.
	BasePath string
}

// BotHandler serves the Bot API:
//
//	GET  /sessions/{id}            session metadata (including ai_paused) and recent messages
//	POST /sessions/{id}/replies    {"text"}  AI auto-reply; 409 when ai_paused
//
// {id} may be the conversation id or the user id. Requests need
// Authorization: Bearer <Token>. Comparison is constant-time. An empty
// Token disables the API (every call is 401).
func (b *Bridge) BotHandler(opts BotHandlerOptions) http.Handler {
	opts.BasePath = strings.TrimSuffix(opts.BasePath, "/")
	h := &botHandler{b: b, token: opts.Token}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions/{id}", h.auth(h.history))
	mux.HandleFunc("POST /sessions/{id}/replies", h.auth(h.reply))
	if opts.BasePath == "" {
		return mux
	}
	return http.StripPrefix(opts.BasePath, mux)
}

type botHandler struct {
	b     *Bridge
	token string
}

func (h *botHandler) auth(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !botTokenOK(r, h.token) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		fn(w, r)
	}
}

func botTokenOK(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || got == "" {
		return false
	}
	return hmac.Equal([]byte(got), []byte(token))
}

// SessionView is a conversation as the Bot API returns it.
type SessionView struct {
	ID            string `json:"id"`
	UserID        string `json:"user_id"`
	UserName      string `json:"user_name"`
	AIPaused      bool   `json:"ai_paused"`
	LastMessageAt int64  `json:"last_message_at,omitempty"`
	LastSender    Sender `json:"last_sender,omitempty"`
	CreatedAt     int64  `json:"created_at"`
}

func sessionView(c *Conversation) SessionView {
	v := SessionView{
		ID:         c.ID,
		UserID:     c.UserID,
		UserName:   c.UserName,
		AIPaused:   c.AIPaused,
		LastSender: c.LastSender,
		CreatedAt:  c.CreatedAt.UnixMilli(),
	}
	if !c.LastMessageAt.IsZero() {
		v.LastMessageAt = c.LastMessageAt.UnixMilli()
	}
	return v
}

func botMessageView(m *Message) MessageView {
	v := MessageView{
		ID:        m.ID,
		Sender:    m.Sender,
		Status:    m.Status,
		Recalled:  m.Recalled,
		Blocks:    []BlockView{},
		CreatedAt: m.CreatedAt.UnixMilli(),
	}
	if m.Sender == SenderAgent && m.AgentID == AIAgentID {
		v.Agent = "AI"
	}
	if m.Recalled {
		return v
	}
	for _, bl := range m.Blocks {
		bv := BlockView{Type: bl.Type, Text: bl.Text}
		if bl.Image != nil {
			bv.Width, bv.Height = bl.Image.Width, bl.Image.Height
		}
		v.Blocks = append(v.Blocks, bv)
	}
	return v
}

func (h *botHandler) history(w http.ResponseWriter, r *http.Request) {
	q := Query{Before: r.URL.Query().Get("before"), After: r.URL.Query().Get("after")}
	if !validID(q.Before) || !validID(q.After) || (q.Before != "" && q.After != "") {
		writeError(w, http.StatusBadRequest, "invalid cursor")
		return
	}
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		q.Limit = n
	}
	conv, msgs, more, err := h.b.SessionHistory(r.Context(), r.PathValue("id"), q)
	if err != nil {
		h.fail(w, err)
		return
	}
	views := make([]MessageView, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, botMessageView(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session":  sessionView(conv),
		"messages": views,
		"has_more": more,
	})
}

func (h *botHandler) reply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	m, err := h.b.SendAgentText(r.Context(), r.PathValue("id"), body.Text)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, botMessageView(m))
}

func (h *botHandler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "session not found")
	case errors.Is(err, ErrAIPaused):
		writeError(w, http.StatusConflict, "ai paused")
	case errors.Is(err, ErrNoTopic):
		writeError(w, http.StatusConflict, "session has no topic yet")
	case errors.Is(err, ErrEmptyMessage):
		writeError(w, http.StatusBadRequest, "message is empty")
	case errors.Is(err, ErrTooLong):
		writeError(w, http.StatusBadRequest, "message is too long")
	case errors.Is(err, ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, "support chat is not available")
	default:
		h.b.log.Error("livechat: bot request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
