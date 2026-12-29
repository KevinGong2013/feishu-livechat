package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/KevinGong2013/feishu-livechat/feishu"
)

func TestMain(m *testing.M) {
	pbkdf2Iter = 1000
	os.Exit(m.Run())
}

func isolateEnv(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("LIVECHAT_DATA_DIR", dir)
	t.Setenv("LIVECHAT_CONFIG_PATH", filepath.Join(dir, "config.json"))
	for _, k := range []string{
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_CHAT_ID", "FEISHU_LARK", "FEISHU_CARD_HINT",
		"LIVECHAT_JWT_SECRET", "LIVECHAT_ALLOWED_ORIGINS", "LIVECHAT_ADMIN_PASSWORD",
		"LIVECHAT_GROK_WEBHOOK_URL", "LIVECHAT_WEBHOOK_URL", "LIVECHAT_WEBHOOK_SECRET", "LIVECHAT_BOT_TOKEN",
		"LIVECHAT_DEMO", "DATABASE_URL",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func stubListen(ctx context.Context, _ *feishu.Client, _ feishu.Sink) error {
	<-ctx.Done()
	return ctx.Err()
}

func startTestServer(t *testing.T, opts serverOptions) (*server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	isolateEnv(t, dir)
	if opts.dataDir == "" {
		opts.dataDir = dir
	}
	if opts.listen == nil {
		opts.listen = stubListen
	}
	if opts.botWait == 0 {
		opts.botWait = time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := newServer(ctx, opts)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() {
		hs.Close()
		cancel()
		s.Close()
	})
	return s, hs
}

func jsonClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func doJSON(t *testing.T, c *http.Client, method, url string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

func bootstrapAndLogin(t *testing.T, c *http.Client, base, password string) {
	t.Helper()
	resp, body := doJSON(t, c, "POST", base+"/admin/api/bootstrap", map[string]string{"password": password})
	if resp.StatusCode != 200 {
		t.Fatalf("bootstrap: %d %v", resp.StatusCode, body)
	}
}

func TestUnconfiguredStartup(t *testing.T) {
	_, hs := startTestServer(t, serverOptions{})

	resp, err := http.Get(hs.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "飞书应用配置") {
		t.Fatalf("admin ui: %d %s", resp.StatusCode, page[:min(len(page), 80)])
	}

	for _, path := range []string{"/api/status", "/api/messages", "/api/events", "/api/ws", "/bot/sessions/x"} {
		resp, err := http.Get(hs.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", path, resp.StatusCode)
		}
		if !strings.Contains(string(raw), "not configured") {
			t.Errorf("%s: body %s", path, raw)
		}
	}

	resp, err = http.Get(hs.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz %d", resp.StatusCode)
	}
}

func TestAdminAuthBootstrapLoginLogout(t *testing.T) {
	_, hs := startTestServer(t, serverOptions{})
	c := jsonClient(t)

	resp, body := doJSON(t, c, "GET", hs.URL+"/admin/api/session", nil)
	if resp.StatusCode != 200 || body["needs_bootstrap"] != true {
		t.Fatalf("session: %d %v", resp.StatusCode, body)
	}

	resp, _ = doJSON(t, c, "GET", hs.URL+"/admin/api/config", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated config: %d", resp.StatusCode)
	}

	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/bootstrap", map[string]string{"password": "short"})
	if resp.StatusCode != 400 {
		t.Fatalf("short password: %d %v", resp.StatusCode, body)
	}

	bootstrapAndLogin(t, c, hs.URL, "correct-horse")

	resp, body = doJSON(t, c, "GET", hs.URL+"/admin/api/config", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("authed config: %d %v", resp.StatusCode, body)
	}

	resp, _ = doJSON(t, c, "POST", hs.URL+"/admin/api/logout", map[string]any{})
	if resp.StatusCode != 200 {
		t.Fatalf("logout %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, c, "GET", hs.URL+"/admin/api/status", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}

	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/login", map[string]string{"password": "wrong-password"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login: %d %v", resp.StatusCode, body)
	}
	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/login", map[string]string{"password": "correct-horse"})
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d %v", resp.StatusCode, body)
	}
	resp, _ = doJSON(t, c, "GET", hs.URL+"/admin/api/status", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status after login: %d", resp.StatusCode)
	}

	info, err := os.Stat(adminPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("admin.json mode %v", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(adminPath())
	if strings.Contains(string(raw), "correct-horse") {
		t.Fatal("password stored in plaintext")
	}
}

func TestAdminEnvPassword(t *testing.T) {
	dir := t.TempDir()
	isolateEnv(t, dir)
	t.Setenv("LIVECHAT_ADMIN_PASSWORD", "env-secret-password")
	ctx, cancel := context.WithCancel(context.Background())
	s, err := newServer(ctx, serverOptions{dataDir: dir, listen: stubListen})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); cancel(); s.Close() })

	c := jsonClient(t)
	resp, body := doJSON(t, c, "GET", hs.URL+"/admin/api/session", nil)
	if body["needs_bootstrap"] != false || body["env_password"] != true {
		t.Fatalf("session %v", body)
	}
	resp, _ = doJSON(t, c, "POST", hs.URL+"/admin/api/bootstrap", map[string]string{"password": "should-not-work"})
	if resp.StatusCode == 200 {
		t.Fatal("bootstrap must be rejected when env password is set")
	}
	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/login", map[string]string{"password": "nope"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid env password: %d %v", resp.StatusCode, body)
	}
	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/login", map[string]string{"password": "env-secret-password"})
	if resp.StatusCode != 200 {
		t.Fatalf("env login: %d %v", resp.StatusCode, body)
	}
}

