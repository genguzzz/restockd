# restockd HTTP API 契约

所有接口位于 `/api` 下，JSON 编码，时间为 RFC3339 字符串，金额为 `{"cents":18800,"currency":"CNY"}`（分）。
错误统一返回非 2xx 与 `{"error":"人类可读信息"}`：参数校验失败 / 前提不满足（无凭据、站点类型不支持、关注未绑账号、
删除仍被引用的账号、站点未启用）400；记录不存在 404；同一关注 / 商品已有锁单在执行 409；站点侧失败（Provider、网络、登录）502；其余 500。

## 认证

单管理员密码（启动参数 / 环境变量 `RESTOCKD_PASSWORD`）。登录成功后服务端写 HttpOnly Cookie `restockd_session`，
前端无需处理 token；任一接口返回 401 时跳转登录页。

不登录可用的只有 `/healthz` 与下面「公开接口」两个只读接口；前端访客只能打开补货统计与可用性页，其它页跳登录。
写操作（非 GET / HEAD / OPTIONS）带了与本站不符的 `Origin` 或 `Sec-Fetch-Site` 时返回 403；登录失败按客户端 IP 限流
（本机反代后取 `X-Real-IP`）。

| 方法 | 路径 | 请求 | 响应 |
|---|---|---|---|
| POST | `/api/login` | `{"password":"..."}` | `{"ok":true}` |
| POST | `/api/logout` | - | `{"ok":true}` |
| GET | `/api/me` | - | `{"ok":true,"version":"0.1.0"}`（未登录 401） |

## Provider（适配器类型，只读）

`GET /api/providers`
```json
[
  {
    "kind": "whmcs",
    "name": "WHMCS",
    "description": "通用 WHMCS（含 Lagom 主题）",
    "capabilities": {"catalog": true, "coupon": true, "order": true, "session_check": true, "login": true, "stock_needs_login": false},
    "default_fetch_mode": "flaresolverr",
    "default_interval_sec": 60,
    "suggested_interval_sec": 0,
    "captcha": ["recaptcha_v2"],
    "config_fields": [
      {"key": "groups", "label": "商品组", "type": "list", "required": true, "placeholder": "cox-isp-vps", "help": "store/<组名> 路径，逗号分隔"},
      {"key": "currency", "label": "货币", "type": "text", "required": false, "default": "CAD"}
    ]
  }
]
```
`config_fields[].type` 取值：`text` | `list`（逗号分隔字符串）| `bool`（"true"/"false"）| `password`。

## Site（被监控站点实例）

`GET /api/sites` → `Site[]`；`POST /api/sites` 新建；`PUT /api/sites/{id}` 更新；`DELETE /api/sites/{id}`；
`POST /api/sites/{id}/poll` 立即轮询一次，返回 `{"ok":true,"products":4}`（站点未启用 400，抓取失败 502）。

`POST /api/sites/{id}/products/{product_id}/poll` 单品刷新：支持 `product_refresh` 的站点（如 `dmit` 拉取单品加购页、`whmcs` 仅拉取所属商品组）返回 `{"ok":true,"scope":"product","products":1,"product":{...}}`；不支持的站点自动回退整站轮询，返回 `{"ok":true,"scope":"site","products":N}`。

