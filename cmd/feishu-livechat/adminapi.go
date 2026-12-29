package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/scene/registration"

	"github.com/KevinGong2013/feishu-livechat/feishu"
)

//go:embed adminui
var adminUIFS embed.FS

type registerSession struct {
	mu            sync.Mutex
	state         string
	url           string
	expiresAt     time.Time
	err           string
	appID         string
	png           []byte
	cancel        context.CancelFunc
	creatorOpenID string
	lark          bool
}

func (s *server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/admin/" || r.URL.Path == "/admin/index.html" {
		s.serveAdminUI(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/admin/api/") {
		s.adminAPI().ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

func (s *server) serveAdminUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/admin" {
		http.Redirect(w, r, "/admin/", http.StatusFound)
		return
	}
	sub, err := fs.Sub(adminUIFS, "adminui")
	if err != nil {
		http.Error(w, "admin ui missing", http.StatusInternalServerError)
		return
	}
	http.ServeFileFS(w, r, sub, "index.html")
}

func (s *server) adminAPI() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/session", s.handleSession)
	mux.HandleFunc("POST /admin/api/bootstrap", s.handleBootstrap)
	mux.HandleFunc("POST /admin/api/login", s.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", s.handleLogout)

	protected := http.NewServeMux()
	protected.HandleFunc("GET /admin/api/status", s.handleStatus)
	protected.HandleFunc("GET /admin/api/config", s.handleGetConfig)
	protected.HandleFunc("PUT /admin/api/config", s.handlePutConfig)
	protected.HandleFunc("POST /admin/api/generate-secret", s.handleGenerateSecret)
	protected.HandleFunc("POST /admin/api/feishu/register", s.handleRegisterStart)
	protected.HandleFunc("GET /admin/api/feishu/register", s.handleRegisterStatus)
	protected.HandleFunc("GET /admin/api/feishu/register/qr.png", s.handleRegisterQR)
	protected.HandleFunc("DELETE /admin/api/feishu/register", s.handleRegisterCancel)
	protected.HandleFunc("GET /admin/api/feishu/groups", s.handleListGroups)
	protected.HandleFunc("POST /admin/api/feishu/groups", s.handleCreateGroup)
	protected.HandleFunc("POST /admin/api/feishu/join-link", s.handleJoinLink)
	mux.Handle("/admin/api/", s.auth.require(protected))
	return mux
}

func decodeAdminJSON(w http.ResponseWriter, r *http.Request, dest any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if r.Body == nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return false
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dest); err != nil && !errors.Is(err, io.EOF) {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return false
	}
	return true
}

func (s *server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"authenticated":   s.auth.authenticated(r),
		"needs_bootstrap": s.auth.needsBootstrap(),
		"env_password":    env("LIVECHAT_ADMIN_PASSWORD", "") != "",
	})
}

func (s *server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if !decodeAdminJSON(w, r, &body) {
		return
	}
	if err := s.auth.bootstrap(body.Password); err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.auth.issueCookie(w, r); err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "session"})
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if !decodeAdminJSON(w, r, &body) {
		return
	}
	if s.auth.needsBootstrap() {
		writeAdminJSON(w, http.StatusConflict, map[string]string{"error": "admin password is not set"})
		return
	}
	if !s.auth.checkPassword(body.Password) {
		writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid password"})
		return
	}
	if err := s.auth.issueCookie(w, r); err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "session"})
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.clearCookie(w, r)
	writeAdminJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeAdminJSON(w, http.StatusOK, s.statusSnapshot())
}

func (s *server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	cfg := s.effCfg
	s.mu.Unlock()
	writeAdminJSON(w, http.StatusOK, maskConfig(cfg))
}

func (s *server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var u configUpdate
	if !decodeAdminJSON(w, r, &u) {
		return
	}
	s.mu.Lock()
	next := applyUpdate(s.fileCfg, u)
	s.mu.Unlock()
	if next.LivechatJWTSecret != "" && len(next.LivechatJWTSecret) < 32 {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "LIVECHAT_JWT_SECRET must be at least 32 bytes"})
		return
	}
	if err := s.saveAndReload(next); err != nil {
		s.log.Error("save config", "err", err)
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save config"})
		return
	}
	s.mu.Lock()
	cfg := s.effCfg
	s.mu.Unlock()
	writeAdminJSON(w, http.StatusOK, maskConfig(cfg))
}

