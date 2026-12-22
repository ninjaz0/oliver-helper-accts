# Oliver ACCTS 桌面端 UI 设计规范 · Graphite Tonal v1

> **状态：定稿。** 本规范由 Opus 5.5 与 Gemini 4 Neon 经过 3 轮讨论确定，适用于 `clients/desktop/frontend/`（Wails v3，原生 HTML/CSS/JS，不使用打包器）和共享的 `web/tokens.css`。
>
> 风格上借鉴 FlClash：色调分层、同心圆角、克制的强调色、线性图标、短促的动效。布局不照搬 FlClash，因为 Oliver ACCTS 只有 3 个界面，没有仪表盘。
>
> 文中所有颜色对比度都按 WCAG 2.x 公式实际计算过，标注的是**实测值**。

---

## 0. 设计原则（遇到冲突时按这个顺序取舍）

1. **用色调分层，不用描边。** 层级靠 `canvas → surface-1 → surface-2 → surface-3` 一级级变亮来表达。卡片边缘只用一圈 ring 阴影，不写 `border`。
2. **颜色只用在需要关注的地方。** 正常状态一律是中性色。强调色只用于主操作、选中态、开关和焦点。黄色、红色只用于告警。
3. **一个元素只给一个信号。** 选中态 = 色调块 + 实心勾，不再加描边或左侧色条。
4. **外壳半透明，内容不透明。** 卡片永远是实色，所以对比度在任何壁纸下都成立。
5. **两个平台共用一套 DOM 和 CSS。** 平台差异只通过 `data-platform`、`data-backdrop` 两个属性表达。

### 0.1 领域约束（所有界面、所有文案都要遵守）

- **不出现任何内部协议用语。** UI 上不能出现 A/B、lease、shared、dispatch、grant、slot、CODEX_HOME 等字样。
- 所有云端账号统一归入「云端」分组。独占和共享的差别**只**体现在可用的操作上：独占有「同步 / 归还」，共享有「刷新 / 退出托管」，不出现在任何标签上。
- v0.1.1 的功能全部保留：
  - 托管池换号（申请 / 审核中）；
  - 自更新，含增量包大小；
  - 本机个人槽位（切换 / 移除）；
  - 多个凭据目录（主目录 / 设为主目录 / 移除 / 添加）；
  - 恢复原登录；
  - 导出诊断；
  - ChatGPT 桌面端提示；
  - 三段归还进度与「重试归还」。
- 所有显示用的词，包括状态词、按钮组、剩余时长、提示优先级，都由 Go 的 `view.go` 产出。前端只负责把 `view` 映射到组件，**不自己拼业务文案**。

---

## 1. 根属性与文件结构

```
clients/desktop/frontend/
  boot.js          # 同步加载，放在 <head> 最前；根据 URL 参数设置根属性，避免首帧闪烁
  tokens.css       # 构建时从 web/tokens.css 复制，或通过 embed 引用同一份；不要手改
  app.css          # 组件和布局
  icons.svg        # SVG sprite（§4）
  popover.html / settings.html / login.html
  popover.js / settings.js / login.js / ui.js（共享组件渲染）
```

`<html>` 上的根属性：

| 属性 | 取值 | 由谁设置 |
|---|---|---|
| `data-window` | `popover` \| `settings` \| `login` | 各自的 html 文件静态写死 |
| `data-platform` | `mac` \| `windows` | `boot.js` 从 URL 参数读取 |
| `data-theme` | **不写** = 跟随系统；`light`；`dark` | `boot.js` 先设一次，之后通过 `ui:env` 事件更新 |
| `data-backdrop` | `translucent` \| `solid` | 同上 |

页面 URL 形如 `popover.html?platform=mac&theme=system&backdrop=translucent`。
- `theme=system` 时**删除** `data-theme` 属性。
- CSP 是 `default-src 'self'`，不能写内联脚本，所以 `boot.js` 必须是外部文件，并且同步加载。

```js
// boot.js —— 不允许有任何异步逻辑
(function () {
  var q = new URLSearchParams(location.search), d = document.documentElement;
  d.dataset.platform = q.get("platform") === "windows" ? "windows" : "mac";
  d.dataset.backdrop = q.get("backdrop") === "solid" ? "solid" : "translucent";
  var t = q.get("theme");
  if (t === "light" || t === "dark") d.dataset.theme = t; else delete d.dataset.theme;
})();

// 在界面模块加载前先缓存异常，待桥接可用后再写入本地日志。
(function () {
  const recent = [];
  let record;
  function capture(message, source, stack) {
    const item = { at: new Date().toISOString(), message: String(message || '界面异常').slice(0, 1000),
      source: String(source || '').split('?')[0].slice(0, 512), stack: String(stack || '').slice(0, 8192) };
    recent.push(item);
    if (recent.length > 30) recent.shift();
    if (record) record(item);
  }
  window.onerror = (message, source, line, column, err) => {
    capture(message, (source || '').split('?')[0] + ':' + line + ':' + column, err?.stack);
  };
  window.addEventListener('unhandledrejection', e => capture(e.reason?.message || e.reason, '', e.reason?.stack));
  window.attachErrorLog = fn => { record = fn; recent.forEach(fn); };
})();
```

---

## 2. Token（`web/tokens.css`，全部内容）

> 兼容性说明：
> - macOS 14 自带的 WebKit **不能依赖 `light-dark()`**，所以深色值要在 `[data-theme="dark"]` 和 `@media (prefers-color-scheme: dark)` 两处各写一遍。
> - CI 加一个测试，断言这两块声明逐字相同。
> - `color-mix()` 在 Safari 16.2+ 和 WebView2 111+ 中都可用。

```css
/* ===== Graphite Tonal v1 — shared tokens (web + desktop) ===== */

/* ---------- 1. 与主题无关 ---------- */
:root {
  /* 字体 */
  --font-sans: -apple-system, BlinkMacSystemFont, "SF Pro Text", "PingFang SC",
               "Segoe UI Variable Text", "Segoe UI", "Microsoft YaHei UI", "Microsoft YaHei", sans-serif;
  --font-mono: ui-monospace, "SF Mono", SFMono-Regular, "Cascadia Mono", Menlo, Consolas, monospace;

  --fw-regular: 400;
  --fw-medium: 500;
  --fw-semibold: 600;          /* 全局最高字重，中文同样不超过 600 */

  --fs-display: 20px;  --lh-display: 28px;   /* 登录标题、设置页标题 */
  --fs-title:   15px;  --lh-title:   22px;   /* 对话框标题 */
  --fs-body:    13px;  --lh-body:    20px;   /* 正文、列表行 */
  --fs-label:   12px;  --lh-label:   16px;   /* 按钮、胶囊、表单标签、分区标题 */
  --fs-caption: 11px;  --lh-caption: 14px;   /* 元信息；全局最小字号，禁止使用 10px */

  /* 间距：4 的倍数 */
  --sp-1: 4px;  --sp-2: 8px;  --sp-3: 12px; --sp-4: 16px;
  --sp-5: 20px; --sp-6: 24px; --sp-7: 32px;

  /* 圆角：同心规则为 卡片 14 = 行 10 + 内边距 4 */
  --r-xs: 6px;     /* 小标签 */
  --r-sm: 10px;    /* 按钮、输入框、行、提示条、抽屉、菜单项 */
  --r-md: 14px;    /* 卡片、菜单 */
  --r-lg: 18px;    /* 对话框 */
  --r-pill: 999px; /* 状态胶囊、换号胶囊、分段控件、开关、导航胶囊 */
  --r-window: 12px;/* 自绘的弹窗外壳（macOS） */

  /* 控件尺寸 */
  --h-sm: 28px;    /* 设置窗里的按钮、抽屉里的按钮、更新条按钮 */
  --h-md: 36px;    /* 弹窗操作区、对话框按钮 */
  --h-lg: 40px;    /* 登录窗输入框和按钮 */
  --h-row: 44px;   /* 账号行、设置行 */
  --h-row-2: 52px; /* 两行文字的设置行（凭据目录、组件） */

  /* 动效 */
  --ease-standard: cubic-bezier(.2, 0, 0, 1);
  --ease-decel:    cubic-bezier(.05, .7, .1, 1);
  --ease-exit:     cubic-bezier(.3, 0, 1, 1);
  --dur-1: 120ms;  /* 悬停、颜色变化 */
  --dur-2: 180ms;  /* 选中态、导航胶囊和开关的滑动、对话框进场 */
  --dur-3: 220ms;  /* 抽屉和提示区的展开、收起 */

  --scrim: rgba(0, 0, 0, .30);
}

/* ---------- 2. 浅色（默认） ---------- */
:root, [data-theme="light"] {
  color-scheme: light;

  --canvas:        #F4F6F9;
  --surface-1:     #FFFFFF;   /* 卡片 */
  --surface-2:     #ECEFF4;   /* 输入框、悬停行、中性胶囊、抽屉 */
  --surface-3:     #E2E6EE;   /* 按下、未选中的头像圆在悬停时 */
  --surface-float: #FFFFFF;   /* 菜单、对话框 */
  --seg-thumb:     #FFFFFF;   /* 分段控件的滑块 */
  --rail-solid:    #ECEFF4;   /* 不透明模式下的导航栏底色 */
  --toggle-off:    #CDD3DD;

  --ink-1: #11141A;           /* 在 canvas 上 17.0 */
  --ink-2: #4B5565;           /* 在 surface-3 上 6.02 */
  --ink-3: #656D7B;           /* 在 canvas 上 4.82，在 surface-2 上 4.52 */

  --hairline:    rgba(15, 23, 42, .06);
  --state-hover: rgba(15, 23, 42, .05);   /* 只用于幽灵按钮和导航项 */
  --state-press: rgba(15, 23, 42, .09);

  --accent:        #2563EB;   /* 填充色；白字在其上 5.17 */
  --accent-hover:  #1D4ED8;   /* 白字 6.70 */
  --accent-press:  #1E40AF;   /* 白字 8.72 */
  --on-accent:     #FFFFFF;
  --accent-ink:    #1D4ED8;   /* 文字、图标、勾、焦点环 */
  --accent-container:    #E8EFFE;
  --on-accent-container: #1D4ED8;   /* 5.81 */
  --leading-active:      #FFFFFF;   /* 选中行里的头像圆 */

  --success: #059669;  --success-ink: #047857;  --success-container: rgba(5, 150, 105, .10);
  --warn:    #B45309;  --warn-ink:    #92400E;  --warn-container:    rgba(180, 83, 9, .10);
  --danger:  #DC2626;  --danger-ink:  #B91C1C;  --danger-container:  rgba(220, 38, 38, .10);
  --danger-fill: #DC2626;  --danger-fill-hover: #B91C1C;   /* 白字 4.83 / 6.47 */

  --ring-card: 0 0 0 1px rgba(15, 23, 42, .05), 0 1px 2px rgba(15, 23, 42, .04);
  --shadow-1:  0 1px 2px rgba(15, 23, 42, .05);
  --shadow-2:  0 8px 24px -8px rgba(15, 23, 42, .18), 0 0 0 1px rgba(15, 23, 42, .06);
  --thumb-shadow: 0 1px 2px rgba(15, 23, 42, .20), 0 0 0 .5px rgba(15, 23, 42, .06);

  --glow: rgba(37, 99, 235, .10);   /* 登录窗顶部的径向光晕 */

  --brand-tile: #18181B;  --brand-ring: #FFFFFF;  --brand-dot: #3B82F6;
}

/* ---------- 3. 深色：显式指定 ---------- */
[data-theme="dark"] {
  color-scheme: dark;

  --canvas:        #111318;
  --surface-1:     #191C24;
  --surface-2:     #20242E;
  --surface-3:     #292E3A;
  --surface-float: #232733;
  --seg-thumb:     #353B48;
  --rail-solid:    #15171D;
  --toggle-off:    #3A4150;

  --ink-1: #EEF1F6;           /* 在 card 上 15.0 */
  --ink-2: #A9B2C2;           /* 在 surface-3 上 6.36 */
  --ink-3: #8590A2;           /* 在 card 上 5.28，在 surface-2 上 4.81 */

  --hairline:    rgba(255, 255, 255, .06);
  --state-hover: rgba(255, 255, 255, .06);
  --state-press: rgba(255, 255, 255, .10);

  --accent:        #2563EB;   /* 填充色两种模式相同，保证白字 ≥ 4.5 */
  --accent-hover:  #1D4ED8;
  --accent-press:  #1E40AF;
  --on-accent:     #FFFFFF;
  --accent-ink:    #7AA2FF;   /* 在 card 上 6.85 */
  --accent-container:    rgba(122, 162, 255, .16);
  --on-accent-container: #C9D8FF;   /* 9.08 */
  --leading-active:      rgba(122, 162, 255, .22);

  --success: #34D399;  --success-ink: #34D399;  --success-container: rgba(52, 211, 153, .14);
  --warn:    #FBBF24;  --warn-ink:    #FBBF24;  --warn-container:    rgba(251, 191, 36, .14);
  --danger:  #F87171;  --danger-ink:  #F87171;  --danger-container:  rgba(248, 113, 113, .14);
  --danger-fill: #DC2626;  --danger-fill-hover: #B91C1C;

  --ring-card: 0 0 0 1px rgba(255, 255, 255, .06);
  --shadow-1:  0 1px 2px rgba(0, 0, 0, .30);
  --shadow-2:  0 12px 32px -8px rgba(0, 0, 0, .55), 0 0 0 1px rgba(255, 255, 255, .08);
  --thumb-shadow: 0 1px 2px rgba(0, 0, 0, .40);

  --glow: rgba(122, 162, 255, .12);

  --brand-tile: #2A2F3A;  --brand-ring: #FFFFFF;  --brand-dot: #3B82F6;
}

/* ---------- 4. 深色：跟随系统（与第 3 块逐字相同，由 CI 校验） ---------- */
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    color-scheme: dark;
    --canvas: #111318; --surface-1: #191C24; --surface-2: #20242E; --surface-3: #292E3A;
    --surface-float: #232733; --seg-thumb: #353B48; --rail-solid: #15171D; --toggle-off: #3A4150;
    --ink-1: #EEF1F6; --ink-2: #A9B2C2; --ink-3: #8590A2;
    --hairline: rgba(255, 255, 255, .06); --state-hover: rgba(255, 255, 255, .06); --state-press: rgba(255, 255, 255, .10);
    --accent: #2563EB; --accent-hover: #1D4ED8; --accent-press: #1E40AF; --on-accent: #FFFFFF;
    --accent-ink: #7AA2FF; --accent-container: rgba(122, 162, 255, .16);
    --on-accent-container: #C9D8FF; --leading-active: rgba(122, 162, 255, .22);
    --success: #34D399; --success-ink: #34D399; --success-container: rgba(52, 211, 153, .14);
    --warn: #FBBF24; --warn-ink: #FBBF24; --warn-container: rgba(251, 191, 36, .14);
    --danger: #F87171; --danger-ink: #F87171; --danger-container: rgba(248, 113, 113, .14);
    --danger-fill: #DC2626; --danger-fill-hover: #B91C1C;
    --ring-card: 0 0 0 1px rgba(255, 255, 255, .06);
    --shadow-1: 0 1px 2px rgba(0, 0, 0, .30);
    --shadow-2: 0 12px 32px -8px rgba(0, 0, 0, .55), 0 0 0 1px rgba(255, 255, 255, .08);
    --thumb-shadow: 0 1px 2px rgba(0, 0, 0, .40);
    --glow: rgba(122, 162, 255, .12);
    --brand-tile: #2A2F3A; --brand-ring: #FFFFFF; --brand-dot: #3B82F6;
  }
}

/* ---------- 5. 平台 ---------- */
[data-platform="windows"] {
  --fs-body: 14px;   /* Segoe UI Variable 在 13px 时偏小 */
  --r-window: 8px;   /* 与 Win11 DWM 的 DWMWCP_ROUND 圆角一致 */
}

/* ---------- 6. 背景材质 ---------- */
[data-backdrop="translucent"] {
  --shell-bg: color-mix(in srgb, var(--canvas) 72%, transparent);
  --rail-bg:  color-mix(in srgb, var(--canvas) 72%, transparent);
}
[data-backdrop="solid"] {
  --shell-bg: var(--canvas);
  --rail-bg:  var(--rail-solid);
}
/* Go 端检测“减少透明度”后会直接改为 solid；这条媒体查询只是 CSS 侧的兜底 */
@media (prefers-reduced-transparency: reduce) {
  [data-backdrop="translucent"] {
    --shell-bg: var(--canvas);
    --rail-bg:  var(--rail-solid);
  }
}

/* ---------- 7. 减少动态效果 ---------- */
@media (prefers-reduced-motion: reduce) {
  :root { --dur-1: 0ms; --dur-2: 0ms; --dur-3: 0ms; }
  *:not(.spinner), *::before, *::after {
    animation-duration: .01ms !important;
    animation-iteration-count: 1 !important;
  }
}
```