```json
{
  "id": "novixlink",
  "kind": "whmcs",
  "name": "NovixLink 诺联",
  "base_url": "https://novixlink.com",
  "config": {"groups": "cox-isp-vps"},
  "interval_sec": 60,
  "fetch_mode": "flaresolverr",
  "egress": ["dmit", "direct"],
  "monitor_account_id": "",
  "tags": ["veteran", "cn-optimized"],
  "hidden_products": ["99"],
  "enabled": true,
  "last_poll_at": "2026-11-24T07:40:00Z",
  "last_error": "",
  "next_poll_at": "2026-11-24T07:41:00Z",
  "consecutive_fail": 0,
  "product_count": 4,
  "in_stock_count": 0,
  "hidden_count": 1
}
```
新建 / 更新请求体为上述对象去掉只读字段（`last_*`、`next_poll_at`、`consecutive_fail`、`*_count`、`hidden_products`）。
`product_count` / `in_stock_count` 不含隐藏商品，`hidden_count` 为隐藏且仍在目录中的商品数。`id` 新建时可空（服务端生成）。
`fetch_mode`：`direct` | `flaresolverr`。`egress`：出口优先级（设置里登记的出口 ID，`direct` 为内置直连），空数组表示使用 `settings.egress.default`。
请求按顺序使用出口：连接失败（出口冷却 2 分钟，对所有站点）或站点 429（按站点 + 出口 + 路径第一段冷却到 Retry-After）时换下一个；
非幂等请求只在连接未建立时换出口；所有出口都在冷却时直接返回限流错误、不发请求。站点显式指定的出口都不可用时报错，不会偷偷回落直连。
FlareSolverr 请求不经过出口层。设置里删除的代理会自动从各站点的 `egress` 中移除。
`monitor_account_id` 必须是本站点的账号。
`tags` 商家标签，只用于展示与筛选：内置键（`giant` 顶级大厂、`veteran` 老牌、`new` 新商家、`lingche` 灵车、`runaway-risk`、`oversold`、
`strict-risk`、`good-support`、`slow-support`、`cn-owned`、`foreign`、`indie`、`sellout`、`heirloom`、`flash-sale`、`cheap`、`cn-optimized`、
`residential`、`big-bandwidth`，中文名与说明在前端 `web/src/utils/siteTags.ts`）或任意自定义文字；保存时去空白、去重，最多 16 个、每个不超过 20 字。

## Product（商品快照）

`GET /api/products?site_id=&status=&region=&line=&category=&q=&include_hidden=` → `Product[]`（`status` 可选 `in_stock|out_of_stock|preorder|closed|unknown`；`region` / `line` 精确匹配规范化地区 / 线路；`category` 按 `/` 路径前缀匹配层级分类；`q` 模糊匹配 ID / 名称 / 分类 / 地区 / 线路；
默认不含隐藏商品，`include_hidden=1` 时包含并带 `"hidden": true`）。
`GET /api/sites/{id}/products` 同上，限定站点。

`POST /api/sites/{site_id}/products/{product_id}/order` 不经关注规则直接锁单 / 试下单 → `Order`（`watch_id` 为空）：
```json
{"account_id": "a1b2", "cycle": "monthly", "options": {"bandwidth_mbps": "200"}, "os": "", "hostname": "", "coupon": "", "gateway": "", "qty": 1, "dry_run": true, "force": false}
```
`account_id` 必填且须属于该站点；`cycle` 缺省 `monthly`，商品有价格时必须是其中之一；`os` / `hostname` / `gateway` 空则用账号默认值。
同一站点 + 商品 + 账号同时只能有一笔在执行（409）。结果与通知规则同关注下单。

**防重复下单**：手动真实下单（直接下单与 `/api/watches/{id}/order`，`dry_run=false`）时，若同一站点 + 商品 + 账号 24 小时内
已有 `placed` 订单则拒绝：409 与 `{"error":"…","order":<已有 Order>}`，不建记录；请求体带 `"force": true` 跳过。
试下单不受限；自动锁单由关注的 `max_orders` 与冷却约束。