func TestConfigPersistMaskAndPartialUpdate(t *testing.T) {
	s, hs := startTestServer(t, serverOptions{})
	c := jsonClient(t)
	bootstrapAndLogin(t, c, hs.URL, "correct-horse")

	secret := "0123456789abcdef0123456789abcdef"
	resp, body := doJSON(t, c, "PUT", hs.URL+"/admin/api/config", map[string]any{
		"feishu_app_id":           "cli_old",
		"feishu_app_secret":       "app-secret-value",
		"feishu_chat_id":          "oc_old",
		"livechat_jwt_secret":     secret,
		"livechat_bot_token":      "bot-token-value",
		"livechat_webhook_url":    "https://example.invalid/hook",
		"livechat_webhook_secret": "hook-secret",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("put: %d %v", resp.StatusCode, body)
	}
	if body["has_feishu_app_secret"] != true || body["feishu_app_secret"] != nil {
		t.Fatalf("secret leaked or missing mask: %v", body)
	}
	if body["has_livechat_jwt_secret"] != true || body["livechat_jwt_secret"] != nil {
		t.Fatalf("jwt mask: %v", body)
	}

	info, err := os.Stat(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("config.json mode %v, want 0600", info.Mode().Perm())
	}

	resp, body = doJSON(t, c, "PUT", hs.URL+"/admin/api/config", map[string]any{
		"feishu_app_id":       "cli_new",
		"feishu_app_secret":   "",
		"livechat_jwt_secret": "",
		"livechat_bot_token":  "",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("partial put: %d %v", resp.StatusCode, body)
	}
	s.mu.Lock()
	got := s.fileCfg
	s.mu.Unlock()
	if got.FeishuAppID != "cli_new" || got.FeishuAppSecret != "app-secret-value" || got.LivechatJWTSecret != secret || got.LivechatBotToken != "bot-token-value" {
		t.Fatalf("partial update lost secrets: %+v", got)
	}

	resp, body = doJSON(t, c, "GET", hs.URL+"/admin/api/config", nil)
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "app-secret-value") || strings.Contains(string(raw), secret) || strings.Contains(string(raw), "bot-token-value") {
		t.Fatalf("GET leaked secrets: %s", raw)
	}
}

func signUser(t *testing.T, secret, sub string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, userClaims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: sub, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
		Name:             "测试",
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestLiveReloadActivatesAndSwaps(t *testing.T) {
	var listens atomic.Int32
	listen := func(ctx context.Context, _ *feishu.Client, _ feishu.Sink) error {
		listens.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	s, hs := startTestServer(t, serverOptions{listen: listen})
	c := jsonClient(t)
	bootstrapAndLogin(t, c, hs.URL, "correct-horse")

	secret1 := "0123456789abcdef0123456789abcdef"
	resp, body := doJSON(t, c, "PUT", hs.URL+"/admin/api/config", map[string]any{
		"feishu_app_id":       "cli_1",
		"feishu_app_secret":   "sec_1",
		"feishu_chat_id":      "oc_1",
		"livechat_jwt_secret": secret1,
		"livechat_bot_token":  "bot-1",
	})
	if resp.StatusCode != 200 || body["configured"] != true {
		t.Fatalf("activate: %d %v", resp.StatusCode, body)
	}

	deadline := time.Now().Add(2 * time.Second)
	for listens.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if listens.Load() < 1 {
		t.Fatal("listener did not start")
	}

	req, _ := http.NewRequest("GET", hs.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+signUser(t, secret1, "u1"))
	apiResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(apiResp.Body)
	apiResp.Body.Close()
	if apiResp.StatusCode != 200 || !strings.Contains(string(raw), `"available":true`) {
		t.Fatalf("api status: %d %s", apiResp.StatusCode, raw)
	}

	botReq, _ := http.NewRequest("GET", hs.URL+"/bot/sessions/nobody", nil)
	botReq.Header.Set("Authorization", "Bearer bot-1")
	botResp, err := http.DefaultClient.Do(botReq)
	if err != nil {
		t.Fatal(err)
	}
	botResp.Body.Close()
	if botResp.StatusCode == http.StatusServiceUnavailable || botResp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("bot api status %d", botResp.StatusCode)
	}

	secret2 := "abcdef0123456789abcdef0123456789"
	resp, body = doJSON(t, c, "PUT", hs.URL+"/admin/api/config", map[string]any{
		"livechat_jwt_secret": secret2,
		"livechat_bot_token":  "bot-2",
		"feishu_chat_id":      "oc_2",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("swap: %d %v", resp.StatusCode, body)
	}

	req, _ = http.NewRequest("GET", hs.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+signUser(t, secret1, "u1"))
	apiResp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old jwt still accepted: %d", apiResp.StatusCode)
	}

	req, _ = http.NewRequest("GET", hs.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+signUser(t, secret2, "u1"))
	apiResp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != 200 {
		t.Fatalf("new jwt rejected: %d", apiResp.StatusCode)
	}

	deadline = time.Now().Add(2 * time.Second)
	for listens.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if listens.Load() < 2 {
		t.Fatalf("listener was not restarted, count=%d", listens.Load())
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("GET", hs.URL+"/api/status", nil)
			req.Header.Set("Authorization", "Bearer "+signUser(t, secret2, "u1"))
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	resp, _ = doJSON(t, c, "PUT", hs.URL+"/admin/api/config", map[string]any{"feishu_chat_id": "oc_3"})
	if resp.StatusCode != 200 {
		t.Fatalf("concurrent reload: %d", resp.StatusCode)
	}
	wg.Wait()

	s.Close()
}

func TestEnvConfiguredBackwardCompatible(t *testing.T) {
	dir := t.TempDir()
	isolateEnv(t, dir)
	secret := "0123456789abcdef0123456789abcdef"
	t.Setenv("FEISHU_APP_ID", "cli_env")
	t.Setenv("FEISHU_APP_SECRET", "sec_env")
	t.Setenv("FEISHU_CHAT_ID", "oc_env")
	t.Setenv("LIVECHAT_JWT_SECRET", secret)
	t.Setenv("LIVECHAT_BOT_TOKEN", "bot-env")

	ctx, cancel := context.WithCancel(context.Background())
	s, err := newServer(ctx, serverOptions{dataDir: dir, listen: stubListen})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); cancel(); s.Close() })

	req, _ := http.NewRequest("GET", hs.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+signUser(t, secret, "u1"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"available":true`) {
		t.Fatalf("env-configured status: %d %s", resp.StatusCode, raw)
	}
}

func fakeAdminFeishu(t *testing.T) (accounts, open *httptest.Server) {
	t.Helper()
	var polls atomic.Int32
	accounts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("action") {
		case "begin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-1",
				"verification_uri_complete": "https://accounts.example/verify?user_code=ABCD",
				"interval":                  1,
				"expire_in":                 600,
			})
		case "poll":
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "cli_new",
				"client_secret": "secret_new",
				"user_info":     map[string]any{"open_id": "ou_admin", "tenant_brand": "feishu"},
			})
		}
	}))
	t.Cleanup(accounts.Close)

	open = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/v3/tenant_access_token/internal"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-1","expire":7200}`)
		case r.URL.Path == "/open-apis/bot/v3/info":
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","bot":{"open_id":"ou_bot","app_name":"在线客服"}}`)
		case r.URL.Path == "/open-apis/im/v1/chats" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"ou_admin"`) {
				t.Errorf("creator not added to group: %s", b)
			}
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"chat_id":"oc_new"}}`)
		case r.URL.Path == "/open-apis/im/v1/chats" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"items":[{"chat_id":"oc_exist","name":"已有群"}],"has_more":false}}`)
		case strings.HasSuffix(r.URL.Path, "/link"):
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"share_link":"https://applink.example/join"}}`)
		default:
			t.Errorf("unexpected Open API call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(open.Close)
	return accounts, open
}