### 2.1 Web 端迁移：旧名映射，先不改外观

在 `web/styles.css` 顶部引入 `tokens.css`，再加一段**别名映射**。第一阶段 web 端外观不变：

```css
:root {
  --bg: var(--canvas);          --surface: var(--surface-1);
  --surface-subtle: var(--surface-2);
  --ink: var(--ink-1);          --ink-secondary: var(--ink-2);  --ink-muted: var(--ink-3);
  --brand: var(--accent);       --brand-hover: var(--accent-hover);
  --brand-soft: var(--accent-container);
}
```

- web 在补完深色样式之前，`<html>` 上**必须写死 `data-theme="light"`**，防止系统深色模式把还没适配的页面变成深色。
- 第二阶段：
  - `.btn--primary` 从黑曜石色改为钴蓝（`--accent`）。黑曜石色只保留在 Logo 里。
  - 圆角迁移：`8→10`、`12→14`、`16→18`。

### 2.2 全局基础样式（`app.css` 开头）

```css
html, body { margin: 0; height: 100%; background: transparent; }
body {
  font: var(--fw-regular) var(--fs-body)/var(--lh-body) var(--font-sans);
  color: var(--ink-1);
  -webkit-font-smoothing: antialiased;
  letter-spacing: 0;                       /* 中文不加字距 */
  -webkit-user-select: none; user-select: none;
  cursor: default;                         /* 桌面端约定：按钮也用箭头光标 */
}
input, textarea { -webkit-user-select: text; user-select: text; }
.num, time, .mono { font-variant-numeric: tabular-nums; }
.mono { font-family: var(--font-mono); }
:focus { outline: none; }
:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }

/* 细滚动条：轨道透明 */
::-webkit-scrollbar { width: 10px; height: 10px; }
::-webkit-scrollbar-thumb {
  background: color-mix(in srgb, var(--ink-3) 35%, transparent);
  border: 3px solid transparent; background-clip: padding-box; border-radius: 999px;
}
::-webkit-scrollbar-track { background: transparent; }
```

- **数字一律用等宽数字**（`tabular-nums`），包括剩余时长、版本号、包大小、百分比、分页 `1/2`。
- 全局禁用右键菜单，输入框除外：`contextmenu` 事件里判断 `e.target.closest('input,textarea')`，否则 `preventDefault`。
- 禁止缩放：拦截 `Ctrl/⌘ + = - 0` 和触控板捏合。

---

## 3. 品牌标识

### 3.1 应用内 Logo（取自 `web/favicon.svg`，改为通过 CSS 变量着色）

```html
<svg class="brand-mark" viewBox="0 0 64 64" aria-hidden="true">
  <rect width="64" height="64" rx="15" fill="var(--brand-tile)"/>
  <circle cx="24" cy="32" r="10" fill="none" stroke="var(--brand-ring)" stroke-width="6"/>
  <circle cx="45.5" cy="32" r="5.5" fill="var(--brand-dot)"/>
</svg>
```

- 深色模式下 tile 是 `#2A2F3A`，再加一圈 `box-shadow: 0 0 0 1px rgba(255,255,255,.08)`（写在 `.brand-mark` 的圆角容器上），这样在 `#111318` 背景上仍能看出边缘。
- 使用尺寸：弹窗头部 24，登录窗 48，空状态 40。
- **废弃 Swift 版的 `key.fill` 蓝色图标块。**

### 3.2 托盘 / 菜单栏图标

用单色模板图：圆环加圆点，不带方块底。

```html
<svg viewBox="0 0 18 18"><circle cx="6.75" cy="9" r="3.5" fill="none" stroke="#000" stroke-width="2"/><circle cx="13.5" cy="9" r="2" fill="#000"/></svg>
```

- macOS 上设为 template image，由系统自动着色。
- Windows 上提供浅色和深色两套 `.ico`，并按任务栏主题切换。
- 异常时在右下角叠加一个 4px 的圆点：warn 用 `#F59E0B`，danger 用 `#EF4444`。叠加圆点的图需要关闭 template 模式。

---

## 4. 图标规范与清单（`icons.svg` sprite）

### 4.1 规格

| 属性 | 取值 |
|---|---|
| 网格 | `viewBox="0 0 24 24"` |
| 线条 | `stroke-width 1.75`，圆角端点和圆角连接（`stroke-linecap/linejoin: round`），`fill none` |
| 颜色 | 一律 `stroke: currentColor` |
| 显示尺寸 | 行内 / 按钮 **16**，账号行的来源图标 **15**，胶囊内 **14**，导航栏 **20** |
| 线宽缩放 | 不加 `vector-effect`，让线宽随尺寸自然缩放（16px 时视觉约 1.17px，和 SF Symbols regular 接近） |

使用方式：

```html
<svg class="icon" width="16" height="16"><use href="icons.svg#i-cloud"/></svg>
```

```css
.icon { flex: none; fill: none; stroke: currentColor; stroke-width: 1.75;
        stroke-linecap: round; stroke-linejoin: round; }
```

**不再使用带底色的图标块**（Swift 版的 `SymbolTile`）。唯一带圆底的是账号行和组件行行首的 28px 头像圆（§5.2）。

### 4.2 清单

下面的路径已在 headless Chromium 中按 48px 和 16px 渲染核对过。

