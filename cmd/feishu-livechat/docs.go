package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"strings"
	"unicode"
)

//go:embed docsui/index.html
var docsHTML string

var docsTmpl = template.Must(template.New("docs").Parse(docsHTML))

// docsView is the non-secret, request-specific data rendered on /docs and
// /docs.md. Secret values never belong on this struct.
type docsView struct {
	HTTPBase     string
	WSBase       string
	Host         string
	Domain       string
	APIBase      string
	WSURL        string
	SSEURL       string
	HealthURL    string
	DocsURL      string
	DocsMDURL    string
	AdminURL     string
	Configured   bool
	FeishuReady  bool
	JWTReady     bool
	BotEnabled   bool
	WebhookOn    bool
	AllowedCORS  string
	StatusLabel  string
	FeishuLabel  string
	JWTLabel     string
	BotLabel     string
	WebhookLabel string
}

func (s *server) serveDocs(w http.ResponseWriter, r *http.Request) {
	view := s.docsView(r)
	var buf bytes.Buffer
	if err := docsTmpl.Execute(&buf, view); err != nil {
		http.Error(w, "docs unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *server) serveDocsMarkdown(w http.ResponseWriter, r *http.Request) {
	view := s.docsView(r)
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(renderDocsMarkdown(view)))
}

func (s *server) docsView(r *http.Request) docsView {
	httpBase, wsBase, host := publicBaseURLs(r)
	s.mu.Lock()
	cfg := s.effCfg
	s.mu.Unlock()

	feishuReady := cfg.FeishuAppID != "" && cfg.FeishuAppSecret != "" && cfg.FeishuChatID != ""
	jwtReady := len(cfg.LivechatJWTSecret) >= 32
	botOn := cfg.LivechatBotToken != ""
	hookOn := cfg.LivechatWebhookURL != "" && cfg.LivechatWebhookSecret != ""
	configured := cfg.configured()

	return docsView{
		HTTPBase:     httpBase,
		WSBase:       wsBase,
		Host:         host,
		Domain:       hostNameOnly(host),
		APIBase:      httpBase + "/api",
		WSURL:        wsBase + "/api/ws",
		SSEURL:       httpBase + "/api/events",
		HealthURL:    httpBase + "/healthz",
		DocsURL:      httpBase + "/docs",
		DocsMDURL:    httpBase + "/docs.md",
		AdminURL:     httpBase + "/admin",
		Configured:   configured,
		FeishuReady:  feishuReady,
		JWTReady:     jwtReady,
		BotEnabled:   botOn,
		WebhookOn:    hookOn,
		AllowedCORS:  strings.TrimSpace(cfg.LivechatAllowedOrigins),
		StatusLabel:  yn(configured, "已完成", "未完成"),
		FeishuLabel:  yn(feishuReady, "已配置", "未配置"),
		JWTLabel:     yn(jwtReady, "已配置", "未配置"),
		BotLabel:     yn(botOn, "已启用", "未启用"),
		WebhookLabel: yn(hookOn, "已启用", "未启用"),
	}
}

func yn(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// publicBaseURLs derives the HTTP and WebSocket origins for this request.
// X-Forwarded-Proto / X-Forwarded-Host are honored when they are safe;
// otherwise the request TLS state and Host are used. Invalid hosts fall
// back to localhost so a crafted Host header cannot inject markup.
func publicBaseURLs(r *http.Request) (httpBase, wsBase, host string) {
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	if p := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); p != "" {
		switch strings.ToLower(p) {
		case "https":
			proto = "https"
		case "http":
			proto = "http"
		}
	}

	host = sanitizeHost(r.Host)
	if fwd := sanitizeHost(firstHeaderValue(r.Header.Get("X-Forwarded-Host"))); fwd != "" {
		host = fwd
	}
	if host == "" {
		host = "localhost"
	}

	httpBase = proto + "://" + host
	wsProto := "ws"
	if proto == "https" {
		wsProto = "wss"
	}
	wsBase = wsProto + "://" + host
	return httpBase, wsBase, host
}

func firstHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// sanitizeHost accepts a Host / X-Forwarded-Host value only when it is a
// plain hostname, IPv4, or bracketed IPv6, with an optional port. Anything
// else (markup, quotes, userinfo, paths) is rejected.
func sanitizeHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" || len(host) > 253+1+5 {
		return ""
	}
	for _, r := range host {
		if r > unicode.MaxASCII || unicode.IsSpace(r) {
			return ""
		}
		switch r {
		case '/', '\\', '?', '#', '@', '<', '>', '"', '\'', '`', '%', '{', '}', '|', '^', ';', ',', '\n', '\r', '\t':
			return ""
		}
	}

	name, port, err := net.SplitHostPort(host)
	hadPort := err == nil
	if !hadPort {
		name, port = host, ""
	}
	if port != "" && !validPort(port) {
		return ""
	}

	if ip := parseHostIP(name); ip != nil {
		if ip.To4() == nil && !strings.HasPrefix(host, "[") {
			return ""
		}
		if hadPort {
			return net.JoinHostPort(ip.String(), port)
		}
		if ip.To4() == nil {
			return "[" + ip.String() + "]"
		}
		return ip.String()
	}
	if !validHostName(name) {
		return ""
	}
	if hadPort {
		return net.JoinHostPort(name, port)
	}
	return name
}

