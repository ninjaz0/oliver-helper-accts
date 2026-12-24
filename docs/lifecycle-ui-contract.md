# 生命周期 Stage 3 · 外壳与前端接口约定

> 本文说明 [后台运行与恢复](agent-lifecycle.md) 的桌面端接口。Core 提供状态和操作，外壳负责窗口与系统设置，前端按快照显示结果。

## 1. 快照：`view.lifecycle`

`agent.SnapshotView` 新增 `Lifecycle LifecycleView \`json:"lifecycle"\``，由 `BuildSnapshotView` 从 `LocalSnapshot.Lifecycle` 推导：

```jsonc
{
  "state": "idle",            // idle | hosting | stopping | stopped | pending_return | conflict | incompatible | server_upgrade
  "statusLine": "",          // 一行状态，可空。例：「本机已停止，联网后需打开 ACCTS 完成归还」「归还结果待核实」
  "stopProgress": "",        // "" | running | unconfirmed | done
  "stopProgressText": "",    // 例：「正在停止托管…」「尚未确认停止」
  "pendingReturn": null,     // 或 {"text": "…", "tone": "warn|danger", "canRetry": true, "contactAdmin": false}
  "desktopPhase": "",       // 可省略。install | personal | cleanup | reopening | waiting_install | waiting_personal | waiting_cleanup | open_failed
  "conflicts": [],           // [{"home": "~/.codex", "text": "登录或配置已变化，无法确认归属，已保留现场"}]
  "longOfflineHint": "",     // 「长时间离线可能需要重新授权，建议先归还」或 ""
  "readOnly": false,         // true 时前端禁用切换/停止/更新等写操作，只保留诊断导出与退出
  "readOnlyText": "",        // 例：「后台版本不兼容，请重新安装 Oliver ACCTS」「服务端需要升级」
  "canEnableHosting": true   // 是否允许用户重新开启托管（无冲突、无待归还）
}
```

桌面快照另含 `hostRevision`，按读取发起或推送入队顺序编号。前端忽略较早的结果。`stale` 或 `busy` 时保留已知状态并转为只读，重新读取后核对结果。登录目标由 `serverUrl, serverSource, serverEditable` 指明。

切换账号、归还和退出登录分别调用 `switch_account_if_match`、`return_if_match` 和 `logout_if_match`，把确认时的 `version` 作为 `expectedVersion`。更改目录调用 `set_codex_homes_if_match`，传 `homes` 和基于 `homesVersion` 的 `expectedVersion`。版本过期须刷新后重新确认。

托管已停止时，选择云端账号会重新开启托管。宿主在 `switch_account_if_match` 中附 `hostingIntent`（`session` 或 `auto`），Core 在同一次操作锁内先核对 `expectedVersion`，再开启托管并切换。不要先单独调用 `set_hosting_intent`，它会使已确认的版本失效。停止托管、重试归还和修改专用目录同样提供 `stop_hosting_if_match`、`retry_pending_return_if_match` 和 `update_preferences_if_match`。

`view.notices` 提供按优先级排列的提示；冲突、待归还、只读三类同时也在 `notices` 中给出（tone: danger/warn），前端不必自行排序。三类提示使用固定 `id`：`lifecycle_conflict`、`lifecycle_pending_return`、`lifecycle_readonly`，前端据此与生命周期卡片去重。

RC2 由两个窗口共用 `desktop_transition` 提示。等待应用退出时显示「重试」或「重试清理」，普通切换可选「稍后」，重新打开窗口后恢复提示。重开失败时显示「打开 ChatGPT」。这些操作调用 `retry_desktop`，按后台当前阶段执行，不从前端接收应用路径或凭据。等待期间保留归还数据，隐藏重复的进度卡和暂清提示。文件归属冲突优先于应用退出提示。