```html
<svg xmlns="http://www.w3.org/2000/svg" style="display:none">
  <!-- 来源 -->
  <symbol id="i-cloud" viewBox="0 0 24 24"><path d="M7.5 18.5h9.75a4.25 4.25 0 0 0 .55-8.46A6 6 0 0 0 6.2 10.6 4 4 0 0 0 7.5 18.5Z"/></symbol>
  <symbol id="i-laptop" viewBox="0 0 24 24"><rect x="4.5" y="5" width="15" height="10.5" rx="1.75"/><path d="M2.5 19h19"/></symbol>

  <!-- 状态 -->
  <symbol id="i-check" viewBox="0 0 24 24"><path d="m5 12.5 4.5 4.5L19 7.5"/></symbol>
  <symbol id="i-check-circle-solid" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9.25" fill="currentColor" stroke="none"/><path d="m8 12.25 2.75 2.75L16 9.75" stroke="var(--icon-on-fill, #fff)" stroke-width="2"/></symbol>
  <symbol id="i-check-circle" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="m8.25 12.25 2.5 2.5 5-5"/></symbol>
  <symbol id="i-alert-triangle" viewBox="0 0 24 24"><path d="M10.3 4.2 2.9 17.1A2 2 0 0 0 4.6 20h14.8a2 2 0 0 0 1.7-2.9L13.7 4.2a2 2 0 0 0-3.4 0Z"/><path d="M12 9.5v4"/><path d="M12 16.75h.01"/></symbol>
  <symbol id="i-alert-circle" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 7.75v5"/><path d="M12 16.25h.01"/></symbol>
  <symbol id="i-info" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 11v5.25"/><path d="M12 7.75h.01"/></symbol>
  <symbol id="i-hourglass" viewBox="0 0 24 24"><path d="M6.5 3.5h11"/><path d="M6.5 20.5h11"/><path d="M7.5 3.5v2.25a4.5 4.5 0 0 0 1.8 3.6L12 11.5l2.7-2.15a4.5 4.5 0 0 0 1.8-3.6V3.5"/><path d="M7.5 20.5v-2.25a4.5 4.5 0 0 1 1.8-3.6L12 12.5l2.7 2.15a4.5 4.5 0 0 1 1.8 3.6v2.25"/></symbol>
  <symbol id="i-spinner" viewBox="0 0 24 24"><path d="M12 3.5a8.5 8.5 0 1 0 8.5 8.5"/></symbol>

  <!-- 操作 -->
  <symbol id="i-swap" viewBox="0 0 24 24"><path d="M4 8h15"/><path d="M15.5 4.5 19 8l-3.5 3.5"/><path d="M20 16H5"/><path d="M8.5 12.5 5 16l3.5 3.5"/></symbol>
  <symbol id="i-refresh" viewBox="0 0 24 24"><path d="M20 12a8 8 0 1 1-2.34-5.66"/><path d="M20 4.5v4h-4"/></symbol>
  <symbol id="i-sync" viewBox="0 0 24 24"><path d="M4.5 10.5A7.5 7.5 0 0 1 18 7.5"/><path d="M18.5 3.5v4.25h-4.25"/><path d="M19.5 13.5A7.5 7.5 0 0 1 6 16.5"/><path d="M5.5 20.5v-4.25h4.25"/></symbol>
  <symbol id="i-return" viewBox="0 0 24 24"><path d="M9 14 4 9l5-5"/><path d="M4 9h10.5a5.5 5.5 0 0 1 0 11H11"/></symbol>
  <symbol id="i-log-out" viewBox="0 0 24 24"><path d="M9.5 20.5H6a1.75 1.75 0 0 1-1.75-1.75V5.25A1.75 1.75 0 0 1 6 3.5h3.5"/><path d="M15.5 16.5 20 12l-4.5-4.5"/><path d="M20 12H9.5"/></symbol>
  <symbol id="i-log-in" viewBox="0 0 24 24"><path d="M14.5 3.5H18a1.75 1.75 0 0 1 1.75 1.75v13.5A1.75 1.75 0 0 1 18 20.5h-3.5"/><path d="M10 16.5 14.5 12 10 7.5"/><path d="M14.5 12H4"/></symbol>
  <symbol id="i-download" viewBox="0 0 24 24"><path d="M12 4v11"/><path d="m7.5 10.5 4.5 4.5 4.5-4.5"/><path d="M4.5 19.5h15"/></symbol>
  <symbol id="i-upload" viewBox="0 0 24 24"><path d="M12 15.5v-11"/><path d="m7.5 9 4.5-4.5L16.5 9"/><path d="M4.5 14v4.25A1.75 1.75 0 0 0 6.25 20h11.5a1.75 1.75 0 0 0 1.75-1.75V14"/></symbol>
  <symbol id="i-external" viewBox="0 0 24 24"><path d="M13.5 4.5h6v6"/><path d="M19.5 4.5 11 13"/><path d="M17.5 13.5v4.25a1.75 1.75 0 0 1-1.75 1.75h-9.5a1.75 1.75 0 0 1-1.75-1.75v-9.5A1.75 1.75 0 0 1 6.25 6.5h4.25"/></symbol>
  <symbol id="i-power" viewBox="0 0 24 24"><path d="M12 3v8.5"/><path d="M7 6.2a7.5 7.5 0 1 0 10 0"/></symbol>
  <symbol id="i-plus" viewBox="0 0 24 24"><path d="M12 5v14"/><path d="M5 12h14"/></symbol>
  <symbol id="i-trash" viewBox="0 0 24 24"><path d="M4 6.5h16"/><path d="M9.25 6.5V4.75A1.25 1.25 0 0 1 10.5 3.5h3a1.25 1.25 0 0 1 1.25 1.25V6.5"/><path d="M6 6.5l.85 12.4A1.75 1.75 0 0 0 8.6 20.5h6.8a1.75 1.75 0 0 0 1.75-1.6L18 6.5"/></symbol>
  <symbol id="i-star" viewBox="0 0 24 24"><path d="M12 3.6 14.47 9.2 20.56 9.82 15.99 13.9 17.29 19.88 12 16.8 6.71 19.88 8.01 13.9 3.44 9.82 9.53 9.2Z"/></symbol>
  <symbol id="i-more" viewBox="0 0 24 24"><circle cx="5.5" cy="12" r="1.25" fill="currentColor"/><circle cx="12" cy="12" r="1.25" fill="currentColor"/><circle cx="18.5" cy="12" r="1.25" fill="currentColor"/></symbol>
  <symbol id="i-x" viewBox="0 0 24 24"><path d="M6.5 6.5l11 11"/><path d="M17.5 6.5l-11 11"/></symbol>
  <symbol id="i-chevron-right" viewBox="0 0 24 24"><path d="m9.5 6 6 6-6 6"/></symbol>
  <symbol id="i-chevron-down" viewBox="0 0 24 24"><path d="m6 9.5 6 6 6-6"/></symbol>
  <symbol id="i-eye" viewBox="0 0 24 24"><path d="M2.75 12S6 5.75 12 5.75 21.25 12 21.25 12 18 18.25 12 18.25 2.75 12 2.75 12Z"/><circle cx="12" cy="12" r="3"/></symbol>
  <symbol id="i-eye-off" viewBox="0 0 24 24"><path d="M9.9 6A9.6 9.6 0 0 1 12 5.75c6 0 9.25 6.25 9.25 6.25a16 16 0 0 1-2.3 3.1"/><path d="M6.6 7.6A15.6 15.6 0 0 0 2.75 12S6 18.25 12 18.25a9.4 9.4 0 0 0 5.4-1.65"/><path d="M9.9 9.9a3 3 0 0 0 4.2 4.2"/><path d="m3.5 3.5 17 17"/></symbol>

  <!-- 导航 / 对象 -->
  <symbol id="i-user" viewBox="0 0 24 24"><circle cx="12" cy="8.25" r="4"/><path d="M4.5 20a7.5 7.5 0 0 1 15 0"/></symbol>
  <symbol id="i-layers" viewBox="0 0 24 24"><path d="M12 3.5 3.5 8 12 12.5 20.5 8Z"/><path d="m3.5 12 8.5 4.5 8.5-4.5"/><path d="m3.5 16 8.5 4.5 8.5-4.5"/></symbol>
  <symbol id="i-settings" viewBox="0 0 24 24"><path d="M18.73 10.07 21.08 10.24 21.08 13.76 18.73 13.93 18.12 15.39 19.67 17.17 17.17 19.67 15.39 18.12 13.93 18.73 13.76 21.08 10.24 21.08 10.07 18.73 8.61 18.12 6.83 19.67 4.33 17.17 5.88 15.39 5.27 13.93 2.92 13.76 2.92 10.24 5.27 10.07 5.88 8.61 4.33 6.83 6.83 4.33 8.61 5.88 10.07 5.27 10.24 2.92 13.76 2.92 13.93 5.27 15.39 5.88 17.17 4.33 19.67 6.83 18.12 8.61Z"/><circle cx="12" cy="12" r="3"/></symbol>
  <symbol id="i-terminal" viewBox="0 0 24 24"><rect x="3" y="4.5" width="18" height="15" rx="2.25"/><path d="m7 9.5 3 2.5-3 2.5"/><path d="M12.5 15h4.5"/></symbol>
  <symbol id="i-app-window" viewBox="0 0 24 24"><rect x="3" y="4.5" width="18" height="15" rx="2.25"/><path d="M3 9h18"/><path d="M6.25 6.75h.01"/><path d="M8.75 6.75h.01"/></symbol>
  <symbol id="i-package" viewBox="0 0 24 24"><path d="M12 2.75 20.25 7.25v9.5L12 21.25 3.75 16.75v-9.5Z"/><path d="M3.75 7.25 12 11.75l8.25-4.5"/><path d="M12 11.75v9.5"/></symbol>
  <symbol id="i-folder" viewBox="0 0 24 24"><path d="M3.5 7.25A1.75 1.75 0 0 1 5.25 5.5h4l2 2.25h7.5a1.75 1.75 0 0 1 1.75 1.75v8.75A1.75 1.75 0 0 1 18.75 20H5.25a1.75 1.75 0 0 1-1.75-1.75Z"/></symbol>
</svg>
```

### 4.3 图标用途

| 图标 | 用在 |
|---|---|
| `cloud` / `laptop` | 账号行的来源头像（§5.2） |
| `check-circle-solid` | 账号行选中勾（`color: var(--accent-ink)`，`--icon-on-fill` 浅色为 `#fff`、深色为 `#111318`） |
| `swap` / `hourglass` | 换号胶囊：申请换号 / 审核中 |
| `sync` / `return` / `refresh` / `log-out` / `log-in` | 同步 / 归还 / 刷新、重试 / 退出托管、退出登录 / 登录 |
| `download` | 更新条 |
| `upload` | 导出诊断 |
| `settings` / `external` / `power` | 弹窗底栏：设置 / 门户 ↗ / 退出 |
| `user` / `layers` / `settings` | 导航栏：账号 / 环境 / 通用 |
| `terminal` / `app-window` / `package` | 组件行：Codex CLI / ChatGPT 桌面端 / 内置 CLI |
| `folder` / `star` / `trash` / `plus` | 凭据目录 / 设为主目录 / 移除 / 添加目录 |
| `alert-triangle` / `alert-circle` / `info` / `check-circle` | 提示条：warn / danger / info / success |
| `more` / `chevron-right` / `eye` / `eye-off` / `x` / `spinner` | ⋯ 菜单 / 翻页 / 密码显示与隐藏 / 关闭 / 加载中 |

转圈动画：

```css
.spinner { animation: spin 800ms linear infinite; }
@keyframes spin { to { transform: rotate(360deg); } }
```

---

## 5. 组件规格

所有尺寸单位都是 CSS px。状态类名统一用 `is-*` 前缀。

### 5.1 卡片 `.card`

