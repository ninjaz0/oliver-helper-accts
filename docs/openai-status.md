# OpenAI 出故障时告诉大家（方案）

只在 ChatGPT 登录或 Codex 受影响时显示一行。点整行看 [OpenAI 官方状态页](https://status.openai.com/)。不弹窗、不发系统通知、不改账号或换号逻辑。正常、加载中、恢复后都不占位置。

**建议拍板**　用「OpenAI 官方故障，Codex 暂时用不了，请稍后再试」和「OpenAI 官方故障，ChatGPT 登录可能变慢」。官方只提供整体情况，不能断言「和你的账号无关」。仅当官方明确说在修复时才写「正在修复」。恢复后直接撤下，避免再打扰一次。

## 服务器怎么判断

2026-12-26 匿名实测。[摘要](https://status.openai.com/api/v2/summary.json) 返回 JSON，含 page、总状态和 components（id、name、status），本次没有事件列表。[事件](https://status.openai.com/api/v2/incidents.json) 返回最近 25 条，含 id、name、status、impact、updated_at、incident_updates，本次没有组件 ID。[仅未解决事件](https://status.openai.com/api/v2/incidents/unresolved.json) 返回 404。更新随事件推进，[一次 Codex 事件](https://status.openai.com/incidents/01MA5BNV2RZZF6BR4WXDGV5ECD) 前三条消息相隔约 12、20 分钟，[登录事件](https://status.openai.com/incidents/01M94FTRJS73YW2AP7XEB4WSES) 相隔约 84 分钟。未找到固定更新周期、可用性保证或公开调用配额。响应要求每次重新验证缓存，未给限流数值。

- 全站共用一个后台任务，每 60 秒取摘要，目标异常才取事件。固定官方地址，不带身份、Cookie 或业务数据，不访问登录、额度接口。5 秒超时，失败逐步退到 15 分钟，遇 429 按 Retry-After 延长等待，最多 24 小时。关闭后再开启立即重新读取。
- 按官方页面分组核对 ID 和名称。只认 ChatGPT 下的 Login（`01JMXBNJXG1S2D9V65P1ZZTD94`）、Codex in ChatGPT Desktop，以及 Codex 下的网页版、API、CLI、VS Code 扩展。忽略同名的 API 登录、一般对话、其他产品和维护。未结束事件的标题须明确提到 ChatGPT 登录或 Codex，仅正文提及不报。Codex 标题含 review、reviews 或 cloud 时跳过。正文只排除明确描述代码审查或云端任务的内容，提到云服务商不影响判断。标题或最新进展指明单端时，必须与该端异常相符。只提到 Codex 时，单端异常点明该端，多端异常统一写「Codex」，在 `components` 列出全部匹配的异常组件。
- 只接收排查中、已定位、监测中的事件。对应组件全部为 `major_outage` 且标题明确不可用才标红。`partial_outage`、`degraded_performance` 或恢复观察用橙色，仅明确延迟才写「变慢」。多起取最严重的，平级取最近更新。解决或组件恢复立即撤下。
- 读失败、格式或枚举异常、来源响应已旧，立即撤自动提示。同一组件恰有一条明确点名且未过期的事件时优先采用它，笼统事件仍可覆盖其他组件。其余有冲突或已满 2 小时未更新的组件单独跳过。未解决却带有解决时间的事件单独跳过。结合响应 Date、Age 和本次成功读取时间，自动提示最多保留 3 分钟，成功复核才续期，不用页面上次改动时间判断。后台「记录」同一问题只记一次，含原因和时间，恢复后重置。漏报可手动补，误报可隐藏本次事件 ID，直到明确解决，不挡新事件。

## 显示条、体检和管理

网页首页导航下、客户端账号标题下、托盘电脑名下共用一个区域。故障在前，公告在后，各最多一条，不轮播，不挤掉本机错误。左图标、中间一句话、右侧外链箭头或公告详情和关闭键。窄屏用短句，放大字体可换行。

| 随已有 `/api/state`、`/agent/v1/state` 返回的可选字段 | 约定 |
| --- | --- |
| `banners[]` | `id, revision, kind, level, text, compactText, action, dismissible, expiresAt`。纯文本，时间用 RFC3339。故障 `incident / degraded 或 outage / openai_status`，不可个人关闭。公告 `announcement / normal 或 important / detail`，按版本关闭。客户端按动作打开固定官网或公告详情，不执行传入网址。 |
| `openaiStatus` | 与有效故障条同源，含 `id, scope, components, level, source, text, expiresAt`。范围为 `chatgpt_login` 或 `codex`，来源为 `official` 或 `manual`。一键体检按功能与组件匹配，命中直接显示结论，保留明确的本机问题。网页版单独异常不能解释命令行失败。缺失或过期不下结论，按服务器时间清除，离线、换用户立即清空。切回标签页时先检查有效期，保留仍有效的提醒并刷新。 |

后台「电脑 → 公告」上半页是「OpenAI 故障」，下半页是「公告」。故障提醒范围可选关闭（默认）、内测或全部。管理员可手动选范围、程度、改一句话、预览、发布和提前结束。发布和修改需要近期身份验证，提前结束不用。手动优先，发布默认 1 小时，修改默认保留原结束时间，也可重新选择时长。到期或提前结束恢复自动。独立于抓取故障，标「管理员提醒」，不冒充官方。操作记审计。

**分批上线**　服务器、网页和后台可先上。只新增一张设置表保存范围、手动内容、截止时间和隐藏的事件，旧版忽略，回退保留表。自动结果仅存内存，重启重新读取。桌面后台、账号页、托盘和体检等 0.7.4 后的客户端，旧版看网页。实现时同步更新接口文档。

**验收**　用假响应离线回放两种 Login、无关产品、两档故障、并发事件、恢复、超时、429、坏格式和过期。核对内测范围、手动覆盖和撤下、公告共存、体检一致、断网唤醒、窄屏深浅色、旧端兼容及数据库升级回退。