```json
{
  "site_id": "usvps24",
  "id": "21",
  "group": "Pinnacle 邀请制会员专线",
  "category": ["Pinnacle 邀请制会员专线"],
  "region": "美国 加州",
  "line": "Pinnacle 专线",
  "name": "pinnacle network - 邀请制会员专线 2号服务器",
  "url": "https://usvps24.com/orders/create?product=pinnacle-network-2",
  "specs": {"cpu": "2", "ram_mb": 2048, "disk_gb": 20, "bandwidth_mbps": 200, "traffic_gb": 0, "location": "US-OC-LAKEFOREST", "ip_type": "商业静态IP(非IDC机房)", "extra": {"slug": "pinnacle-network-2"}},
  "prices": [
    {"cycle": "monthly", "amount": {"cents": 18800, "currency": "CNY"}, "setup": {"cents": 0, "currency": "CNY"}, "ref_id": "77"},
    {"cycle": "annually", "amount": {"cents": 180480, "currency": "CNY"}, "setup": {"cents": 0, "currency": "CNY"}, "ref_id": "80"}
  ],
  "options": [
    {"key": "bandwidth_mbps", "label": "带宽", "choices": [{"value": "200", "label": "200 Mbps", "delta_monthly": {"cents": 0, "currency": "CNY"}}, {"value": "300", "label": "300 Mbps", "delta_monthly": {"cents": 8800, "currency": "CNY"}}]}
  ],
  "os_templates": [{"value": "ubuntu-22.04", "label": "Ubuntu 22.04 LTS", "delta_monthly": {"cents": 0, "currency": ""}}],
  "stock": {"status": "in_stock", "qty": 12, "reason": ""},
  "no_discount": false,
  "fetched_at": "2026-11-24T07:40:00Z",
  "watched": true,
  "last_order": {"status": "placed", "created_at": "2026-11-24T07:30:01Z", "pay_url": "https://usvps24.com/invoices/5678", "invoice_id": "5678", "error": ""},
  "last_placed_at": "2026-11-24T07:30:01Z"
}
```
`cycle` 取值：`monthly|quarterly|semiannually|annually|biennially|triennially|onetime`。`stock.qty` 可能缺省（站点未披露）。
**隐藏商品**：`POST /api/sites/{site_id}/products/{product_id}/hide` / `.../unhide` → 更新后的 `Site`（`hidden_products` 只经这两个接口修改，
站点 PUT 不会改动它）。隐藏商品不列出、不计数、不产生事件与通知、不触发自动锁单（关注仍保留）；目录比对照常进行，取消隐藏不会补发积压事件。
手动下单不受隐藏限制。`/api/stats` 的 `products` / `in_stock` 同样不含隐藏商品。

`last_order`：该商品最近一笔订单（任意状态，含试下单与失败，来自关注或直接下单）；`last_placed_at`：最近一次成功锁单时间。没有时两字段都省略。

**补货统计**：`GET /api/stock-windows?site_id=a,b&product_id=x,y&since=<unix ms>&until=<unix ms>&limit=` →
`{"windows": StockWindow[], "products": [...], "truncated": false}`。返回与 `[since, until)` 有重叠的在售期（补货 → 售罄，在售中的视为持续到现在），
最新在前，最多 20000 条（超出时 `truncated: true`）；各条件均可省略。`products` 是涉及商品的展示信息
（`site_id`、`id`、`name`、`group`、`category`、`region`、`line`、`url`、`status`、`price`），已下架的商品不在其中。
单个商品的在售期也可用 `GET /api/sites/{site_id}/products/{product_id}/stock-history?limit=`（默认 100）。

**公开接口（无需登录，脱敏）**：
- `GET /api/public/stock-windows?range=24h|7d|30d|90d|1y`（默认 30d）→ `{"windows", "products", "sites": [{"id","name"}], "truncated", "since"}`，
  字段同 `/api/stock-windows`，只含已启用站点与未隐藏商品，商品 `url` 只保留商家域名的链接。
- `GET /api/public/sla?hours=24|72|168&buckets=36|72|144|288&site_id=` → 同 `/api/sla`，但只含已启用站点；`routes` 为空、
  异常轮询的 `route` 为空；原因里的出口名改写（如「线路冷却中」「network error，切换备用线路」），`detail` 中的 IP、非商家域名与地址、
  邮箱、出口名被替换为占位符，商家 URL 去掉查询串。参数取其它值 400，停用或不存在的站点 404。
- 两个接口结果缓存 30 秒，每 IP 每分钟 60 次（超出 429），内部错误统一回 503 `temporarily unavailable`、不带原文。