```css
.card { background: var(--surface-1); border-radius: var(--r-md); padding: var(--sp-1);
        box-shadow: var(--ring-card); }
```

- 卡片永远不透明，不写 `border`。
- 卡片内部的行与行之间，需要时才画分隔线：

```css
.row + .row::before { content: ""; position: absolute; top: 0; left: 12px; right: 12px;
                      height: 1px; background: var(--hairline); }
```

- **账号行之间不画分隔线**（靠悬停色块区分）。设置行之间画分隔线。

### 5.2 账号行 AccountRow（弹窗和设置窗共用）

```
| 8 | ◯28 | 10 | 主文字（13/20 500）              | meta  | 8 | ✓16 | 8 |
|   |     |    | 可选副文字（11/14 ink-3）         |       |   |     |   |
```

**行本身**

| 属性 | 值 |
|---|---|
| 高度 | 44 |
| 圆角 | 10 |
| 内边距 | `0 8px` |
| 布局 | `display:flex; align-items:center; gap:10px` |
| 位置 | 卡片内边距 4，所以头像圆的左边距离卡片边缘 12 |

**头像圆**：28×28，`border-radius:999px`，图标 15px。
- 云端账号一律用 `cloud`，本机账号一律用 `laptop`。
- **不用首字母**：托管池邮箱常有相同前缀，例如 `pool-01@`、`pool-02@`，首字母会撞；本机槽位也可能没有邮箱。

**文字**
- 主文字是 `label`（邮箱或槽位名），`var(--fs-body)/18px var(--fw-medium) var(--ink-1)`，单行省略，`title` 属性放完整值。
- 副文字 `subtitle` 是可选的，例如同一邮箱下不同工作区的名称，11/14、`ink-3`。有副文字时，主文字行高改为 16，两行文字一起垂直居中，行高仍是 44。

**行尾 meta**：12/16、`tabular-nums`，`margin-left:auto`。
- 云端账号显示剩余时长，如 `剩 4 小时`，用 `ink-2`。
- 本机账号显示套餐，如 `Plus`，用 `ink-3`。
- `待同步`、`审核中` 这类状态用纯文字 `ink-3`，**不加胶囊**。

**每行不加「云端」「本机」标签。**

**行尾勾位**：16×16 的固定占位，**始终保留宽度**，避免切换选中项时内容跳动。只有选中行才显示 `check-circle-solid`。

**状态样式**

| 状态 | 行背景 | 头像圆 | 头像图标 | 文字 | 其他 |
|---|---|---|---|---|---|
| 默认 | 透明 | `--surface-2` | `--ink-2` | `ink-1` | — |
| 悬停（可点击时） | `--surface-2` | `--surface-3` | `--ink-2` | — | 过渡 `background var(--dur-1) var(--ease-standard)` |
| 按下 | `--surface-3` | — | — | — | **列表行不做缩放** |
| 选中 `.is-active` | `--accent-container` | `--leading-active` | `--accent-ink` | 主文字 `--on-accent-container`，字重仍为 500；meta 用 `--on-accent-container`，透明度 .8 | 显示勾；悬停时背景不变 |
| 切换中 `.is-switching` | — | 内容换成 16px `spinner`，颜色 `--accent-ink` | — | — | 整个列表 `pointer-events:none` |
| 禁用 `.is-disabled` | — | — | — | — | `opacity:.5`，不响应悬停 |
| 键盘焦点 | — | — | — | — | `:focus-visible` 时显示 2px `--accent-ink` 描边，`outline-offset:-2px` |

**交互**
- **弹窗里**：点击整行即切换。如果切换前需要归还当前账号，先在该行下方展开「归还并切换」抽屉（§5.5）。
- **设置窗里**：行本身不响应点击，避免误触。行尾多一个操作位，位于 meta 和勾位之间：
  - 非选中行：悬停或 `:focus-within` 时淡入「切换」次要按钮（`btn--secondary btn--sm`，`opacity 0→1`，`var(--dur-1)`）。用 `visibility` 预留宽度，所以不会挤动其他内容。
  - 本机行：始终显示 ⋯ 菜单按钮（§5.12），菜单里有「移除」。

### 5.3 分组标题 GroupHeader 与换号胶囊 SwapChip

**分组标题**
- 高 28，内边距 `0 8px`，`display:flex; align-items:center; justify-content:space-between`。
- 文字只有**纯文字**「云端」或「本机」，不带图标：11/14、500、`ink-3`。
- 卡片里第二个分组标题加 `margin-top:8px`。分组之间不画分隔线。
- **规则：分组不为空就显示标题**。即使只有一种来源也显示，保持一致。

**换号胶囊**（只在「云端」标题右侧，且只对托管池用户渲染）

| 属性 | 值 |
|---|---|
| 高度 | 22 |
| 内边距 | `0 8px 0 6px` |
| 圆角 | 999 |
| 间距 | `gap:4px` |
| 图标 | 14 |
| 文字 | 12/16、500 |
| 默认 | 底色 `--surface-2`，文字 `--ink-2`，图标 `swap`，文案「申请换号」 |
| 悬停 | 底色 `--surface-3` |
| 按下 | `transform: scale(.98)`（胶囊算按钮） |
| 审核中 | 图标 `hourglass`，文案「审核中」，文字 `--ink-3`，`aria-disabled="true"`，不响应悬停 |
| 禁用 | `opacity:.45`。归还进行中或有其他操作进行中时禁用 |

**不使用强调色。** 强调色只留给主操作和选中态。

### 5.4 状态胶囊 StatusPill

| 属性 | 值 |
|---|---|
| 高度 | 22 |
| 内边距 | `0 8px` |
| 圆角 | 999 |
| 间距 | `gap:6px` |
| 圆点 | 6×6 |
| 文字 | 12/16、500 |

`view.go` 输出 `{ text, tone }`。tone 与样式、状态词的对应关系：

| tone | 底色 | 圆点 | 文字色 | 状态词（来自 `view.go`） |
|---|---|---|---|---|
| `ok` | `--surface-2` | `--success` | `--ink-2` | 在线 |
| `busy` | `--surface-2` | `--accent-ink`，带脉冲 | `--ink-2` | 连接中、重连中、归还中 |
| `idle` | `--surface-2` | `--ink-3` | `--ink-2` | 未登录、未托管 |
| `warn` | `--warn-container` | `--warn` | `--warn-ink` | 已暂停、离线、待重试、已暂清 |
| `danger` | `--danger-container` | `--danger` | `--danger-ink` | 凭证过期、已失效 |

新协议（`lifecycle.protocolVersion == 2`）断网重连时为「重连中」；`disconnected` 表示没有运行中的托管连接（未开始、已停止或因错误结束），不会自动重连，显示「未托管」，不出现「已离线，网络恢复后会自动重连。」。「离线」只用于旧协议快照。

脉冲动画：

```css
@keyframes pulse { 0%,100% { opacity: 1 } 50% { opacity: .35 } }
/* 1.2s ease-in-out infinite；减少动态效果时停止 */
```

### 5.5 提示区：两条通道

**系统通道 `.notice-slot`**：系统发起的状态信息。同一时刻只显示一条，并且可以翻页。

| 优先级 | 类型 | tone | 图标 | 行尾 |
|---|---|---|---|---|
| 1 | 归还进度 / 归还中断 | info / warn | 步骤条（§5.6） | — |
| 2 | 操作错误；后台最近一次启动或连接失败的原因（Go `last_error`，warn / `alert-triangle`，已由失效、过期、冲突、待归还、只读提示说明时不出现） | danger | `alert-circle` | 可关闭 `x` |
| 3 | 已失效 / 凭证过期 | danger | `alert-circle` | —（主按钮已变为「重新登录」） |
| 4 | 已暂停 / 离线 / 已暂清 | warn | `alert-triangle` | — |
| 4 | 共享账号用量采集待核验或异常 | info / warn | `info` / `alert-triangle` | 显示原因，不提供换号操作 |
| 5 | 授权列表确认当前授权在 1 小时内到期 | warn | `hourglass` | 「申请换号」小按钮（仅在换号可用时） |
| 6 | ChatGPT 桌面端提示 | info | `info` | 「知道了」 |
| 7 | 临时信息 / 成功（如“已提交换号申请”） | info / success | `info` / `check-circle` | 4 秒后自动消失 |

**提示条 `.notice` 的样式**

| 属性 | 值 |
|---|---|
| 最小高度 | 40 |
| 圆角 | 10 |
| 内边距 | `10px 12px` |
| 布局 | `display:flex; gap:10px; align-items:flex-start` |
| 图标 | 16，`margin-top:1px` |
| 文字 | 12/18、`--ink-1`；多行时自然换行，**不省略** |
| 描边 | 无 |

| tone | 底色 | 图标色 |
|---|---|---|
| info | `--surface-2` | `--ink-2` |
| success | `--success-container` | `--success-ink` |
| warn | `--warn-container` | `--warn-ink` |
| danger | `--danger-container` | `--danger-ink` |

**行尾按钮**：用 `btn--ghost btn--sm`，高 24（这一处特例为 24），文字颜色随 tone 的 ink 色。

**翻页 `1/2 ›`**：队列里有不止一条时，出现在行尾最右侧。
- 11/14、`tabular-nums`、`--ink-3`，后面跟一个 20×20 的 `chevron-right` 幽灵图标按钮。
- 点击切到下一条，循环。
- 一旦有**更高优先级**的条目进入队列，回到第 1 条。

**进出动画**：用和抽屉相同的 `grid-template-rows` 展开方式，透明度 `0→1`，时长 `var(--dur-3)`。

**提示区为空时**，容器高度为 0，也不占用父容器的 `gap`：用 `:empty` 或 `hidden` 控制，并让父容器把这一项排除在 gap 之外。

**用户通道：上下文抽屉 `.drawer`**：用户自己发起的内容，**贴在触发它的元素正下方**展开。

```css
.drawer { display: grid; grid-template-rows: 0fr; opacity: 0;
          transition: grid-template-rows var(--dur-3) var(--ease-standard),
                      opacity var(--dur-3) var(--ease-standard); }
.drawer.is-open { grid-template-rows: 1fr; opacity: 1; }
.drawer > .drawer__inner { overflow: hidden; min-height: 0; }
.drawer__panel { margin-top: 4px; background: var(--surface-2); border-radius: var(--r-sm);
                 padding: 10px; display: flex; flex-direction: column; gap: 8px; }
```

- 抽屉里的文字是 12/18、`--ink-2`。
- 按钮行右对齐，`gap:8px`：「取消」用 `btn--ghost btn--sm`，确认用 `btn--primary btn--sm`。
- **同一时刻只允许打开一个抽屉**。
- 按 Esc：先关抽屉，没有抽屉时再关窗口。
- 抽屉里的输入框底色用 `--surface-1`，因为抽屉面板本身已经是 `surface-2`。

| 抽屉 | 位置 | 内容 |
|---|---|---|
| 换号申请 | 「云端」分组标题下方，在卡片内 | 输入框「原因（可选）」高 32；按钮「取消」「提交」（提交中显示 spinner +「提交中…」） |
| 确认归还 | 弹窗操作区下方 | 「将上传最新凭据并恢复原登录。」按钮「取消」「确认归还」 |
| 归还并切换 | 目标账号行下方 | 「将先归还当前账号，再切换到目标账号。」按钮「取消」「归还并切换」 |

