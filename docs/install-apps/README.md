# 在客户端里安装 ChatGPT 和 Codex CLI

调研和计划 · 2026-12-24 · 等用户确认，还没有写代码 · 排在 0.7.2 之后

资料都在 2026-12-24 查阅，只看公开页面和公开下载的文件。标「实测」的是在 Linux 上检查官方文件得到的，标「推断」的还没有在真机上验证。

## 1. 结论

能做。推荐的做法是**从官方地址下载，在客户电脑上核对是 OpenAI 的正版，再装到系统的标准位置**。

| | 做法 | 装不成时 |
| --- | --- | --- |
| Mac | 客户端自己下载 OpenAI 的安装包，断了接着下，核对后放进「应用程序」 | 用浏览器打开官方下载 |
| Windows | 打开微软给 ChatGPT 做的安装程序，下载和安装由微软完成 | 第一版打开官网。以后加 OpenAI 的离线安装包 |
| Codex CLI | 可选，放在设置的「环境」页，运行 OpenAI 的安装脚本 | 打开官方说明 |

- 默认只提示装 ChatGPT。它自带 Codex，多数客户不需要另装 CLI。
- 全程不经过我们的服务器，服务端和数据库都不用改。
- 开工前要先修「有没有装」的判断。现在 Windows 上装了也认不出来（见第 2 节）。

三个影响体验的事实：

