# 出口 IP 观测的部署与维护

[设计](README.md) · [验收记录](verification.md) · [接口](../api.md#出口-ip-观测)

默认关闭。不配置入口时，服务端不发票、不建库，管理台不出现相关内容，客户端每 10 分钟左右询问一次是否已启用。

## 参数

每个参数都可以改用环境变量，名称为 `ACCTS_` 加大写参数名，例如 `-egress-v4` 对应 `ACCTS_EGRESS_V4`。同时给出时以参数为准。**生产环境用环境变量**：0.5.1 及更早的版本遇到不认识的参数会拒绝启动，不认识的环境变量则直接忽略，回滚不受影响。

| 参数 | 说明 |
|---|---|
| `-egress-v4`、`-egress-v6` | 两族各自的上报地址，如 `https://v4.accts.example.com`。只配一个时，另一族显示「入口未配置」 |
| `-egress-enabled` | 默认 `true`。设为 `false` 时停止发票和收样，隐藏管理页，已有记录继续按期清理 |
| `-egress-source-header` | 反向代理写入来源地址的专用请求头。客户端直连本服务时留空。不接受 `X-Forwarded-For` 和 `Forwarded` |
| `-egress-trusted-proxies` | 允许写该请求头的代理地址或网段。与上一项必须同时给出 |
| `-egress-geo-db` | 地区库位置，默认 `<data>/geo/dbip-city-lite.mmdb` |
| `-egress-geo-install <文件>` | 检查并安装一个地区库后退出。运行中的服务在一分钟内换用新库 |

客户端只信任服务地址本身，或在它前面加 `v4.`、`v6.` 的名称，端口也要相同。使用独立 mTLS 端口的命令行设备，入口须在同一端口，否则启动日志会给出提醒。

## 入口的要求

1. **域名。** `v4.` 只发布 A 记录，`v6.` 只发布 AAAA 记录，都直接指向受控的反向代理，不经过会改变地址族或来源地址的 CDN。
2. **证书。** 两个名称都要有客户端信任的有效证书。
3. **反向代理。** 对这两个名称只放行 `POST /api/agent/egress/observe` 和 `GET /api/agent/egress/check`，其余返回 404。保留 `Host`，用连接的真实来源**覆盖**专用请求头，不重试上游。
4. **日志。** 关闭这两个路径的访问日志，错误日志不得含来源地址、`Authorization` 或响应体。
5. **限时。** 上游连接 1 秒、读写 3 秒。排队超过 1 秒的样本会被服务端丢弃。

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

两份示例都用真实程序（nginx 1.26、Caddy 2.6）跑通了下面的自检，并确认这两个名称上的其他路径均返回 404。

对应的服务端环境变量：

```sh
ACCTS_EGRESS_V4=https://v4.accts.example.com
ACCTS_EGRESS_V6=https://v6.accts.example.com
ACCTS_EGRESS_SOURCE_HEADER=X-Accts-Exit
ACCTS_EGRESS_TRUSTED_PROXIES=127.0.0.1
```

### 自检

启动 5 秒后及之后每 5 分钟，服务端按客户端的方式访问两个入口，核对解析、证书、转发、地址族，并故意带一个伪造的来源头，确认反向代理会覆盖它。发现问题时管理台显示原因，「错误」页也有记录。

服务器可能无法访问自己的公网地址，或不认识客户端使用的私有 CA。只要最近一分钟收到过该族的有效样本，这两种情况不算异常。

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

服务端不访问第三方。每月从 [DB-IP City Lite](https://db-ip.com/db/download/ip-to-city-lite) 下载 MMDB，解压后安装：

```sh
accts-server -data /var/lib/oliver-accts -egress-geo-install dbip-city-lite-2026-12.mmdb
```

安装前会检查格式、双栈样本和版本，失败时保留原来的库。没有地区库、库损坏或超过 70 天未更新都不影响收样，只显示「地区未知」或过期提示。已有记录保留当时的地区和版本，换库不会改写历史。使用条件是在显示地区的页面注明 DB-IP 和 CC BY 4.0，管理台已包含。

## 数据、备份与清理

- 观测数据只在 `<data>/egress.db`，不进主库、用量库和 `/api/state`。
- 记录滚动保留 180 天，每小时清理一次，查询时也按同一界限过滤。删除用户后其历史立即不可读，随后清除。
- 不要把 `egress.db` 放进长期备份。确需恢复旧副本时，直接用新版服务端打开即可，过期和已删除用户的记录在开放查询前就不可见，随后被清除。
- 升级前的备份如包含该文件，请与主库备份同样按 180 天内销毁。
- 查看记录在「审计 → 出口 IP 查看记录」，不含地址。

## 停用与回滚

1. 设 `ACCTS_EGRESS_ENABLED=false` 并重启。服务端立即停止发票和收样，管理页隐藏，客户端在一轮内停止上报，之后约每 10 分钟询问一次。
2. 需要退回旧版本时直接换回旧程序，环境变量和 `egress.db` 可以留着。客户端遇到旧服务端会记一行日志，约每 30 分钟再试，登录和托管不受影响。
3. 入口域名和证书可以最后再撤。

## 容量

2026-12-22 在 6 核 arm64 虚拟机上用真实服务端程序和模拟设备测得，未含 TLS 握手（由反向代理承担）：

| 场景 | 上报耗时 p50 / p99 | 丢失 | 服务端 CPU |
|---|---|---|---|
| 1000 台稳定运行，400 次/秒 | 0.5 / 4 毫秒 | 0 / 24,000 | 约 0.23 核 |
| 1000 台每轮都换地址 | 0.6 / 6 毫秒 | 0 / 24,000 | 约 0.23 核 |
| 1000 台在同一瞬间启动 | 6 / 327 毫秒，最慢 0.48 秒 | 0 / 12,000 | 峰值内存 86 MB |

同时进行的设备状态查询和管理台快照没有变慢。地址段约 140 字节一条，1000 台每天各换 4 次地址，180 天约 0.1 GB。每台设备每天约产生 120 至 150 MB 的加密流量，按流量计费的网络需要留意。