设置窗的确认操作使用对话框（§5.11），不用抽屉。

### 5.6 三节点归还步骤条 ReturnStepper

它在系统通道里作为第 1 优先级的提示条显示。

```
正在归还账号                               1/2 ›
 ●━━━━━━━━━━━◉─────────────○
上传          清理          完成
```

**整体**
- 提示条底色 `--surface-2`，中断时改为 `--warn-container`。
- 标题 12/16、600、`ink-1`：「正在归还账号」，中断时「归还未完成，可重试」。
- 标题下方 8px 是节点行。

**节点**：直径 14。

| 节点状态 | 样式 |
|---|---|
| 待开始 | 底色 `--surface-3` |
| 进行中 | 底色 `--surface-1`，加 `box-shadow: inset 0 0 0 2px var(--accent-ink)`，内含 6px 实心圆点 `--accent-ink`，圆点带脉冲 |
| 已完成 | 底色 `--success`，内含 10px 白色 `check`，线宽 2.5 |
| 中断 | 底色 `--warn`，内含白色「!」 |

**连线**
- 高 2、圆角 1、`flex:1`、`margin: 0 6px`。
- 默认 `--surface-3`。左侧节点已完成时填 `--success`。
- 正在进行的那一段显示流光：

```css
background: linear-gradient(90deg, var(--surface-3) 0%, var(--accent-ink) 50%, var(--surface-3) 100%);
background-size: 200% 100%;
animation: flow 1.2s linear infinite;
```

- 中断时，中断点左侧的连线改为 `--warn`。

**节点标签**：位于节点正下方 4px，11/14、500。
- 待开始 `ink-3`，进行中 `ink-1`，已完成 `ink-2`。

**阶段映射**（来自 snapshot 的 `returnStage`）

| returnStage | 上传 | 清理 | 完成 | 其他 |
|---|---|---|---|---|
| `uploading` | 进行中 | 待开始 | 待开始 | — |
| `wiping`、`confirming` | 已完成 | 进行中 | 待开始 | — |
| `done` | 已完成 | 已完成 | 已完成 | 1.5 秒后移出队列 |
| `failed`，或需要重试 | — | — | — | 中断样式；操作区主按钮变为「重试归还」 |

### 5.7 更新条 UpdateBar（独立通道，永远不会被其他提示挤掉）

| 属性 | 值 |
|---|---|
| 高度 | 40 |
| 背景 | `--surface-1` |
| 圆角 | 10 |
| 阴影 | `--ring-card` |
| 内边距 | `0 6px 0 12px` |
| 布局 | `gap:8px`，`position:relative; overflow:hidden` |
| 图标 | `download` 16，`--accent-ink` |

**文字**：「新版本 v0.1.2」12/16、600、`ink-1`，后面跟「 · 1.2 MB · 增量」12/16、400、`ink-3`、`tabular-nums`。不是增量包时去掉「 · 增量」。

**行尾按钮**（`btn--sm`）

| 状态 | 按钮 / 文字 |
|---|---|
| 可以自更新 | 主按钮「更新」 |
| 不能自更新 | 次要按钮「详情」，点击打开设置窗「通用」页并定位到版本与更新 |
| 失败 | 图标换成 `alert-circle`（`--danger-ink`），文字「更新失败」，按钮「重试」 |
| 更新中 | 隐藏按钮，文字换成阶段文案：「下载中 46%」/「校验中…」/「安装中…」 |

**进度线**（更新中才显示）

```css
.update-bar__progress { position:absolute; left:0; bottom:0; height:2px;
                        background: var(--accent); width: var(--p);
                        transition: width var(--dur-2) linear; }
```

不知道进度时，显示一段 30% 宽的线条，以 1.4 秒为周期从左滑到右。

### 5.8 按钮

```css
.btn { display:inline-flex; align-items:center; justify-content:center; gap:6px;
       height: var(--h-md); padding: 0 14px; border: 0; border-radius: var(--r-sm);
       font: var(--fw-medium) var(--fs-body)/1 var(--font-sans); white-space: nowrap;
       transition: background-color var(--dur-1) var(--ease-standard),
                   transform var(--dur-1) var(--ease-standard); }
.btn:active:not(:disabled) { transform: scale(.98); }   /* 只有按钮缩放，列表行不缩放 */
.btn:disabled, .btn[aria-disabled="true"] { opacity: .45; pointer-events: none; }
.btn .icon { width: 16px; height: 16px; }
```

**尺寸**

| 尺寸 | 高度 | 内边距 | 文字 |
|---|---|---|---|
| `btn--sm` | 28 | `0 10px` | 12/16、500，图标 14 |
| 默认 | 36 | `0 14px` | body、500 |
| `btn--lg` | 40 | `0 16px` | body、600 |
| `btn--block` | — | — | `width:100%` |
| `btn--icon` | 与高度相同的正方形 | 0 | 只放图标 |

**变体**

| 变体 | 默认 | 悬停 | 按下 | 用途 |
|---|---|---|---|---|
| `btn--primary` | `--accent` 底，`--on-accent` 字，`--shadow-1` | `--accent-hover` | `--accent-press` | 每个视图**最多一个** |
| `btn--secondary` | `--surface-1` 底，`--ink-1` 字，`--ring-card` | `--surface-2` | `--surface-3` | 放在 canvas 上，或放在会变色的悬停行里 |
| `btn--tonal` | `--surface-2` 底，`--ink-1` 字，无阴影 | `--surface-3` | — | 卡片内的静态设置行（例如「检查更新」「导出…」） |
| `btn--ghost` | 透明，`--ink-2` 字 | `--state-hover`，`--ink-1` 字 | `--state-press` | 底栏、取消、文字链接 |
| `btn--danger` | `--danger-fill` 底，白字 | `--danger-fill-hover` | — | 只用在危险确认对话框的确认按钮上 |
| `btn--danger-ghost` | 透明，`--danger-ink` 字 | `--danger-container` | — | 设置窗的「退出登录」 |

**忙碌状态** `.is-busy`：文字前插入 14px `spinner`，文字换成进行时，例如「登录中…」「检查中…」。用 `min-width` 锁定原宽度，避免按钮宽度跳动。同时设置 `aria-busy="true"` 并禁用按钮。

**焦点**：全局使用 `:focus-visible` 描边（2px `--accent-ink`，偏移 2）。

### 5.9 开关 Toggle（34×20）

```html
<button class="toggle" role="switch" aria-checked="true"><span class="toggle__thumb"></span></button>
```

```css
.toggle { position:relative; width:34px; height:20px; border:0; padding:0; border-radius:999px;
          background: var(--toggle-off); transition: background-color var(--dur-2) var(--ease-standard); }
.toggle__thumb { position:absolute; top:2px; left:2px; width:16px; height:16px; border-radius:50%;
                 background:#FFFFFF; box-shadow: var(--thumb-shadow);
                 transition: transform var(--dur-2) var(--ease-standard); }
.toggle[aria-checked="true"] { background: var(--accent); }
.toggle[aria-checked="true"] .toggle__thumb { transform: translateX(14px); }
.toggle:disabled, .toggle[aria-disabled="true"] { opacity:.45; }
```

- 点击整行设置也能切换开关。行上加 `aria-labelledby` 指向标题。
- 写入进行中（含确认对话框打开期间）开关设 `aria-disabled="true"`，忽略点击、空格和整行点击，但保留焦点；`disabled` 只用于不能更改的情况。
- 写入失败时开关回弹到原状态，并在系统通道显示一条错误。

### 5.10 分段控件 SegmentedControl（外观：跟随系统 / 浅色 / 深色）

| 部分 | 规格 |
|---|---|
| 容器 | 宽 240，高 28，内边距 2，圆角 999，底色 `--surface-2`，`position:relative; display:grid; grid-template-columns:repeat(3,1fr)` |
| 滑块 `.seg__thumb` | 绝对定位，`top:2; bottom:2; left:2`，宽 `calc((100% - 4px)/3)`，圆角 999，底色 `--seg-thumb`，阴影 `--shadow-1`；位置 `transform: translateX(calc(100% * var(--i)))`，过渡 `var(--dur-2) var(--ease-standard)` |
| 选项 | 高 24，12/16、500；未选中 `--ink-2`，选中 `--ink-1`。用 `role="radiogroup"` / `role="radio"`，左右方向键切换 |

选择后立即生效：调用 `Bridge.Call("set_appearance", {mode: "system"|"light"|"dark"})`，详见 §7.3。

### 5.11 对话框 Modal（只用于设置窗）

| 部分 | 规格 |
|---|---|
| 遮罩 | `position:fixed; inset:0; background: var(--scrim)`，淡入 `var(--dur-1)` |
| 对话框 | 宽 340，圆角 **18**，底色 `--surface-float`，阴影 `--shadow-2`，内边距 20，`display:flex; flex-direction:column; gap:12px` |
| 标题 | 15/22、600、`ink-1` |
| 正文 | body/20、`ink-2` |
| 按钮行 | `margin-top:8px`，右对齐，`gap:8px`，默认尺寸（36）；左边是「取消」（`btn--secondary`），右边是确认按钮（`btn--primary` 或 `btn--danger`） |
| 进场 | `opacity 0→1` + `scale(.96→1)`，`var(--dur-2) var(--ease-decel)` |
| 退场 | `var(--dur-1) var(--ease-exit)` |

**键盘与焦点**
- 焦点锁在对话框内。
- Esc 等于取消。
- 普通对话框打开时，焦点在确认按钮上，Enter 等于确认。
- **危险对话框打开时，焦点在「取消」上。**
- 点击遮罩等于取消。

**对话框清单**（文案沿用 v0.1.1）

| 标题 | 正文 | 确认按钮 |
|---|---|---|
| 退出登录？ | 退出后将恢复原登录并释放当前设备名额。 | `btn--danger`「退出登录」 |
| 恢复原登录？ | 将退出当前托管并恢复接管前的本机登录。 | `btn--primary`「恢复」 |
| 确认归还？ | 将上传最新凭据并恢复原登录。 | `btn--primary`「确认归还」 |
| 归还并切换？ | 将先归还当前账号，再切换到目标账号。 | `btn--primary`「归还并切换」 |
| 移除这个本机账号？ | 移除后将删除该账号在本地保存的登录副本。 | `btn--danger`「移除」 |
| 移除这个凭据目录？ | 不再管理该目录，目录里的文件不会被删除。 | `btn--danger`「移除」 |

### 5.12 ⋯ 菜单 OverflowMenu

**触发按钮**：`btn--ghost btn--icon btn--sm`（28×28），图标 `more` 16，`aria-haspopup="menu"`。

**菜单**

| 属性 | 值 |
|---|---|
| 最小宽度 | 168 |
| 内边距 | 4 |
| 圆角 | 14（= 菜单项 10 + 内边距 4） |
| 底色 | `--surface-float` |
| 阴影 | `--shadow-2` |
| 层级 | `z-index:50` |
| 定位 | 触发按钮右下方，间距 4，右边缘对齐；下方空间不够时向上翻 |
| 动画 | `opacity` + `translateY(-4px→0)`，`var(--dur-1)` |

**菜单项**
- 高 32，圆角 10，内边距 `0 10px`，`gap:8px`，图标 16，文字 body、`ink-1`。
- 悬停或键盘高亮时底色 `--surface-2`。
- 危险项：文字和图标用 `--danger-ink`，悬停底色 `--danger-container`。
- 分隔线：1px `--hairline`，`margin: 4px 6px`。

