# 新版 ChatGPT 桌面端能切换什么

调研于 2026-12-19，关联[需求草案 §9](design.md)。

**桌面端按一个新版应用规划。** 用户本人登录后，可以在同一应用里用 ChatGPT 和 Codex。判断 CC Switch 是否切换成功，要看客户希望换的是账号、模型供应商，还是云端工作区。三者的验收结果可能不同。

## 应用与版本

[OpenAI 迁移说明](https://help.openai.com/en/articles/20001276-moving-to-the-new-chatgpt-desktop-app)确认 macOS 和 Windows 的 Codex 应用升级后成为新版 ChatGPT。旧应用改称 ChatGPT Classic，可与新版同时存在。旧版的登录行为不能用来推断新版。

这台 Mac 上的 ChatGPT 版本是 `26.1212.42035`，签名标识为 `com.openai.codex`。应用内置的 Codex CLI 是 `0.178.0-alpha.5`，终端默认的 CLI 是 `0.166.0`。排查兼容性时必须分别记录这两个版本。上述信息取自本机应用元数据、签名、内置包清单和 CLI 的版本输出。本次未读取用户凭据，未切换真实账号或发起付费请求。

## CC Switch 的三种现象

| 用户观察 | 能据此确认什么 | 还要单独验证什么 |
|---|---|---|
| 从官方账号 A 切换到 B | [账号切换逻辑](https://github.com/farion1231/cc-switch/blob/f9b7253b182adb89e7e8196918e0faa25df4bc74/src-tauri/src/services/provider/codex_login.rs)区分用户与工作区，支持选择本机已授权的登录 | 看桌面端当前用户和工作区，检查新会话是否使用 B。已有进程可能保留原状态，见 [#7700](https://github.com/farion1231/cc-switch/issues/7700) |
| 切换供应商后头像还在 | [官方登录保留指南](https://github.com/farion1231/cc-switch/blob/f9b7253b182adb89e7e8196918e0faa25df4bc74/docs/guides/codex-official-auth-preservation-guide-zh.md)说明身份可以保持不变，模型请求另走其他供应商 | 通过供应商用量记录确认实际计费方，头像不能说明费用归属 |
| Work 可以选择自定义模型并收发消息 | [维护者在同版本 macOS 应用上的测试](https://github.com/farion1231/cc-switch/issues/10683#issuecomment-7805824282)表明，暂停使用官方登录时 Work 可以在本机运行。[Windows 11 用户](https://github.com/farion1231/cc-switch/issues/10683#issuecomment-7805970445)在桌面版 26.1212.41730 也报告成功 | 该模式下账号、官方用量、云端聊天和项目暂时不可见。没有证据说明云端 Chat 也会采用自定义模型 |

上述 Work 结果来自项目维护者与社区，适用范围限于报告中的版本和模式。早期版本有[要求账号认证的报错](https://github.com/farion1231/cc-switch/issues/8747#issuecomment-6358314117)。另据[维护者对用量统计的说明](https://github.com/farion1231/cc-switch/issues/10686#issuecomment-7808290508)，本机 Codex 会话统计无法覆盖全部云端 Chat 和 Work 消耗。不能把本机计数直接用作客户账单。

[官方认证说明](https://learn.chatgpt.com/docs/auth)明确 CLI 与 IDE 扩展共享登录缓存，桌面端也支持浏览器登录。文档没有承诺运行中的所有客户端会同步切换。API Key 可用于本地 Codex，部分云端功能仍要求本人登录、工作区成员资格和对应权限。

## 其他方案与产品选择

- **同一用户管理多个身份。** [ChatGPT Desktop Switcher](https://github.com/odiak/chatgpt-desktop-switcher) 在 macOS 上为不同账号分别保留应用环境，每个环境首次启动时由本人登录。作者将它定位为个人原型。可参考其交互，尤其是明确标识当前身份，避免把本机项目误当成云端账号的标志。
- **用户希望在官方应用中使用自己的组织权限。** 由用户在官方应用完成登录，组织管理成员、席位和角色。对外提供配置与管理工具。客户若需要完整云端体验，优先评估此方案。
- **客户购买模型调用能力。** [Magpie](https://github.com/yetone/magpie/blob/d6207becc3dd882ef6f62995b7549a9844441c8b/internal/agent/desktopapp.go)可参考其桌面应用识别，[sub2api](https://github.com/Wei-Shaw/sub2api)可参考其网关计量。商业产品使用获授权的 API，遵循[官方网关接入说明](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway)。先验证本地 Codex 的兼容性。第三方推理或项目 API Key 不能承诺获得官方 ChatGPT 工作区权益。
- **客户在自研客户端使用自己的订阅。** [Sign in with ChatGPT](https://developers.openai.com/siwc/quickstart)允许符合条件的应用请求用户授权。身份登录与使用订阅额度有不同准入条件，商业合作目前有限制。授权对象是自研应用。

[个人条款](https://openai.com/policies/terms-of-use/)限制共享账号。[服务协议 §2.2、§3.1–3.2](https://openai.com/policies/services-agreement/)允许把 API 集成进客户应用，同时禁止转售或出租账号访问权。独占租期无法改变这项限制。

## 建议的首轮验收

1. 在 macOS 和 Windows 用本人授权的测试账号登录新版桌面端。记录应用版本、内置 CLI、独立 CLI、IDE 版本及工作区。用无敏感信息的测试项目验证云端可见性。
2. 保持身份不变，只切换获授权的模型供应商。分别在新建的 Codex、Work、Chat 会话检查可选模型、回复和计量记录。没有对应计量证据的入口标记为未验证。
3. 用官方流程切换本人有权使用的另一工作区或账号。重启前后分别核对用户、工作区和云端测试项目。记录本地项目是否保留，单独判断云端权限。
4. 若选择商业网关，在两个测试租户间验证额度隔离、重复计费保护、到期拒绝和独占冲突。将共享额度与独占运行资源设为互斥选项。撤销只应影响本产品授权，保留用户自己的官方登录。

**待确定的产品承诺**是客户是否必须看到官方云端历史、项目和订阅权益。若必须，优先做本人登录与工作区管理。若只需在桌面端、CLI 和 IDE 调用模型，优先验证网关与计费。两者可以共用 Go 管理后台，但需要分开验收。