在 Windows 上，外部关闭请求可能跳过 ChatGPT 的运行任务确认，等待提示需说明重试会重启并中断任务，也可按 `Ctrl+Q` 退出。ChatGPT 正在运行且本机尚未托管时，`view.restartsDesktop` 为真。独享账号卡在「一键上号」下方说明会重启，其他用户看到最低优先级的 `desktop_restart` 提示。已经托管时 `view.restoreRestartsDesktop` 为真：添加、移除凭据目录或更换主目录、恢复原登录和退出登录前，须在确认框说明会重启并中断任务，取消则不做任何改动。

## 2. 桌面状态：`get_desktop_state().background`

```jsonc
"background": {
  "kind": "embedded",        // embedded（Windows 进程内 Core）| service（macOS 系统后台）| session（macOS 会话子进程）| none（未连接任何 Core）
  "supported": true,         // macOS 仅在 .app 内运行且系统 ≥13 时为 true；Windows 恒为 false（没有独立后台开关）
  "systemStatus": "notRegistered", // enabled | requiresApproval | notRegistered | unconfirmed | notFound | unsupported
  "enabled": false,          // 用户是否开启「登录 Mac 后在后台保持托管」
  "connected": true,         // 与 Core 的 IPC hello 是否成功
  "statusText": "后台未开启", // 设置副行：「待系统批准」「后台已运行」「后台未开启」「开启时将向 macOS 注册后台服务」「正在连接后台…」
  "needsApprovalAction": false // true 时显示「打开系统设置」按钮
}
```

`launchAtLogin` 和 `launchAtLoginSupported` 分别给出开关和支持情况。`launchAtLoginStatus` 区分 `disabled`、`unknown`、`unsupported`、macOS 的 `enabled` 或 `requiresApproval`、Windows 的 `registered`。Windows 注册自启项后仍可能受系统设置限制。

## 3. 新增 Bridge 外壳方法（加入 `shellMethods` 白名单）

| 方法 | 参数 | 返回 | 说明 |
|---|---|---|---|
| `get_background_state` | — | `background` 对象 | 同 §2 |
| `set_background_hosting` | `{"enabled": bool}` | `background` 对象 | 开：收尾本次运行子进程 → `SMAppService.agent.register` → 握手确认后才返回 `statusText:"后台已运行"`。关：先 `stop_hosting` 收尾成功再 `unregister`；收尾受阻返回错误文案且保持停用意图 |
| `open_login_items_settings` | — | `{"ok":true}` | macOS 打开「系统设置 › 通用 › 登录项」；其他平台报错 |
| `get_quit_options` | — | 见下 | 由 Go 按平台与状态决定退出确认内容 |
| `quit_app` | `{choice, expectedVersion, acceptPending}`，默认选择 `quit` | 返回 `{quitting, exit}`，未完成时另含 `pending:true, text`。外壳重新检查可用选项，安装更新期间拒绝退出 |

`exit` 分别报告 `localCleaned`、`cloudStatus` 和 `systemStatus`。选择 `stop_and_quit` 后，若已清理本机、系统后台状态已确认但仍待云端归还，可重新核对并选「仍然退出」（`acceptPending:true`）。保留待办，联网后重新打开处理。

只要返回 `pending:true`，界面就同时给「仍然退出」。`quit` 带 `acceptPending:true` 时须再次核对 `expectedVersion`，一致时不再等本机清理，`localCleaned` 报 `false`，程序结束时和下次启动时再各试一次。

`get_quit_options` 返回：

```jsonc
{
  "expectedVersion": "…",         // 当前快照版本，有值时返回
  "confirm": true,                 // false 时前端直接 quit_app({choice:"quit"})
  "title": "退出 Oliver ACCTS？",
  "body": "仅退出界面后，后台仍会保持托管。",
  "hint": "",                      // 可选第二行，如 longOfflineHint
  "options": [                     // 按显示顺序，最后一个为默认（primary）之外的取消由前端固定追加
    {"choice": "stop_and_quit", "label": "停止托管并退出", "variant": "danger-ghost"},
    {"choice": "ui_only", "label": "仅退出界面", "variant": "primary", "default": true}
  ]
}
```

