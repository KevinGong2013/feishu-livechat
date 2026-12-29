# feishu-livechat

把网站的在线客服接到**飞书话题群**：每位用户在群里有一个话题，客服直接在飞书（手机或电脑）里回复，支持文字和图片。

*Live chat for your website, answered from a Feishu/Lark topic group: one topic per user, agents reply by @-ing the bot.*

```
网站聊天窗 ──HTTP──► feishu-livechat ──飞书 Open API──► 客服话题群
    ▲                 │  第一次发消息：机器人发一张用户卡片（@所有人），开出这个用户的话题
    │                 │  之后的消息：都追加在同一个话题里
    └──SSE / WebSocket 实时推送───┘◄── 长连接事件：话题里 @机器人 的回复转发给用户
```

## 客服怎么用

- 每位用户一个话题，话题第一条是用户卡片（名字、邮箱等，以及「打开后台」之类的按钮）。卡片 @所有人，所以群里每个客服都会收到这个话题的后续消息。卡片发出后不再更新。
- **只有 @机器人 的回复才会发给用户**；没有 @机器人 的消息只有客服能看到，可以放心在话题里讨论。
- 转发成功的消息会被机器人贴上 ✅（`DONE`），没能转发的贴 ❌（`CrossMark`）。用户在网页上读到某条客服消息后，机器人再给**每一条**新读到的客服消息贴一个已读表情（默认 `Get`）。没有表情的消息就是只有客服看得到的。
- 能转发的是文字和图片：要发截图，就在输入框里先 @机器人 再粘贴图片，一起发出去。@ 会被去掉，链接保留文字和地址，表情、视频、文件等其他内容不会转发。
- 在飞书里撤回已转发的消息，用户那边也会撤回。
- 如果有人删掉了话题的根卡片，用户下次发消息时会自动开一个新话题。

## 快速开始：独立部署

