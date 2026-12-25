# 在客户端里安装 ChatGPT 和 Codex CLI

调研和计划 · 用户 2026-12-24 同意方案，ChatGPT 进 0.7.2，Codex CLI 进 0.7.3 · 第 9 节写了做到哪一步

资料都在 2026-12-24 查阅，只看公开页面和公开下载的文件。标「实测」的是在 Linux 上检查官方文件得到的，标「推断」的还没有在真机上验证。

## 1. 结论

能做。推荐的做法是**从官方地址下载，在客户电脑上核对是 OpenAI 的正版，再装到系统的标准位置**。

| | 做法 | 装不成时 |
| --- | --- | --- |
| Mac | 客户端自己下载 OpenAI 的安装包，断了接着下，核对后放进「应用程序」 | 用浏览器打开官方下载 |
| Windows | 打开微软给 ChatGPT 做的安装程序，下载和安装由微软完成 | 打开商店里的 ChatGPT 页面，再不行打开官网 |
| Codex CLI | 可选，放在设置的「环境」页。确认这台电脑没有 Codex 后，客户端自己下载官方文件，核对后放到官方脚本用的位置 | 打开官方说明 |

- 默认只提示装 ChatGPT。它自带 Codex，多数客户不需要另装 CLI。
- 全程不经过我们的服务器，服务端和数据库都不用改。
- 开工前要先修「有没有装」的判断。现在 Windows 上装了也认不出来（见第 2 节）。

三个影响体验的事实：