**普通用户（Telegram 登录，不能锁单）**：Cookie `restockd_user`（签名，90 天；每次请求复查用户是否存在且未停用）。
- `POST /api/user/login` → `{"token","url","expires_at"}`（url 为 bot 深链 `https://t.me/<bot>?start=login_<token>`，10 分钟有效）；
  `POST /api/user/login/poll {"token"}` → `{"state": "pending|done|expired|denied", "reason"}`，`done` 时写 Cookie，令牌一次性（POST：防止链接触发登录、令牌进访问日志）。
  bot 里确认后给「返回网页」一次性链接 `<发起域名>/login?resume=<code>`，`POST /api/user/login/resume {"code"}` → 写 Cookie，返回 `{"redirect"}`。
- `POST /api/user/logout`；`GET /api/user/me` → `{"user", "sub_limit", "bot_username"}`；`PUT /api/user/me {"notify": bool}`。
- `GET /api/user/subs` → `[{id, site_id, product_id, created_at, site_name, product}]`；`POST /api/user/subs {"site_id","product_id"}`
  （只能关注已启用站点的未隐藏商品，超过上限 400）；`DELETE /api/user/subs/{site_id}/{product_id}`；`POST /api/user/test` 发测试推送。
- `GET /api/user/sites` → `[{site_id, site_name, created_at, available}]`；`POST /api/user/sites {"site_id"}`（关注整个站点，最多 10 个）；
  `DELETE /api/user/sites/{site_id}`。
- 管理员：`GET /api/feedback` → `{"items": [{id, telegram_id, telegram_username, name, user_id, text, has_media, handled, created_at}], "open"}`；
  `PUT /api/feedback/{id} {"handled": bool}`。反馈只经公开 bot 提交（`/feedback` 或深链 `?start=feedback` 之后的下一条消息）。
- `GET /api/public/products`（无需登录，缓存 30 秒）→ `{"products": [...], "sites": [{id,name}]}`：商品不含配置项、订单状态，链接只保留商家域名。
- 管理员：`GET /api/users` → `{"users": [... , subs], "bot": {"ready","username","queue"}}`；`PUT /api/users/{id} {"disabled": bool}`；
  `DELETE /api/users/{id}`；`GET /api/public-bot`。设置项 `public_bot: {enabled, token, sub_limit, signup_closed}`（token 打码回传）。

**站点可用性（SLA）**：`GET /api/sla?hours=72&buckets=72&site_id=` → `{"since", "until", "step_sec", "generated_at", "sites": SiteSla[]}`。
每次整站轮询记一条（保留 8 天），按时长加权还原成状态时间线：
`up` 正常（首选出口一次成功）、`degraded` 降级（拿到数据但靠备用出口 / 重试 / 首选出口冷却中 / 部分数据缺失）、
`down` 不可用（轮询失败，库存停在上次成功时）、`paused` 已停用（手动停用站点期间）、`nodata` 无数据（服务没在运行、调度卡住）。
`hours` 1–168，`buckets` 12–720（桶宽取整到分钟、边界对齐）。时间桶多一个 `partial`（部分不可用：失败累计 ≥ 2 分钟但不到一半；
不到 2 分钟的短暂失败算降级，仍计入不可用时长）。`uptime` =（正常 + 降级）÷ 有数据时长，`healthy` = 正常 ÷ 有数据时长，
停用与无数据都不计入。每站点还有时长分项、轮询 / 失败 / 降级次数、成功耗时 P50 / P95、失败原因与出口计数、`outages`（中断次数）；
指定 `site_id` 时另附 `incidents`（连续同类异常合并的事件）与 `samples`（异常轮询明细，最近 300 条）。
失败原因键：`cooling`、`rate_limited`、`blocked`、`challenge`、`session`、`timeout`、`http_5xx`、`http_4xx`、`network`、`error`。

## Account（托管账号）