- macOS 独立后台模式默认仅退出界面（`ui_only`），可写时另提供 `stop_and_quit`。
- 会话进程和 Windows 进程内 Core 在托管、停止或待归还等状态下确认退出，默认 `quit`。可重试归还或持有独占租约时可选 `return_first`，只读或冲突时不提供。首次归还须提交 `expectedVersion`，已有待办则重试原归还。
- 无需确认时返回 `confirm:false`。

## 4. 推送事件

所有事件都经既有 Wails 事件 `core:push` 以 `{event, data}` 送达，不另设顶层 Wails 事件。

- `quit_requested`（`{"window":"popover"|"settings"}`）：⌘Q、托盘菜单「退出」或系统菜单触发时，外壳**不直接退出**。触发时设置窗位于前台则 `window:"settings"`，由设置窗弹模态；否则显示弹窗并 `window:"popover"`，由弹窗抽屉处理。各窗口只处理与自己匹配的事件；前端调用 `get_quit_options` 并展示确认（弹窗内用抽屉，设置窗用模态）。系统注销/关机不推送，直接按 §5 系统退出处理。
- `background_state`（`background` 对象）：后台系统状态或连接状态变化时推送。
- 只读时禁用账号、目录和托管变更，以及检查和安装更新。仍可使用本次会话外观、登录项、反馈和发件箱、诊断、`open_external` 和退出。「尚未确认停止」的重试调用 `stop_hosting`。`resolve_conflict` 不带 `path` 时作用于全部冲突。
- 既有 `snapshot` 推送继续携带 `view.lifecycle`。

## 5. 前端呈现（与 desktop-ui-design.md 一致）

- 手动启动按钮统一为「开启托管」。系统尚未确认注册且组件完整时，`unconfirmed` 允许手动注册。组件缺失或损坏时，`notFound` 禁用开关并提示重装。
- 自选号池未托管且没有待处理的独占租约时，若只有一个可选云端账号，「开启托管」会将当前按钮的 `params.grantId` 传给 `connect`。客户端重新核实这条授权，收回或换号后刷新列表，等待用户重新选择。多个可选账号时，`view.chooseHostingAccount` 为真，从账号行点选。打开窗口、刷新和本机账号均不会触发选号。单账号模式与托管号池沿用服务端分配策略。
- 发生本机冲突时显示「已暂停」，去掉云端账号选中标记，禁用切换和恢复，保留冲突卡片中的处理操作。
- 设置和菜单栏的云端账号列表只展示服务端分配给本设备的生效授权和备用共享授权。收回或换号时移除旧授权，保留其他有效授权。正在归还的账号只显示归还进度。本机为恢复或归还保留的记录不得补入列表。

- 设置 › 通用 › 偏好：macOS 显示两个开关——「登录时显示菜单栏图标」（`set_launch_at_login`）和「登录 Mac 后在后台保持托管」（`set_background_hosting`，副行 `background.statusText`，需要时附「打开系统设置」按钮）。首次开启前以模态说明影响；关闭前以模态说明「将停止托管并归还当前账号」。Windows 只显示「开机自启」。
- 弹窗/设置：`view.lifecycle.conflicts` 非空时显示冲突卡，按钮「重新检查」(`resolve_conflict {action:"recheck"}`) 与「保留当前登录」(`resolve_conflict {action:"keep_local"}`)。
- `pendingReturn` 存在时显示待归还卡，`canRetry` 时提供「重试归还」(`retry_pending_return`)；`contactAdmin` 时为 danger 且无重试。
- `readOnly` 时显示只读诊断横幅，按第 4 节限制操作。
- 停止中显示 `stopProgressText`，不得用无限转圈替代；`unconfirmed` 时显示「尚未确认停止」与「重试」。