**键盘**：上下方向键移动，Enter 执行，Esc 关闭并把焦点还给触发按钮。点击外部或窗口失焦时关闭。

### 5.13 输入框 TextField

```css
.field { display:flex; flex-direction:column; gap:6px; }
.field__label { font: var(--fw-medium) var(--fs-label)/var(--lh-label) var(--font-sans); color: var(--ink-2); }
.input { height: var(--h-lg); padding: 0 12px; border: 0; border-radius: var(--r-sm);
         background: var(--surface-2); color: var(--ink-1);
         font: var(--fw-regular) var(--fs-body)/var(--lh-body) var(--font-sans);
         transition: background-color var(--dur-1), box-shadow var(--dur-1); }
.input::placeholder { color: var(--ink-3); }
.input:hover { background: var(--surface-3); }
.input:focus { background: var(--surface-1); box-shadow: 0 0 0 2px var(--accent-ink); outline: none; }
.input.is-invalid { box-shadow: 0 0 0 2px var(--danger); }
.input--sm { height: 32px; font-size: var(--fs-label); }
```

**带「小眼睛」的密码框**
- 外面包一层 `position:relative`，输入框右内边距改为 40。
- 小眼睛按钮 `btn--ghost btn--icon`，28×28，`position:absolute; right:6px; top:6px`，圆角 8。
- 图标在 `eye` 和 `eye-off` 之间切换，`aria-label` 在「显示密码」和「隐藏密码」之间切换。
- **输入框内不放前置图标。**

### 5.14 生命周期卡片与退出确认（[lifecycle-ui-contract.md](lifecycle-ui-contract.md) §5）

**生命周期面板 `.life-panel`**：弹窗里放在提示区与账号卡之间，设置窗放在「账号」页提示区下方。`flex-direction:column; gap:8px`，没有内容时 `hidden`，不占父容器的 gap。卡片沿用提示条 `.notice` 的底色、圆角、内边距和图标色，多一行右对齐按钮（`btn--sm` 高 28，`gap:8px`，上间距 8）。所有文字取自 `view.lifecycle`，前端只写按钮标签。

| 顺序 | 卡片 | tone / 图标 | 内容 | 按钮 |
|---|---|---|---|---|
| 1 | 只读诊断 `readOnly` | danger / `alert-circle` | `readOnlyText` | `btn--secondary`「导出诊断…」（弹窗里为「导出诊断」，打开「通用 › 维护」） |
| 2 | 停止进度 `stopProgress` | running：info / `hourglass`；unconfirmed：warn / `alert-triangle`；done：success / `check-circle` | `stopProgressText`，**不用转圈** | 仅 unconfirmed：「重试」（`refresh`，调用 `stop_hosting`） |
| 3 | 冲突 `conflicts[]` | warn / `alert-triangle` | 每项一组：`home`（12/18 mono，单行省略，`title` 为全文）+ `text`（`ink-2`） | `btn--ghost`「保留当前登录」+ `btn--secondary`「重新检查」 |
| 4 | 待归还 `pendingReturn` | `tone`；`contactAdmin` 时一律 danger / `alert-circle` | `text`；有 `longOfflineHint` 时下方加 11/14 `ink-2` 的 `alert-triangle` 小字 | `canRetry` 且非 `contactAdmin`：「重试归还」（`refresh`） |
| 5 | 状态行 `statusLine` | info / `info` | 与上面重复时不显示 | — |

- `view.notices` 里同文案的冲突 / 待归还 / 只读提示，在显示面板的位置（弹窗、设置窗「账号」页）不重复出现；「环境」「通用」页照常显示。
- **长时间离线提示** `longOfflineHint`：有待归还卡时写在卡内；否则写在当前云端账号行下方（11/14、`--warn-ink`、12px `alert-triangle`，左缩进 46 与行文字对齐）；没有这样的行时作为单独的 warn 卡。
- **只读**：禁用切换、换号、主操作、本机账号移除、凭据目录、恢复原登录、退出登录、到期提醒、后台托管开关与「打开系统设置」、检查与安装更新；系统通道里 Go 提示的行尾操作一律隐藏（「知道了」也是写操作，同样被拒绝）。保留「导出诊断」、外观、菜单栏图标开关、「下载安装包」、底栏「门户」（`open_external` 只打开浏览器，只读时仍允许，便于按提示重新安装）和底栏电源按钮。

**退出确认**（电源按钮与 `quit_requested` 推送）：先调 `get_quit_options`；`confirm:false` 直接 `quit_app({choice:"quit"})`。

- 弹窗：底栏下方的 gapless 抽屉。标题 12/16、600、`ink-1`；正文 `.drawer__text`；`hint`（Go 未给时用 `longOfflineHint`）与结果行为 12/18 带 12px 图标的 `--warn-ink` / `--danger-ink` 文字。按钮行「取消」（`btn--ghost`）在左，其后按 `options` 顺序，`variant` 取自 Go，焦点落在 `default` 项。
- 设置窗：同样内容的对话框（§5.11），只在 `quit_requested` 带 `{"window":"settings"}` 时出现。
- 进行中：所选按钮忙碌（「停止中…」「归还中…」「退出中…」），取消与 Esc 失效。`quit_app` 返回 `pending:true` 时显示 `text`，按钮变为「取消」「重试」，焦点在「重试」。失败同理显示错误。界面不会自行关闭或假装已退出。

---

## 6. 三个窗口的布局

### 6.1 托盘弹窗（宽 336 × 高度随内容，最大 640）

```
┌────────────────────────────────────────────┐ ← 外壳：--shell-bg；macOS 圆角 12
│ 12                                          │
│  [◼24] MacBook-Oliver             ● 在线    │ 头部 48
│        Oliver Team                          │
│ 12                                          │
│  ┌ 提示区（为空时不占位）──────────────────┐│
│  └────────────────────────────────────────┘│
│  ┌ 账号卡（surface-1 · r14 · p4）──────────┐│ flex:1，可滚动
│  │ 云端                       [⇄ 申请换号] ││ 分组标题 28
│  │ ▓(☁) alice@team.com     剩 4 小时   ✓ ▓ ││ 选中行 44
│  │  (☁) bob@team.com       剩 21 小时      ││
│  │ 本机                                    ││ 与上一组间距 8
│  │  (💻) me@gmail.com           Plus        ││
│  └────────────────────────────────────────┘│
│  [   ⟳ 同步（次要）  ] [  ↩ 归还（主要）  ] │ 操作区 36，gap 8
│  [抽屉：确认归还]                           │ 只在需要时出现
│  ┌ ↓ 新版本 v0.1.2 · 1.2 MB · 增量  [更新] ┐│ 更新条 40（有更新时才显示）
│  └────────────────────────────────────────┘│
│  ⚙ 设置   ↗ 门户                      ⏻   │ 底栏 32
│ 12                                          │
└────────────────────────────────────────────┘
```

**外壳 `.popover`**

```css
width: 336px; max-height: 640px; box-sizing: border-box; padding: 12px;
display: flex; flex-direction: column; gap: 12px;
background: var(--shell-bg); border-radius: var(--r-window); overflow: hidden;
```

- 底栏与它上面一项的间距是 8，用 `margin-top:-4px`。
- 内容区宽 312。

**头部**（高 48，左右内边距 4，`display:flex; align-items:center; gap:10px`）
- Logo 24。
- 文字列，`min-width:0`：
  - 设备名：body/18、600、`ink-1`，单行省略；
  - 租户：11/14、`ink-3`，单行省略。没有租户时只显示一行，居中。
- 右侧 `margin-left:auto` 放 StatusPill。
- 未登录时，设备名显示「Oliver ACCTS」，没有租户行。
- **头部在 macOS 上可拖动吗？不可以**，弹窗是贴着图标出现的。

**账号卡** `flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain;`
- 弹窗本身最高 640，所以列表大约在第 6 行开始滚动。头部、提示、更新条越多，能放的行越少，这些都由 flex 自动计算。
- 滚动时分组标题吸顶：`position:sticky; top:-4px; background: var(--surface-1); z-index:1`。

独享用户的账号卡改用[独享样稿](exclusive/prototype.html)的布局（`exclusive.js`、`.xc-*`），不显示「云端」「本机」分组，本机账号在设置窗中管理。

**操作区**：`display:grid; grid-template-columns:1fr 1fr; gap:8px`，最多 2 个按钮，高 36，各带 16px 图标。按钮组合由 `view.actions` 决定：

| 场景 | 左（`btn--secondary`） | 右（`btn--primary`） |
|---|---|---|
| 独占账号使用中 | 同步 `sync` | 归还 `return`（先展开确认抽屉） |
| 共享账号使用中 | 刷新 `refresh` | 退出托管 `log-out` |
| 归还中断 | 同步 | 重试归还 `refresh` |
| 未登录 | — | 登录 `log-in`（`grid-column:1/-1`） |
| 已失效 / 凭证过期 | — | 重新登录（全宽） |
| 本机账号使用中，没有云端账号 | 刷新 | — |

只有 1 个次要按钮时，它也占满整行。

**底栏**（高 32，`display:flex; align-items:center; gap:4px`）
- 左侧：`btn--ghost btn--sm` 两个按钮，「设置」（图标 `settings`）和「门户」（文字后带 `external` 12px）。
- 右侧：`margin-left:auto` 放 `btn--ghost btn--icon btn--sm`，图标 `power`，`title="退出 Oliver ACCTS"`。
- macOS 启用独立后台后，点击电源或按 ⌘Q 显示「退出 Oliver ACCTS？」。正文为「仅退出界面后，后台仍会保持托管。」默认「仅退出界面」，另有「停止托管并退出」和「取消」。未启用时提示退出将暂停托管。各项行为见[后台运行与恢复设计](agent-lifecycle.md)。

**未登录时的空状态**：账号卡里没有云端分组，改为一个空状态块：
- 内边距 `24px 16px`，居中排列，`gap:8px`。
- Logo 40。
- 「登录后即可使用云端账号」body/20、500、`ink-1`。
- 「本机账号仍可在下方切换」11/14、`ink-3`。这一行只在存在本机账号时显示。
- 本机账号存在时，下面接「本机」分组。
- 操作区只有一个全宽主按钮「登录」，点击打开登录窗。

**无可用账号**（已登录但云端列表为空）：卡片内显示一行 44 高的居中文字「暂无可用账号」，`ink-3`。

**弹窗的窗口行为**
- 每次显示时，立即用最近一份 snapshot 渲染。
- 失焦时隐藏。Esc 先关抽屉，再隐藏弹窗。
- 键盘：上下方向键在账号行之间移动，Enter 切换。

### 6.2 设置窗（640×460，固定大小）

```
x: 0        84                                                  640
   ┌────────┬────────────────────────────────────────────────────┐ y=0
   │ ● ● ●  │  账号  ● 在线                      [刷新] [登录]    │ 页头 64（可拖动）
   │ (40)   ├────────────────────────────────────────────────────┤
   │ ╭────╮ │  （提示区）                                         │
   │ │ 👤 │ │  云端账号                           [⇄ 申请换号]    │ 分区标题 28
   │ ╰────╯ │  ┌──────────────────────────────────────────────┐  │
   │  账号  │  │ ▓(☁) alice@team.com      剩 4 小时        ✓ ▓ │  │
   │        │  │  (☁) bob@team.com        剩 21 小时 [切换]    │  │
   │  📚    │  └──────────────────────────────────────────────┘  │
   │  环境  │  本机账号                                          │
   │        │  ┌──────────────────────────────────────────────┐  │
   │  ⚙     │  │  (💻) me@gmail.com           Plus       ⋯   │  │
   │  通用  │  └──────────────────────────────────────────────┘  │
   │        │                                                    │
   │•v0.1.1 │                                                    │
   └────────┴────────────────────────────────────────────────────┘ y=460
```