`GET /api/accounts?site_id=` → `Account[]`；`POST /api/accounts`；`PUT /api/accounts/{id}`；`DELETE /api/accounts/{id}`。
```json
{
  "id": "a1b2",
  "site_id": "usvps24",
  "label": "主号",
  "user_agent": "Mozilla/5.0 ...",
  "status": "active",
  "identity": "me@example.com",
  "balance": {"cents": 0, "currency": "CNY"},
  "checked_at": "2026-11-24T07:40:00Z",
  "last_error": "",
  "defaults": {"gateway": "qianjimiao", "os": "debian-12", "hostname": "", "ssh_key": ""},
  "created_at": "2026-11-24T07:00:00Z",
  "username": "me@example.com",
  "has_password": true,
  "login_at": "2026-11-24T07:39:00Z",
  "credentials_rejected": false,
  "cookie_names": ["laravel_session", "XSRF-TOKEN", "cf_clearance"]
}
```
`status`：`unknown|active|expired`。Cookie 值永不回传，只回 `cookie_names`。
`DELETE` 时账号仍被关注规则或站点 `monitor_account_id` 引用返回 400（信息里列出引用方）。

- `POST /api/accounts/{id}/cookies` 请求 `{"raw":"<粘贴内容>","user_agent":"可选，cf_clearance 必须配同一 UA"}`
  支持 `a=1; b=2`、`Cookie: ...`、Cookie-Editor JSON 数组、Netscape cookies.txt。响应 `{"ok":true,"cookie_names":[...]}`。
- `POST /api/accounts/{id}/check` 校验会话 → 返回更新后的 `Account`（校验结果在 `status` / `last_error` 里；站点类型不支持校验 400）。
- `POST /api/accounts/{id}/login` 用托管凭据立即登录 → 更新后的 `Account`；登录失败返回 502 与原因（账号状态同步置为 `expired`）。

**账号密码托管**：新建 / 更新请求体可带 `"username"` 与 `"password"`（`username` 省略不修改；`password` 省略或 `"******"` 不修改，空串清除）。
响应只回 `"username"`、`"has_password"`、`"login_at"`，密码永不回传。站点类型声明 `capabilities.login` 时，
会话失效由引擎自动登录并重试一次（下单 / 报价 / 校验在尚无 Cookie 时先登录；轮询公开库存不预先登录）；验证码走设置里的 Solver 链。
站点拒绝密码时推送 `account` 事件并置 `credentials_rejected`，暂停自动登录直到修改凭据或手动调用 `/login`；
其它登录失败（验证码超时、网络等）暂停自动登录 5 分钟（手动 `/login` 不受限）。`account` 事件只在账号变为失效或密码新被拒时推送一次。
修改用户名会丢弃旧 Cookie。登录 / 校验 / 报价的超时为人工验证超时 + 1 分钟（至少 2 分钟）。

新建请求体：`{"site_id":"usvps24","label":"主号","user_agent":"","defaults":{...},"cookies_raw":"可选","username":"可选","password":"可选"}`。

## Watch（关注 / 自动锁单规则）

`GET /api/watches?site_id=` → `Watch[]`；`POST /api/watches`；`PUT /api/watches/{id}`；`DELETE /api/watches/{id}`。
```json
{
  "id": "w1",
  "site_id": "usvps24",
  "product_id": "21",
  "product_name": "pinnacle network - 邀请制会员专线 2号服务器",
  "cycle": "monthly",
  "options": {"bandwidth_mbps": "200", "ip_count": "1"},
  "os": "debian-12",
  "hostname": "",
  "coupon": "bf2026",
  "gateway": "qianjimiao",
  "qty": 1,
  "account_id": "a1b2",
  "auto_order": true,
  "max_price_cents": 20000,
  "max_orders": 1,
  "orders_placed": 0,
  "notify": true,
  "enabled": true,
  "created_at": "2026-11-24T07:00:00Z",
  "last_triggered": "2026-11-24T07:30:00Z"
}
```
- `max_price_cents` 为 0 表示不限；`max_orders` 自动锁单上限（达到后不再自动下单，仅通知）。
- `POST /api/watches/{id}/quote` → `Quote`：`{"subtotal":{...},"discount":{...},"total":{...},"coupon_valid":true,"message":""}`
- `POST /api/watches/{id}/order` 请求 `{"dry_run":true,"force":false}` → `Order`（dry_run 只走到提交前一步；`force` 见上文防重复下单）。
  一旦建立订单记录，失败也返回 200 与 `status: "failed"` 的订单；关注未绑账号 400，已有锁单在执行 409。

## Order（锁单记录）

