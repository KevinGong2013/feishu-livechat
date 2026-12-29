package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	livechat "github.com/KevinGong2013/feishu-livechat"
	"github.com/KevinGong2013/feishu-livechat/feishu"
	"github.com/KevinGong2013/feishu-livechat/localblob"
	"github.com/KevinGong2013/feishu-livechat/sqlstore"
)

const unconfiguredError = "livechat is not configured; complete setup at /admin"

type listenFunc func(ctx context.Context, c *feishu.Client, sink feishu.Sink) error

type serverOptions struct {
	dataDir     string
	log         *slog.Logger
	accountsURL string
	openBaseURL string
	listen      listenFunc
	botWait     time.Duration
	demo        bool
}

// server is the standalone HTTP process: admin UI, livechat API, Bot API.
// The livechat runtime can be swapped when configuration is saved.
type server struct {
	opts   serverOptions
	log    *slog.Logger
	store  *sqlstore.Store
	blobs  livechat.BlobStore
	auth   *adminAuth
	runCtx context.Context

	mu       sync.Mutex
	fileCfg  persistedConfig
	effCfg   persistedConfig
	runtime  *liveRuntime
	listenWG sync.WaitGroup

	handler http.Handler

	reg *registerSession
}

type liveRuntime struct {
	cfg      persistedConfig
	api      http.Handler
	bot      http.Handler
	bridge   *livechat.Bridge
	origins  string
	client   *feishu.Client
	cancel   context.CancelFunc
	listener atomic.Value // string
	lastErr  atomic.Value // string
}

func newServer(ctx context.Context, opts serverOptions) (*server, error) {
	if opts.log == nil {
		opts.log = slog.Default()
	}
	if opts.dataDir == "" {
		opts.dataDir = dataDir()
	}
	if opts.listen == nil {
		opts.listen = func(ctx context.Context, c *feishu.Client, sink feishu.Sink) error {
			return c.Listen(ctx, sink)
		}
	}
	if opts.botWait <= 0 {
		opts.botWait = time.Minute
	}

	db, dialect, err := openDB(opts.dataDir)
	if err != nil {
		return nil, err
	}
	store := sqlstore.New(db, dialect)
	if err := store.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	blobs, err := localblob.New(filepath.Join(opts.dataDir, "images"))
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	auth, err := newAdminAuth()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	fileCfg, err := loadPersistedConfig()
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	s := &server{
		opts:    opts,
		log:     opts.log,
		store:   store,
		blobs:   blobs,
		auth:    auth,
		runCtx:  ctx,
		fileCfg: fileCfg,
	}
	s.effCfg = overlayEnv(fileCfg)
	s.handler = s.routes()
	if err := s.applyRuntime(s.effCfg); err != nil {
		s.log.Error("activate livechat", "err", err)
	}
	return s, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *server) Close() {
	s.swapRuntime(nil)
	s.listenWG.Wait()
	s.cancelRegister()
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/admin", http.HandlerFunc(s.serveAdminUI))
	mux.Handle("/admin/", http.HandlerFunc(s.serveAdmin))
	mux.Handle("/api/", http.HandlerFunc(s.serveAPI))
	mux.Handle("/bot/", http.HandlerFunc(s.serveBot))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /docs", s.serveDocs)
	mux.HandleFunc("GET /docs.md", s.serveDocsMarkdown)
	if s.opts.demo {
		sub, _ := fs.Sub(demoFS, "demo")
		mux.Handle("GET /", http.FileServerFS(sub))
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/admin/", http.StatusFound)
		})
	}
	return mux
}

func (s *server) current() *liveRuntime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtime
}

func (s *server) serveAPI(w http.ResponseWriter, r *http.Request) {
	rt := s.current()
	if rt == nil || rt.api == nil {
		cors(unconfiguredHandler(), "").ServeHTTP(w, r)
		return
	}
	cors(rt.api, rt.origins).ServeHTTP(w, r)
}

func (s *server) serveBot(w http.ResponseWriter, r *http.Request) {
	rt := s.current()
	if rt == nil || rt.bot == nil {
		unconfiguredHandler().ServeHTTP(w, r)
		return
	}
	rt.bot.ServeHTTP(w, r)
}

func unconfiguredHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeAdminJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": unconfiguredError,
			"setup": "/admin",
		})
	})
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) applyRuntime(cfg persistedConfig) error {
	if err := cfg.livechatReady(); err != nil {
		s.swapRuntime(nil)
		return nil
	}

	secret := []byte(cfg.LivechatJWTSecret)
	rt := &liveRuntime{cfg: cfg}
	rt.listener.Store("connecting")
	rt.lastErr.Store("")

	client, err := feishu.New(feishu.Config{
		AppID:       cfg.FeishuAppID,
		AppSecret:   cfg.FeishuAppSecret,
		ChatID:      cfg.FeishuChatID,
		Lark:        cfg.FeishuLark,
		CardHint:    cfg.FeishuCardHint,
		OpenBaseURL: s.opts.openBaseURL,
		Logger:      s.log,
		OnState: func(state string, err error) {
			if state != "" {
				rt.listener.Store(state)
			}
			if err != nil {
				rt.lastErr.Store(err.Error())
			} else if state == "connected" {
				rt.lastErr.Store("")
			}
		},
	})
	if err != nil {
		return err
	}

	var onUser func(context.Context, livechat.UserMessageEvent)
	if cfg.LivechatWebhookURL != "" && cfg.LivechatWebhookSecret != "" {
		onUser = grokWebhook(cfg.LivechatWebhookURL, cfg.LivechatWebhookSecret, s.log)
		s.log.Info("grok webhook enabled")
	} else if cfg.LivechatWebhookURL != "" {
		s.log.Error("webhook URL is set but LIVECHAT_WEBHOOK_SECRET is missing; webhook disabled")
	}

	bridge, err := livechat.New(livechat.Config{
		Store:         s.store,
		Blobs:         s.blobs,
		Backend:       client,
		Logger:        s.log,
		OnUserMessage: onUser,
	})
	if err != nil {
		return err
	}

	signing := sha256.Sum256(append([]byte("feishu-livechat image urls\n"), secret...))
	api := bridge.Handler(livechat.HandlerOptions{
		BasePath:       "/api",
		SigningKey:     signing[:],
		Authenticate:   jwtAuthenticator(secret),
		AgentName:      s.store.AgentNames("客服 %02d"),
		AllowedOrigins: splitOrigins(cfg.LivechatAllowedOrigins),
	})
	bot := bridge.BotHandler(livechat.BotHandlerOptions{
		BasePath: "/bot",
		Token:    cfg.LivechatBotToken,
	})

	listenCtx, cancel := context.WithCancel(s.runCtx)
	rt.api = api
	rt.bot = bot
	rt.bridge = bridge
	rt.origins = cfg.LivechatAllowedOrigins
	rt.client = client
	rt.cancel = cancel

	s.swapRuntime(rt)

	s.listenWG.Add(1)
	go func() {
		defer s.listenWG.Done()
		s.keepListening(listenCtx, rt)
	}()
	return nil
}

func (s *server) keepListening(ctx context.Context, rt *liveRuntime) {
	backoff := 5 * time.Second
	for {
		rt.listener.Store("connecting")
		s.log.Info("connecting to 飞书 (long connection)")
		err := s.opts.listen(ctx, rt.client, rt.bridge)
		if ctx.Err() != nil {
			rt.listener.Store("stopped")
			return
		}
		if err == nil {
			err = errors.New("long connection closed")
		}
		rt.listener.Store("error")
		rt.lastErr.Store(err.Error())
		s.log.Error("feishu: long connection", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			rt.listener.Store("stopped")
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

func (s *server) swapRuntime(next *liveRuntime) {
	s.mu.Lock()
	old := s.runtime
	s.runtime = next
	s.mu.Unlock()
	if old != nil && old.cancel != nil {
		old.cancel()
	}
}

func (s *server) saveAndReload(file persistedConfig) error {
	if err := savePersistedConfig(file); err != nil {
		return err
	}
	s.mu.Lock()
	s.fileCfg = file
	s.effCfg = overlayEnv(file)
	eff := s.effCfg
	s.mu.Unlock()
	return s.applyRuntime(eff)
}

func (s *server) statusSnapshot() map[string]any {
	s.mu.Lock()
	cfg := s.effCfg
	rt := s.runtime
	s.mu.Unlock()

	st := map[string]any{
		"configured":      cfg.configured(),
		"feishu_app_id":   cfg.FeishuAppID,
		"feishu_chat_id":  cfg.FeishuChatID,
		"feishu_lark":     cfg.FeishuLark,
		"webhook_enabled": cfg.LivechatWebhookURL != "" && cfg.LivechatWebhookSecret != "",
		"bot_api_enabled": cfg.LivechatBotToken != "",
		"listener":        "stopped",
		"needs_bootstrap": s.auth.needsBootstrap(),
	}
	if rt != nil {
		if v, _ := rt.listener.Load().(string); v != "" {
			st["listener"] = v
		}
		if v, _ := rt.lastErr.Load().(string); v != "" {
			st["error"] = v
		}
	}
	if err := cfg.livechatReady(); err != nil {
		st["config_error"] = err.Error()
	} else if cfg.LivechatWebhookURL != "" && cfg.LivechatWebhookSecret == "" {
		st["config_error"] = "LIVECHAT_WEBHOOK_SECRET is required when a webhook URL is set"
	}
	return st
}