**窗口**
- 640×460，不可调整大小，禁用最大化。窗口标题「Oliver ACCTS 设置」：macOS 上不显示，但会出现在调度中心和 Windows 标题栏里。
- macOS：标题栏透明、内容铺满整个窗口（`MacTitleBarHiddenInset` 配合 `MacToolbarStyleUnifiedCompact`）。
- Windows：使用原生标题栏（高 32，在客户区之外），开启 Mica。

**导航栏 `.rail`**

| 属性 | 值 |
|---|---|
| 宽度 | macOS 84，Windows 80，共用 `--rail-width` |
| 背景 | `--rail-bg`，右侧 `box-shadow: inset -1px 0 0 var(--hairline)` |
| macOS 顶部 | 预留 40px 给红绿灯，并且这块可拖动（`--wails-draggable: drag`） |
| 红绿灯对齐 | 使用 macOS 原生紧凑工具栏。三个按钮的中心在当前系统上约为 x = 19 / 42 / 65，按钮组与侧栏一起居中，左右各留约 12px |
| Windows 顶部 | 预留 12 |
| Logo | **导航栏里不放 Logo**。macOS 上这个位置是红绿灯，Windows 上标题栏已经显示了应用图标 |

**导航项**（从 y=48 开始，Windows 从 y=12 开始；每项宽度与侧栏一致，高 52，项间距 8）

| 部分 | 规格 |
|---|---|
| 胶囊区 | 56×32，水平居中（macOS x = 14..70，Windows x = 12..68），圆角 999 |
| 图标 | 20，居中放在胶囊区内 |
| 标签 | 胶囊下方 4px，12/16，居中 |
| 未选中 | 图标 `--ink-2`，标签 `--ink-2`、500；悬停时胶囊区底色 `--state-hover` |
| 选中 | 图标 `--on-accent-container`，标签 `--ink-1`、600 |

**选中胶囊**：整个导航栏只有**一个**共享的 `.rail__pill` 元素（56×32，`--accent-container`），通过 `transform: translateY(...)` 滑到当前项，过渡 `var(--dur-2) var(--ease-standard)`。

**导航项清单**

| 顺序 | 图标 | 标签 |
|---|---|---|
| 1 | `user` | 账号 |
| 2 | `layers` | 环境 |
| 3 | `settings` | 通用 |

**异常圆点**：只在「账号」项上显示。
- 当 StatusPill 的 tone 是 `warn` 或 `danger` 时，在胶囊区右上角显示 6px 圆点：位置相对胶囊 `top:6px; right:16px`，颜色是 `--warn` 或 `--danger`，外圈 `box-shadow: 0 0 0 2px var(--rail-bg)`。如果 `--rail-bg` 是半透明的，外圈改用 `--canvas`。
- 正常时不显示。

**底部版本号**（`position:absolute; bottom:16px`，水平居中）
- `v0.1.1`，11/14、`--font-mono`、`ink-3`。
- 有新版本时，左侧 4px 处显示 6px 的 `--accent` 圆点。
- 整块是一个 `btn--ghost`，高 24，点击跳到「通用 → 版本与更新」。

**键盘**：导航栏用 `role="tablist"`，上下方向键切换；⌘1/2/3（Windows 上是 Ctrl+1/2/3）直接跳页；⌘W 关闭窗口。

**内容区 `.content`**（macOS x 84–640，Windows x 80–640）

- **页头**
  - macOS 高 64，`padding:24px 24px 12px`。标题行占 y=24..52，上边距和左右边距均为 24。滚动区另留 4px，内容从 y=68 开始。整个页头可拖动，按钮除外（按钮设 `--wails-draggable: no-drag`）。
  - Windows 高 56，`padding:8px 24px 0`。
  - 标题 20/28、600。
  - 右侧 `margin-left:auto` 放页面级操作按钮（`btn--sm`，最多 2 个）。
- **滚动区**：页头以下，`overflow-y:auto; padding: 4px 24px 24px`，内容宽度 macOS 508、Windows 512。各分区之间间距 20。
- **分区标题**：高 28，`display:flex; align-items:center; justify-content:space-between`，文字 12/16、600、`ink-2`。分区标题和下面的卡片间距 4。
- **设置行 `.setting-row`**：最小高度 44，内边距 `0 12px`，圆角 10，`gap:12px`。
  - 左侧文字列：标题 body/20、500、`ink-1`；可选说明 12/16、`ink-3`。
  - 右侧 `margin-left:auto` 放控件。
  - 行与行之间画缩进分隔线（§5.1）。

#### 6.2.1 「账号」页

1. **页头**：「账号」+ StatusPill（`margin-left:10px`）。右侧按钮与弹窗的操作区**完全一致**，取自同一个 `view.actions`，只是尺寸用 `btn--sm`，例如独占时是 `[同步] [归还]`，未登录时是 `[登录]`。
   - **不做头部大卡片，也不做底部小卡片**，状态只显示在这一处。其他页面靠导航栏上的异常圆点提示。
2. **提示区**：与弹窗是同一个组件，同样的优先级队列，同样包含归还步骤条。
3. **「云端账号」分区**
   - 托管池用户在分区标题右侧显示 SwapChip，点击后在卡片顶部展开换号抽屉。
   - 卡片里是 AccountRow 的设置窗版本：非选中行悬停时显示「切换」。
   - 切换需要先归还时，弹出「归还并切换？」对话框。
   - 未登录时，卡片内显示空状态：内边距 20，Logo 40，「登录后即可使用云端账号」，加一个 `btn--primary btn--sm`「登录」。
4. **「本机账号」分区**
   - 每行都有 ⋯ 菜单，菜单里只有「移除」（危险项），点击弹出对话框确认。
   - 非选中行悬停时显示「切换」。
   - 列表为空时，卡片内显示一行 44 高的文字「暂无本机账号」，`ink-3`，左内边距 12。

#### 6.2.2 「环境」页（页头没有操作按钮）

1. **「已检测组件」卡片**
   - 每行 44 高，结构与账号行相同：28px 头像圆（`--surface-2`）+ 15px 图标。
   - 三行依次是 Codex CLI（`terminal`）、ChatGPT 桌面端（`app-window`）、内置 CLI（`package`）。
   - 行尾：版本号 12/16 mono、`ink-2`；然后 `gap:12px`，再放状态。状态是「圆点 + 文字」，**没有底色**：
     - 正常：`--success` 圆点 +「运行中」或「已安装」（文案由 `view.go` 给出），文字 `ink-2`；
     - 未安装：`--ink-3` 圆点 +「未安装」；
     - 版本过旧等异常：`--warn` 圆点 + 文字 `--warn-ink`。
2. **「凭据目录」卡片**
   - 每行 52 高，两行文字。
   - 行首是 28px 头像圆 + `folder` 图标。
   - 主行：路径，12/16 mono、`ink-1`，路径缩写为 `~/…`，`title` 属性放完整路径。第一行在路径后面加 4px 间距，再放一个小标签「主目录」：
     - 小标签：高 18，内边距 `0 6px`，圆角 **6**，11/14、500，底色 `--accent-container`，文字 `--on-accent-container`。
   - 副行：11/14、`ink-3`，例如「已托管 · 含本机备份」或「未托管」，由 `view.go` 拼好。**不再堆叠三个胶囊。**
   - 行尾 ⋯ 菜单：「设为主目录」（`star`，主目录这一行不显示此项）和「移除」（危险项，弹对话框）。
   - 卡片最后一行是「添加目录…」：`btn--ghost`，高 36，左对齐，图标 `plus`，文字 `--accent-ink`，宽度占满，左内边距 12。点击打开系统的文件夹选择对话框。
3. **「本机恢复」卡片**：一个设置行。
   - 标题「恢复原登录」，说明「退出当前托管并恢复本机备份。」。
   - 行尾 `btn--tonal btn--sm`「恢复…」，点击弹对话框。
   - 当前没有托管时，按钮禁用，说明改为「当前未托管，无需恢复。」。
4. ChatGPT 桌面端提示走系统通道。「环境」页顶部也放一个提示区，与「账号」页共用同一个队列。

#### 6.2.3 「通用」页（页头没有操作按钮）

1. **「外观」卡片**：设置行「主题」+ SegmentedControl（跟随系统 / 浅色 / 深色）。
2. **「偏好」卡片**
   - Windows 保留「开机自启」。macOS 分开设置「登录时显示菜单栏图标」和「登录 Mac 后在后台保持托管」。后台开关默认关闭，副行展示「待系统批准」「后台已运行」或具体待办。关闭后台前说明对当前托管的影响。
     - 第一行 `set_launch_at_login`：macOS 标题「登录时显示菜单栏图标」，Windows「开机自启」。
     - 第二行仅 macOS 且 `get_desktop_state().background` 存在时显示：开关取 `background.enabled`，副行 `background.statusText`（`needsApprovalAction` 或系统状态为 `requiresApproval`/`notFound` 时用 `--warn-ink`）；`needsApprovalAction` 时开关左侧加 `btn--tonal btn--sm`「打开系统设置 ↗」（`open_login_items_settings`，点击不切换整行）。`supported:false`、只读或关闭状态下 `canEnableHosting:false` 时禁用，副行改为说明原因：`supported:false` 时「移动到「应用程序」文件夹后可用」，只读时 `lifecycle.readOnlyText`，`canEnableHosting:false` 时「请先完成待归还或处理本机冲突后再开启」（后两者用 `--warn-ink`）；但系统状态为 `requiresApproval`/`notFound` 时副行始终保留 `statusText`，这是要先处理的事。
     - 开启前弹「在后台保持托管？」对话框说明影响（确认「开启」）；关闭前弹危险对话框「关闭后台托管？」——「将停止托管并归还当前账号。之后登录 Mac 时不会自动恢复托管。」（确认「停止并关闭」）。取消或 `set_background_hosting` 失败时开关回弹，失败时系统通道显示错误。`background_state` 推送随时刷新这一行。
   - 「授权到期前提醒」+ 开关，说明「到期前 30 分钟提醒」。系统通知和应用内提醒均使用授权列表的期限。
   - 设置行**不加行首图标**。
3. **「版本与更新」卡片**
   - 第 1 行：标题「当前版本」，说明「v0.1.1（构建 2）」，用 mono、`tabular-nums`。行尾 `btn--tonal btn--sm`「检查更新」，检查时显示忙碌态「检查中…」。
   - 检查结果：
     - 已是最新：说明行后面追加 ` · ` + `check-circle` 12px +「已是最新版本」，颜色 `--success-ink`。
     - 有新版本：第 2 行展开（用抽屉动画）。标题「新版本 v0.1.2」，600；说明「1.2 MB · 增量」，或者不能自更新的原因，例如「当前安装方式不支持自动更新」。行尾在可以自更新时是 `btn--primary btn--sm`「立即更新」，否则是 `btn--secondary btn--sm`「下载安装包」。
     - 更新中：这一行底部显示与 UpdateBar 相同的 2px 进度线，说明换成阶段文案。