`GET /api/orders?limit=100` → `Order[]`；可选筛选 `site_id`、`product_id`、`account_id`、`watch_id`（同时给出时取交集）
```json
{
  "id": "o1",
  "watch_id": "w1",
  "site_id": "usvps24",
  "account_id": "a1b2",
  "product_id": "21",
  "product_name": "pinnacle network 2号",
  "spec": {"product_id": "21", "cycle": "monthly", "options": {}, "os": "debian-12", "coupon": "bf2026", "gateway": "qianjimiao", "qty": 1, "dry_run": false},
  "status": "placed",
  "result": {"order_id": "1234", "invoice_id": "5678", "pay_url": "https://usvps24.com/invoices/5678", "total": {"cents": 15040, "currency": "CNY"}, "message": ""},
  "error": "",
  "created_at": "2026-11-24T07:30:01Z",
  "duration_ms": 842
}
```
`status`：`pending|placed|dry_run|failed`。每笔订单都会落到 `placed|dry_run|failed` 之一并记 `order` 事件；
试下单（成败）只记事件不推送通知。订单记录保留 90 天。

`result.paid`：账单已付清（下单时用余额付清，或提取二维码时发现已付款），不需要再付款，也没有二维码。
`result.pay_qrs`：支付二维码，锁单后自动提取；提取不到时为付款链接本身：
```json
[{"kind": "alipay", "label": "支付宝扫码", "gateway": "qianjimiao.alipay", "content": "https://qr.alipay.com/bax00000001", "deep_link": "alipays://platformapi/startapp?saId=10000007&qrcode=https%3A%2F%2Fqr.alipay.com%2Fbax00000001", "native": true, "note": "打开支付宝扫一扫直接付款", "fetched_at": "2026-11-24T07:30:03Z", "expires_at": "0001-01-01T00:00:00Z"}]
```
- `kind`：`alipay|wechat|cashier|invoice`（支付宝 / 微信 / 免登录的第三方收银台 / 商家账单页）；`native` 为 `true` 表示支付 App 扫码直接付款，否则是网页链接
- `expires_at` 为零值表示站点没给出有效期

- `POST /api/orders/{id}/pay-qr` body 可省略，或 `{"gateway": "qianjimiao.wechat"}` 切换支付方式（会改账单的支付方式）→ 更新后的 `Order`；
  只支持已锁单且未付清的订单，同一订单正在刷新时 409；发现账单已付清时返回 `result.paid=true`；没取到新码时保留未过期的原码
- `GET /api/orders/{id}/pay-qr.png?index=0&size=320` → PNG（本机生成，`size` 128～1024）；没有二维码或不需要付款时 404

## Event（事件流）

`GET /api/events?limit=200&site_id=` → `Event[]`
```json
{"id": 42, "type": "restock", "site_id": "novixlink", "product_id": "41", "title": "LAS-COX Lite 补货 (3 台)", "detail": "", "created_at": "2026-11-24T07:30:00Z"}
```
`type`：`restock|sold_out|price_change|new_product|order|challenge|poll_error|account`（`account`：会话失效无法自动恢复、自动登录被拒）。

### 实时推送（SSE）

`GET /api/stream`，`text/event-stream`，每条 `event: <name>` + `data: <json>`：
- `event: event` → `Event`（新事件）
- `event: site` → `Site`（轮询状态变化）
- `event: challenge` → `Pending`（新挂起挑战）
- `event: challenge_done` → `{"id":"..."}`
- `event: order` → `Order`
- `event: account` → `Account`（任何账号变化：保存、Cookie、登录、校验、状态、会话滚动刷新）
每 25 秒有 `: ping` 注释行保活。

## Challenge（人工验证收件箱）

