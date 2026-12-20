// boot.js —— 不允许有任何异步逻辑
(function () {
  var q = new URLSearchParams(location.search), d = document.documentElement;
  d.dataset.platform = q.get("platform") === "windows" ? "windows" : "mac";
  d.dataset.backdrop = q.get("backdrop") === "solid" ? "solid" : "translucent";
  var t = q.get("theme");
  if (t === "light" || t === "dark") d.dataset.theme = t; else delete d.dataset.theme;
})();