func (s *server) handleGenerateSecret(w http.ResponseWriter, _ *http.Request) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "rng"})
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]string{"secret": hex.EncodeToString(b)})
}

func (s *server) handleRegisterStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AppName string `json:"app_name"`
	}
	if r.ContentLength != 0 && !decodeAdminJSON(w, r, &body) {
		return
	}
	st, err := s.startRegister(strings.TrimSpace(body.AppName))
	if err != nil {
		writeAdminJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeAdminJSON(w, http.StatusOK, st)
}

func (s *server) handleRegisterStatus(w http.ResponseWriter, _ *http.Request) {
	writeAdminJSON(w, http.StatusOK, s.registerStatus())
}

func (s *server) handleRegisterQR(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	sess := s.reg
	s.mu.Unlock()
	if sess == nil {
		writeAdminJSON(w, http.StatusNotFound, map[string]string{"error": "no setup waiting for a scan"})
		return
	}
	sess.mu.Lock()
	png := sess.png
	state := sess.state
	sess.mu.Unlock()
	if state != "waiting" || len(png) == 0 {
		writeAdminJSON(w, http.StatusNotFound, map[string]string{"error": "no setup waiting for a scan"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (s *server) handleRegisterCancel(w http.ResponseWriter, _ *http.Request) {
	s.cancelRegister()
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) startRegister(appName string) (map[string]any, error) {
	if appName == "" {
		appName = "在线客服"
	}
	s.mu.Lock()
	if s.reg != nil {
		s.reg.mu.Lock()
		active := s.reg.state == "waiting" || s.reg.state == "starting"
		st := s.reg.snapshotLocked()
		s.reg.mu.Unlock()
		if active {
			s.mu.Unlock()
			return st, nil
		}
	}
	ctx, cancel := context.WithTimeout(s.runCtx, 20*time.Minute)
	sess := &registerSession{state: "starting", cancel: cancel}
	s.reg = sess
	s.mu.Unlock()

	ready := make(chan struct{})
	go s.runRegister(ctx, sess, appName, ready)
	select {
	case <-ready:
	case <-time.After(30 * time.Second):
		return nil, errors.New("timed out starting Feishu registration")
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.state == "failed" {
		return sess.snapshotLocked(), errors.New(sess.err)
	}
	return sess.snapshotLocked(), nil
}

func (sess *registerSession) snapshotLocked() map[string]any {
	st := map[string]any{"state": sess.state}
	if sess.url != "" {
		st["url"] = sess.url
	}
	if !sess.expiresAt.IsZero() {
		st["expires_at"] = sess.expiresAt.UTC().Format(time.RFC3339)
	}
	if sess.err != "" {
		st["error"] = sess.err
	}
	if sess.appID != "" {
		st["app_id"] = sess.appID
	}
	return st
}

func (s *server) registerStatus() map[string]any {
	s.mu.Lock()
	sess := s.reg
	s.mu.Unlock()
	if sess == nil {
		return map[string]any{"state": "idle"}
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	st := sess.snapshotLocked()
	if sess.state == "waiting" && time.Now().After(sess.expiresAt) {
		st["state"] = "expired"
	}
	return st
}

func (s *server) cancelRegister() {
	s.mu.Lock()
	sess := s.reg
	s.mu.Unlock()
	if sess == nil {
		return
	}
	sess.mu.Lock()
	if sess.cancel != nil && (sess.state == "waiting" || sess.state == "starting") {
		sess.cancel()
		sess.state, sess.err, sess.png = "failed", "cancelled", nil
	}
	sess.mu.Unlock()
}

func (s *server) runRegister(ctx context.Context, sess *registerSession, appName string, ready chan struct{}) {
	defer sess.cancel()
	var once sync.Once
	signal := func() { once.Do(func() { close(ready) }) }
	defer signal()

	fail := func(state string, err error) {
		s.log.Warn("feishu register", "state", state)
		sess.mu.Lock()
		if sess.state != "failed" || sess.err != "cancelled" {
			sess.state, sess.err, sess.png = state, err.Error(), nil
		}
		sess.mu.Unlock()
	}

	reg, err := feishu.RegisterApp(ctx, feishu.RegisterOptions{
		Name:        appName,
		AccountsURL: s.opts.accountsURL,
		OnURL: func(url string, expiresIn int) {
			png, _ := feishu.QRCodePNG(url)
			sess.mu.Lock()
			sess.state, sess.url, sess.expiresAt, sess.png = "waiting", url, time.Now().Add(time.Duration(expiresIn)*time.Second), png
			sess.mu.Unlock()
			signal()
		},
	})
	var expired *registration.ExpiredError
	var denied *registration.AccessDeniedError
	switch {
	case errors.As(err, &expired):
		fail("expired", err)
		return
	case errors.As(err, &denied):
		fail("declined", err)
		return
	case err != nil:
		fail("failed", err)
		return
	}

	s.mu.Lock()
	next := s.fileCfg
	next.FeishuAppID = reg.AppID
	next.FeishuAppSecret = reg.AppSecret
	next.FeishuLark = reg.Lark
	s.mu.Unlock()
	if err := s.saveAndReload(next); err != nil {
		fail("failed", err)
		return
	}
	sess.mu.Lock()
	sess.state, sess.appID, sess.png = "done", reg.AppID, nil
	sess.creatorOpenID, sess.lark = reg.CreatorOpenID, reg.Lark
	sess.mu.Unlock()
}

func (s *server) feishuSetupClient() (*feishu.Client, persistedConfig, error) {
	s.mu.Lock()
	cfg := s.effCfg
	s.mu.Unlock()
	if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" {
		return nil, cfg, errors.New("Feishu app credentials are not configured")
	}
	c, err := feishu.New(feishu.Config{
		AppID:       cfg.FeishuAppID,
		AppSecret:   cfg.FeishuAppSecret,
		ChatID:      cfg.FeishuChatID,
		Lark:        cfg.FeishuLark,
		OpenBaseURL: s.opts.openBaseURL,
		Logger:      s.log,
	})
	return c, cfg, err
}

func (s *server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	c, _, err := s.feishuSetupClient()
	if err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	chats, err := c.ListChats(r.Context())
	if err != nil {
		writeAdminJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if chats == nil {
		chats = []feishu.Chat{}
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"groups": chats})
}

func (s *server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !decodeAdminJSON(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "在线客服"
	}
	c, _, err := s.feishuSetupClient()
	if err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if _, err := c.WaitReady(r.Context(), s.opts.botWait); err != nil {
		writeAdminJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	var members []string
	s.mu.Lock()
	if s.reg != nil {
		s.reg.mu.Lock()
		if s.reg.creatorOpenID != "" {
			members = append(members, s.reg.creatorOpenID)
		}
		s.reg.mu.Unlock()
	}
	s.mu.Unlock()
	chatID, err := c.CreateTopicGroup(r.Context(), name, "在线客服：每位用户一个话题，@机器人 的回复会发给用户。", members...)
	if err != nil {
		writeAdminJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Lock()
	next := s.fileCfg
	next.FeishuChatID = chatID
	s.mu.Unlock()
	if err := s.saveAndReload(next); err != nil {
		writeAdminJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save config"})
		return
	}
	out := map[string]any{"chat_id": chatID, "name": name}
	if link, err := c.ShareLink(r.Context(), chatID, "week"); err == nil {
		out["join_link"] = link
	}
	writeAdminJSON(w, http.StatusOK, out)
}

func (s *server) handleJoinLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Validity string `json:"validity"`
		ChatID   string `json:"chat_id"`
	}
	if r.ContentLength != 0 && !decodeAdminJSON(w, r, &body) {
		return
	}
	switch body.Validity {
	case "":
		body.Validity = "week"
	case "week", "year", "permanently":
	default:
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "validity must be week, year or permanently"})
		return
	}
	c, cfg, err := s.feishuSetupClient()
	if err != nil {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	chatID := strings.TrimSpace(body.ChatID)
	if chatID == "" {
		chatID = cfg.FeishuChatID
	}
	if chatID == "" {
		writeAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "chat id is required"})
		return
	}
	link, err := c.ShareLink(r.Context(), chatID, body.Validity)
	if err != nil {
		writeAdminJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]string{"url": link})
}