4. **「维护」卡片**：设置行「导出诊断」，说明「生成脱敏日志，便于排查问题」，行尾 `btn--tonal btn--sm`，带 `upload` 图标，文字「导出…」。导出完成后，在系统通道显示「已导出到 …」，并提供「在访达中显示」（Windows 上是「在资源管理器中显示」）按钮。
5. **「账户」卡片**（放在最底部）
   - 设置行：标题是设备名，说明是租户名。
   - 行尾 `btn--danger-ghost btn--sm`，图标 `log-out`，文字「退出登录」，点击弹出危险对话框。
   - 有未归还的账号时，按钮禁用，说明改为「请先归还当前账号」，颜色 `--warn-ink`。
   - 未登录时，标题「未登录」，行尾 `btn--primary btn--sm`「登录」。

### 6.3 登录窗（360×508，固定大小）

```
┌──────────────────────────────────────┐
│ ● ● ●       （顶部钴蓝径向光晕）       │ 上内边距 44（macOS）/ 36（Windows）
│               [◼ 48]                 │
│                 16                   │
│          登录 Oliver ACCTS           │ 20/28 600
│        使用管理员分配的账号登录         │ 12/16 ink-3（距上 4）
│                 24                   │
│  账号                                 │ 标签 12/16，与输入框间距 6
│  [______________________________]    │ 40
│                 14                   │
│  密码                                 │
│  [__________________________ 👁 ]    │ 40
│  ⚠ 账号或密码错误，如忘记请联系管理员。   │ 错误行，固定预留 20（距上 6）
│                 16                   │
│  [             登录              ]   │ btn--primary btn--lg btn--block
│                  8                   │
│              暂不登录                 │ btn--ghost btn--sm，居中
└──────────────────────────────────────┘ 下内边距 24
```

**窗口**
- 360×508，不可调整大小。登录按钮下方有两段说明：Token 用量统计和[出口 IP 观测](egress-ip/README.md)。升级前已登录的用户在弹窗和设置窗看到一次性提示，点「查看说明」打开「通用 → 用量统计与隐私」。
- macOS：标题栏透明，只保留关闭按钮，最小化和缩放按钮隐藏。
- Windows：原生标题栏 + Mica，禁用最大化。

**背景**

```css
background: radial-gradient(120% 60% at 50% -10%, var(--glow) 0%, transparent 60%), var(--shell-bg);
```

**内容**：`padding: 44px 32px 24px`（Windows 上上内边距是 36），`display:flex; flex-direction:column`，左右内边距 32，所以输入框宽 296。

**标题区**：居中。macOS 上 Logo 所在区域可拖动。

**输入**
- 窗口打开时自动聚焦「账号」。
- 在「账号」里按 Enter 跳到「密码」，在「密码」里按 Enter 提交。
- 两个输入框都关闭自动纠错和首字母大写：`autocomplete="username"` / `"current-password"`，`spellcheck="false"`，`autocapitalize="off"`。

**错误行**
- 固定预留 20px 高，避免出现错误时窗口内容跳动。
- 样式：12/16，颜色 `--danger-ink`，前面加 14px `alert-circle` 图标，`gap:6px`。
- 出错的那个输入框加 `.is-invalid`。用户重新输入时清除错误。
- 文案：
  - 「请输入账号」
  - 「请输入密码」
  - 「账号或密码错误，如忘记请联系管理员。」
  - 网络或服务错误由 `view.go` 给出。

**登录中**：按钮显示 spinner +「登录中…」，两个输入框和「暂不登录」都禁用。登录成功后关闭窗口，弹窗刷新。

**「暂不登录」**：关闭登录窗。不登录也可以管理本机账号。按 Esc 效果相同。

**不再显示「忘记密码请联系管理员」常驻文字**，这句话已经并入错误文案。

---

## 7. 平台实现说明

### 7.1 材质与 `data-backdrop` 的取值

| 窗口 | macOS | Win11 22H2+（build ≥ 22621） | Win10 / 旧版 Win11 |
|---|---|---|---|
| 托盘弹窗 | `translucent`：原生半透明 + 72% canvas 色调层 | **`solid`**（定稿：统一用实色 Graphite Tonal，不用 Acrylic）。DWM 圆角 `DWMWCP_ROUND`，系统阴影 | `solid` |
| 设置窗 | `translucent`：导航栏透出原生材质，内容区不透明 canvas | `translucent`：Mica，导航栏透出 Mica | `solid` |
| 登录窗 | `translucent` | `translucent`（Mica） | `solid` |

**任何平台**，只要用户开启了“减少透明度”，就一律设为 `solid`：
- macOS 检测 `NSWorkspace.shared.accessibilityDisplayShouldReduceTransparency`；
- Windows 检测注册表 `HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize\EnableTransparency = 0`。

Go 端要监听这两个设置的变化（macOS：`NSWorkspaceAccessibilityDisplayOptionsDidChangeNotification`；Windows：`WM_SETTINGCHANGE`），变化后推送 `ui:env`。

**Wails v3 窗口选项**（字段名以锁定的 Wails v3 alpha 版本为准，P0 时核对）
- `BackgroundType: BackgroundTypeTranslucent`；
- `Mac.Backdrop: MacBackdropTranslucent`，`Mac.TitleBar: MacTitleBarHiddenInset`；
- `Windows.BackdropType: Mica`。
- `solid` 时：`BackgroundType: BackgroundTypeSolid`，`BackgroundColour` 设为当前主题的 `--canvas`（浅色 `#F4F6F9` / 深色 `#111318`）。

macOS 弹窗如果 Wails 只提供通用的半透明材质，而不是 `.popover` 材质，也可以接受：上面叠的 72% canvas 色调层会把不同材质的差异抹平。

**可拖动区域**：设置窗导航栏顶部 40px 和整个页头（64px），登录窗顶部 52px，用 `--wails-draggable: drag`。区域内所有可交互元素设为 `no-drag`。

### 7.2 首帧不闪烁的握手

1. 窗口提前创建，并且**保持隐藏**。创建后不销毁，关闭只是隐藏。
2. Go 生成页面 URL 时带上 `platform`、`theme`（实际设置值）和 `backdrop`。`solid` 时，原生窗口背景色设为当前主题的 canvas 色。
3. `boot.js` 在 CSS 加载之前设置根属性，所以第一帧颜色就是对的。
4. 页面拿到第一份 snapshot 并完成渲染后，调用 `Events.Emit("ui:ready", { height })`。弹窗的 `height` 是 `document.documentElement.scrollHeight`，上限 640。
5. Go 收到后设置窗口大小，再 `Show()`。如果 500ms 内没收到 `ui:ready`，也直接显示，作为兜底。
6. 弹窗内容高度变化时（提示、抽屉、更新条出现或消失），用 `ResizeObserver` 节流到一帧一次，发送 `ui:resize`。
   - macOS：窗口顶部贴着菜单栏，向下伸长。
   - Windows：窗口底部贴着任务栏，**向上伸长**，右边缘距工作区 12px。
   - 抽屉动画期间，窗口跟随内容逐帧变化，不跳变。

### 7.3 外观同步

**用户在「通用 → 外观」里选择主题后**
1. JS 立即更新 `data-theme`，界面马上变化。
2. JS 调用 `Bridge.Call("set_appearance", {mode})`。
3. Go 保存设置，然后：
   - macOS：给**所有窗口**设置 `NSAppearance`。`system` 设为 `nil`，`light` 设为 `NSAppearanceNameAqua`，`dark` 设为 `NSAppearanceNameDarkAqua`。半透明材质会随之切换明暗。**如果不同步，CSS 是深色而原生材质是浅色，界面会出现明显色差。**
   - Windows：给所有窗口设置 `DwmSetWindowAttribute(DWMWA_USE_IMMERSIVE_DARK_MODE)`，标题栏和 Mica 会跟着变。
   - 向所有窗口广播 `ui:env {theme, backdrop}`。
4. `theme=system` 时，系统外观变化由 CSS 的 `prefers-color-scheme` 自动处理。Go 只需要处理 `solid` 模式下原生背景色的更新。

### 7.4 其他与原生手感有关的约定

- 禁止选中文本（输入框除外），禁用右键菜单，禁用缩放（§2.2）。
- 所有外部链接（例如「门户 ↗」）都通过 Go 用系统浏览器打开。WebView 拦截一切导航。
- 不加载任何远程字体或图片。字体只用系统字体栈。
- 正式版关闭 DevTools。
- `title` 提示使用 WebView 原生样式，不自绘。

---

## 8. 从 Swift 版迁移的对照（避免遗漏）

| Swift v0.1.1 | 新设计 |
|---|---|
| `SymbolTile(key.fill)` 品牌图标块 | Brand mark（§3） |
| `PillTabBar` 顶部标签页：当前 / 环境 / 设置 | macOS 84px、Windows 80px 的导航栏，含账号 / 环境 / 通用 |
| 设置窗「当前」头部卡片，以及「设置 → 当前账号」 | 删除。状态只出现在「账号」页页头；设备名和租户放到「通用 → 账户」 |
| 每行的 `TagCapsule`「云端 / 本机」 | 删除，由分组标题表达 |
| 选中行：着色填充 + 描边 + 勾 + 加粗 | 色调块 + 实心勾 |
| 「主目录 / 已托管 / 未托管」三个胶囊 | 1 个「主目录」小标签 + 一行副文字 |
| `preferenceRow` 的行首图标块 | 删除 |
| 弹窗里堆叠的 10 段内容 | 头部 / 系统提示 / 账号卡（内含换号抽屉）/ 操作区 / 用户抽屉 / 更新条 / 底栏 |
| 系统 `.alert` 确认框 | 设置窗用对话框（§5.11），弹窗用抽屉（§5.5） |
| 登录窗的「取消」按钮 | 「暂不登录」文字按钮 + Esc |
| `accentColor`（跟随系统强调色） | 固定钴蓝。**不跟随系统强调色** |

## 9. 验收清单

- [ ] 浅色和深色模式下，所有文字对比度 ≥ 4.5（包括 11px 的 `ink-3`），主按钮白字 ≥ 4.5。
- [ ] 把 macOS 壁纸换成纯红、纯白、纯黑，弹窗卡片里的文字依然清晰（卡片不透明）。
- [ ] 开启“减少透明度”或关闭 Windows 的“透明效果”后，所有窗口在 1 秒内变为实色，不需要重启应用。
- [ ] 开启“减少动态效果”后，没有滑动或展开动画，但 spinner 仍在转。
- [ ] 切换外观时，原生材质、标题栏和 CSS 同时变化，没有色差。
- [ ] 弹窗首次显示和每次重新显示，都没有白色闪烁。
- [ ] UI 上任何地方都看不到 A/B、lease、shared、grant、dispatch、CODEX_HOME 字样。
- [ ] 同时出现两个系统提示时显示 `1/2 ›`，翻页后能看到第二条。同时有新版本时，更新条照常显示。
- [ ] 弹窗和设置窗的账号行在像素级上一致（并排截图对比）。
- [ ] Windows 上正文是 14px；中文回退到 Microsoft YaHei UI；数字等宽。
- [ ] 键盘可以完成所有操作：Tab 顺序合理，焦点环可见，菜单和对话框支持方向键和 Esc。