func parseHostIP(name string) net.IP {
	if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
		return net.ParseIP(name[1 : len(name)-1])
	}
	return net.ParseIP(name)
}

func validPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	n := 0
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

func validHostName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	if ip := net.ParseIP(name); ip != nil {
		return true
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if !validDNSLabel(label) {
			return false
		}
	}
	return true
}

func validDNSLabel(label string) bool {
	if label == "" || len(label) > 63 {
		return false
	}
	for i, c := range label {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' && i > 0 && i < len(label)-1:
		default:
			return false
		}
	}
	return true
}

func hostNameOnly(host string) string {
	if host == "" {
		return ""
	}
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	return name
}

func renderDocsMarkdown(v docsView) string {
	var b strings.Builder
	p := func(format string, args ...any) {
		fmt.Fprintf(&b, format, args...)
	}

	p("# feishu-livechat 对接文档\n\n")
	p("本文档由当前运行中的服务即时生成，连接地址对应当前访问入口。原始 Markdown：[%s](%s)。管理后台：[%s](%s)。\n\n", v.DocsMDURL, v.DocsMDURL, v.AdminURL, v.AdminURL)
	p("本页**不会**展示 `LIVECHAT_JWT_SECRET`、`FEISHU_APP_SECRET`、`LIVECHAT_WEBHOOK_SECRET`、`LIVECHAT_BOT_TOKEN` 或管理员密码。密钥只保存在服务器上，由业务后端和 Bot 自行读取。\n\n")

	p("## 1. 当前服务连接信息\n\n")
	p("| 项目 | 值 |\n|---|---|\n")
	p("| HTTP Base URL | `%s` |\n", v.HTTPBase)
	p("| API 前缀 | `%s` |\n", v.APIBase)
	p("| WebSocket URL | `%s` |\n", v.WSURL)
	p("| SSE URL | `%s` |\n", v.SSEURL)
	p("| 健康检查 | `%s` |\n", v.HealthURL)
	p("| 飞书 / JWT 配置 | %s |\n", v.StatusLabel)
	p("| 飞书应用与话题群 | %s |\n", v.FeishuLabel)
	p("| JWT 密钥 | %s |\n", v.JWTLabel)
	p("| Bot API | %s |\n", v.BotLabel)
	p("| Webhook | %s |\n", v.WebhookLabel)
	if v.AllowedCORS != "" {
		p("| 允许的跨域来源 | `%s` |\n", v.AllowedCORS)
	}
	p("\n")
	if !v.Configured {
		p("当前尚未完成飞书 / JWT 配置。请先打开 [%s](%s) 完成初始化；完成前 `/api/*` 与 `/bot/*` 返回 503。`/docs`、`/healthz` 与 `/admin` 始终可用。\n\n", v.AdminURL, v.AdminURL)
	} else {
		p("服务已完成基础配置。用户接口需要业务后端签发的 JWT；Bot API 需要 `LIVECHAT_BOT_TOKEN`。\n\n")
	}

	p("## 2. 微信小程序后台域名白名单\n\n")
	p("登录 [微信公众平台](https://mp.weixin.qq.com/) → **开发管理 → 开发设置 → 服务器域名**，按当前部署填入：\n\n")
	p("| 类型 | 合法域名 |\n|---|---|\n")
	p("| request 合法域名 | `%s` |\n", v.HTTPBase)
	p("| uploadFile 合法域名 | `%s` |\n", v.HTTPBase)
	p("| downloadFile 合法域名 | `%s` |\n", v.HTTPBase)
	p("| socket 合法域名 | `%s` |\n", v.WSBase)
	p("\n")
	p("说明：\n\n")
	p("- 正式版小程序要求 HTTPS / WSS，且域名需完成备案。开发者工具可勾选「不校验合法域名」。\n")
	p("- 白名单只填域名（可带端口），不要带路径。当前主机名：`%s`。\n", v.Domain)
	p("- 图片下载走 `%s/api/files/...` 签名链接，因此 **downloadFile** 也必须配置同一域名。\n", v.HTTPBase)
	p("- 若聊天页是网站而不是小程序，把站点 Origin 写入 `LIVECHAT_ALLOWED_ORIGINS`。\n\n")

	p("### 反向代理（Nginx / Caddy）\n\n")
	p("WebSocket 需要转发升级头；SSE 需要关闭缓冲。\n\n")
	p("Nginx 示例：\n\n")
	p("```nginx\n")
	p("location / {\n")
	p("    proxy_pass http://127.0.0.1:8080;\n")
	p("    proxy_http_version 1.1;\n")
	p("    proxy_set_header Host $host;\n")
	p("    proxy_set_header X-Forwarded-Host $host;\n")
	p("    proxy_set_header X-Forwarded-Proto $scheme;\n")
	p("    proxy_set_header Upgrade $http_upgrade;\n")
	p("    proxy_set_header Connection $connection_upgrade;\n")
	p("    proxy_buffering off;\n")
	p("    proxy_cache off;\n")
	p("    proxy_read_timeout 3600s;\n")
	p("}\n")
	p("```\n\n")
	p("`map $http_upgrade $connection_upgrade { default upgrade; '' close; }` 需写在 `http` 段。\n\n")
	p("Caddy 示例：\n\n")
	p("```caddy\n")
	p("%s {\n", v.Domain)
	p("    reverse_proxy 127.0.0.1:8080 {\n")
	p("        flush_interval -1\n")
	p("    }\n")
	p("}\n")
	p("```\n\n")
	p("Caddy 会自动处理 WebSocket 升级。`flush_interval -1` 用于立刻下发 SSE。请同时设置 `X-Forwarded-Proto` / `X-Forwarded-Host`（Caddy 默认会带），这样本页生成的地址才是公网 HTTPS / WSS。\n\n")

	p("## 3. 业务服务端适配（JWT 签发）\n\n")
	p("网站或小程序后端使用 **HS256** 和服务器上的 `LIVECHAT_JWT_SECRET` 签发用户 token，交给前端，放在 `Authorization: Bearer <token>`。`GET /api/ws` 与 `GET /api/events` 在无法自定义请求头时也接受 `?token=`。\n\n")
	p("Claims：\n\n")
	p("| Claim | 必填 | 说明 |\n|---|---|---|\n")
	p("| `sub` | 是 | 用户稳定 ID |\n")
	p("| `exp` | 是 | 过期时间（Unix 秒） |\n")
	p("| `name` | 否 | 显示名，写入开话题卡片 |\n")
	p("| `fields` | 否 | `[{label, value}]`，卡片上的资料行 |\n")
	p("| `links` | 否 | `[{text, url}]`，卡片上的按钮 |\n\n")
	p("用户卡片**只在开话题时生成一次**，之后不会更新。卡片上放不变的信息（ID、邮箱、注册时间）；会变的数据用 `links` 链到业务后台。\n\n")

	p("Go：\n\n")
	p("```go\n")
	p("token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{\n")
	p("    \"sub\":  user.ID,\n")
	p("    \"exp\":  time.Now().Add(12 * time.Hour).Unix(),\n")
	p("    \"name\": user.Name,\n")
	p("    \"fields\": []map[string]string{{\"label\": \"邮箱\", \"value\": user.Email}},\n")
	p("    \"links\":  []map[string]string{{\"text\": \"打开后台\", \"url\": adminURL}},\n")
	p("})\n")
	p("signed, err := token.SignedString([]byte(os.Getenv(\"LIVECHAT_JWT_SECRET\")))\n")
	p("```\n\n")

	p("Node.js（jsonwebtoken）：\n\n")
	p("```js\n")
	p("const token = jwt.sign({\n")
	p("  sub: user.id,\n")
	p("  name: user.name,\n")
	p("  fields: [{ label: \"邮箱\", value: user.email }],\n")
	p("  links: [{ text: \"打开后台\", url: `https://admin.example.com/users/${user.id}` }],\n")
	p("}, process.env.LIVECHAT_JWT_SECRET, { algorithm: \"HS256\", expiresIn: \"12h\" });\n")
	p("```\n\n")

	p("Python（PyJWT）：\n\n")
	p("```python\n")
	p("token = jwt.encode({\n")
	p("    \"sub\": user.id,\n")
	p("    \"name\": user.name,\n")
	p("    \"fields\": [{\"label\": \"邮箱\", \"value\": user.email}],\n")
	p("    \"exp\": int(time.time()) + 12 * 3600,\n")
	p("}, SECRET, algorithm=\"HS256\")  # SECRET = LIVECHAT_JWT_SECRET\n")
	p("```\n\n")

	p("## 4. 微信小程序完整对接指南\n\n")
	p("下列地址已填入当前服务。所有用户接口都需要 JWT。未完成配置时接口返回 503。\n\n")

	p("### GET /api/status\n\n")
	p("检查服务是否可用。`available=false` 时隐藏聊天入口。\n\n")
	p("```js\n")
	p("wx.request({\n")
	p("  url: \"%s/status\",\n", v.APIBase)
	p("  header: { Authorization: \"Bearer \" + token },\n")
	p("  success(res) { console.log(res.data.available); },\n")
	p("});\n")
	p("```\n\n")

	p("### GET /api/messages\n\n")
	p("拉取历史，升序返回 `{\"messages\": [...], \"has_more\": bool}`。不带参数时返回最新一页。`before=<id>` 取更早的消息，`after=<id>` 取更新的消息（断线补齐）。\n\n")
	p("```js\n")
	p("wx.request({\n")
	p("  url: \"%s/messages\",\n", v.APIBase)
	p("  header: { Authorization: \"Bearer \" + token },\n")
	p("  success(res) { (res.data.messages || []).forEach(upsert); },\n")
	p("});\n")
	p("// 加载更早：url: \"%s/messages?before=\" + oldestId\n", v.APIBase)
	p("// 断线补齐：url: \"%s/messages?after=\" + newestId\n", v.APIBase)
	p("```\n\n")

	p("### POST /api/messages\n\n")
	p("发送文字。正文 `{\"text\"}`，最多 4000 字。每个用户每分钟最多 20 条，超出返回 429。\n\n")
	p("```js\n")
	p("wx.request({\n")
	p("  url: \"%s/messages\",\n", v.APIBase)
	p("  method: \"POST\",\n")
	p("  header: { Authorization: \"Bearer \" + token, \"Content-Type\": \"application/json\" },\n")
	p("  data: { text: \"你好\" },\n")
	p("});\n")
	p("```\n\n")

	p("### POST /api/images\n\n")
	p("使用 `wx.uploadFile`，multipart 字段名为 `file`。支持 PNG / JPEG / GIF / WebP，最大 10MB。返回消息里的图片 `url` 是相对路径签名链接，展示时拼成 `%s` + url。\n\n", v.HTTPBase)
	p("```js\n")
	p("wx.uploadFile({\n")
	p("  url: \"%s/images\",\n", v.APIBase)
	p("  filePath: tempFilePath,\n")
	p("  name: \"file\",\n")
	p("  header: { Authorization: \"Bearer \" + token },\n")
	p("  success(res) {\n")
	p("    const msg = JSON.parse(res.data);\n")
	p("    const imageURL = \"%s\" + msg.blocks.find(b => b.type === \"image\").url;\n", v.HTTPBase)
	p("  },\n")
	p("});\n")
	p("```\n\n")

	p("### POST /api/read 与 GET /api/unread\n\n")
	p("`POST /api/read` 正文 `{\"message_id\"}`，成功返回 204。`GET /api/unread` 返回 `{\"count\": n}`，用于未读红点。\n\n")
	p("```js\n")
	p("wx.request({\n")
	p("  url: \"%s/unread\",\n", v.APIBase)
	p("  header: { Authorization: \"Bearer \" + token },\n")
	p("  success(res) { console.log(res.data.count); },\n")
	p("});\n")
	p("wx.request({\n")
	p("  url: \"%s/read\",\n", v.APIBase)
	p("  method: \"POST\",\n")
	p("  header: { Authorization: \"Bearer \" + token, \"Content-Type\": \"application/json\" },\n")
	p("  data: { message_id: lastId },\n")
	p("});\n")
	p("```\n\n")

	p("### GET /api/ws\n\n")
	p("`wx.connectSocket` 可用 Header `Authorization: Bearer <token>`，或把 token 放在查询参数 `?token=`。握手成功后服务端立刻发一帧 `ready`，之后每条新消息或状态变化发一帧 `message`。客户端按 `id` 合并/去重；同一条消息会先以 `sending` 出现，再以 `sent` 或 `failed` 出现。撤回时再推一次，`recalled: true` 且不再带 `blocks`。服务端约每 25 秒 ping 一次，读超时 60 秒；小程序运行时会自动回复 pong。断线重连后用 `GET /api/messages?after=<最新id>` 补齐。\n\n")
	p("帧格式：\n\n")
	p("```json\n")
	p("{\"type\":\"ready\",\"data\":{}}\n")
	p("{\"type\":\"message\",\"data\":{\"id\":\"0192…\",\"sender\":\"agent\",\"status\":\"sent\",\"blocks\":[{\"type\":\"text\",\"text\":\"…\"}],\"created_at\":1760000000000}}\n")
	p("```\n\n")
	p("```js\n")
	p("wx.connectSocket({\n")
	p("  url: \"%s\",\n", v.WSURL)
	p("  header: { Authorization: \"Bearer \" + token },\n")
	p("  // 若运行环境不便带头：url: \"%s?token=\" + encodeURIComponent(token)\n", v.WSURL)
	p("});\n")
	p("wx.onSocketMessage((res) => {\n")
	p("  const frame = JSON.parse(res.data);\n")
	p("  if (frame.type === \"message\") upsert(frame.data); // recalled: true 时标记撤回\n")
	p("});\n")
	p("wx.onSocketClose(() => {\n")
	p("  // 重连后：GET %s/messages?after=<最新id>\n", v.APIBase)
	p("});\n")
	p("```\n\n")

	p("消息对象：\n\n")
	p("```json\n")
	p("{\"id\":\"0192…\",\"sender\":\"user|agent\",\"status\":\"sending|sent|failed\",\"recalled\":false,\"agent\":\"客服 03\",\n")
	p(" \"blocks\":[{\"type\":\"text\",\"text\":\"…\"},{\"type\":\"image\",\"url\":\"/api/files/…\",\"width\":800,\"height\":600}],\n")
	p(" \"created_at\":1760000000000}\n")
	p("```\n\n")

	p("## 5. Grok Bot / 服务端自动回复对接\n\n")
	p("用户消息成功发到飞书话题后，若该会话未暂停 AI（`ai_paused=false`）且已配置 Webhook，服务会异步 POST 一条 JSON 事件。回调失败不影响用户发送。当前 Webhook：%s。当前 Bot API：%s。\n\n", v.WebhookLabel, v.BotLabel)

	p("### Webhook 事件与验签\n\n")
	p("请求头：\n\n")
	p("```\n")
	p("Content-Type: application/json\n")
	p("X-Livechat-Signature: sha256=<hex(HMAC-SHA256(secret, raw body))>\n")
	p("```\n\n")
	p("事件体示例：\n\n")
	p("```json\n")
	p("{\"event\":\"user.message\",\"conversation_id\":\"0192…\",\"user_id\":\"u1\",\"user_name\":\"张三\",\"ai_paused\":false,\"online\":true,\n")
	p(" \"message\":{\"id\":\"0192…\",\"sender\":\"user\",\"status\":\"sent\",\"blocks\":[{\"type\":\"text\",\"text\":\"你好\"}],\"created_at\":1760000000000}}\n")
	p("```\n\n")
	p("Node.js 验签：\n\n")
	p("```js\n")
	p("const crypto = require(\"crypto\");\n")
	p("function verify(rawBody, header, secret) {\n")
	p("  const expect = \"sha256=\" + crypto.createHmac(\"sha256\", secret).update(rawBody).digest(\"hex\");\n")
	p("  const a = Buffer.from(expect);\n")
	p("  const b = Buffer.from(header || \"\");\n")
	p("  return a.length === b.length && crypto.timingSafeEqual(a, b);\n")
	p("}\n")
	p("```\n\n")
	p("密钥是服务器上的 `LIVECHAT_WEBHOOK_SECRET`，本页不展示。\n\n")

	p("### Bot API\n\n")
	p("使用 `Authorization: Bearer <LIVECHAT_BOT_TOKEN>`，路径前缀 `/bot`，不走用户 JWT。未设置 Bot Token 时一律 401。\n\n")
	p("| 接口 | 说明 |\n|---|---|\n")
	p("| `GET %s/bot/sessions/{id}` | 会话元数据（含 `ai_paused`）和最近消息。`{id}` 可以是 conversation id 或 user id |\n", v.HTTPBase)
	p("| `POST %s/bot/sessions/{id}/replies` | 正文 `{\"text\"}`。写入 AI 回复并推给用户，同时在飞书话题发「AI 自动回复」卡片 |\n\n", v.HTTPBase)
	p("`POST …/replies` 在会话不存在时返回 404；在 `ai_paused=true` 时返回 **409** `{\"error\":\"ai paused\"}`，不会落库也不会发卡片。客服在话题里 @机器人 回复用户后，该会话会自动暂停 AI。\n\n")
	p("```js\n")
	p("await fetch(\"%s/bot/sessions/\" + conversationId, {\n", v.HTTPBase)
	p("  headers: { Authorization: \"Bearer \" + process.env.LIVECHAT_BOT_TOKEN },\n")
	p("});\n")
	p("const res = await fetch(\"%s/bot/sessions/\" + conversationId + \"/replies\", {\n", v.HTTPBase)
	p("  method: \"POST\",\n")
	p("  headers: { Authorization: \"Bearer \" + process.env.LIVECHAT_BOT_TOKEN, \"Content-Type\": \"application/json\" },\n")
	p("  body: JSON.stringify({ text: \"您好，我是助手\" }),\n")
	p("});\n")
	p("if (res.status === 409) {\n")
	p("  const body = await res.json();\n")
	p("  if (body.error === \"ai paused\") return; // 人工已接手，停止自动回复\n")
	p("}\n")
	p("```\n\n")

	p("### 飞书长连接 `card.action.trigger`\n\n")
	p("AI 自动回复卡片上有「撤回」和「暂停本会话 AI / 恢复本会话 AI」按钮。这些点击通过飞书**长连接**以 `card.action.trigger` 回调送达本服务，不经过公网 HTTP 回调地址。已创建过的飞书应用需要在开发者后台「事件与回调」中：\n\n")
	p("1. 事件订阅方式选择**使用长连接接收事件**；\n")
	p("2. 在**回调配置**里同样使用长连接，并添加 `card.action.trigger`；\n")
	p("3. 确认已订阅 `im.message.receive_v1` 与 `im.message.recalled_v1`。\n\n")
	p("点「撤回」后，用户端 WebSocket / SSE 会收到 `recalled: true`。点暂停后，后续 `POST /bot/sessions/{id}/replies` 返回 409。\n")

	return b.String()
}