`GET /api/challenges` → `Pending[]`
```json
{
  "id": "9f1c...",
  "challenge": {"kind": "turnstile", "site_key": "0x4AAA...", "page_url": "https://usvps24.com/cart", "action": "", "site_id": "usvps24", "account_id": "a1b2", "purpose": "usvps24 锁单 pinnacle-network-2"},
  "created_at": "2026-11-24T07:30:00Z",
  "expires_at": "2026-11-24T07:35:00Z"
}
```
`kind`：`turnstile|recaptcha_v2|recaptcha_v3|hcaptcha`（Cloudflare 质询由出口层的 FlareSolverr 回退处理，不进收件箱）。
- `POST /api/challenges/{id}/solve` 请求 `{"token":"可选","cookies_raw":"可选","user_agent":"可选"}`（至少其一）→ `{"ok":true}`
- `POST /api/challenges/{id}/cancel` → `{"ok":true}`

## Settings

`GET /api/settings` / `PUT /api/settings`（整体覆盖；密码类字段回传 `"******"`，PUT 时原样传回 `"******"` 表示不修改）。
```json
{
  "telegram": {"enabled": true, "bot_token": "******", "chat_id": "123456", "api_base": ""},
  "email": {"enabled": false, "host": "smtp.gmail.com", "port": 587, "username": "", "password": "******", "from": "", "to": "", "starttls": true},
  "bark": {"enabled": true, "device_urls": "******", "group": "restockd", "sound": "", "icon": ""},
  "solver": {"flaresolverr_url": "http://127.0.0.1:8191", "external_url": "", "external_token": "******", "manual_timeout_sec": 300, "exits": ["kddi", "home-cn"]},
  "polling": {"idle_interval_sec": 3600, "viewer_interval_sec": 300},
  "egress": {"proxies": [{"id": "la", "name": "LA proxy", "url": "socks5://127.0.0.1:1080", "enabled": true}], "default": ["la", "direct"]},
  "notify_events": ["restock", "order", "challenge", "account"]
}
```
列表字段（`egress.proxies`、`egress.default`、`solver.exits`、`notify_events`）始终为数组，不会是 `null`。
- `solver.exits`：外部求解服务解普通 token 类验证码（Turnstile / reCAPTCHA / hCaptcha）时的备用出口顺序（支持 `direct`、自建代理、`node-…` 节点与 `sub-…` 订阅整组；未知或空 ID 返回 400，删除的代理/节点会自动移出）；空数组表示只用站点当前出口。先试站点当前出口，求解服务返回错误时按顺序改试 `solver.exits`（跳过已试过或未启用的出口），全部失败后才进人工验证一次；失败的 `(站点, 出口)` 在内存中记 6 小时，下次直接从可用出口开始（上下文取消或求解服务不可达不记失败、也不换出口重试）；带 `click`、`session_cookies` 或 `image` 的挑战绑定会话，始终固定在站点出口。
- `polling`：没有启用中关注规则的站点自动降频——无人访问按 `idle_interval_sec`，有人访问（SSE 连着或最近
  `viewer_interval_sec` 内有已登录请求）按 `viewer_interval_sec`，访问开始时立即刷新一次；都不低于站点自身间隔。
  有关注的站点始终按站点 `interval_sec`。增删关注规则会立即重排。
- 自动轮询对齐到时间网格：每个整点（UTC）起按间隔排开，间隔 180 秒即每小时 :00、:03、:06… 的第 0 秒；
  不整除一小时的间隔每小时重新起算。出发时间按最近几轮实测的「开始轮询 → 请求抵达站点」耗时提前，
  让请求在网格时刻到达站点。`next_poll_at` 是网格时刻。启动首轮、手动轮询、访问触发的刷新不在网格上，
  之后的轮询直接回到最近的网格时刻。
  站点 `interval_sec` 没有下限（最小 1 秒），保存时规约到能对齐网格的最近取值：不足 1 分钟取 60 的约数
  （1/2/3/4/5/6/10/12/15/20/30 秒），1 分钟到 1 小时取整除 60 的分钟数，更长取整除 24 的小时数；`default_interval_sec` 只是新建站点时的默认值；
  站点有已知限流机制时 Provider 给出 `suggested_interval_sec`（0 = 无）与 `interval_note`，只用于界面提示。
- `bark.device_urls`：Bark 设备地址 `https://<server>/<device key>`，逗号 / 换行分隔多台；属于密钥，读取时回传 `"******"`。
  补货 / 锁单 / 人工验证以 `timeSensitive` 级别推送，其余事件为 `active`。