func TestQRRegisterAndGroupSetup(t *testing.T) {
	accounts, open := fakeAdminFeishu(t)
	_, hs := startTestServer(t, serverOptions{accountsURL: accounts.URL, openBaseURL: open.URL})
	c := jsonClient(t)
	bootstrapAndLogin(t, c, hs.URL, "correct-horse")

	resp, body := doJSON(t, c, "POST", hs.URL+"/admin/api/feishu/register", map[string]string{"app_name": "在线客服"})
	if resp.StatusCode != 200 || body["state"] != "waiting" || body["url"] == "" {
		t.Fatalf("start register: %d %v", resp.StatusCode, body)
	}

	qr, err := c.Get(hs.URL + "/admin/api/feishu/register/qr.png")
	if err != nil {
		t.Fatal(err)
	}
	png, _ := io.ReadAll(qr.Body)
	qr.Body.Close()
	if qr.StatusCode != 200 || len(png) < 8 || string(png[:8]) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("qr png: %d len=%d", qr.StatusCode, len(png))
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		_, st := doJSON(t, c, "GET", hs.URL+"/admin/api/feishu/register", nil)
		if st["state"] == "done" {
			if st["app_id"] != "cli_new" {
				t.Fatalf("register status: %v", st)
			}
			if _, ok := st["app_secret"]; ok {
				t.Fatal("register status leaked app secret")
			}
			goto registered
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("registration did not complete")
registered:

	_, cfg := doJSON(t, c, "GET", hs.URL+"/admin/api/config", nil)
	if cfg["feishu_app_id"] != "cli_new" || cfg["has_feishu_app_secret"] != true {
		t.Fatalf("config after register: %v", cfg)
	}

	resp, body = doJSON(t, c, "GET", hs.URL+"/admin/api/feishu/groups", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("list groups: %d %v", resp.StatusCode, body)
	}

	resp, body = doJSON(t, c, "POST", hs.URL+"/admin/api/feishu/groups", map[string]string{"name": "客服群"})
	if resp.StatusCode != 200 || body["chat_id"] != "oc_new" {
		t.Fatalf("create group: %d %v", resp.StatusCode, body)
	}
	if body["join_link"] != "https://applink.example/join" {
		t.Fatalf("join link: %v", body)
	}
}

func TestConfigFileHelpers(t *testing.T) {
	dir := t.TempDir()
	isolateEnv(t, dir)
	in := persistedConfig{FeishuAppID: "cli", FeishuAppSecret: "s", LivechatJWTSecret: "0123456789abcdef0123456789abcdef"}
	if err := savePersistedConfig(in); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
	got, err := loadPersistedConfig()
	if err != nil || got.FeishuAppSecret != "s" {
		t.Fatalf("load: %+v %v", got, err)
	}
	masked := maskConfig(got)
	if !masked.HasFeishuAppSecret || masked.FeishuAppID != "cli" {
		t.Fatalf("mask: %+v", masked)
	}
}
