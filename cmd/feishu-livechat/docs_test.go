package main

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func getBody(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(raw)
}

func TestDocsAvailableUnconfiguredAndConfigured(t *testing.T) {
	_, hs := startTestServer(t, serverOptions{})

	resp, html := getBody(t, hs.URL+"/docs")
	if resp.StatusCode != 200 {
		t.Fatalf("unconfigured /docs: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("unconfigured /docs content-type %q", ct)
	}
	if !strings.Contains(html, "当前服务连接信息") || !strings.Contains(html, "未完成") {
		t.Fatalf("unconfigured html missing status: %s", html[:min(len(html), 200)])
	}

	resp, md := getBody(t, hs.URL+"/docs.md")
	if resp.StatusCode != 200 {
		t.Fatalf("unconfigured /docs.md: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Fatalf("unconfigured /docs.md content-type %q", ct)
	}
	if !strings.Contains(md, "当前服务连接信息") || !strings.Contains(md, "未完成") {
		t.Fatalf("unconfigured markdown: %s", md[:min(len(md), 200)])
	}

	adminResp, adminHTML := getBody(t, hs.URL+"/admin/")
	if adminResp.StatusCode != 200 || !strings.Contains(adminHTML, `href="/docs"`) {
		t.Fatalf("admin ui missing /docs link")
	}
}

func TestDocsAvailableWhenConfigured(t *testing.T) {
	dir := t.TempDir()
	isolateEnv(t, dir)
	t.Setenv("FEISHU_APP_ID", "cli_docs")
	t.Setenv("FEISHU_APP_SECRET", "docs-app-secret-value")
	t.Setenv("FEISHU_CHAT_ID", "oc_docs")
	t.Setenv("LIVECHAT_JWT_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("LIVECHAT_BOT_TOKEN", "docs-bot-token-value")
	t.Setenv("LIVECHAT_WEBHOOK_URL", "https://example.invalid/hook")
	t.Setenv("LIVECHAT_WEBHOOK_SECRET", "docs-webhook-secret-value")
	t.Setenv("LIVECHAT_ADMIN_PASSWORD", "docs-admin-password-value")

	hs := startDocsServerKeepEnv(t, dir)

	resp, html := getBody(t, hs.URL+"/docs")
	if resp.StatusCode != 200 || !strings.Contains(html, "已完成") {
		t.Fatalf("configured /docs: %d %s", resp.StatusCode, html[:min(len(html), 200)])
	}
	if !strings.Contains(html, "已启用") {
		t.Fatalf("configured html missing enabled flags")
	}
	resp, md := getBody(t, hs.URL+"/docs.md")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/markdown") {
		t.Fatalf("configured /docs.md: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(md, "已完成") || !strings.Contains(md, hs.URL+"/api") {
		t.Fatalf("configured markdown missing urls: %s", md[:min(len(md), 300)])
	}
}

func startDocsServerKeepEnv(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := newServer(ctx, serverOptions{dataDir: dir, listen: stubListen, botWait: time.Second})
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
	return hs
}

func TestDocsDynamicURLs(t *testing.T) {
	s, hs := startTestServer(t, serverOptions{})

	resp, md := getBody(t, hs.URL+"/docs.md")
	if resp.StatusCode != 200 {
		t.Fatalf("http /docs.md: %d", resp.StatusCode)
	}
	if !strings.Contains(md, hs.URL+"/api") || !strings.Contains(md, "ws"+strings.TrimPrefix(hs.URL, "http")+"/api/ws") {
		t.Fatalf("plain http urls: %s", md)
	}

	tlsSrv := httptest.NewTLSServer(s)
	t.Cleanup(tlsSrv.Close)
	client := tlsSrv.Client()
	tlsResp, err := client.Get(tlsSrv.URL + "/docs.md")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(tlsResp.Body)
	tlsResp.Body.Close()
	tlsMD := string(raw)
	if tlsResp.StatusCode != 200 {
		t.Fatalf("https /docs.md: %d", tlsResp.StatusCode)
	}
	ws := "wss" + strings.TrimPrefix(tlsSrv.URL, "https") + "/api/ws"
	if !strings.Contains(tlsMD, tlsSrv.URL+"/api") || !strings.Contains(tlsMD, ws) {
		t.Fatalf("https urls: want %s and %s in %s", tlsSrv.URL, ws, tlsMD)
	}

	req := httptest.NewRequest(http.MethodGet, "http://internal/docs.md", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "support.example.com")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("forwarded /docs.md: %d", rec.Code)
	}
	fwd := rec.Body.String()
	if !strings.Contains(fwd, "https://support.example.com") || !strings.Contains(fwd, "wss://support.example.com/api/ws") {
		t.Fatalf("forwarded urls: %s", fwd)
	}

	req = httptest.NewRequest(http.MethodGet, "http://internal/docs", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "support.example.com")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	html := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(html, "https://support.example.com") || !strings.Contains(html, "wss://support.example.com/api/ws") {
		t.Fatalf("forwarded html urls: %d %s", rec.Code, html[:min(len(html), 300)])
	}
}

func TestDocsRejectMaliciousHost(t *testing.T) {
	s, _ := startTestServer(t, serverOptions{})

	payloads := []string{
		`evil.example"><script>alert(1)</script>`,
		`"><img src=x onerror=alert(1)>`,
		`support.example.com/<script>alert(1)</script>`,
		`javascript:alert(1)`,
		"evil.example\r\nX-Injected: 1",
	}
	for _, host := range payloads {
		for _, path := range []string{"/docs", "/docs.md"} {
			req := httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil)
			req.Host = host
			req.Header.Set("X-Forwarded-Host", host)
			req.Header.Set("X-Forwarded-Proto", "https")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Code != 200 {
				t.Fatalf("%s host %q: %d", path, host, rec.Code)
			}
			for _, bad := range []string{"<script>alert(1)</script>", "onerror=alert(1)", "javascript:alert(1)", `"><img`, "X-Injected"} {
				if strings.Contains(body, bad) {
					t.Errorf("%s leaked %q from host %q", path, bad, host)
				}
			}
			if strings.Contains(body, host) {
				t.Errorf("%s echoed unsanitized host %q", path, host)
			}
		}
	}
}

func TestDocsNeverLeakSecrets(t *testing.T) {
	dir := t.TempDir()
	isolateEnv(t, dir)
	secrets := map[string]string{
		"FEISHU_APP_SECRET":       "feishu-app-secret-DO-NOT-LEAK",
		"LIVECHAT_JWT_SECRET":     "jwt-secret-DO-NOT-LEAK-0123456789ab",
		"LIVECHAT_WEBHOOK_SECRET": "webhook-secret-DO-NOT-LEAK",
		"LIVECHAT_BOT_TOKEN":      "bot-token-DO-NOT-LEAK",
		"LIVECHAT_ADMIN_PASSWORD": "admin-password-DO-NOT-LEAK",
	}
	t.Setenv("FEISHU_APP_ID", "cli_secret")
	t.Setenv("FEISHU_CHAT_ID", "oc_secret")
	t.Setenv("LIVECHAT_WEBHOOK_URL", "https://example.invalid/hook")
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	hs := startDocsServerKeepEnv(t, dir)

	for _, path := range []string{"/docs", "/docs.md"} {
		_, body := getBody(t, hs.URL+path)
		for k, v := range secrets {
			if strings.Contains(body, v) {
				t.Errorf("%s leaked %s", path, k)
			}
		}
	}
}

func TestSanitizeHostAndPublicURLs(t *testing.T) {
	if got := sanitizeHost("support.example.com"); got != "support.example.com" {
		t.Fatalf("plain host: %q", got)
	}
	if got := sanitizeHost("support.example.com:8443"); got != "support.example.com:8443" {
		t.Fatalf("host port: %q", got)
	}
	if got := sanitizeHost("[::1]:8080"); got != "[::1]:8080" {
		t.Fatalf("ipv6: %q", got)
	}
	for _, bad := range []string{
		`evil.com"><script>`,
		"evil.com/path",
		"evil.com:99999",
		"evil.com:0",
		"::1",
		"",
	} {
		if got := sanitizeHost(bad); got != "" {
			t.Errorf("sanitizeHost(%q)=%q, want empty", bad, got)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "http://localhost/docs", nil)
	req.Host = "localhost:8080"
	httpBase, wsBase, host := publicBaseURLs(req)
	if httpBase != "http://localhost:8080" || wsBase != "ws://localhost:8080" || host != "localhost:8080" {
		t.Fatalf("plain: %s %s %s", httpBase, wsBase, host)
	}

	req = httptest.NewRequest(http.MethodGet, "https://localhost/docs", nil)
	req.Host = "localhost:8443"
	req.TLS = &tls.ConnectionState{}
	httpBase, wsBase, _ = publicBaseURLs(req)
	if httpBase != "https://localhost:8443" || wsBase != "wss://localhost:8443" {
		t.Fatalf("tls: %s %s", httpBase, wsBase)
	}

	req = httptest.NewRequest(http.MethodGet, "http://internal/docs", nil)
	req.Host = "internal:8080"
	req.Header.Set("X-Forwarded-Proto", "https,http")
	req.Header.Set("X-Forwarded-Host", "support.example.com, other.example")
	httpBase, wsBase, host = publicBaseURLs(req)
	if httpBase != "https://support.example.com" || wsBase != "wss://support.example.com" || host != "support.example.com" {
		t.Fatalf("forwarded: %s %s %s", httpBase, wsBase, host)
	}
}