- `egress.proxies[].url` 中的密码读取时为 `******`，原样传回表示密码不修改（主机、端口、用户名以传回的为准）；
  `id` 必填、不重复且不能为 `direct`（否则 400）。
- `POST /api/egress/{id}/test`（`id` 可为 `direct`）→ `{"ok":true,"ip":"…","loc":"US","colo":"LAX","ms":420}`，经该出口访问 Cloudflare trace；
  请求失败为 `{"ok":false,"error":"…"}`，出口不存在或已停用 400。
- `POST /api/settings/test-notify` → `{"ok":true,"results":{"telegram":"ok","email":"disabled","bark":"not configured"}}`
  （每个通道：`ok` / 错误信息 / `disabled` 未启用 / `not configured` 已启用但缺少必填项）

## 代理订阅（内置 sing-box）

机场订阅和粘贴的分享链接（vless / vmess / trojan / ss / hysteria2 / tuic / anytls / socks / http，Clash YAML、sing-box JSON、
base64 订阅都认）经内置 sing-box 变成出口：每个启用的节点占一个 `127.0.0.1` 本机端口（起点 `RESTOCKD_PROXY_PORT_BASE`，默认 23000），
出口 ID 为 `node-…`；每个订阅另有整组出口 `sub-<订阅 id>`，在站点 / 关注 / 默认的出口优先级里按顺序展开成组内启用的节点。
订阅刷新后同一节点的 ID 和端口不变；机场删掉的节点会从站点 / 关注的出口列表里移除（整组出口保留）。

- `GET /api/egress` → `{"exits":[{"id":"direct","name":"直连","kind":"direct","enabled":true}, {"id":"p1","kind":"proxy",…},
  {"id":"sub-ab12cd34","name":"机场","kind":"group","group":"ab12cd34","group_name":"机场",…}, {"id":"node-1a2b3c4d5e","kind":"node","group":"ab12cd34",…}]}`
  ——所有出口选择框的选项（直连、设置里的代理、每个订阅先整组再节点、手动导入的节点）。
- `GET /api/proxypool` → `{"status":{"running":true,"version":"1.14.8","nodes":12},"subscriptions":[…],"nodes":[…]}`；
  订阅地址只回 `url_masked`（含 token）；订阅带 `traffic`（来自 `subscription-userinfo`，字节，`expire` 为 Unix 秒）。
  变化时 SSE 推 `proxypool`（同样的结构）。
- `POST /api/proxypool/subscriptions` `{"name","url","update_hours":24,"enabled":true,"egress":""}` 添加并立即下载（`egress` 为下载订阅用的出口，空 = 直连）；
  下载失败时订阅仍保存，返回的订阅里 `last_error` 是原因。`PUT …/subscriptions/{id}` 修改（`url` 为空表示不改，改了地址会重新下载），
  `DELETE …/subscriptions/{id}` 删除订阅及其节点，`POST …/subscriptions/{id}/refresh` 立即更新。`update_hours` 为 0 时只手动更新。
- `POST /api/proxypool/import` `{"text":"vless://…\ntrojan://…"}` → `{"added":2,"total":3,"errors":["…"]}`，导入为手动节点，已有的节点跳过。
- `PUT /api/proxypool/nodes/{id}` `{"name","enabled"}`；`POST /api/proxypool/nodes/delete` `{"ids":[…]}` → `{"deleted":n}`
  （订阅里的节点下次更新会回来，长期不用请停用）；`POST /api/proxypool/nodes/test` `{"ids":[]}`（空 = 全部启用节点）
  → `{"results":{"node-…":{"ok":true,"ms":420,"ip":"…","loc":"JP","tested_at":"…"}}}`，结果随节点保存。
- 设置里自建代理的 `id` 不能以 `node-` / `sub-` 开头（留给订阅出口）。

## Stats（首页）

`GET /api/stats`
```json
{"sites": 2, "products": 15, "in_stock": 1, "watches": 3, "auto_watches": 2, "orders_24h": 0, "pending_challenges": 0, "events_24h": 12}
```