适合不是 Go 写的网站。Go 服务可以把它当库嵌进去，见[作为 Go 库嵌入](#作为-go-库嵌入)。

### Docker + 网页初始化（推荐）

不必先跑 CLI。启动容器后打开浏览器完成配置即可：

```bash
docker build -t feishu-livechat .
docker run -d -p 8080:8080 -v livechat-data:/data --name livechat feishu-livechat
```

打开 [http://localhost:8080/admin](http://localhost:8080/admin) 完成配置。对接当前部署时，打开 [http://localhost:8080/docs](http://localhost:8080/docs)（原始 Markdown：[http://localhost:8080/docs.md](http://localhost:8080/docs.md)）：页面会按本次访问地址填好 HTTP / WebSocket URL、小程序域名白名单和示例代码，且不展示任何密钥。

1. 首次访问设置管理员密码（也可用环境变量 `LIVECHAT_ADMIN_PASSWORD`）。
2. 按向导完成：飞书扫码或手动填写 App ID / Secret → 创建或选择话题群 → 生成 `LIVECHAT_JWT_SECRET` 与跨域 → 可选的 Grok Bot Webhook / Bot Token。
3. 保存后立即生效，无需重启容器。配置写在数据卷的 `config.json`（权限 0600）。

未完成配置时，`/healthz`、`/admin`、`/docs` 与 `/docs.md` 可用，`/api/*` 与 `/bot/*` 返回 503 JSON。`/admin/api/*` 需要登录后的 HttpOnly 会话 Cookie。

可选：`-e LIVECHAT_ADMIN_PASSWORD=…` 固定管理员密码；`-e LIVECHAT_CONFIG_PATH=/data/config.json` 自定义配置文件路径。

已有的 `feishu-livechat init` 与纯环境变量部署仍然有效，环境变量优先于 `config.json`。

### 1. 扫码初始化

```bash
feishu-livechat init
```

终端会显示一个二维码。用飞书扫码（或者把下面的链接发到飞书里点开），会打开一个已经填好的「创建应用」页面：应用名、需要的权限、需要订阅的事件都预先填好了，确认即可。这和 lark-cli 用的是同一套飞书官方「扫码一键创建应用」机制。确认后 `init` 会自动完成：

- 创建话题群：机器人是群主（所以能在卡片里 @所有人），扫码的人自动进群；
- 生成其他客服用的入群链接；
- 把 App ID、App Secret、群 chat_id 和新生成的 token 签名密钥写进 `feishu-livechat.env`（权限 0600）。之后 `serve`、`setup`、`token` 都会自动读取这个文件，环境变量优先于文件。

需要申请的权限都不是敏感权限：机器人只接收 @它 的消息，不需要「获取群组中所有消息」。

<details>
<summary>手动创建应用（扫码不可用时）</summary>

1. 在[飞书开放平台](https://open.feishu.cn/app)创建**企业自建应用**，开启**机器人**能力。
2. 开通权限：`im:message`、`im:message:send_as_bot`、`im:message.group_at_msg:readonly`、`im:resource`、`im:chat`。
3. 「事件与回调」选择**使用长连接接收事件**，添加 `im.message.receive_v1` 和 `im.message.recalled_v1`；在**回调配置**里加上 `card.action.trigger`（AI 自动回复卡片上的撤回 / 暂停按钮需要它）。
4. 创建版本并发布。
5. `FEISHU_APP_ID=… FEISHU_APP_SECRET=… feishu-livechat setup -name 在线客服`：创建话题群（机器人是群主），打印 chat_id 和入群链接。入群链接过期后用 `setup -chat oc_xxx` 重新生成。

也可以用已有的话题群：把机器人拉进去，并确认群设置允许机器人 @所有人。

</details>

**扫码创建后要确认的两件事**（这台开发机连不到飞书，所以还没实测）：

- 事件订阅方式是不是**长连接**：如果客服 @机器人 后用户没收到，到开放平台应用页「事件与回调」里检查。
- 应用的**可用范围**是否包含所有客服：如果只有扫码人自己，其他客服 @机器人 可能没有反应，需要把客服加进可用范围并发布版本。

### 2. 准备网站这一侧

`init` 已经生成了 `LIVECHAT_JWT_SECRET`。网站后端用它给登录用户签 token（见第 4 步）；如果聊天窗和服务不在同一个域名下，还要设置 `LIVECHAT_ALLOWED_ORIGINS`。

### 3. 启动

```bash
feishu-livechat serve        # 读取 feishu-livechat.env
```

或者用 Docker，把配置作为环境变量传入（与网页配置二选一或混用，环境变量优先）：

```bash
docker run -d -p 8080:8080 -v livechat-data:/data \
  -e FEISHU_APP_ID=cli_xxx -e FEISHU_APP_SECRET=xxx -e FEISHU_CHAT_ID=oc_xxx \
  -e LIVECHAT_JWT_SECRET="$(openssl rand -hex 32)" \
  -e LIVECHAT_ALLOWED_ORIGINS=https://www.example.com \
  feishu-livechat
```

`serve` 在缺少飞书 / JWT 配置时也会启动，此时请打开 `/admin` 完成初始化。部署起来后访问 `/docs` 即可看到当前实例的小程序与服务端对接说明（`/docs.md` 为同一内容的 Markdown）。

| 环境变量 | 说明 |
|---|---|
| `FEISHU_APP_ID` / `FEISHU_APP_SECRET` | 自建应用凭证（网页配置完成前可空） |
| `FEISHU_CHAT_ID` | 客服话题群的 chat id（网页配置完成前可空） |
| `FEISHU_LARK` | `1` 表示使用 Lark 国际版（open.larksuite.com） |
| `FEISHU_CARD_HINT` | 用户卡片底部的提示文字 |
| `LIVECHAT_JWT_SECRET` | 网站后端签发用户 token 的密钥，至少 32 字节（网页配置完成前可空） |
| `LIVECHAT_DATA_DIR` | 数据目录，SQLite 数据库和图片都放在这里，默认 `./data`（镜像里是 `/data`） |
| `LIVECHAT_CONFIG_PATH` | 网页配置文件路径，默认 `<data-dir>/config.json` |
| `LIVECHAT_ADMIN_PASSWORD` | `/admin` 登录密码。未设置且尚未保存密码哈希时，首次打开 `/admin` 会要求设置 |
| `DATABASE_URL` | 设置为 `postgres://…` 时改用 Postgres；留空用 SQLite |
| `LISTEN_ADDR` | 默认 `:8080` |
| `LIVECHAT_ALLOWED_ORIGINS` | 允许跨域调用的网站，逗号分隔；`*` 表示任意 |
| `LIVECHAT_DEMO` | `1` 时在 `/` 提供一个演示聊天页 |
| `LIVECHAT_GROK_WEBHOOK_URL` | 用户消息送达飞书后，把事件 POST 到这个 URL。未设置时再读 `LIVECHAT_WEBHOOK_URL` |
| `LIVECHAT_WEBHOOK_URL` | `LIVECHAT_GROK_WEBHOOK_URL` 的别名 |
| `LIVECHAT_WEBHOOK_SECRET` | Webhook HMAC-SHA256 密钥；设置了 Webhook URL 时必填 |
| `LIVECHAT_BOT_TOKEN` | Bot API 的 Bearer token。未设置时 `/bot/` 一律返回 401 |

### 4. 网站后端给登录用户签 token

用 HS256 和 `LIVECHAT_JWT_SECRET` 签 JWT，交给前端聊天窗，放在 `Authorization: Bearer <token>` 里。微信小程序的 `wx.connectSocket` 也可以把同一个 token 放在查询参数 `?token=` 里（`GET /events` 同样接受）。

- `sub`：用户的稳定 ID（必填）
- `exp`：过期时间（必填）
- `name`、`fields`、`links`：开话题时用来生成用户卡片

```js
// Node.js（jsonwebtoken）
const token = jwt.sign({
  sub: user.id,
  name: user.name,
  fields: [{ label: "邮箱", value: user.email }, { label: "注册时间", value: "2026-03-01" }],
  links: [{ text: "打开后台", url: `https://admin.example.com/users/${user.id}` }],
}, process.env.LIVECHAT_JWT_SECRET, { algorithm: "HS256", expiresIn: "12h" });
```

```python
# Python（PyJWT）
token = jwt.encode({"sub": user.id, "name": user.name,
                    "fields": [{"label": "邮箱", "value": user.email}],
                    "exp": int(time.time()) + 12 * 3600}, SECRET, algorithm="HS256")
```

本地试用：设置 `LIVECHAT_DEMO=1`，用 `feishu-livechat token -user u1 -name 张三 -field 邮箱=z@example.com` 生成一个 token，打开 `http://localhost:8080/` 粘贴进去。

卡片只在开话题时生成一次，以后不会更新。所以卡片上放不会变的信息（ID、邮箱、注册时间），会变的数据用 `links` 链接到你的后台去看。

## HTTP API

所有接口都需要 `Authorization: Bearer <token>`，只有 `/files` 例外（它靠 URL 里的签名鉴权）。独立部署时路径前缀是 `/api`。`GET /events` 和 `GET /ws` 在没有 `Authorization` 时也接受 `?token=`（给不能自定义请求头的客户端）。

| 接口 | 说明 |
|---|---|
| `GET /status` | `{"available": bool}`：没接入飞书应用时为 false，前端据此隐藏聊天入口 |
| `GET /messages?before=&after=&limit=` | 消息历史，升序返回；`{"messages": [...], "has_more": bool}`。不带参数时返回最新一页 |
| `POST /messages` `{"text"}` | 发文字，最多 4000 字 |
| `POST /images` | 发图片：请求体直接是图片，或 multipart 的 `file` 字段。支持 PNG / JPEG / GIF / WebP，最大 10 MB |
| `POST /read` `{"message_id"}` | 标记已读到某条消息。水位线前进后，异步给新读到的客服消息贴已读表情；接口不等待飞书，贴表情失败也不影响本次返回 |
| `GET /unread` | 未读的客服回复数，`{"count": n}` |
| `GET /events` | SSE：先发一个 `ready`，之后每条新消息或有变化的消息（发送成功/失败、撤回）都是一个 `message` 事件 |
| `GET /ws` | WebSocket：与 `/events` 推送相同的实时事件，帧格式见下 |
| `GET /files/{key}?exp=&sig=` | 图片，短期有效的签名链接 |

每个用户每分钟最多发 20 条（`livechat.Config.MaxMessagesPerMinute`），超出返回 429：所有用户共用机器人在群里的发送频率额度，一个人刷屏会拖慢其他人。

消息格式：

```json
{"id": "0192…", "sender": "user|agent", "status": "sending|sent|failed", "recalled": false, "agent": "客服 03",
 "blocks": [{"type": "text", "text": "…"}, {"type": "image", "url": "/api/files/…", "width": 800, "height": 600}],
 "created_at": 1760000000000}
```

- 前端按 `id` 合并消息：同一条消息会先以 `sending` 出现，再以 `sent` 或 `failed` 出现一次。
- `id` 是 UUIDv7，可以直接按字符串排序。
- `agent` 只出现在客服回复上，是给用户看的客服名（`HandlerOptions.AgentName`，内置的 `store.AgentNames` 按客服第一次回复的先后编号）；没配置时不返回。
- SSE / WebSocket 断线重连后，请求 `GET /messages?after=<最新 id>` 补齐断线期间的消息。
- `EventSource` 不能带请求头，所以要用 `fetch` 读取 SSE。写法见 `cmd/feishu-livechat/demo/index.html`。也可以用 `GET /events?token=`。

### WebSocket（`GET /ws`）

给微信小程序 `wx.connectSocket` 以及其它需要双向连接的客户端。鉴权与其它接口相同：优先 `Authorization: Bearer <token>`，否则读 `?token=`。握手成功后服务端立刻发一帧 `ready`，之后每条新消息或状态变化（发送成功/失败、撤回）发一帧 `message`。`data` 与 SSE 的 `data:` 以及 `GET /messages` 里的消息对象相同。

```json
{"type":"ready","data":{}}
{"type":"message","data":{"id":"0192…","sender":"agent","status":"sent","blocks":[{"type":"text","text":"…"}],"created_at":1760000000000}}
```

撤回时同一条消息再推一次，`"recalled": true`，且不再带 `blocks` 内容。客户端应按 `id` 合并，并忽略未知的 `type`。服务端大约每 25 秒发一次 WebSocket ping，读超时 60 秒；对端应回复 pong（浏览器和小程序运行时会自动回复）。客户端不必发送业务帧。

Origin：缺少 `Origin`、值为 `null`、微信小程序域名（`servicewechat.com` 及其子域）、与请求 Host 相同的浏览器 Origin 均接受。跨域页面把站点列入 `LIVECHAT_ALLOWED_ORIGINS`（嵌入时设 `HandlerOptions.AllowedOrigins`）。鉴权仍靠 token，不靠 Origin。

小程序示例：

```js
wx.connectSocket({
  url: "wss://support.example.com/api/ws",
  header: { Authorization: "Bearer " + token },
  // 若运行环境不便带头：url: "wss://support.example.com/api/ws?token=" + encodeURIComponent(token)
});
wx.onSocketMessage((res) => {
  const frame = JSON.parse(res.data);
  if (frame.type === "message") upsert(frame.data);
});
```

## 作为 Go 库嵌入

嵌进已有的 Go 服务时，飞书应用不写在环境变量里，而是在**运营管理页面扫码接入**：配置存进数据库（App Secret 由宿主加密），接入或更换应用都即时生效，不用重启。

```go
store := sqlstore.New(db, sqlstore.Postgres) // 建表 SQL 在 sqlstore/migrations/（含可重复执行的 ai_paused 迁移），也可以直接调用 store.Migrate(ctx)

// 飞书配置存在 livechat_settings 表里，用宿主自己的加密（实现 feishu.Sealer）封装
rt, _ := feishu.NewRuntime(feishu.RuntimeConfig{Settings: feishu.KVSettings(store, mySealer)})
go rt.Run(ctx, bridge) // 只在处理客服回复的进程里运行：读取已保存的应用并保持长连接

bridge, _ := livechat.New(livechat.Config{
	Store:   store,
	Blobs:   myBlobStore, // 实现 livechat.BlobStore；如果也实现了 URLSigner，图片直接用对象存储的签名链接
	Backend: rt,          // 还没接入应用时，用户接口返回 503，GET /status 返回 available=false
	OnAgentMessage: func(ctx context.Context, userID string, m *livechat.Message, online bool) {
		if !online {
			// 用户没开着页面：发 Web Push / 站内信 / 邮件
		}
	},
})

// 用户侧接口
mux.Handle("/api/v1/support/", bridge.Handler(livechat.HandlerOptions{
	BasePath:   "/api/v1/support",
	SigningKey: imageURLKey,
	Authenticate: func(r *http.Request) (livechat.User, error) {
		u := currentUser(r) // 你自己的登录态
		return livechat.User{ID: u.ID, Name: u.Name, Fields: …, Links: …}, nil
	},
	AllowedOrigins: []string{"https://www.example.com"}, // 聊天页与 API 不同源时，供 GET /ws 校验 Origin
	// 可选：客服回复上带的名字（消息的 agent 字段）。按客服第一次回复的先后编号，
	// 用户能分清是哪位客服，又看不到真名
	AgentName: store.AgentNames("客服 %02d"),
}))

// 运营管理页接口：务必挂在你自己的管理员鉴权后面
mux.Handle("/api/v1/admin/support/", requireAdmin(rt.AdminHandler("/api/v1/admin/support")))
```

运营管理页用到的接口（`rt.AdminHandler`）：

| 接口 | 说明 |
|---|---|
| `GET /status` | 当前接入的应用、群、机器人名，长连接状态（`connected` / `connecting` / `error`…），以及进行中的扫码流程（`setup.state`：`waiting` → `creating` → `done`，或 `failed` / `declined` / `expired`） |
| `POST /setup` `{"app_name","group_name"}` | 发起扫码接入，返回链接和过期时间。已经有一个在等扫码的流程时直接返回它，刷新页面不会让正在扫的码失效 |
| `GET /setup/qr.png` | 链接对应的二维码图片，页面直接 `<img>` 显示 |
| `DELETE /setup` | 取消进行中的扫码 |
| `POST /join-link` `{"validity"}` | 生成新的客服入群链接（`week` / `year` / `permanently`） |

扫码确认后，Runtime 会创建话题群（机器人是群主，扫码的管理员自动进群），保存配置，并切换到新应用。重新扫码就是更换应用：用户下一条消息会在新群里开新话题。

## Grok Bot 自动回复

用户消息成功发到飞书话题后，如果该会话没有暂停 AI（`ai_paused=false`），独立服务会异步 POST 一条 JSON 事件到 Webhook。回调失败或超时不会影响用户发送。

Webhook 请求头：

```
Content-Type: application/json
X-Livechat-Signature: sha256=<hex(HMAC-SHA256(secret, raw body))>
```

事件体示例：

```json
{"event":"user.message","conversation_id":"0192…","user_id":"u1","user_name":"张三","ai_paused":false,"online":true,
 "message":{"id":"0192…","sender":"user","status":"sent","blocks":[{"type":"text","text":"你好"}],"created_at":1760000000000}}
```

Bot 用 `LIVECHAT_BOT_TOKEN` 调用下面的接口（路径前缀 `/bot`，不走用户 JWT）：

| 接口 | 说明 |
|---|---|
| `GET /bot/sessions/{id}` | 会话元数据（含 `ai_paused`）和最近消息。`{id}` 可以是 conversation id 或 user id |
| `POST /bot/sessions/{id}/replies` `{"text"}` | 写入 AI 回复：入库、经 SSE `GET /events` 和 WebSocket `GET /ws` 推给用户，并在飞书话题里发一张标题为「AI 自动回复」的卡片，卡片 `message_id` 记入 `messages.remote_id` |

`POST …/replies` 在会话不存在时返回 404；在 `ai_paused=true` 时返回 **409** `{"error":"ai paused"}`，不会落库也不会发卡片。

卡片上有两个按钮：

- 「撤回」：走现有的撤回逻辑，用户端 SSE / WebSocket 会收到 `recalled: true`，卡片原地改成已撤回并去掉撤回按钮。
- 「暂停本会话 AI」/「恢复本会话 AI」：切换该会话的 `ai_paused`，并原地更新按钮文案。

客服在话题里 **@机器人** 回复用户后，该会话会自动 `ai_paused=true`，AI 不再自动回复，直到卡片上恢复或调用方把暂停关掉。已有库接入时，实现可选接口 `livechat.AIPauseStore`（`sqlstore` 已实现），并在 `livechat.Config.OnUserMessage` 里自行处理用户消息即可。`sqlstore` 的 `0003_ai_paused` 迁移在 SQLite 和 Postgres 上都可以重复执行。

嵌入时挂上 Bot API：

```go
mux.Handle("/bot/", bridge.BotHandler(livechat.BotHandlerOptions{BasePath: "/bot", Token: botToken}))
```

已创建过的飞书应用需要在开发者后台补上回调 `card.action.trigger`，并确认「回调配置」同样使用长连接。

## 限制和注意事项

- **只转发文字和图片。** 手机飞书从相册直接发的图片是单独一条消息，带不了 @，所以不会转发。要和 @机器人 写在同一条消息里发。
- **卡片的 @所有人** 需要机器人有 @所有人 的权限；`setup` 建的群里机器人是群主，没问题。第一次部署后，请确认客服确实收到了新话题的提醒。
- **多实例部署：** 飞书的长连接事件每条只投递给其中一个实例；SSE / WebSocket 实时推送也只在本进程内。用户的页面如果连在另一个实例上，要等它重连补齐才能看到。单实例部署不受影响。跨实例推送（Redis）在路线图里。
- 表情回执用的 `emoji_type` 可以通过 `feishu.Config` 修改：送达 `DeliveredEmoji` 默认 `DONE`，失败 `FailedEmoji` 默认 `CrossMark`，已读 `ReadEmoji` 默认 `Get`（留空也是 `Get`）。
- 话题的根卡片永远不更新，所以不受飞书「卡片只能在 14 天内更新」的限制。

## 开发

```bash
go test -race ./...
# 同时测 Postgres：
LIVECHAT_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5432/livechat_test?sslmode=disable go test ./sqlstore/
```

代码结构：

- `livechat`（根目录）：会话、消息、桥接逻辑、HTTP 接口
- `feishu`：飞书后端、消息解析、长连接、建群
- `sqlstore`：SQLite / Postgres 存储
- `localblob`：本地磁盘图片存储
- `cmd/feishu-livechat`：独立服务（含 `/admin` 网页初始化与 `/docs` 对接文档）

## 路线图

- 可直接嵌入的聊天窗组件和 JS 客户端（npm）
- Redis 跨实例推送
- 未登录访客
- 其他话题型 IM 后端（Telegram 论坛话题、Slack）

## License

MIT
