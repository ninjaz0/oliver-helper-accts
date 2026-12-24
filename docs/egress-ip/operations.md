# 出口 IP 观测的部署与维护

[设计](README.md) · [验收记录](verification.md) · [接口](../api.md#出口-ip-观测)

没有开关，配置好入口后一直记录。生产环境必须配置入口。没有配置时服务端照常启动，供本地开发使用，但不签发观测票、不新建观测库，启动日志写「没有配置观测入口，出口 IP 没有在记录」，管理台的设备页显示同样的异常。客户端每 10 分钟左右再问一次，入口配好后自动开始，不用重新登录或重启。

只接受 0.7.0 起的客户端上报。旧版客户端没有构建号，请求时返回 426，不会产生记录。等待安装必需更新的客户端照常上报。

**首版只观测 IPv4**（2026-12-22 决定）。主站只有 IPv4 地址，可以直接兼作观测入口，不需要新域名、证书或网络改动。没有配置的地址族不会请求，也不会显示。

## 配置入口

1. **反向代理。** 在主站原有配置里加一行，用连接的真实来源覆盖专用请求头。其余不变。

   ```caddyfile
   accts.example.com {
       encode zstd gzip
       reverse_proxy 127.0.0.1:8787 {
           flush_interval -1
           header_up X-Accts-Exit {remote_host}
       }
   }
   ```

   nginx 在对应的 `location` 里加 `proxy_set_header X-Accts-Exit $remote_addr;`，并保留 `proxy_set_header Host $http_host;`。

2. **服务端环境变量。**

   ```sh
   ACCTS_EGRESS_V4=https://accts.example.com
   ACCTS_EGRESS_SOURCE_HEADER=X-Accts-Exit
   ACCTS_EGRESS_TRUSTED_PROXIES=127.0.0.1
   ```

3. **地区库。** 见[下文](#地区库)。可以后补，之前的记录显示「地区未知」。
4. **检查入口状态。** 首次自检成功时记录「IPv4 观测入口自检通过」，故障后检查成功时记录「IPv4 观测入口恢复正常」。入口自检和设备样本是两个独立信号。

先做第 1 步再做第 2 步。缺少第 1 步时，自检会报「反向代理没有覆盖客户端自带的来源请求头」或「没有写入来源地址」，样本不会入库。

另外注意三点。主站与客户端之间不能有会改变来源地址的 CDN。主站如开启访问日志，应排除 `/api/agent/egress/observe`，不记录来源地址和 `Authorization`。主站以后若发布 AAAA 记录，要改用单独的 `v4.` 名称，见[增加 IPv6](#以后增加-ipv6)，自检会提醒。

## 参数

每个参数都可以改用环境变量，名称为 `ACCTS_` 加大写参数名，例如 `-egress-v4` 对应 `ACCTS_EGRESS_V4`。同时给出时以参数为准。**生产环境用环境变量**：0.5.1 及更早的版本遇到不认识的参数会拒绝启动，不认识的环境变量则直接忽略，回滚不受影响。0.6 及以前的 `ACCTS_EGRESS_ENABLED` 已取消，留在环境里也不起作用。

| 参数 | 说明 |
|---|---|
| `-egress-v4`、`-egress-v6` | 两族各自的上报地址。只能是服务地址本身，或在它前面加 `v4.`、`v6.` 的名称，端口也要相同，否则客户端不予理会。没有配置的族不观测、不显示 |
| `-egress-source-header` | 反向代理写入来源地址的专用请求头。客户端直连本服务时留空。不接受 `X-Forwarded-For` 和 `Forwarded` |
| `-egress-trusted-proxies` | 允许写该请求头的代理地址或网段。与上一项必须同时给出 |
| `-egress-geo-db` | 地区库位置，默认 `<data>/geo/dbip-city-lite.mmdb` |
| `-egress-geo-install <文件>` | 检查并安装一个地区库后退出。运行中的服务在一分钟内换用新库 |

入口不是主站地址，也不是在主站地址前加 `v4.` 或 `v6.` 时，客户端不会使用。设置了 `ACCTS_PUBLIC_URL` 时，启动日志会给出提醒。

## 自检

启动 5 秒后及之后每 5 分钟，服务端按客户端的方式访问入口，核对解析、证书、转发、地址族，并故意带一个伪造的来源头，确认反向代理会覆盖它。发现问题时管理台显示原因，「错误」页也有记录。

服务器可能无法访问自己的公网地址，或不认识客户端使用的私有 CA。如果最近一分钟收到了有效样本，日志会说明「最近一分钟收到有效样本，自检未通过」，此时不记入口异常。同一状态只记一次。故障日志只列出域名解析、请求超时、TLS 握手或 TCP 连接等错误类别，省略请求地址、随机值和底层错误原文。

| 提示 | 处理 |
|---|---|
| 入口域名没有 A（AAAA）记录 | 补上对应记录 |
| 入口域名同时发布了另一地址族的记录 | 删掉多余的记录，或检查 CDN 是否自动添加 |
| 入口证书无效 | 检查证书是否覆盖该名称、是否过期 |
| 服务器无法连接此入口 | 检查监听、防火墙和该族的外部连通性 |
| 入口没有把观测请求转发到本服务 | 检查反向代理的路径和上游 |
| 反向代理没有写入来源地址、写入的来源地址无效或不唯一、没有覆盖客户端自带的来源请求头 | 改为覆盖写入唯一的专用头 |
| 反向代理没有保留入口域名 | 保留 `Host` |

## 地区库

地区查询使用本地文件。配置 CleanIP 密钥后，评分查询会把出口 IP 发给 CleanIP。每月从 [DB-IP City Lite](https://db-ip.com/db/download/ip-to-city-lite) 下载 MMDB，解压后安装：

```sh
accts-server -data /var/lib/oliver-accts -egress-geo-install dbip-city-lite-2026-12.mmdb
```

安装前会检查格式、双栈样本和版本，失败时保留原来的库。没有地区库、库损坏或超过 70 天未更新都不影响收样，只显示「地区未知」或过期提示。已有记录保留当时的地区和版本，换库不会改写历史。使用条件是在显示地区的页面注明 DB-IP 和 CC BY 4.0，管理台已包含。

## IP 评分和自动停用

规则见 [IP 观测、评分与自动停用](../ip-quality/README.md)。没有额外参数也能启动，两条规则默认「只观察」，在后台「电脑 → IP 观测」里改。

| 环境变量 | 说明 |
|---|---|
| `ACCTS_CLEANIP_KEY_FILE` | CleanIP 密钥文件，默认 `<data>/cleanip.key`。权限必须是 0600，属主是运行服务的用户，内容只有密钥一行。放好后不用重启 |
| `ACCTS_CLEANIP_LIMIT` | 每 30 天最多查多少个不同 IP，默认 500，和套餐一致 |
| `ACCTS_IP_REGION_AFTER`、`ACCTS_IP_SCORE_AFTER`、`ACCTS_IP_RESUME_AFTER` | 停用和恢复前的时长，默认 `2m`、`5m`、`1m`，范围 30 秒到 1 小时 |

- 没有密钥文件或权限不对时，启动日志写「没有可用的 CleanIP 密钥文件，暂不查询 IP 评分，地区规则照常」。
- 自动判断使用 IPv4。最近一次入口自检失败或超过 15 分钟，两条规则都停止判断。地区库不可用或超过 70 天只影响地区规则。每条规则连续 1 小时无法判断时，解除这条规则造成的停用。**地区库要每月更新。**
- 需要马上让所有人恢复：后台把两条规则改成「只观察」。
- 回退到 0.7.0 或 0.7.1：直接换回旧程序，停用自动失效，数据不用处理。

## 数据、备份与清理

- 出口地址历史和评分原文在 `<data>/egress.db`。主库记录停用、放行、变更和质保证据，确认和低分使用的证据含地址，保留到订单结束后 180 天。`/api/state` 只增加客户的停用提示或平台的待处理台数，不含出口地址。
- 记录滚动保留 180 天，每小时清理一次，查询时也按同一界限过滤。删除用户后其历史立即不可读，随后清除。
- 不要把 `egress.db` 放进长期备份。确需恢复旧副本时，直接用新版服务端打开即可，过期和已删除用户的记录在开放查询前就不可见，随后被清除。
- 普通备份应排除观测库及其附属文件。临时副本也须遵守原记录的 180 天期限，不能从备份时间重新计时。恢复数据时须先清除过期记录和已删除用户的历史。
- 查看记录在「记录 → 操作记录 → 查看出口 IP」，不含地址。没有配置入口时，已有的查看记录仍可查。

## 回滚

1. 观测出错不影响登录、派发和托管，不需要为它回退服务端程序。按[自检](#自检)的提示修好入口即可，客户端会自动恢复上报。
2. 如需把整个服务回退到 `0.5.1` 及更早版本：**若 0.5.2 运行期间已经执行过账号删除（主库存在 `deleted_at<>0` 墓碑或待处理的上游撤销队列），严禁直接用旧版二进制打开升级后的 `accts.db`**（旧版快照查询不过滤 `deleted_at` 且缺少撤销消费者）。整版回退必须按发布核验文档停服并恢复切换前备份的主库和用量库；`ACCTS_EGRESS_*` 环境变量和 `egress.db` 可保留。
3. 反向代理里加的那一行可以留着，不影响主站。

## 容量

2026-12-22 按两族同时观测，在 6 核 arm64 虚拟机上用真实服务端程序和模拟设备测得，未含 TLS 握手（由反向代理承担）：

| 场景 | 上报耗时 p50 / p99 | 丢失 | 服务端 CPU |
|---|---|---|---|
| 1000 台稳定运行，每秒 400 次 | 0.5 / 4 毫秒 | 0 / 24,000 | 约 0.23 核 |
| 1000 台每轮都换地址 | 0.6 / 6 毫秒 | 0 / 24,000 | 约 0.23 核 |
| 1000 台在同一瞬间启动 | 6 / 327 毫秒，最慢 0.48 秒 | 0 / 12,000 | 峰值内存 86 MB |

同时进行的设备状态查询和管理台快照没有变慢。地址段约 140 字节一条，1000 台每天各换 4 次地址，180 天约 0.1 GB。只观测 IPv4 时，每台全天在线的设备每天约产生 60 至 75 MB 的加密流量，按流量计费的网络需要留意。

## 以后增加 IPv6

观测和历史记录已支持 IPv6，配好入口即可启用，不用改客户端。自动评分和停用仍只判断 IPv4。

1. **域名。** 用两个单独的名称，`v4.` 只发布 A 记录，`v6.` 只发布 AAAA 记录，都直接指向反向代理。新增前先确认主域名有自己的解析记录。如果它只靠通配符解析，新增下级名称会让主域名失去解析。
2. **证书。** 两个名称都要有客户端信任的有效证书。
3. **反向代理。** 对这两个名称只放行 `POST /api/agent/egress/observe` 和 `GET /api/agent/egress/check`，其余返回 404。保留 `Host`，覆盖写入专用请求头，不重试上游，关闭访问日志。上游连接 1 秒、读写 3 秒，排队超过 1 秒的样本会被服务端丢弃。
4. **参数。** `ACCTS_EGRESS_V4=https://v4.accts.example.com`、`ACCTS_EGRESS_V6=https://v6.accts.example.com`。

nginx 示例：

```nginx
server {
    listen 443 ssl;
    listen [::]:443 ssl;
    server_name v4.accts.example.com v6.accts.example.com;
    ssl_certificate     /path/fullchain.pem;
    ssl_certificate_key /path/privkey.pem;
    access_log off;
    error_log  /var/log/nginx/egress.log crit;
    client_max_body_size 1k;

    location ~ ^/api/agent/egress/(observe|check)$ {
        proxy_pass http://127.0.0.1:8787;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Accts-Exit $remote_addr;
        proxy_set_header X-Forwarded-Proto https;
        proxy_next_upstream off;
        proxy_connect_timeout 1s;
        proxy_send_timeout 3s;
        proxy_read_timeout 3s;
    }
    location / { return 404; }
}
```

Caddy 示例：

```caddyfile
v4.accts.example.com, v6.accts.example.com {
	@egress path /api/agent/egress/observe /api/agent/egress/check
	handle @egress {
		reverse_proxy 127.0.0.1:8787 {
			header_up X-Accts-Exit {remote_host}
			header_up X-Forwarded-Proto https
			transport http {
				dial_timeout 1s
				response_header_timeout 3s
			}
		}
	}
	respond 404
}
```

以上示例和「配置入口」一节的 Caddy 配置都用真实程序（nginx 1.26、Caddy 2.6）跑通了自检。
