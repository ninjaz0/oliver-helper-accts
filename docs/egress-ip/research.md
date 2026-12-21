# 出口 IP 调研与本地验证

2026-12-21 · Oliver ACCTS · 基线 `faee624`。首批三组 GPT-6.3 Astra 分别核对来源地址、定时更新、网络切换。后续三组复核运行时、双栈入口、地区与保留。下列链接指向调研时阅读的版本。[设计讨论稿](README.md)和 [30 项验收清单](risks.md)另列。

## 先分清观测对象

服务器只能说明它的可信入口收到这一次请求时看到了哪个源地址。公司网关、VPN、按应用或域名分流、多出口负载均衡都可能让另一条连接得到不同结果。即使在同一设备、同一秒请求两个站点，其中一个结果也不能证明另一个站点看到了相同 IP。客户端选定代理后，请求新建连接也无法控制远端代理怎样转发。

本次确定观测 ACCTS 入口。ACCTS 当前分发登录态，不承载所有模型请求。指定探测站点只证明到该站点的路径。采样无需读取对话、浏览历史、网卡列表、Wi-Fi 名称或地理位置。

## 11 个开源项目的取舍

| 项目 | 核实的做法 | 对 ACCTS 的意义 |
|---|---|---|
| [echoip / ifconfig.co](https://github.com/mpolden/echoip/blob/27646b3c4c39041baf8734063e87e71d46f53362/http/http.go#L85-L133) | `ipFromRequest` 可按开关先读取查询参数，再读指定头，最后取连接对端。 | 可借鉴单次请求观测。客户端自填地址适合查询工具，不能作为设备观测证据。 |
| [ifconfig.io](https://github.com/georgyo/ifconfig.io/blob/f3604f8b31a0de7650c814235be07c3b07dbcfd0/handler.go#L358-L375) | `clientAddr` 先解析对端并规范化，仅在对端可信时读取配置头的首项。 | 先核对对端。读取首项需要上游保证清洗，否则不能直接信任。 |
| [Caddy](https://github.com/caddyserver/caddy/blob/5e8b49ad6fd12e6509f48b92b66b8c1416917f09/modules/caddyhttp/server.go#L1972-L2001) | 严格模式从右向左剥离可信代理，跳过坏值，无结果时回退对端。 | 适合在已知拓扑的边缘处理多跳。必须验收头缺失或损坏时不会把 CDN 或反代地址报成出口。 |
| [chi](https://github.com/go-chi/chi/blob/7a71d40988a63728d8a700c0667325ed29fd3933/middleware/client_ip.go#L121-L150) | `ClientIPFromXFF` 先核对对端，再逐跳检查，遇到无法解析的边界值就留空。 | 可信证据不足时标为未知。无需为此替换现有路由框架。 |
| [ddns-go v6.18.3](https://github.com/jeessy2/ddns-go/blob/9c27726595f05225de653fa480918f8e7a1280d0/util/http_client_util.go#L245-L328) | 区分 tcp4 和 tcp6，检测可禁用代理与复用。[RunTimer](https://github.com/jeessy2/ddns-go/blob/9c27726595f05225de653fa480918f8e7a1280d0/dns/index.go#L41-L60) 在完成后再等待。 | 借鉴独立连接，保留 ACCTS 代理。完成后才等 5 秒会叠加请求耗时。 |
| [ddns-updater v2.10.0](https://github.com/qdm12/ddns-updater/blob/64996182d84adfeb7a873ea32f76b50918f90970/internal/update/service.go#L407-L440) | [启动时主动触发](https://github.com/qdm12/ddns-updater/blob/64996182d84adfeb7a873ea32f76b50918f90970/cmd/ddns-updater/main.go#L240-L247)，单个循环处理周期、手动更新和取消。 | 首次立即采样，之后一条调度线，不把每个刻度都变成一个并发请求。 |
| [ddclient v4.0.0](https://github.com/ddclient/ddclient/blob/d6da6b878de4c12402fdc954249f5a7cef32e638/ddclient.in#L3644-L3742) | `nic_updateable` 区分最近尝试、成功、失败后的等待和强制更新，分别比较 v4 与 v6。 | 将成功观测与尝试分开，本次按族独立比较每一次地址变化。DNS 服务的冷却时间不适合五秒采样。 |
| [Tailscale v1.82.5](https://github.com/tailscale/tailscale/blob/v1.82.5/net/netcheck/netcheck.go#L684-L706) | netcheck 分别跟踪两族地址，比较不同目的地的 IPv4 地址端口组合。[netmon](https://github.com/tailscale/tailscale/blob/v1.82.5/net/netmon/netmon.go#L386-L410) 将连续事件合并。 | UDP STUN 的映射含端口，不能替代指定 HTTPS 目标。首版以轮询覆盖静默换址，事件监听留待有需求时再加。 |
| [Syncthing v1.29.5](https://github.com/syncthing/syncthing/blob/v1.29.5/lib/discover/global.go#L101-L142) | 通告客户端与查询客户端分开，通告禁复用、配置 TLS 会话缓存，处理[服务端指定的等待](https://github.com/syncthing/syncthing/blob/v1.29.5/lib/discover/global.go#L288-L319)。 | 借鉴独立客户端。其低频通告不能证明高频采样的成本可接受，TLS 恢复另测。 |
| [Go 1.26.0](https://github.com/golang/go/blob/go1.26.0/src/net/http/transport.go#L188-L193) | 可关闭 HTTP 连接复用。拨号时会[分离请求的取消信号](https://github.com/golang/go/blob/go1.26.0/src/net/http/transport.go#L1516-L1550)，[清理空闲连接](https://github.com/golang/go/blob/go1.26.0/src/net/http/transport.go#L893-L919)也处理已无人等待的拨号。 | 网络预算要约束底层拨号、代理 CONNECT 和 TLS 握手，结束时只清理采样专用资源。 |
| [curl 8.13.0](https://github.com/curl/curl/blob/curl-8_13_0/lib/url.c#L3550-L3559) | 强制新建连接时，还区分后续重定向和认证过程。 | 固定目标并禁跳转，避免探测流量与认证材料转到其他站点。 |

[NGINX realip](https://nginx.org/en/docs/http/ngx_http_realip_module.html#real_ip_recursive)、[Caddy 可信代理说明](https://caddyserver.com/docs/caddyfile/options#trusted-proxies-strict)和 [MDN 转发头说明](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/X-Forwarded-For#selecting_an_ip_address)用于确认信任边界。Go 的 [IsGlobalUnicast](https://pkg.go.dev/net/netip#Addr.IsGlobalUnicast) 也会接受私网和 ULA。需要同时参考 IANA [IPv4](https://www.iana.org/assignments/iana-ipv4-special-registry/) 和 [IPv6](https://www.iana.org/assignments/iana-ipv6-special-registry/) 特殊用途表。时间行为参见 [Go Ticker](https://pkg.go.dev/time#NewTicker) 与 [HTTP Retry-After](https://www.rfc-editor.org/rfc/rfc9110.html#section-10.2.3)。

## 首轮四个隔离实验

使用本机 Go 1.26.0、Darwin arm64，在临时目录用标准库与项目测试库运行以下实验，未使用真实账号或查询外部 IP。实验只反映本机条件。

1. 两个 `httptest.NewTLSServer` 分别回 A 和 B。始终向同一 URL 串行发四个 HTTP/1.1 POST，每次读取并关闭响应体。通过自定义 `DialContext` 把当次新拨号目标依次设置为 A、B、B、A。允许复用时只拨号一次，读到 AAAA。禁用复用时拨号四次，读到 ABBA。这只验证新拨号能跟随模拟路由，不包含 VPN、操作系统代理或 CDN 的真实转发。
2. 让专用 Transport 的模拟拨号器等待上下文取消。在进入拨号后取消请求，等待 `Do` 返回，观察拨号是否仍活着，再调用该 Transport 的 `CloseIdleConnections`。连续 10 次均出现请求已结束、拨号仍活跃，清理后拨号才退出。实现时还需验证真实 DNS、代理握手及极慢响应下的取消和资源回收。
3. 取预热的临时 SQLite 测试库，使用 Go 测试覆盖文件注入测量，构造一个租户、1,000 台设备和 1,000 个有效共享授权。每次依次执行现有的 `LookupActiveDeviceByTokenHash` 和 `CheckActiveGrantValid`。连续五组、每组一万次串行，平均每对查询 33.45 至 40.33 微秒。每组再模拟 200 个并发调用，整批耗时 8.48 至 9.48 毫秒。人为占住数据库唯一连接 150 毫秒后，一对查询需约 151 至 153 毫秒。实验不含生产数据、预算规则、网络与其他写入负载，也未测试将来新增的查询。结果支持先评估限时只读查询，不能推导线上容量。
4. 两组各 300 个连续串行的全新回环 TLS 1.3、HTTP/1.1 连接，使用 Go 测试证书、模拟 Bearer 和会话请求头、空 POST 和 204 响应。统计客户端套接字读写的双向字节。关闭 TLS 会话缓存时合计 1,341,228 字节。开启仅限此测试客户端的会话缓存时，仍有 300 次新建连接，299 次恢复 TLS 会话，合计 1,086,191 字节。按全天 17,280 次线性折算约为 73.68 和 59.67 MiB。这个量级排除了 TCP/IP、DNS、代理、重传、生产证书链与客户端证书开销。实际环境的恢复率、能耗、流量需分平台测量。

## 当前项目的约束

- [Core.run](../../internal/agent/core.go) 已持有状态锁。macOS 可只退界面，Windows 托盘进程持有 Core。[CLI run](../../cmd/accts-agent/main.go) 仍有直接调用旧版 Daemon 的入口，不能假设都走 V2。
- [V2 连接](../../internal/agent/stream_v2.go) 的握手成功和本机应用凭据成功是两个时点。后者可参考 [activateUsage](../../internal/agent/usage_bridge.go)。本次按 ACCTS 登录运行，两者都不作为启动条件。`apply` 自己的子上下文在成功后也会被取消，不能直接作为轮询循环的生命周期。
- [代理](../../internal/agent/proxy.go) 支持环境变量和系统手动设置，系统缓存 2 秒，无 PAC 解释器。Go [环境代理](https://github.com/golang/go/blob/go1.26.0/src/net/http/transport.go#L964-L976) 有进程级缓存。[设备 HTTP 客户端](../../internal/agent/identity.go) 含 Bearer 包装、mTLS、自定义 CA 和拒绝跳转，默认超时长于采样间隔。
- [认证入口](../../internal/server/agent_gateway.go) 同时注册于主站和专用网关。`writeAgentFrame` 对带 decision 的包手工组装字段，若新增 WS 协商能力须覆盖真实序列化。当前建议独立 HTTP 协商。[现有 clientIP](../../internal/server/reports.go) 用于问题反馈，开启代理信任时只看最右 XFF 或 X-Real-IP，不能直接当通用可信链解析器。[反馈存储](../../internal/store/reports.go)会保存上报时的地址，不能用于高频探测。
- [Hub](../../internal/hub/hub.go) 的连接号在进程内递增，同一连接可换授权。[授权检查](../../internal/store/lifecycle.go) 和展示在线采用独立时间，两者均不应由 IP 更新。[主库连接上限为 1](../../internal/store/store.go)，[设备认证](../../internal/store/devices_grants.go) 目前按 token 摘要或证书指纹查询该库。
- [管理员设备表](../../web/admin/app.js) 使用[通用快照轮询](../../web/api.js)，一次请求结束后约 8 秒再刷新。服务器每 5 秒收到样本与页面更新是两个时钟。完整 IP 不宜混入租户也能读取的通用快照。

## 按已确认规则追加的核验

### 应用生命周期

[macOS 宿主](../../clients/desktop/host_darwin.go)在无后台进程时可通过 `inspect-cloud` 执行单次只读查询。只挂 [Core](../../internal/agent/core.go) 会漏掉已登录、界面开着但未托管的情况。建议用按需只读辅助进程接棒。仅靠 WS 会漏掉正常的非托管时段。检查 [IPC](../../internal/agent/ipc.go) 与 [设备存储](../../internal/store/devices_grants.go) 后，明确账号登录、业务授权与进程代次要分开处理。

首轮实验 3 测的两次查询包含共享授权校验。最新方案不依赖授权。新查询需单独验证设备、租户、会话与超时，原测量仅说明单连接的排队风险。

### 地址族、代理与入口

- 2026-12-21 对默认主机 `accts.nevas.dev` 用本机 `dig` 和 Google Public DNS 的 DNS-over-HTTPS 分别查 A、AAAA。返回成功，有 A，没有 AAAA 答案。未向生产观测 URL 发送探测，未验证源站 IPv6 链路，也未变更任何记录。正式接入前要重新查对两个观测主机、证书和外部连通性。
- 用本机 Go 1.26.0 的两个 `httptest` TLS 入口，分别绑定 `127.0.0.1` 和 `::1`，分别按服务端收到的连接对端判族。从同一基准在 0、5、10 秒并行发三轮新 POST，三轮完成于约 0.003、5.009、10.010 秒，累计拨号 2、4、6 次。每轮均收到 v4 和 v6。回环只用于验证传输，生产地址过滤会拒绝回环。
- 让仅监听 IPv4 的本地 HTTP CONNECT 代理转发到 IPv6 TLS 入口。将到代理的拨号强制为 `tcp6` 时连接失败，使用正常 TCP 到代理时入口确认 IPv6。解释见 [Go Transport 代理握手](https://github.com/golang/go/blob/go1.26.0/src/net/http/transport.go#L1815-L1885)和 [SOCKS5 目标地址格式](https://www.rfc-editor.org/rfc/rfc1928.html#section-4)。此处未实测 SOCKS、真机 VPN 或公网转换网络。
- 使用单族域名仍需检查 [DNS64 合成](https://www.rfc-editor.org/rfc/rfc6147.html#section-5.1)、[CDN 自动发布 IPv6](https://developers.cloudflare.com/network/ipv6-compatibility/) 和[代理原始 IPv6 头](https://developers.cloudflare.com/fundamentals/reference/http-headers/#cf-connecting-ipv6)。最终判断依据是受信入口原始源地址。代理解析、DNS 分流与站点策略都可能影响结果。
- 首轮实验 4 的单族数据乘二，粗略对应每台双栈全天约 147.36 或 119.34 MiB。新票据、证书、传输层报文及代理成本都未测量，不能用来承诺上限。

### 地区库与保留

候选 [DB-IP City Lite](https://db-ip.com/db/download/ip-to-city-lite) 提供每月离线库，支持 [IPv4 与 IPv6](https://db-ip.com/db/format/ip-to-city-lite/csv.html)。按 [MMDB 字段](https://db-ip.com/db/format/ip-to-city-lite/mmdb.html)读取国家、行政区和城市，Go 侧可评估 [maxminddb-golang v2](https://pkg.go.dev/github.com/oschwald/maxminddb-golang/v2)。若采用，页面标明 DB-IP、[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)、版本和字段处理。替代的 [GeoLite City](https://dev.maxmind.com/geoip/docs/databases/city-and-country/) 须另核[数据库授权和旧版本处理](https://www.maxmind.com/en/geolite/eula)。本轮没有下载或随仓库分发地址库，地区精度尚未抽样。

本机 SQLite 3.53.1 内存库插入 100,000 条合成地址段。使用整数映射键，IPv4、IPv6 二进制各半，首末毫秒、地区三字段、库版本，另建用户历史、设备族历史和过期时间三个索引。用新增页数乘页大小除以行数，约 **137.30 字节／段**。该结果只用于数量级估算，未含映射表、真实地名长度分布、开放断档、运行状态、WAL、复制或备份。设备每天 4 段是假设，不是来自用户的使用数据。

### 原型检查

在仅含示例数据的 [HTML](admin-preview.html) 上注入测试时钟和临时交互断言。320、360、390、728、1024 像素宽度均通过同一组 25 项检查，包含明暗外观、5 秒定时器、保持展开、首末时间、条件筛选、翻页、空态、换址、断档、同址恢复、切换用户、跨 180 天边界的地址段和滚动断档、长 IPv6 和横向溢出。测试代码未写入原型。这里没有运行真实产品的 [30 项验收](risks.md)。
