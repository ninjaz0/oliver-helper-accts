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