1. **安装包很大。** Mac 604 MB，Windows 855 MB（实测）。断点续传是必需的。
2. **Windows 必须有管理员同意。** OpenAI 的说明写着 “An administrator must approve the installation”（[部署文档](https://learn.chatgpt.com/docs/enterprise/windows-deployment)）。原因是安装包里带一个系统服务。
3. **Intel 芯片的 Mac 快停止支持了。** 官方支持到 2027 年 1 月 15 日（[公告](https://help.openai.com/en/articles/20001756-end-of-intel-mac-support-for-chatgpt-and-codex)）。

## 2. 改之前没装时会怎样

0.7.2 已修好下面几条，保留在这里说明原因。检测现在都在 `internal/appinstall/find*.go`。

以下来自读代码，没有在真机上重现。说的是「环境」页的检测。控制正在运行的 ChatGPT、登录时找 Codex 各有一套更准的判断（`desktop_proc_windows.go`、`desktop_control_darwin.go`、`internal/codexlogin`），修的时候合成一套。

- **一键上号照样成功，但什么都不会打开。** 上号只负责写登录，只会重新打开原本开着的 ChatGPT（`internal/agent/desktop_transition.go`）。没装的客户会看到「托管中」，然后不知道该做什么。
- **「环境」页在 Windows 上认不出 ChatGPT。** `detectWindowsDesktop` 只看 `%LOCALAPPDATA%\Programs` 下的两个文件，而官方版是商店包，不在那里。没运行时一律显示「未检测到」。
- **Mac 会把旧版 ChatGPT Classic 当成新版。** `detectMacDesktop` 看到第一个 `ChatGPT.app` 就算装了，不核对是哪个应用。装在别的位置的也找不到。
- **终端里的 Codex 可能认不出来。** 只按程序自己的 PATH 查找，Mac 图形程序的 PATH 通常不含 `~/.local/bin` 和 `/opt/homebrew/bin`。

直接按现在的结果显示「安装」，会让已经装好的 Windows 客户再装一次，所以第一步是修这个判断。

## 3. ChatGPT 桌面版

### 三个应用的区别

| 应用 | 身份 | 我们支持吗 |
| --- | --- | --- |
| ChatGPT（新版，含 Chat、Work、Codex） | Mac `com.openai.codex`；Windows `OpenAI.Codex_2p2nqsd0c76g0` | 支持，要装的就是它 |
| Codex 桌面应用 | 同上，[更新后就变成新版 ChatGPT](https://help.openai.com/en/articles/20001276-moving-to-the-new-chatgpt-desktop-app) | 支持，让它自己更新 |
| ChatGPT Classic（旧版） | Windows `OpenAI.ChatGPT-Desktop_2p2nqsd0c76g0`，[商店编号 9NT1R1C2HH7J](https://apps.microsoft.com/detail/9nt1r1c2hh7j) | 不支持，它不读 Codex 的登录。官方计划 2027 年 1 月 30 日停用 |

新版和旧版可以同时存在，不需要也不应该动旧版。

### Mac

| 项目 | 查到的情况 |
| --- | --- |
| 官方地址 | [ChatGPT.dmg](https://persistent.oaistatic.com/codex-app-prod/ChatGPT.dmg)，写在官方的[更新管理文档](https://learn.chatgpt.com/docs/enterprise/manage-app-updates)里。地址固定，内容随版本更换 |
| 大小 | 603,796,579 字节，装好约 1.65 GB（实测） |
| 断点续传 | 支持。带 `If-Range` 时，文件没换返回 206，换了返回 200 从头给（实测） |
| 版本 | 应用自己的[更新清单](https://persistent.oaistatic.com/codex-app-prod/appcast.xml)公开可读，当天是 26.1218.51550。没有文档说明，只能参考 |
| 系统 | 官方要求 [macOS 14](https://help.openai.com/en/articles/9275200-downloading-the-chatgpt-macos-app)，和我们的客户端一样 |
| 芯片 | 上面的地址只有 Apple 芯片版（实测）。Intel 版另有文件，但没找到写明地址的官方文档 |
| 管理员 | 管理员账户放进「应用程序」不用输密码。普通账户可以放进自己的 `~/Applications` |
| 更新 | 应用自己更新（Sparkle） |
| 签名 | `Developer ID Application: OpenAI OpCo, LLC (2DC432GLL2)`，带公证凭证文件（实测能读到，有效性要在 Mac 上验） |

### Windows

| 项目 | 查到的情况 |
| --- | --- |
| 官方推荐 | [微软的网页安装程序](https://get.microsoft.com/installer/download/9PLM9XGG6VKS?cid=website_cta_psi)，813 KB，由微软签名（实测） |
| 它做什么 | 检查系统和地区，用商店的接口下载安装，装完自动打开应用（[微软说明](https://learn.microsoft.com/en-us/windows/apps/distribute-through-store/how-to-use-store-web-installer-for-distribution)）。通常不用打开商店应用，条件不符时会转到商店页面 |
| 命令行 | `winget install --id 9PLM9XGG6VKS -s msstore`。有的电脑[没有 winget](https://learn.microsoft.com/en-us/windows/package-manager/winget/) |
| 离线包 | 有，地址固定：[x64](https://persistent.oaistatic.com/codex-app-prod/ChatGPT-x64.msix) 855 MB，[ARM64](https://persistent.oaistatic.com/codex-app-prod/ChatGPT-arm64.msix) 878 MB，另有[许可文件](https://persistent.oaistatic.com/codex-app-prod/ChatGPT-License.xml)。没有 MSI 或普通 EXE |
| 系统 | Windows 10 版本 2004（19041）以上，装好约 1.95 GB（实测安装包清单） |
| 管理员 | 必须。没有权限时报 `0x80073D28` |
| 更新 | 应用自己更新，商店也会更新。离线安装的也会更新 |

**商店地区不对或被禁用时：**

- 微软的公开目录对中国区返回这个应用，内容和美国区一样（实测）。国内仍有人遇到「此应用在您所在的地区不可用」（[社区教程](https://zhuanlan.zhihu.com/p/2072639921098168156)），所以能不能装上要在国内真机试。
- 公司禁用商店应用不会挡住网页安装程序，但公司可以另外屏蔽 `get.microsoft.com`（微软说明同上）。
- Windows 更新服务被关掉时会失败，OpenAI 的人在 [#13673](https://github.com/openai/codex/issues/13673) 确认过。国内不少「优化」工具会关它（推断）。
- 旧的系统服务没清干净时，新版会反复装不上，见 [#53132](https://github.com/openai/codex/issues/53132)。这是对方的问题，我们不去改客户的注册表。

## 4. Codex CLI

| 方式 | 要先装别的吗 | 判断 |
| --- | --- | --- |
| 官方安装脚本用的那份文件，由客户端下载和安装 | 不用 | 选这个 |
| 直接运行[官方安装脚本](https://learn.chatgpt.com/docs/codex/cli) | 不用 | 不选，原因见下 |
| npm | 要 Node.js | 不选 |
| Homebrew | 要 Homebrew | 不选 |
| [GitHub 单文件](https://github.com/openai/codex/releases/latest) | 不用 | 不选。官方说只拷 `codex.exe` 不算完整安装 |

2026-12-24 开工前重新下载了[Mac](https://chatgpt.com/codex/install.sh) 和 [Windows](https://chatgpt.com/codex/install.ps1) 的脚本，和调研时完全一样，最新版是 0.180.0。

**为什么不直接运行脚本：** 它没有进度，不能续传，限时 5 分钟（178 MB 约需 5 Mbps），会替换已有的 `codex`，还把自己排到 PATH 最前面。所以只照它的文件来源、核对办法和目录结构，自己做一遍。

### 从哪里下，怎么核对

1. 读 `https://releases.openai.com/codex/channels/latest`，得到版本号和每个文件的 SHA-256。
2. 下载 `https://releases.openai.com/codex/releases/<版本>/codex-package-<平台>.tar.gz`。只接受这个域名，断了接着下。大小：Apple 芯片 178 MB，Intel 192 MB，Windows x64 209 MB，ARM64 193 MB，解开后 436 到 575 MB。
3. 核对 SHA-256，不对就删掉。
4. 解开到临时目录，核对说明文件里的版本和平台，再核对里面**每个程序和动态库**的签名：Mac 是 OpenAI 的 Team ID `2DC432GLL2`，Windows 是 OpenAI OpCo, LLC。Windows 有两个例外，只认这两个位置：`codex-path\rg.exe` 官方没有签名，只靠 SHA-256；`vcruntime140.dll` 是微软签名。官方以后给它们签上自己的名也能通过。
5. 运行一次 `codex --version`，版本要对得上。用临时的 `CODEX_HOME`，不碰客户的设置和登录。

### 放在哪里

和官方脚本一样，所以装好后 `codex update` 可以照常更新，我们不管更新。

| | Mac | Windows |
| --- | --- | --- |
| 程序 | `~/.codex/packages/standalone/releases/<版本>-<平台>`，旁边的 `current` 指向它 | 同左 |
| 命令 | `~/.local/bin/codex` | `%LOCALAPPDATA%\Programs\OpenAI\Codex\bin` |
| 新终端怎么找到 | 在 `~/.zprofile`（bash、fish 用各自的文件）末尾加一段，标记和官方脚本相同 | 在当前用户的 PATH 末尾加上面的目录 |

都不用管理员权限，也不用 Node.js。

Mac 上还要补两样安装包里没有、官方脚本自己加的东西：版本目录里的 `codex` 链接（少了它，`codex update` 会当成没装完，重下一遍），和 `selection-history`（少了它，官方脚本不清理旧版本）。Windows 不需要。

**PATH 只加在最后。** 官方脚本加在最前面。加在最后，客户自己的 `codex` 和其他程序永远优先。已经在 PATH 里就不改。Windows 上原来的文字和类型（`%变量%`）原样保留。

### 已经有 Codex 的

「环境」页显示「已安装」，没有「安装」按钮。会查：程序自己的 PATH、注册表里的 PATH（Windows）、客户的终端里能不能找到（Mac，包括别名），以及 Homebrew、npm、bun、pnpm、Volta、asdf、nvm 的常用位置。找到了但确认不了的（例如坏掉的链接），也不装。下载前、动手前各再查一次。

**手动删过 Codex、但没删干净的**（官方没有卸载命令，这种情况会有）照样能装。看得出是官方脚本留下的东西，先改名放到一边，装好后删掉，失败或断电时改回原名（中间客户又用官方脚本装过的，只还原版本目录）：同版本的目录、`current`、`auto-update-version`、`selection-history`，以及指向官方目录的旧命令链接。其他版本的目录不动。`selection-history` 只记「现在用哪个、上一个是哪个」，官方脚本每次整份重写，所以我们也重写，并把原来的版本记成「上一个」。

看不出来历的（例如客户自己把 `current` 指到别处）不动，也不装，在下载前就提示「请先移走 <位置>」。

### 中途失败、取消、断电

**撤回只有一条原则：只删能证明是自己放的，证明不了就留下。** 官方脚本用的位置、链接和内容和我们一样，光看名字和内容分不出来，所以另外留证据：

- 版本目录里放一个随机标识，改成正式名字之前就放好。装好后删掉。
- 链接和小文件先用带标识的临时名字做好，把它们在磁盘上的编号写进记录，再改成正式名字。

动手之前先写记录，写到磁盘上才继续。失败或取消时按记录撤回；程序被杀掉或断电，下次打开客户端时撤回。只要有一个位置换成了别人的东西，就说明客户后来用别的办法装过，这时我们放的也可能正在被用，全部留下，只清临时文件。

安装期间占用官方脚本的 `install.lock`，两边不会同时动手；客户正在用官方脚本装时，等它装完再看。旧版 Mac 上官方脚本用另一种锁，靠上面的证据保证不误删。

上次没撤干净（例如 Windows 上文件被占用）时不开始新的安装，提示重启电脑后再试。

`auth.json` 和 `config.toml` 全程不读不写。

## 5. 条款

以下是对原文的理解，不是法律意见。

| 问题 | 原文 | 判断 |
| --- | --- | --- |
| 把 ChatGPT 安装包放在我们服务器上 | [使用条款](https://openai.com/policies/row-terms-of-use/)禁止 “Modify, copy, lease, sell or distribute any of our Services”，Services 包括 “associated software applications”。[服务条款](https://openai.com/policies/service-terms/)第 10 节：“You may not modify, redistribute, or sublicense the Licensed Materials” | **不能。** |
| 客户点一下，由我们的软件从官方地址下载安装 | 没有查到明确允许或禁止的条文。官方文档写了用部署工具安装，但对象是企业自己的电脑 | 风险较低：文件直接来自官方，没有改动，由客户自己触发。**要用户定** |
| 转发 Codex CLI | 代码是 [Apache-2.0](https://github.com/openai/codex/blob/main/LICENSE)，允许转发，但要附许可和声明 | 可以，但没有必要。安装包里还有别的组件，各有许可 |
| 用 ChatGPT 的图标 | [品牌规范](https://openai.com/brand/)：“Don’t use the logo without permission or outside OpenAI’s terms” | 只写文字「安装 ChatGPT」，用我们自己的图标，不说成合作或官方 |
| 地区 | [支持地区](https://help.openai.com/en/articles/7947663-chatgpt-and-openai-api-supported-countries-and-territories)不含中国大陆。“Accessing or offering access to our services outside of the countries and territories listed below may result in your account being blocked or suspended” | 装上不等于能用。这个功能不改客户的地区设置，也不绕过地区检查。**要用户知道** |

账号共享和出租的限制见[桌面端调研](../desktop-research.md)，这个功能不改变那里的结论。

## 6. 怎么确认是正版

只看下载地址不够，核对不过就不装。

| 对象 | 核对什么 | 现有代码能不能用 |
| --- | --- | --- |
| Mac 应用 | OpenAI 的 Team ID `2DC432GLL2`、应用标识 `com.openai.codex`、签名完整、已公证 | `desktopTrusted` 的条件对得上新安装包。要加上：[严格检查内部每个组件和全部架构](https://developer.apple.com/documentation/security/static-code-validation-flags)、确认是 [Developer ID 签名](https://developer.apple.com/documentation/technotes/tn3127-inside-code-signing-requirements/)、确认公证。断网查不了公证时提示重试，不当成假的 |
| 微软安装程序 | 有效的微软签名 | `authenticOpenAI` 只认 OpenAI，要改成能指定签名者。它不联网查证书有没有被吊销，新下载的程序要查。微软签名不能说明装的是谁，所以下载地址写死，再由下一行确认 |
| 装好的 Windows 应用 | 包身份是 `OpenAI.Codex_2p2nqsd0c76g0` | 要新写。用 [GetPackagesByPackageFamily](https://learn.microsoft.com/en-us/windows/win32/api/appmodel/nf-appmodel-getpackagesbypackagefamily) 查当前用户，再用 [Package](https://learn.microsoft.com/en-us/uwp/api/windows.applicationmodel.package) 确认状态正常、有启动入口。`desktopPackages` 里还有 Beta 版：装了 Beta 也算有，但「装好了」只认正式版 |
| Windows 离线包 | 商店签名有效，包名 `OpenAI.Codex`，发布者 `CN=50BDFD77-8903-4850-9FFE-6E8522F64D5B` | 不能用 `authenticOpenAI`：离线包由微软商店签名，不是 OpenAI 的证书（实测）。发布者算出来的后缀正是 `2p2nqsd0c76g0`（实测） |
| Codex CLI | 官方公布的 SHA-256，加上每个程序的 OpenAI 签名 | Windows 用原来的 `authenticOpenAI`，已移到 `internal/appinstall`，两处共用 |

## 7. 会遇到的问题

「常见」是估计，没有统计数据。

| 问题 | 会不会常见 | 客户看到什么 | 我们怎么处理 | 还不行时 |
| --- | --- | --- | --- | --- |
| 国内下载慢或断掉 | 很常见 | 进度和剩余时间，断了显示「下载断了」 | Mac：自动重试并续传，关掉客户端下次也能接着下。跟随系统代理。Windows：由微软下载 | 「用浏览器下载」 |
| 代理按网站分流 | 常见 | 同上 | 现在不支持自动代理脚本（PAC），没有另设代理时会变成直连。安装下载要用系统接口问出该走哪个代理 | 「用浏览器下载」，浏览器会按客户的规则走 |
| 下载期间官方换了新版 | 常见，几乎每天更新 | 进度回到 0 | 用 `If-Range` 判断。换了就从头下，不拼接两个版本 | 同上 |
| 下载地址变了 | 少见 | 「用浏览器下载」 | 地址写在客户端里，不由服务器下发。404 直接给退路，下个版本更新地址 | 官方下载页 |
| 磁盘不够 | 偶尔 | 还差多少 | 开始前检查。Mac 要 3 GB，Windows 要 4 GB | 清理后重试 |
| 没有管理员权限（Mac） | 少见 | 没有感觉 | 改装到 `~/Applications` | |
| 没有管理员权限（Windows） | 公司电脑常见 | 系统要管理员密码 | 不绕过 | 请管理员操作 |
| Mac 拦截 | 少见，新版已公证 | 系统提示来自互联网，是否打开 | 装之前自己核对公证。不关闭系统检查，不删除系统加的下载标记 | 按系统提示处理 |
| 公司电脑限制 | 少见 | 「没有装好」 | 不绕过 | 联系公司 IT |
| 杀毒软件误报 | Windows 偶尔。我们的程序没有签名，再去启动安装程序更容易被盯上 | 杀毒软件弹窗 | 只启动带微软签名的安装程序，不改安全设置，不教客户关杀毒 | 打开官网自己装 |
| Windows 商店不可用 | 国内常见 | 「ChatGPT 没有装好」 | 打开商店里的 ChatGPT 页面，商店会显示原因 | 官网，或由管理员按 OpenAI 的说明装离线包 |
| 装在别的位置 | 偶尔 | 正常显示已安装 | 问系统，不只看固定位置。排除废纸篓和还没拷出来的安装盘 | |
| 查不出有没有装 | 少见 | 不显示「安装」 | 查询失败不当成没装，下次打开窗口再查 | 「环境」页能看到「探测失败」 |
| 下载期间客户自己装好了 | 偶尔 | 「ChatGPT 已装好」 | 每一步之前重查，查到就停下并清理 | |
| 电脑睡眠、切换网络 | 常见 | 进度停住后继续 | 按断线处理，自动续传 | 「继续下载」 |
| 先上了号，后来才装 | 偶尔 | 装好后直接是「打开 ChatGPT」 | 不用再上一次号 | |
| 装的是旧版 | 偶尔 | 正常显示已安装 | 不插手，应用自己会更新 | |
| 装的是 ChatGPT Classic | 常见 | 显示要安装 ChatGPT | 装新版，不动旧版。Mac 上旧版占着 `ChatGPT.app` 时，新版装到 `~/Applications`。两处都占着就不装 | 打开官方下载页 |
| 安装时 ChatGPT 正在运行 | 少见，新版在运行就说明已装 | 不出现安装 | 动手前再查一次。旧版在运行不影响 | |
| 装到一半断电或关掉 | 偶尔 | 再打开时接着下，或重新装 | 先放临时名字，核对后一步改名，不会留下半个应用 | 重试 |
| Codex 装好但终端找不到 | 常见 | 装之前就开着的终端里提示找不到 | 新开的终端能找到。检测时直接看安装位置 | 重新打开终端 |
| 目标位置有来历不明的东西 | 少见 | 「请先移走 <位置>」 | 不覆盖 | 移走后重试 |
| 没有权限写入（以前用 `sudo` 装过东西） | 偶尔 | 「Codex CLI 没有装好」和那个文件夹的位置 | 下载前就检查 | 改好权限后重试 |
| 第一次打开要过系统提示 | 每次都有。Windows 还可能出现「Finish Windows setup」，[有人卡在这里](https://github.com/openai/codex/issues/32492) | 系统或 ChatGPT 自己的窗口 | 不代点。真机记录出现哪些 | 客服说明 |
| 装完接着上号 | 每次 | 「ChatGPT 已装好」下面是「一键上号」 | 见第 8 节 | |
| 客户自己的登录不能丢 | 每次都要保证 | 没有变化 | ChatGPT 的安装不读写 `~/.codex`。上号仍走现有流程，会先存好原登录 | 「恢复原登录」 |

## 8. 做法

### 界面

- **没装时**，「安装 ChatGPT」是主按钮，「一键上号」降为次要按钮但一直能点。有人只用终端或编辑器，检测也可能出错，所以不能挡住上号。已装 Codex CLI 的不提示。
- **安装中**，按钮换成进度，可以取消，也可以关掉窗口。
- **装好后**，「一键上号」变回主按钮。这次安装后第一次上号成功，显示「打开 ChatGPT」，打开过就不再出现。
- 设置的「环境」页给 ChatGPT 和 Codex CLI 各放一个「安装」。
- 不自动安装，不在客户没点的时候下载。

小字只留两处，都是不写就会卡住：Windows 的「请在 Microsoft 的安装窗口里继续」，和出错时的处理办法。

### Mac 的步骤

1. 查有没有装，查磁盘和芯片。Intel 直接打开官方下载页。
2. 下载到客户端自己的缓存目录，记下 ETag 和大小，断了按它们续传。
3. 只读挂载安装盘，不在访达里显示。
4. 核对里面的应用。
5. 拷到目标目录的临时名字下，再核对一次。
6. 用「目标已存在就失败」的方式改名为 `ChatGPT.app`，绝不覆盖。
7. 推出安装盘，删掉缓存。

改名用系统的 `RENAME_EXCL`，不能照搬自更新里交换两个应用的 `RENAME_SWAP`。

### Windows 的步骤

0.7.2 是稳妥版，不由客户端启动别的程序：

1. 查有没有装。
2. 在浏览器里打开微软的安装程序，客户自己点开下载的文件。
3. 每 3 秒按包身份查一次，装给当前用户才算装好。查到就显示「已装好」，等一小时没有就回到「安装 ChatGPT」。
4. 装不上时可以点「打开微软商店」。

以后在真机上试过，再改成由客户端核对微软签名后直接打开安装程序，省掉客户点文件那一步。

### 和一键上号的衔接

下载期间可以照常上号。微软的安装程序装完会自己打开 ChatGPT，如果客户正好在「刚装好、还没打开」的那几秒点上号，可能一边写登录一边启动（推断）。处理办法：查到装好后，等 ChatGPT 出现并过完现有的 10 秒启动保护，或 20 秒没出现，再执行客户点的上号。按钮显示「上号中…」，不用再点。

Mac 不需要等：装好后不会自己打开 ChatGPT。

### 中断后怎么办

重新启动后不相信记录里写的进度，先重新检测，再按下表处理。

| 断在哪里 | 怎么恢复 |
| --- | --- |
| 正在下载 | 核对大小和 ETag，显示「继续下载」，客户点了才接着下。七天没动就删掉 |
| Mac 挂载或拷贝时 | 推出我们挂的安装盘，删掉我们的临时目录，用已下载的安装包重来 |
| Mac 已改名，还没记成功 | 检测到已装好，只清理临时文件 |
| Windows 已交给微软 | 先查结果，不自动再开一次安装程序 |
| 客户点了取消 | 下载时停止并删除文件。微软的安装程序不由我们关，只是不再等它 |

临时文件和安装盘都带我们的标记，只清理带标记的。

### 放在哪里

在桌面客户端的进程里做，不放进管理登录的后台，也不占它的锁。代码在 `internal/appinstall`，下载放在系统的缓存目录。客户端自己要更新时，正在下载可以打断，更新后接着下。正在拷贝就先等。现有更新等久了会强制交接（`clients/desktop/updates.go`），那时停止拷贝，按上表恢复。

### 为什么不选别的

| 做法 | 不选的原因 |
| --- | --- |
| 放在我们服务器上 | 条款不允许 |
| 下发第三方镜像地址 | 无法保证来源，条款问题一样 |
| 只放一个官网链接 | 最省事，可以做退路。但 600 MB 在国内容易断，还要自己拖进「应用程序」 |
| Windows 离线包 | 官方命令会[装给这台电脑上以后新建的用户](https://learn.microsoft.com/en-us/powershell/module/dism/add-appxprovisionedpackage)，超出客户自己点的范围。还要用没签名的程序申请管理员权限，系统会显示「未知发布者」 |
| 只打开商店里的 ChatGPT 页面 | 要客户自己在商店里找按钮。[小窗口模式](https://learn.microsoft.com/en-us/windows/apps/develop/launch/launch-store-app)已在 2026 年 2 月停用。留作退路 |
| winget | 有的电脑没有，走的也是商店，出错信息更难懂 |
| 微软安装程序的 `--silent` | 文件里有这个参数，公开说明里没有。静默安装也不符合这个功能的要求 |
| Mac 用更新清单里的压缩包 | 747 MB，更大，而且地址没有文档 |
| 直接用 ChatGPT 自带的 Codex 当 CLI | 官方没有这样的用法，更新后路径可能变 |

## 9. 分几步

每一步都能单独上线。0.7.2 做了第 1、2 步，0.7.3 做第 3 步。

| 步骤 | 内容 | 做完客户得到什么 |
| --- | --- | --- |
| 1 | 修好「有没有装」的判断。没装时显示「安装 ChatGPT」：Windows 打开微软安装程序，Mac 用浏览器下载官方安装包。装好后衔接上号 | 不再出现「上号成功却不知道去哪用」。最有用，先做 |
| 2 | Mac 在客户端里下载和安装 | Mac 也点一下就装好 |
| 3 | 「环境」页安装 Codex CLI，做法见第 4 节 | 会用终端的客户省事 |

Windows 离线安装包暂不做。先看国内真机上微软安装程序能不能装，装不上的多了再单独设计和审查：装给谁、管理员权限怎么申请、核对后怎么防止文件被换掉。

## 10. 怎么测

**自动测试：** 续传、文件中途换版本、服务器不支持续传、断网、磁盘满、每一步中断后重来、目标已存在、签名不对、只有 Classic、重复点击、代理设置、上号和安装以各种先后顺序同时发生、客户端更新打断安装。用假服务器和假安装包。检测部分要在 Mac 和 Windows 的 CI 上跑。`.github/workflows/install.yml` 在一次性的 Mac 上用真安装包走全程，在 Windows 上装官方离线包看能不能认出来，只在相关文件改动时跑。Codex CLI 在一次性的 Mac 和 Windows 上各装一遍：下到一半断开、接着下、最后一步故意失败看有没有撤干净、核对值不对、装好、新开终端运行 `codex --version`、再点一次不会重装、`codex update` 能用、只删掉命令后能重新装上。

**先做小试验再写正式代码：**

1. Mac：现有核对加严后，对真安装包能否通过；拷到两个目录后能否正常打开和自动更新；会弹哪些提示。
2. Windows：没有签名的客户端启动微软安装程序，Defender 会不会拦；包身份查询在 x64 和 ARM64 上准不准。
3. 国内网络：Mac 安装包、微软安装程序、Codex 下载，各在直连、系统代理、PAC、虚拟网卡（TUN）下试一次。

**必须用真机的：**

| 机器 | 试什么 |
| --- | --- |
| 没装过 ChatGPT 的 Apple 芯片 Mac | 从点安装到上号、打开、能用。管理员和普通账户各一次 |
| 装着 ChatGPT Classic 的 Mac | 旧版不受影响 |
| Windows 11 x64，中国区 | 全流程。管理员和普通账户各一次 |
| Windows 10 x64 | 全流程 |
| Windows ARM64 | 至少装上并认出来 |
| 关掉 Windows 更新的 Windows | 失败提示和退路 |
| 装着国内常见杀毒软件的 Windows | 有没有拦截 |

用户自己的 Mac 不适合试安装，它已经装了 ChatGPT 并在使用。可以用虚拟机或另一台电脑。

## 11. 实测结果和还没弄清的

2026-12-24 在 CI 的一次性机器上，用官方安装包跑过：

| 机器 | 结果 |
| --- | --- |
| Mac（Apple 芯片） | 下到 83 MB 时断开，重新打开后接着下完，核对签名和公证，装进「应用程序」并打开。系统放行，来源是 Notarized Developer ID。应用上没有下载标记，所以预计不会弹「来自互联网」，真机上再看一眼 |
| Windows（x64） | 装上官方离线包后，能认出 ChatGPT 和版本 |

安装这一步在那台虚拟机上用了 3 分钟，没有百分比。真机应该快得多，还没量过。

没试过的：

- Codex CLI 在真实客户电脑上的安装，Intel 芯片的 Mac，bash 和 zsh 以外的终端。
- 国内不用代理能不能连上 `persistent.oaistatic.com` 和 `releases.openai.com`，速度多少。
- 微软安装程序在国内的成功率，以及它的下载走不走客户的代理。
- 微软安装程序装给普通账户时，用了别人的管理员密码会怎样。
- Intel 版安装包有没有写进文档的地址。

## 12. 用户定的

用户 2026-12-24 回复「同意」，全部按建议做。第 3 条改为进 0.7.2。Codex CLI 的安装 2026-12-25 定进 0.7.3。

| | 问题 | 建议 |
| --- | --- | --- |
| 1 | 由我们的软件从官方下载并安装，条款没有明说允许 | 接受。只用官方地址，客户自己点，不转存安装包 |
| 2 | 默认装什么 | 只提示 ChatGPT，Codex CLI 放在「环境」页自选 |
| 3 | 第一版做到哪 | 第 1、2 步一起，放进 0.7.3 |
| 4 | Windows 会弹出微软的安装窗口，还要管理员同意 | 接受，这是官方推荐的方式 |
| 5 | Intel 芯片的 Mac | 只打开官方下载页，不单独做 |
| 6 | 测试机器 | 要一台国内网络的 Windows 电脑和一台没装过 ChatGPT 的 Mac，虚拟机也行 |

样图在主检出目录的 `dist/ui-install/` 和 `dist/ui-codex-cli/`，不进 git。

## 13. 审查

2026-12-24 由 GPT-6.3 Astra 审了一轮，10 条意见，另有一个替代做法。

| 意见 | 处理 |
| --- | --- |
| Codex 脚本会改变已有安装 | 采纳，读脚本核实。第 4 节加了保护 |
| Windows 查到包不等于能用，名单含 Beta | 采纳，第 6、8 节 |
| 微软自动打开和上号可能撞上 | 采纳，第 8 节「衔接」 |
| 自更新和中断缺少处理步骤 | 采纳，第 8 节「中断后怎么办」 |
| 离线安装影响其他用户 | 采纳，移出计划 |
| 检测的描述要限定范围 | 采纳，第 2 节 |
| 核对条件写清楚 | 采纳，第 6 节 |
| 两处官方资料说得过满 | 采纳，第 3、4 节 |
| 补充测试场景 | 采纳，第 7、10 节 |
| 不要一律让客户点「是」 | 采纳，删掉这半句 |
| 替代做法：Windows 用商店小窗口 | 不作首选。微软已停用小窗口，只当退路 |

审查没有做真机安装，也没有重新检查安装包。

代码另审了三轮，同一位审查者：并发、退出和更新时的先后顺序改了几处，最后两处小改由作者自查。Windows 没有加应用状态检查，审查者接受。