1. **安装包很大。** Mac 604 MB，Windows 855 MB（实测）。断点续传是必需的。
2. **Windows 必须有管理员同意。** OpenAI 的说明写着 “An administrator must approve the installation”（[部署文档](https://learn.chatgpt.com/docs/enterprise/windows-deployment)）。原因是安装包里带一个系统服务。
3. **Intel 芯片的 Mac 快停止支持了。** 官方支持到 2027 年 1 月 15 日（[公告](https://help.openai.com/en/articles/20001756-end-of-intel-mac-support-for-chatgpt-and-codex)）。

## 2. 现在没装时会怎样

以下来自读代码，没有在真机上重现。

- **一键上号照样成功，但什么都不会打开。** 上号只负责写登录，只会重新打开原本开着的 ChatGPT（`internal/agent/desktop_transition.go`）。没装的客户会看到「托管中」，然后不知道该做什么。
- **「环境」页在 Windows 上认不出 ChatGPT。** `detectWindowsDesktop` 只看 `%LOCALAPPDATA%\Programs` 下的两个文件，而官方版是商店包，不在那里。没运行时一律显示「未检测到」。
- **Mac 会把旧版 ChatGPT Classic 当成新版。** `detectMacDesktop` 看到第一个 `ChatGPT.app` 就算装了，不核对是哪个应用。装在别的位置的也找不到。
- **终端里的 Codex 可能认不出来。** 检测只按后台程序的 PATH 查找，Mac 图形程序的 PATH 通常不含 `~/.local/bin` 和 `/opt/homebrew/bin`。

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
| 它做什么 | 检查系统和地区，用商店的接口下载安装，装完自动打开应用（[微软说明](https://learn.microsoft.com/en-us/windows/apps/distribute-through-store/how-to-use-store-web-installer-for-distribution)）。不需要打开商店应用 |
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
| [官方安装脚本](https://learn.chatgpt.com/docs/codex/cli) | 不用 | 选这个 |
| npm | 要 Node.js | 不选 |
| Homebrew | 要 Homebrew | 不选 |
| [GitHub 单文件](https://github.com/openai/codex/releases/latest) | 不用 | 不选。要自己管更新和 PATH，官方也说只拷 `codex.exe` 不算完整安装 |

读[脚本](https://github.com/openai/codex/blob/main/README.md)（[Mac](https://chatgpt.com/codex/install.sh)、[Windows](https://chatgpt.com/codex/install.ps1)）得到的细节：

- 从 `releases.openai.com` 下载，失败再试 GitHub，用 SHA-256 核对。0.180.0 的 Apple 芯片包 178 MB，Windows x64 包 209 MB。
- 程序放在 `~/.codex/packages/standalone`。命令入口在 Mac 是 `~/.local/bin/codex`，在 Windows 是 `%LOCALAPPDATA%\Programs\OpenAI\Codex\bin`。
- Mac 会在 `~/.zprofile` 或 `~/.bash_profile` 加一段 PATH，Windows 改用户 PATH。两边都要新开终端才生效。
- 重跑一次脚本就是更新。没有查到官方的独立版卸载命令。
- Windows 原生支持 x64 和 ARM64，不用 WSL，也不用管理员。
- **每个文件限时 5 分钟，不能续传。** 178 MB 要在 5 分钟内下完，需要约 5 Mbps。慢的网络会失败，再从 GitHub 重来。
- `CODEX_NON_INTERACTIVE=1` 时不提问，不会卸载客户原有的 npm 或 Homebrew 版本。

它和我们托管的登录在同一个 `~/.codex` 里，但脚本只写 `packages/`，不碰 `auth.json`。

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
| Mac 应用 | OpenAI 的 Team ID `2DC432GLL2`、应用标识 `com.openai.codex`、签名完整、已公证 | `desktopTrusted` 的条件对得上新安装包。要加上：检查内部每个组件、确认是 Developer ID 签名、确认公证 |
| 微软安装程序 | 有效的微软签名 | `authenticOpenAI` 只认 OpenAI，要改成能指定签名者。只能证明来自微软，装的是谁由下一行确认 |
| 装好的 Windows 应用 | 包身份是 `OpenAI.Codex_2p2nqsd0c76g0` | 名单 `desktopPackages` 可以直接用。要加「按包身份查有没有装」，系统接口是 [GetPackagesByPackageFamily](https://learn.microsoft.com/en-us/windows/win32/api/appmodel/nf-appmodel-getpackagesbypackagefamily) |
| Windows 离线包 | 商店签名有效，包名 `OpenAI.Codex`，发布者 `CN=50BDFD77-8903-4850-9FFE-6E8522F64D5B` | 不能用 `authenticOpenAI`：离线包由微软商店签名，不是 OpenAI 的证书（实测）。发布者算出来的后缀正是 `2p2nqsd0c76g0`（实测） |
| Codex 脚本 | Windows 脚本带 OpenAI OpCo, LLC 的签名（实测能读到）。Mac 脚本没有签名，只能靠 HTTPS 和固定域名 | 要试现有函数能不能验脚本，它是为程序文件写的 |

## 7. 会遇到的问题

「常见」是估计，没有统计数据。

| 问题 | 会不会常见 | 客户看到什么 | 我们怎么处理 | 还不行时 |
| --- | --- | --- | --- | --- |
| 国内下载慢或断掉 | 很常见 | 进度和剩余时间，断了显示「下载断了」 | Mac：自动重试并续传，关掉客户端下次也能接着下。跟随系统代理。Windows：由微软下载 | 「用浏览器下载」 |
| 代理按网站分流 | 常见 | 同上 | 现在不支持自动代理脚本（PAC），会变成直连。安装下载要用系统接口问出该走哪个代理 | 「用浏览器下载」，浏览器会按客户的规则走 |
| 下载期间官方换了新版 | 常见，几乎每天更新 | 进度回到 0 | 用 `If-Range` 判断。换了就从头下，不拼接两个版本 | 同上 |
| 下载地址变了 | 少见 | 「用浏览器下载」 | 地址写在客户端里，不由服务器下发。404 直接给退路，下个版本更新地址 | 官方下载页 |
| 磁盘不够 | 偶尔 | 还差多少 | 开始前检查。Mac 要 3 GB，Windows 要 4 GB | 清理后重试 |
| 没有管理员权限（Mac） | 少见 | 没有感觉 | 改装到 `~/Applications` | |
| 没有管理员权限（Windows） | 公司电脑常见 | 系统要管理员密码 | 不绕过 | 请管理员操作 |
| Mac 拦截 | 少见，新版已公证 | 系统提示来自互联网，是否打开 | 装之前自己核对公证。不关闭系统检查，不删除系统加的下载标记 | 按系统提示处理 |
| 公司电脑限制 | 少见 | 「没有装好」 | 不绕过 | 联系公司 IT |
| 杀毒软件误报 | Windows 偶尔。我们的程序没有签名，再去启动安装程序更容易被盯上 | 杀毒软件弹窗 | 只启动带微软签名的安装程序，不改安全设置，不教客户关杀毒 | 打开官网自己装 |
| Windows 商店不可用 | 国内常见 | 「ChatGPT 没有装好」 | 第一版给官网。第三步加离线安装包，它不经过商店下载 | 官网 |
| 装在别的位置 | 偶尔 | 正常显示已安装 | 问系统，不只看固定位置。排除废纸篓和还没拷出来的安装盘 | |
| 装的是旧版 | 偶尔 | 正常显示已安装 | 不插手，应用自己会更新 | |
| 装的是 ChatGPT Classic | 常见 | 显示要安装 ChatGPT | 装新版，不动旧版。Mac 上旧版占着 `ChatGPT.app` 时，新版装到 `~/Applications` | |
| 安装时 ChatGPT 正在运行 | 少见，新版在运行就说明已装 | 不出现安装 | 动手前再查一次。旧版在运行不影响 | |
| 装到一半断电或关掉 | 偶尔 | 再打开时接着下，或重新装 | 先放临时名字，核对后一步改名，不会留下半个应用 | 重试 |
| Codex 装好但终端找不到 | 常见 | 旧终端里提示找不到 | 装好时提示「打开新的终端窗口使用」。检测时直接看安装位置 | 重启电脑 |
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

小字只留两处，都是不写就会卡住：Windows 的「请在 Microsoft 的安装窗口里继续，系统询问时点「是」」，和出错时的处理办法。

### Mac 的步骤

1. 查有没有装，查磁盘和芯片。Intel 直接打开官方下载页。
2. 下载到客户端自己的缓存目录，记下 ETag 和大小，断了按它们续传。
3. 只读挂载安装盘，不在访达里显示。
4. 核对里面的应用。
5. 拷到目标目录的临时名字下，再核对一次。
6. 用「目标已存在就失败」的方式改名为 `ChatGPT.app`，绝不覆盖。
7. 推出安装盘，删掉缓存。

重新启动后不相信记录里写的进度，从第 1 步重新判断。残留的临时文件和安装盘由下次启动清理，只清理带我们标记的。

### Windows 的步骤

1. 查有没有装，查系统版本和磁盘。
2. 下载微软的安装程序（813 KB），核对微软签名后打开。
3. 每 2 秒按包身份查一次。查到就算装好，不看安装程序的返回值。
4. 安装程序关了，再等 30 秒仍没有，就显示「没有装好」。

微软的安装程序装完会自己打开 ChatGPT。客户这时点「一键上号」，走现有的「退出、写登录、重新打开」流程，刚打开 10 秒内不去关它的规则继续有效。

### 放在哪里

在桌面客户端的进程里做，不放进管理登录的后台，也不占它的锁。安装状态存成客户端目录里的一个小文件。客户端自己要更新时，正在拷贝就等它拷完，正在下载可以打断，更新后接着下。

### 为什么不选别的

| 做法 | 不选的原因 |
| --- | --- |
| 放在我们服务器上 | 条款不允许 |
| 下发第三方镜像地址 | 无法保证来源，条款问题一样 |
| 只放一个官网链接 | 最省事，可以做退路。但 600 MB 在国内容易断，还要自己拖进「应用程序」 |
| Windows 一律用离线包 | 855 MB 由我们下载，还要用没签名的程序申请管理员权限，系统会显示「未知发布者」 |
| winget | 有的电脑没有，走的也是商店，出错信息更难懂 |
| 微软安装程序的 `--silent` | 文件里有这个参数，公开说明里没有。用户也要求不静默安装 |
| Mac 用更新清单里的压缩包 | 747 MB，更大，而且地址没有文档 |
| 直接用 ChatGPT 自带的 Codex 当 CLI | 官方没有这样的用法，更新后路径可能变 |

## 9. 分几步

每一步都能单独上线。

| 步骤 | 内容 | 做完客户得到什么 |
| --- | --- | --- |
| 1 | 修好「有没有装」的判断。没装时显示「安装 ChatGPT」：Windows 打开微软安装程序，Mac 用浏览器下载官方安装包。装好后衔接上号 | 不再出现「上号成功却不知道去哪用」。最有用，先做 |
| 2 | Mac 在客户端里下载和安装 | Mac 也点一下就装好 |
| 3 | Windows 的离线安装包 | 商店不可用的客户也能装 |
| 4 | 「环境」页安装 Codex CLI | 会用终端的客户省事 |

建议第 1、2 步一起放进 0.7.3。第 3 步先看真实情况：如果国内真机上微软安装程序大多能装，就不急。第 4 步最后做，并先实测国内 5 分钟内能不能下完。

第 3 步要单独审查，因为它要管理员权限：安装包的核对必须由有权限的那个进程自己做，并且锁住文件，避免核对后被换掉。标准账户用别人的管理员密码时，要装给当前这位用户而不是管理员，官方命令 `Add-AppxProvisionedPackage` 之后可能要重新登录 Windows 才出现。

## 10. 怎么测

**自动测试：** 续传、文件中途换版本、服务器不支持续传、断网、磁盘满、每一步中断后重来、目标已存在、签名不对、只有 Classic、重复点击、代理设置。用假服务器和假安装包。检测部分要在 Mac 和 Windows 的 CI 上跑。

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

## 11. 还没弄清的

- 国内不用代理能不能连上 `persistent.oaistatic.com` 和 `releases.openai.com`，速度多少。
- 微软安装程序在国内的成功率，以及它的下载走不走客户的代理。
- 微软安装程序装给普通账户时，用了别人的管理员密码会怎样。
- Intel 版安装包有没有写进文档的地址。
- Mac 上由程序拷进去的应用，第一次打开是否还弹「来自互联网」。

## 12. 需要用户定

| | 问题 | 建议 |
| --- | --- | --- |
| 1 | 由我们的软件从官方下载并安装，条款没有明说允许 | 接受。只用官方地址，客户自己点，不转存安装包 |
| 2 | 默认装什么 | 只提示 ChatGPT，Codex CLI 放在「环境」页自选 |
| 3 | 第一版做到哪 | 第 1、2 步一起，放进 0.7.3 |
| 4 | Windows 用微软的安装窗口，会多一个别人的窗口 | 接受，官方推荐，也最不容易被杀毒软件拦 |
| 5 | Intel 芯片的 Mac | 只打开官方下载页，不单独做 |
| 6 | 测试机器 | 要一台国内网络的 Windows 电脑和一台没装过 ChatGPT 的 Mac，虚拟机也行 |

样图在主检出目录的 `dist/ui-install/`，不进 git。
