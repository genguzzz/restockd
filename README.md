# restockd

自托管的 VPS 补货监控 + 自动锁单服务。单个 Go 二进制，内嵌 Vue 3 管理界面，SQLite 存储。

- 多站点监控：商品列表、规格、各周期价格、配置项、库存（数量）；无关注的站点自动降频（默认 1 小时，有人打开界面时立即刷新并改为 5 分钟）
- 关注规则：指定周期 / 配置 / 系统 / 优惠码 / 支付方式 / 价格上限 / 锁单次数
- 自动锁单：有货即用托管账号下单，生成**未支付**账单（不会自动付款），Telegram / 邮件 / Bark（iOS 推送）通知付款链接
- 支付二维码：锁单后从账单页 / 收银台提取支付宝、微信扫码串（usvps24、WHMCS 系、Blossom），随 Telegram / 邮件发图，界面可扫码、刷新或切换支付方式；取不到时用付款链接生成；二维码都在本机生成
- 账号托管：账号密码自动登录（会话失效自动重登，验证码走 Solver 链），或粘贴 Cookie（请求头 / Cookie-Editor JSON / cookies.txt）；会话滚动刷新自动回写，失效提醒
- 号池与巡检：关注可用「号池」，按顺序取第一个可用账号，账号出错自动换下一个并告警；定期（默认每小时）校验所有账号的登录状态
- 验证码：Turnstile / reCAPTCHA / hCaptcha / 图片验证码走 Solver 链（外部 HTTP 求解服务 → 人工收件箱，界面粘贴 token / Cookie）；Cloudflare 质询由出口层经同一出口的 FlareSolverr 处理，见[验证码求解](#验证码求解)
- 实时：SSE 推送事件、站点状态、订单、待处理验证

## 架构

```
cmd/restockd            入口：配置、首启预置站点、HTTP 服务
internal/domain         统一领域模型（Product / Price / Stock / Watch / Order ...）
internal/provider       Provider 接口与注册表
  ├─ whmcs              通用 WHMCS（Lagom / standard_cart），按商品组监控，购物车流程锁单
  ├─ dmit               dmit.io（定制 WHMCS dmit_cart_2020），全量机房 / 线路库存监控与自动锁单
  ├─ vmiss              app.vmiss.com（WHMCS Lagom2），自动发现全部商品组与新上架机型，监控与自动锁单
  ├─ bytevirt           bytevirt.com（WHMCS Lagom2），读整站目录 JSON 一次拿全部库存，锁单复用 WHMCS 流程
  ├─ zorocloud          my.zorocloud.com（WHMCS Lagom2），读官方库存接口 /stock.json，锁单复用 WHMCS 流程
  ├─ blossom            blossomhost.us（自研 JSON 商店），全量库存 / 预售监控与自动锁单
  ├─ missionhost        missionhost.org（Next.js 商店），/plans 页 JSON-LD 监控库存，邮箱验证码登录，结账生成 Stripe 付款页
  ├─ usvps24            usvps24.com（Laravel + Inertia），公开 JSON 监控，/cart/checkout 锁单
  ├─ blesta             通用 Blesta Order 插件（如 lowendrack.com），自动发现分组，监控与自动锁单（账号导入 Cookie）
  ├─ zjmf               智简魔方旧版前台（如云悠 yunyoo.cc），邮箱登录，购物车锁单（购物车页要过 Cloudflare 质询）
  ├─ paymenter          Paymenter（Livewire，如 AetherCloud 分步商店），Turnstile 登录，购物车锁单
  └─ htmlutil           表单序列化、金额 / 周期解析、验证码探测
internal/fetch          HTTP 客户端（直连或经代理）、FlareSolverr 客户端、质询 / 限流错误分类、Cookie 解析
internal/egress         出口层：直连与代理统一为「出口」，按优先级使用，连接失败 / 限流时回退并冷却（Pool 接口，可接代理池）
internal/solver         验证码 Solver 接口：Chain、External、FlareSolverr、ManualBroker
internal/engine         每站点调度协程（无关注站点按需降频）、快照 diff、关注匹配、锁单执行、账号会话与自动登录、通知、事件总线
internal/payqr          支付二维码：从收银台响应提取扫码串、链接校验、PNG 渲染
internal/notify         Telegram / SMTP / Bark，Hub 按事件类型过滤分发
internal/store          SQLite（WAL），JSON 文档存储
internal/api            REST + SSE + 内嵌静态资源（契约见 docs/api.md）
web/                    Vue 3 + naive-ui 前端
```

### 新增一个主机商

1. 新建 `internal/provider/<name>/`，实现 `provider.Provider`：
   - `Meta()`：Kind、能力声明、最短 / 默认轮询间隔、默认抓取方式、配置字段（前端据此自动生成表单）、可能出现的验证码类型
   - `Catalog(ctx, env)`：返回 `domain.Catalog`（商品、价格、库存、配置项）
2. 可选实现 `provider.Orderer`（`Quote` 算价 / 校验优惠码、`PlaceOrder` 锁单，`spec.DryRun` 时停在提交前）、
   `provider.SessionChecker`（校验 Cookie 是否有效）与 `provider.Authenticator`（用托管账号密码登录，Cookie 留在
   `env.Session`；会话失效时引擎自动调用并重试，实现方只需在失效时返回 `provider.ErrSessionExpired`）、
   `provider.PayQRResolver`（锁单后提取支付二维码，不实现时引擎用 `PayURL` 生成）。
3. 在 `init()` 中 `provider.Register(meta, factory)`，并在 `cmd/restockd/main.go` 里空导入。
4. 所有网络请求经 `env.Client.Do(ctx, env.Session, req)`；遇到验证码构造 `solver.Challenge` 交给 `env.Solver`。
   使用 WHMCS 的商家无需写代码，在「站点」页选 `whmcs` 填商品组即可。

## 本地开发

前端产物通过 `go:embed` 内嵌，首次 `go build` 前需先构建一次前端：

```bash
make web                        # npm ci + 构建 web/dist
make test                       # Go（-race）+ 前端单测
cd web && npm install && npm run dev   # 前端 http://localhost:5173，/api 代理到 8080
RESTOCKD_PASSWORD=dev go run ./cmd/restockd -debug
```

## 部署（Docker Compose，推荐）

一套 compose 带齐三个服务：restockd、[FlareSolverr](https://github.com/FlareSolverr/FlareSolverr)（Cloudflare 整站质询）、
[turnstile-solver](https://github.com/genguzzz/turnstile-solver)（Turnstile / reCAPTCHA v2 / 图片验证码）。
镜像发布在 GHCR，支持 amd64 / arm64。

```bash
mkdir restockd && cd restockd
curl -fsSLO https://raw.githubusercontent.com/genguzzz/restockd/main/compose.yml
curl -fsSL https://raw.githubusercontent.com/genguzzz/restockd/main/.env.example -o .env
sed -i "s/^SOLVER_TOKEN=.*/SOLVER_TOKEN=$(openssl rand -hex 24)/" .env
vi .env                         # 设置 RESTOCKD_PASSWORD，可选 RESTOCKD_PUBLIC_URL / TZ
docker compose up -d
```

- 界面只绑 `127.0.0.1:8080`（`.env` 里 `RESTOCKD_PORT` 可改），SSH 隧道访问：`ssh -L 8080:127.0.0.1:8080 <user>@<host>`，
  或在前面放 nginx / Caddy 反向代理（SSE 需要关闭缓冲）。
- 三个服务在同一 compose 网络里，求解服务不对外暴露端口。首次启动时 restockd 自动填好两个求解服务地址和 token；
  之后以界面「设置 → 验证码求解」里保存的值为准。
- 数据在命名卷 `restockd_restockd-data`（SQLite），备份：`docker compose cp restockd:/data ./backup`。
- 代理出口跑在宿主机上时，在设置里写 `socks5://host.docker.internal:<端口>`，并让代理监听 docker 网桥地址（不只 127.0.0.1）。
- 升级：界面「设置 → 版本与更新」或概览页的更新提示里一键升级。容器入口是 `restockd supervise`，它托管服务进程，把新版本下载到数据卷
  （`/data/upgrade/bin`，按 `checksums.txt` 校验），重启服务进程并等它就绪，失败自动换回；全程是容器里的普通用户，
  不需要挂 `docker.sock`。也可以照旧 `docker compose pull && docker compose up -d`：镜像自带的版本更新时优先用镜像的。
  固定版本把 `:latest` 换成 `:<版本>` 或 `:sha-<提交>`。

## 部署（systemd，单二进制）

从 [Releases](https://github.com/genguzzz/restockd/releases) 下载 `restockd-linux-amd64`（或 arm64，附 `checksums.txt`），
或自己构建：

```bash
make build                      # 生成 bin/restockd-linux-amd64
```

服务器上：

```bash
useradd --system --home /var/lib/restockd --shell /usr/sbin/nologin restockd
install -d -o restockd -g restockd -m 700 /var/lib/restockd
install -D -m 755 restockd-linux-amd64 /opt/restockd/restockd
install -D -m 600 restockd.env.example /etc/restockd/restockd.env   # 修改密码
install -m 644 restockd.service /etc/systemd/system/restockd.service
systemctl daemon-reload && systemctl enable --now restockd
```

默认只监听 `127.0.0.1:8080`，通过 SSH 隧道访问：`ssh -L 8080:127.0.0.1:8080 -p <port> <user>@<host>`。

### 在线升级

服务每 6 小时检查一次 GitHub 上的新版本，有新版本时概览页和顶栏会提示，「设置 → 版本与更新」里看更新日志、一键升级。
systemd 部署先装一次升级器（sudo 只用来写 systemd 单元，升级本身不以 root 运行）：

```bash
/opt/restockd/restockd install-upgrader          # 默认 -data /var/lib/restockd -service restockd
```

它装上 `restockd-upgrade.path`、`restockd-upgrade.service`，给 `restockd.service` 加一个 `Restart=always` 的 drop-in，
并把 `/opt/restockd` 交给 restockd 用户。点「升级」只是在数据目录写一个请求文件；升级器同样以 restockd 用户运行
（`NoNewPrivileges`、`ProtectSystem=strict`，只能写 `/opt/restockd` 和数据目录），自己从 GitHub 下载该版本，按
`checksums.txt` 校验并运行一次 `version`，把旧二进制留作 `restockd.prev` 后替换，给服务发 SIGTERM 由 systemd 拉起，
等新进程报告就绪；新版本没起来就换回旧的。主服务仍然写不了 `/opt/restockd`。
日志：`journalctl -u restockd-upgrade`。设 `RESTOCKD_UPDATE_CHECK=0` 可关闭自动检查。

### 发布新版本

1. 在 `CHANGELOG.md` 写好新版本一节（`## vX.Y.Z - 日期`），没有这一节发布会失败。
2. `git tag vX.Y.Z && git push origin vX.Y.Z`：release 工作流测试、构建 amd64 / arm64 二进制和 `checksums.txt`，
   以这一节为说明创建 GitHub Release；各实例随后检查到更新。

## 验证码求解

restockd 本身不带打码实现，自动登录 / 锁单遇到的验证码按下面两类处理（Docker Compose 部署已全部配好）。都不配也能用：验证码会进人工收件箱并推送通知，在界面粘贴 token 或 Cookie。

| 场景 | 服务 | 设置 → 验证码求解 |
| --- | --- | --- |
| Cloudflare 整站质询（5 秒盾，拿 `cf_clearance`） | [FlareSolverr](https://github.com/FlareSolverr/FlareSolverr) | `FlareSolverr URL`：compose 部署为 `http://flaresolverr:8191`，systemd 部署为 `http://127.0.0.1:8191`（`docker compose -f deploy/flaresolverr.compose.yml up -d`） |
| 页面里的 Turnstile / reCAPTCHA v2 / 图片验证码（登录、结算） | [turnstile-solver](https://github.com/genguzzz/turnstile-solver) | `外部求解服务 URL`：compose 部署为 `http://turnstile-solver:8192/solve`，单独部署按它的 README 为 `http://127.0.0.1:8192/solve`；`Token` = `SOLVER_TOKEN` |

站点走代理出口时，两者都经同一代理访问，token / Cookie 与下单请求同 IP。

外部求解服务也可以换成自己的实现（打码平台转换层等），协议：

```
POST <external_url>   Authorization: Bearer <token>
{"kind":"turnstile"|"recaptcha_v2"|"image", "site_key":"...", "page_url":"...", "action":"...",
 "invisible":true, "click":"#login", "proxy":"socks5://host:port", "image":"<base64>"}   // 按需出现
→ {"token":"...", "user_agent":"...", "cookies":"a=1; b=2"}   失败 → {"error":"..."}
```

`image` 的 `token` 是识别出的字符；`click` 表示站点只认真实点击该按钮生成的 token（见 turnstile-solver 的点击模式）。

## 代理订阅

「设置 → 代理订阅」可以添加机场订阅或粘贴节点链接（vless / vmess / trojan / ss / hysteria2 / tuic / anytls 等）。
restockd 内置 sing-box（不需要另装），每个节点变成一个出口，每个订阅还有一个「整组」出口（按顺序用组内节点，出问题自动换下一个）；
在站点、关注或默认出口优先级里直接选。订阅按设定的间隔自动更新，节点 ID 与本机端口不变。

- 节点入站只监听 `127.0.0.1`，端口从 23000 起（`RESTOCKD_PROXY_PORT_BASE` 可改），注意别和本机其它服务冲突。
- Docker 部署时 FlareSolverr 在另一个容器里，连不到 restockd 容器的 `127.0.0.1`：走 FlareSolverr 的站点（Cloudflare 整站质询）
  请选自建代理出口，或把 FlareSolverr 与 restockd 放在同一网络命名空间。
- 从源码构建需要带上 `-tags with_quic,with_utls`（`make` 已带），否则 Hysteria2 / TUIC / REALITY 节点启动不了。

## 注意

- `cf_clearance` 绑定 UA 与出口 IP：在本机浏览器复制的 Cookie 放到服务器上通常无效，Cloudflare 站点请用 FlareSolverr。
- Turnstile / reCAPTCHA 的 token 绑定目标站点域名且几分钟内过期；人工收件箱里的挑战需在过期前处理。
- 自动下单可能违反部分商家条款，请自行评估；本程序只生成未支付账单，不会付款。

## License

MIT
