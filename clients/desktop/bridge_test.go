package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type fakeCall struct {
	method string
	params json.RawMessage // without the number of the click
	at     json.RawMessage // with it
}

// unnumbered takes the number away again that every click has.
func unnumbered(raw json.RawMessage) json.RawMessage {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil || p["run"] == nil {
		return append(json.RawMessage(nil), raw...)
	}
	delete(p, "run")
	delete(p, "n")
	if len(p) == 0 {
		return nil
	}
	raw, _ = json.Marshal(p)
	return raw
}

type fakeCore struct {
	mu      sync.Mutex
	calls   []fakeCall
	results map[string]any
	errs    map[string]error
	hook    func(method string) // runs before returning (tests that need to interleave)
}

func newFakeCore() *fakeCore {
	return &fakeCore{results: map[string]any{}, errs: map[string]error{}}
}

func (f *fakeCore) Call(_ context.Context, method string, params json.RawMessage) (any, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{method, unnumbered(params), append(json.RawMessage(nil), params...)})
	res, hasRes := f.results[method]
	err := f.errs[method]
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		hook(method)
	}
	if err != nil {
		return nil, err
	}
	if hasRes {
		return res, nil
	}
	return map[string]bool{"ok": true}, nil
}

func (f *fakeCore) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.method
	}
	return out
}

func (f *fakeCore) last() fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return fakeCall{}
	}
	return f.calls[len(f.calls)-1]
}

type fakeHost struct {
	mu         sync.Mutex
	ready      []string
	resized    []int
	opened     []string
	closed     []string
	urls       []string
	themes     []string
	revealed   []string
	saved      []byte
	savedName  string
	savePath   string
	dir        string
	launch     bool
	quits      int
	session    []string // what it was told
	sessionErr error
	at         json.RawMessage // the number of the last click that changed the background
	untrusted  bool
	bg         backgroundState
}

func (h *fakeHost) desktopState() desktopState {
	return desktopState{Background: h.bg, Platform: "mac", Theme: "system", Backdrops: map[string]string{}}
}
func (h *fakeHost) uiReady(window string, _, _ int) {
	h.mu.Lock()
	h.ready = append(h.ready, window)
	h.mu.Unlock()
}
func (h *fakeHost) resizePopover(height int) {
	h.mu.Lock()
	h.resized = append(h.resized, height)
	h.mu.Unlock()
}
func (h *fakeHost) openWindow(window, tab, section string) error {
	h.mu.Lock()
	h.opened = append(h.opened, strings.Trim(window+"/"+tab+"/"+section, "/"))
	h.mu.Unlock()
	return nil
}
func (h *fakeHost) closeWindow(window string) error {
	h.mu.Lock()
	h.closed = append(h.closed, window)
	h.mu.Unlock()
	return nil
}
func (h *fakeHost) openURL(u string) error {
	h.mu.Lock()
	h.urls = append(h.urls, u)
	h.mu.Unlock()
	return nil
}
func (h *fakeHost) pickDirectory() (string, error) { return h.dir, nil }
func (h *fakeHost) saveFile(name string, data []byte) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.savedName, h.saved = name, data
	return h.savePath, nil
}
func (h *fakeHost) revealPath(p string) error {
	h.mu.Lock()
	h.revealed = append(h.revealed, p)
	h.mu.Unlock()
	return nil
}
func (h *fakeHost) launchAtLogin() (bool, bool, error) { return h.launch, true, nil }
func (h *fakeHost) setLaunchAtLogin(on bool) error {
	h.launch = on
	return nil
}
func (h *fakeHost) applyTheme(theme string) {
	h.mu.Lock()
	h.themes = append(h.themes, theme)
	h.mu.Unlock()
}
func (h *fakeHost) setBackground(ctx context.Context, on bool) (backgroundState, error) {
	h.bg.Enabled, h.at = on, numbered(ctx, nil)
	return h.bg, nil
}
func (h *fakeHost) openLoginItems() error              { return nil }
func (h *fakeHost) trustedWindow(context.Context) bool { return !h.untrusted }
func (h *fakeHost) quit()                              { h.quits++ }
func (h *fakeHost) quitSession(name string, _ json.RawMessage) error {
	h.session = append(h.session, "quit "+name)
	return h.sessionErr
}
func (h *fakeHost) keepSession(name string) { h.session = append(h.session, "keep "+name) }

var testRuntime = runtimeInfo{AppPath: "/Applications/OliverACCTS.app", Version: "0.2.0", Build: 200, PID: 4242, Platform: "mac"}

func newTestBridge(t *testing.T) (*Bridge, *fakeCore, *fakeHost) {
	t.Helper()
	core := newFakeCore()
	host := &fakeHost{}
	upd := newUpdateController(&fakeWorld{}, newInstaller(t.TempDir()), testRuntime, nil)
	return newBridge(core, host, upd, testRuntime), core, host
}

func bcall(t *testing.T, b *Bridge, method string, params string) (any, error) {
	t.Helper()
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	return b.Call(context.Background(), method, raw)
}

func TestBridgeExportsOnlyApprovedMethods(t *testing.T) {
	typ := reflect.TypeOf(&Bridge{})
	var names []string
	for i := range typ.NumMethod() {
		names = append(names, typ.Method(i).Name)
	}
	if !reflect.DeepEqual(names, []string{"Call", "DeleteQueuedReport", "GetReportOutbox", "LoginAtServer"}) {
		t.Fatalf("unexpected bridge bindings %v", names)
	}
}

func TestBridgeCopySecret(t *testing.T) {
	b, core, host := newTestBridge(t)
	var copied string
	b.clip = &secretClipboard{set: func(_ context.Context, s string) (clipToken, error) { copied = s; return clipToken{}, nil }, clear: func(context.Context, clipToken) clearResult { copied = ""; return clearCleared }}
	for _, bad := range []string{`{}`, `{"text":"123456"}`, `{"text":"123456","ttlMs":-1}`, `{"text":"","ttlMs":9}`, `{"text":1}`} {
		if _, err := bcall(t, b, "copy_secret", bad); err == nil || copied != "" || strings.Contains(err.Error(), "123456") {
			t.Fatal(bad, err)
		}
	}
	host.untrusted = true
	if _, err := bcall(t, b, "copy_secret", `{"text":"123456","ttlMs":9}`); err == nil || copied != "" {
		t.Fatal("untrusted window wrote the clipboard")
	}
	host.untrusted = false
	// A huge lifetime is cut to the maximum instead of overflowing.
	if _, err := bcall(t, b, "copy_secret", `{"text":"123456","ttlMs":9223372036854775807}`); err != nil || copied != "123456" {
		t.Fatal(err)
	}
	if len(core.calls) != 0 {
		t.Fatal("secret sent to the core")
	}
	b.clip.flush()
	if copied != "" {
		t.Fatal("kept after quitting")
	}
}

func TestBridgeRejectsUnknownMethods(t *testing.T) {
	b, core, host := newTestBridge(t)
	for _, m := range []string{
		"", "eval", "Get_Snapshot", "get_snapshot ", " get_snapshot", "quit_app\n", "__proto__",
		"dispatch", "../get_snapshot", "update_codex_homes;rm", "ServeUnix", "Snapshot", strings.Repeat("x", 300),
	} {
		_, err := bcall(t, b, m, `{}`)
		if err == nil || !strings.Contains(err.Error(), "未知操作") {
			t.Errorf("method %q: err = %v, want 未知操作", m, err)
		}
		if strings.ContainsAny(err.Error(), "\n\r") || len([]rune(err.Error())) > 60 {
			t.Errorf("method %q: error not sanitized: %q", m, err)
		}
	}
	if got := core.methods(); len(got) != 0 {
		t.Fatalf("rejected methods reached the Core: %v", got)
	}
	if host.quits != 0 {
		t.Fatal("rejected method reached the host")
	}
}

// internalMethod: the pages never see passwords and links of a sign-in, nor the
// link of a payment.
func internalMethod(m string) bool {
	return m == "hello" || m == "checkup_state" || m == "prepare_shutdown" || m == "prepare_update" || m == "set_update_lock" || strings.HasPrefix(m, "exclusive_login_") || m == "shop_payment_link"
}

func TestBridgeShop(t *testing.T) {
	b, core, host := newTestBridge(t)
	core.results["shop_payment_link"] = map[string]string{"url": "https://accts.test/pay/861?k=secret"}
	res, err := bcall(t, b, "shop_pay_in_browser", `{"no":"861"}`)
	if err != nil || len(host.urls) != 1 || host.urls[0] != "https://accts.test/pay/861?k=secret" {
		t.Fatal(err, host.urls)
	}
	if raw, _ := json.Marshal(res); strings.Contains(string(raw), "secret") {
		t.Fatalf("the page got the link: %s", raw)
	}
	for _, link := range []any{map[string]string{"url": "file:///etc/passwd"}, map[string]string{}, "x", nil} {
		core.results["shop_payment_link"] = link
		if _, err := bcall(t, b, "shop_pay_in_browser", `{"no":"861"}`); err == nil {
			t.Fatal("opened", link)
		}
	}
	core.errs["shop_payment_link"] = errors.New("这笔付款已结束，请刷新后查看")
	if _, err := bcall(t, b, "shop_pay_in_browser", `{"no":"861"}`); err == nil || err.Error() != "这笔付款已结束，请刷新后查看" {
		t.Fatal(err)
	}
	if len(host.urls) != 1 {
		t.Fatal(host.urls)
	}

	for _, section := range []string{"", "renew:ord_0a1B"} {
		if _, err := bcall(t, b, "open_window", `{"window":"settings","tab":"shop","section":"`+section+`"}`); err != nil {
			t.Fatal(section, err)
		}
	}
	for _, p := range []string{`"tab":"env","section":"renew:ord_1"`, `"tab":"shop","section":"renew:ord_1&tab=x"`, `"tab":"shop","section":"renew:"`} {
		if _, err := bcall(t, b, "open_window", `{"window":"settings",`+p+`}`); err == nil {
			t.Fatal("accepted", p)
		}
	}
	if got := strings.Join(host.opened, " "); got != "settings/shop settings/shop/renew:ord_0a1B" {
		t.Fatal(got)
	}

	// Only a window that the user looks at can spend money or sign up.
	host.untrusted = true
	sent := len(core.methods())
	for _, m := range []string{"shop_buy", "shop_pay_in_browser", "register", "register_at_server"} {
		if _, err := bcall(t, b, m, `{"no":"861"}`); err == nil {
			t.Fatal(m)
		}
	}
	if len(core.methods()) != sent {
		t.Fatal("reached the core")
	}
}

func TestBridgeForwardsEveryCoreMethod(t *testing.T) {
	for _, m := range agent.CoreMethods {
		if internalMethod(m) {
			if isBridgeMethod(m) {
				t.Errorf("internal method %s exposed", m)
			}
			continue
		}
		if !isBridgeMethod(m) {
			t.Errorf("Core method %q not callable through the bridge", m)
		}
		if shellMethods[m] {
			t.Errorf("shell method %q shadows a Core method", m)
		}
	}
	for m := range shellMethods {
		if agent.IsAllowedCoreMethod(m) {
			t.Errorf("shell method %q collides with a Core method", m)
		}
	}
	b, core, _ := newTestBridge(t)
	for _, m := range agent.CoreMethods {
		if internalMethod(m) {
			continue
		}
		if _, err := bcall(t, b, m, `{"id":"x","m":1}`); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		last := core.last()
		if m == "submit_report" || m == "preview_report" {
			var p agent.ReportParams
			if last.method != m || json.Unmarshal(last.params, &p) != nil || p.ID != "x" || p.AppVersion != AppVersion {
				t.Errorf("%s 未正确补充版本信息", m)
			}
			continue
		}
		if last.method != m || string(last.params) != `{"id":"x","m":1}` {
			t.Errorf("%s forwarded as %s %s", m, last.method, last.params)
		}
	}
}

func TestBridgeNormalizesParams(t *testing.T) {
	b, core, _ := newTestBridge(t)
	for _, p := range []string{"", "null", "  null  "} {
		if _, err := bcall(t, b, "get_snapshot", p); err != nil {
			t.Fatal(err)
		}
		if got := string(core.last().params); got != "{}" {
			t.Errorf("params %q forwarded as %q", p, got)
		}
	}
}

func TestBridgeCoreErrorsPassThrough(t *testing.T) {
	b, core, _ := newTestBridge(t)
	core.errs["pull_now"] = errors.New("请先登录")
	if _, err := bcall(t, b, "pull_now", ""); err == nil || err.Error() != "请先登录" {
		t.Fatalf("err = %v", err)
	}
	core.errs["login"] = errors.New("账号或密码错误")
	if _, err := bcall(t, b, "login", `{"username":"a","password":"b"}`); err == nil || err.Error() != "账号或密码错误，如忘记请联系管理员。" {
		t.Fatalf("login err = %v", err)
	}
	// The v0.2.1 report: the first login after logout showed the raw Go error.
	core.errs["login"] = errors.New(`Post "https://accts.nevas.dev/agent/v1/login": EOF`)
	if _, err := bcall(t, b, "login", `{"username":"a","password":"b"}`); err == nil || err.Error() != "网络连接中断，请检查网络或代理后重试。" {
		t.Fatalf("login err = %v", err)
	}
	// Other operations never show raw transport errors either.
	core.errs["switch_account"] = errors.New(`检查目标云端账号失败: Get "https://accts.nevas.dev/agent/v1/state": proxyconnect tcp: dial tcp 127.0.0.1:7890: connect: connection refused`)
	if _, err := bcall(t, b, "switch_account", `{"source":"cloud","id":"g"}`); err == nil || err.Error() != "代理连接失败，请检查系统代理设置后重试。" {
		t.Fatalf("switch err = %v", err)
	}
}

func TestBridgeStartsNoHostingBeforeAnUpdate(t *testing.T) {
	b, core, h := newTestBridge(t)
	for m, params := range map[string]string{"prepare_update": "{}", "set_update_lock": `{"locked":false}`} {
		if _, err := bcall(t, b, m, params); err == nil {
			t.Fatal("a page can call", m)
		}
	}
	world := b.updates.world.(*fakeWorld)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	if err := b.updates.ask(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	starts := map[string]string{
		"ip_continue": `{"cardId":"c","heldAt":1}`,
		"connect":     "", "set_hosting_intent": `{"intent":"session"}`, "switch_account": `{"source":"cloud","id":"g"}`,
		"switch_account_if_match": `{"source":"cloud","id":"g"}`, "set_exclusive_current": `{"id":"c"}`,
		"set_background_hosting": `{"enabled":true}`, "start_card_signin": `{"id":"c"}`,
	}
	for m, params := range starts {
		if _, err := bcall(t, b, m, params); !errors.Is(err, errUpdateFirst) {
			t.Errorf("%s: %v", m, err)
		}
	}
	if len(core.methods()) != 0 || h.bg.Enabled {
		t.Fatal(core.methods())
	}
	// Whatever gives an account back or leaves goes on working.
	for m, params := range map[string]string{
		"set_hosting_intent": `{"intent":"stopped"}`, "stop_hosting": "", "voluntary_return": "", "restore_personal": "", "logout": "",
		"switch_account": `{"source":"personal","id":"p"}`, "set_background_hosting": `{"enabled":false}`, "retry_pending_return": "", "get_snapshot": "",
		"export_diagnostics": "",
	} {
		if _, err := bcall(t, b, m, params); err != nil {
			t.Errorf("%s: %v", m, err)
		}
	}
}

func TestValidateExternalURL(t *testing.T) {
	ok := map[string]string{
		"https://accts.example.com/":          "https://accts.example.com/",
		"HTTPS://Example.com/a?b=1#c":         "https://Example.com/a?b=1#c",
		"http://localhost:8080/":              "http://localhost:8080/",
		"http://127.0.0.1:3000/portal":        "http://127.0.0.1:3000/portal",
		"http://[::1]:8443/":                  "http://[::1]:8443/",
		"  https://accts.example.com/x  ":     "https://accts.example.com/x",
		"https://accts.example.com:8443/安装说明": "https://accts.example.com:8443/%E5%AE%89%E8%A3%85%E8%AF%B4%E6%98%8E",
	}
	for in, want := range ok {
		got, err := validateExternalURL(in)
		if err != nil || got != want {
			t.Errorf("validateExternalURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "file:///etc/passwd", "FILE:///C:/Windows", "javascript:alert(1)", "JaVaScRiPt:alert(1)",
		"data:text/html,<b>x</b>", "vbscript:msgbox", "http://example.com/", "http://192.168.1.2/",
		"https://user:pw@example.com/", "https://user@example.com/", "ftp://example.com/", "https:///nohost",
		"https://exa mple.com/", "https://example.com/\nx", "https://example.com/\tx", "mailto:a@b.c",
		"chrome://settings", "//example.com/", "/relative", "wails://wails/popover.html", "ms-settings:privacy",
		"https://" + strings.Repeat("a", 2050) + ".com/",
	} {
		if got, err := validateExternalURL(in); err == nil {
			t.Errorf("validateExternalURL(%q) accepted as %q", in, got)
		}
	}

	b, _, host := newTestBridge(t)
	if _, err := bcall(t, b, "open_external", `{"url":"javascript:alert(1)"}`); err == nil {
		t.Error("open_external accepted javascript:")
	}
	if _, err := bcall(t, b, "open_external", `{"url":"https://accts.example.com/"}`); err != nil {
		t.Fatal(err)
	}
	if len(host.urls) != 1 || host.urls[0] != "https://accts.example.com/" {
		t.Errorf("opened %v", host.urls)
	}
}

func TestBridgeWindowMethods(t *testing.T) {
	b, _, host := newTestBridge(t)
	for _, tc := range [][2]int{{0, 220}, {100, 220}, {380, 380}, {640, 640}, {9999, 820}, {-5, 220}} {
		in, want := tc[0], tc[1]
		res, err := bcall(t, b, "resize_popover", `{"height":`+jsonInt(in)+`}`)
		if err != nil {
			t.Fatal(err)
		}
		if res.(map[string]int)["height"] != want {
			t.Errorf("resize_popover(%d) = %v, want %d", in, res, want)
		}
	}
	if _, err := bcall(t, b, "ui_ready", `{"window":"popover","width":336,"height":400}`); err != nil {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "ui_ready", `{"window":"devtools"}`); err == nil {
		t.Error("ui_ready accepted an unknown window")
	}
	if _, err := bcall(t, b, "resize_popover", `{"height":"tall"}`); err == nil {
		t.Error("resize_popover accepted a string height")
	}
	for _, p := range []string{
		`{"window":"settings","tab":"general","section":"update"}`,
		`{"window":"settings","tab":"general","section":"maintenance"}`,
		`{"window":"settings","tab":"accounts"}`,
		`{"window":"login"}`,
		`{"window":"popover"}`,
	} {
		if _, err := bcall(t, b, "open_window", p); err != nil {
			t.Errorf("open_window %s: %v", p, err)
		}
	}
	for _, p := range []string{
		`{"window":"https://evil.example/"}`,
		`{"window":"settings","tab":"../../x"}`,
		`{"window":"settings","section":"logs"}`,
	} {
		if _, err := bcall(t, b, "open_window", p); err == nil {
			t.Errorf("open_window %s accepted", p)
		}
	}
	if _, err := bcall(t, b, "close_window", `{"window":"login"}`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(host.opened, []string{"settings/general/update", "settings/general/maintenance", "settings/accounts", "login", "popover"}) ||
		!reflect.DeepEqual(host.closed, []string{"login"}) || !reflect.DeepEqual(host.ready, []string{"popover"}) {
		t.Errorf("host saw opened=%v closed=%v ready=%v", host.opened, host.closed, host.ready)
	}
	if !reflect.DeepEqual(host.resized, []int{220, 220, 380, 640, 820, 220}) {
		t.Errorf("resized = %v", host.resized)
	}
}

func jsonInt(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestBridgeAppearance(t *testing.T) {
	b, core, host := newTestBridge(t)
	for _, mode := range []string{"system", "light", "dark", " Dark "} {
		if _, err := bcall(t, b, "set_appearance", `{"mode":"`+mode+`"}`); err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		want := strings.ToLower(strings.TrimSpace(mode))
		if last := core.last(); last.method != "update_preferences" || string(last.params) != `{"theme":"`+want+`"}` {
			t.Errorf("%q forwarded as %s %s", mode, last.method, last.params)
		}
	}
	if !reflect.DeepEqual(host.themes, []string{"system", "light", "dark", "dark"}) {
		t.Errorf("themes applied = %v", host.themes)
	}
	n := len(core.methods())
	if _, err := bcall(t, b, "set_appearance", `{"mode":"blue"}`); err == nil {
		t.Error("set_appearance accepted an unknown mode")
	}
	if len(core.methods()) != n {
		t.Error("invalid appearance reached the Core")
	}

	// update_preferences with a theme also syncs native appearance; other keys do not.
	host.themes = nil
	core.results["update_preferences"] = agent.LocalSnapshot{Config: agent.UIConfig{Theme: "dark"}}
	if _, err := bcall(t, b, "update_preferences", `{"theme":"dark"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "update_preferences", `{"notifyExpiry":true}`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(host.themes, []string{"dark"}) {
		t.Errorf("themes after update_preferences = %v", host.themes)
	}
}

func TestBridgeExportDiagnostics(t *testing.T) {
	b, core, host := newTestBridge(t)
	if _, err := bcall(t, b, "reveal_export", ""); err == nil {
		t.Error("reveal_export before any export succeeded")
	}
	core.results["export_diagnostics"] = map[string]any{"os": "darwin", "connection": "online"}
	host.savePath = "/Users/me/Downloads/oliver-accts-diagnostics.json"
	res, err := bcall(t, b, "export_diagnostics_file", "")
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["saved"] != true || m["path"] != host.savePath || host.savedName != diagnosticsFileName {
		t.Errorf("export result = %v (name %q)", m, host.savedName)
	}
	if !strings.Contains(string(host.saved), "\n  \"os\": \"darwin\"") || !strings.HasSuffix(string(host.saved), "}\n") {
		t.Errorf("saved data not pretty JSON: %q", host.saved)
	}
	if _, err := bcall(t, b, "reveal_export", ""); err != nil || len(host.revealed) != 1 || host.revealed[0] != host.savePath {
		t.Errorf("reveal_export: %v %v", err, host.revealed)
	}
	host.savePath = ""
	res, err = bcall(t, b, "export_diagnostics_file", "")
	if err != nil || res.(map[string]any)["cancelled"] != true {
		t.Errorf("cancelled export = %v, %v", res, err)
	}
}

func TestBridgeMiscShellMethods(t *testing.T) {
	b, _, host := newTestBridge(t)
	res, err := bcall(t, b, "pick_codex_home", "")
	if err != nil || res.(map[string]any)["cancelled"] != true {
		t.Errorf("pick cancelled = %v, %v", res, err)
	}
	host.dir = "/Users/me/.codex"
	res, _ = bcall(t, b, "pick_codex_home", "")
	if res.(map[string]any)["path"] != "/Users/me/.codex" {
		t.Errorf("pick = %v", res)
	}
	if _, err := bcall(t, b, "set_launch_at_login", `{}`); err == nil {
		t.Error("set_launch_at_login without enabled succeeded")
	}
	res, err = bcall(t, b, "set_launch_at_login", `{"enabled":true}`)
	if err != nil || !host.launch || res.(map[string]any)["enabled"] != true {
		t.Errorf("set_launch_at_login = %v, %v", res, err)
	}
	if _, err := bcall(t, b, "get_desktop_state", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "quit_app", ""); err != nil || host.quits != 1 {
		t.Errorf("quit_app: %v quits=%d", err, host.quits)
	}
}

func TestBridgeLifecycle(t *testing.T) {
	b, core, h := newTestBridge(t)
	for _, m := range []string{"get_background_state", "set_background_hosting", "open_login_items_settings", "get_quit_options", "quit_app"} {
		if !shellMethods[m] || !isBridgeMethod(m) {
			t.Fatalf("missing %s", m)
		}
	}
	for _, p := range []string{"{}", `{"enabled":"true"}`, `{"enabled":null}`} {
		if _, err := bcall(t, b, "set_background_hosting", p); err == nil {
			t.Fatalf("accepted %s", p)
		}
	}
	if _, err := bcall(t, b, "set_background_hosting", `{"enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "open_login_items_settings", ""); err != nil {
		t.Fatal(err)
	}
	if v, err := bcall(t, b, "get_background_state", ""); err != nil || !v.(backgroundState).Enabled {
		t.Fatal(v, err)
	}
	if _, err := bcall(t, b, "quit_app", `{"choice":"quit"}`); err == nil {
		t.Fatal("stale choice")
	}
	if _, err := bcall(t, b, "quit_app", `{"choice":"ui_only"}`); err != nil || h.quits != 1 || len(core.methods()) != 0 {
		t.Fatal("UI quit mutated core", err, core.methods())
	}
}

func TestQuitMatrix(t *testing.T) {
	for _, tc := range []struct{ kind, state, mode, want string }{
		{"none", "idle", "", ""},
		{"service", "idle", "", "stop_and_quit,ui_only"},
		{"service", "hosting", "lease", "stop_and_quit,ui_only"},
		{"service", "incompatible", "", "ui_only"},
		{"session", "idle", "", ""},
		{"session", "hosting", "share", "quit"},
		{"session", "hosting", "lease", "return_first,quit"},
		{"embedded", "stopped", "", ""},
		{"embedded", "hosting", "share", "quit"},
		{"embedded", "hosting", "lease", "return_first,quit"},
		{"embedded", "pending_return", "", "return_first,quit"},
	} {
		s := agent.LocalSnapshot{Grant: agent.GrantSnapshot{Mode: tc.mode, GrantID: "g"}, Lifecycle: agent.LifecycleSnapshot{Phase: tc.state}}
		if tc.state == "pending_return" {
			s.Lifecycle.PendingReturn = &agent.PendingReturn{}
		}
		s.View = agent.BuildSnapshotView(s, time.Time{})
		q := quitChoices(backgroundState{Kind: tc.kind, Connected: true}, s)
		var opts []string
		for i, o := range q.Options {
			if o.Default != (i == len(q.Options)-1) {
				t.Errorf("default: %+v", q)
			}
			opts = append(opts, o.Choice)
		}
		if q.Confirm != (tc.want != "") || strings.Join(opts, ",") != tc.want {
			t.Errorf("%+v got %+v", tc, q)
		}
	}
}

func TestBridgeRejectsUntrustedLifecycleCalls(t *testing.T) {
	b, core, h := newTestBridge(t)
	h.untrusted = true
	if _, err := bcall(t, b, "update_preferences", `{"autoSendCrashReports":true}`); err == nil {
		t.Fatal("untrusted window enabled automatic crash uploads")
	}
	for _, m := range []string{"announcements", "announcement_read", "set_background_hosting", "stop_hosting", "retry_pending_return", "set_hosting_intent", "apply_update_now", "quit_app"} {
		if _, err := bcall(t, b, m, `{"enabled":true}`); err == nil {
			t.Fatal(m)
		}
	}
	if len(core.methods()) != 0 || h.bg.Enabled || h.quits > 0 {
		t.Fatal("side effects from untrusted caller")
	}
}

type readOnlyPeer struct{ *fakeCore }

func (readOnlyPeer) Snapshot() agent.LocalSnapshot {
	s := agent.LocalSnapshot{Lifecycle: agent.LifecycleSnapshot{Phase: "incompatible"}}
	s.View = agent.BuildSnapshotView(s, time.Time{})
	return s
}
func TestReadOnlyBlocksAgentWritesAndUpdates(t *testing.T) {
	b, c, h := newTestBridge(t)
	b.core = readOnlyPeer{c}
	for _, method := range []string{"stop_hosting", "retry_pending_return", "set_background_hosting", "set_hosting_intent", "check_update_now", "apply_update_now", "resolve_conflict", "switch_account", "update_preferences"} {
		if _, err := bcall(t, b, method, `{"enabled":true}`); err == nil {
			t.Fatalf("accepted %s", method)
		}
	}
	if _, err := bcall(t, b, "set_appearance", `{"mode":"light"}`); err != nil || len(h.themes) != 1 {
		t.Fatal(err)
	}
	if _, err := bcall(t, b, "open_external", `{"url":"https://accts.example.com/download"}`); err != nil {
		t.Fatalf("read-only blocked open_external: %v", err)
	}
	if len(c.methods()) > 0 || h.bg.Enabled {
		t.Fatal("read-only calls reached the writer", c.methods())
	}
}

type pendingPeer struct{ *fakeCore }

func (pendingPeer) Snapshot() agent.LocalSnapshot {
	s := agent.LocalSnapshot{Version: "v", Lifecycle: agent.LifecycleSnapshot{PendingReturn: &agent.PendingReturn{}}}
	s.View = agent.BuildSnapshotView(s, time.Time{})
	return s
}

func TestQuitReturnFirstRequiresCleanupAndReceipt(t *testing.T) {
	for _, result := range []agent.StopResult{
		{CloudReturned: true},
		{LocalCleaned: true},
		{LocalCleaned: true, CloudReturned: true, PendingReturn: &agent.PendingReturn{}},
		{LocalCleaned: true, CloudReturned: true},
	} {
		b, core, host := newTestBridge(t)
		b.core = pendingPeer{core}
		core.results["retry_pending_return_if_match"] = result
		got, err := bcall(t, b, "quit_app", `{"choice":"return_first","expectedVersion":"v"}`)
		if err != nil || core.last().method != "retry_pending_return_if_match" {
			t.Fatal(got, err)
		}
		if result.LocalCleaned && result.CloudReturned && result.PendingReturn == nil {
			if host.quits != 1 || got.(map[string]any)["quitting"] != true {
				t.Fatal("confirmed return did not quit")
			}
		} else if host.quits != 0 || got.(map[string]any)["pending"] != true || got.(map[string]any)["text"] == "" {
			t.Fatal("incomplete return did not stay pending", got)
		}
	}
}

func TestFeedbackBridge(t *testing.T) {
	b, c, h := newTestBridge(t)
	b.fallback.Dir = t.TempDir()
	b.core = readOnlyPeer{c}
	c.results["preview_report"] = map[string]string{"clientReportId": "r1"}
	for _, m := range []string{"record_ui_error", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report"} {
		if !isBridgeMethod(m) {
			t.Fatal(m)
		}
		if _, err := bcall(t, b, m, `{"message":"rt_SECRET","includeLogs":true}`); err != nil {
			t.Fatal(m, err)
		}
	}
	if strings.Contains(string(c.last().params), "SECRET") {
		t.Fatal("日志未脱敏")
	}
	h.untrusted = true
	for _, m := range []string{"dismiss_crash", "preview_report", "submit_report"} {
		if _, err := bcall(t, b, m, "{}"); err == nil {
			t.Fatal(m)
		}
	}
	h.untrusted = false
	if _, err := bcall(t, b, "open_window", `{"window":"settings","section":"feedback","prefill":{"kind":"error","title":"错误"}}`); err != nil || b.prefill == nil || b.prefill.Title != "错误" {
		t.Fatal(err)
	}
	c.errs["preview_report"] = agent.ErrCoreNotReady
	if _, err := bcall(t, b, "preview_report", `{"kind":"error","category":"other"}`); err != nil {
		t.Fatal(err)
	}
	c.hook = func(string) { panic("令牌异常") }
	if _, err := bcall(t, b, "get_snapshot", ""); err == nil || err.Error() != "操作异常，已记录" {
		t.Fatal(err)
	}
	if list, err := agent.PendingCrashes(b.fallback.Dir); err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
}
func TestHelperExit(t *testing.T) {
	dir := t.TempDir()
	var h helperTail
	_, _ = h.Write([]byte(strings.Repeat("a", 70000) + "\npassword=SECRET"))
	if len(h.tail) != 65536 {
		t.Fatal(len(h.tail))
	}
	h.exited(dir, 0, 0)
	h.expected.Store(true)
	h.exited(dir, 0, 2)
	h.expected.Store(false)
	h.exited(dir, 0, -1)
	list, err := agent.PendingCrashes(dir)
	if err != nil || len(list) != 1 || list[0].ExitCode != -1 {
		t.Fatal(list, err)
	}
}

func TestFeedbackBridgeSanitizesIOErrors(t *testing.T) {
	b, c, _ := newTestBridge(t)
	for _, m := range []string{"get_pending_crashes", "preview_report", "submit_report", "dismiss_crash"} {
		c.errs[m] = errors.New("open /Users/fixture/crashes/pending.json: permission denied")
		if _, err := bcall(t, b, m, "{}"); err == nil || strings.Contains(err.Error(), "fixture") {
			t.Error(m, err)
		}
	}
}

type hostingPeer struct{ *fakeCore }

func (hostingPeer) Snapshot() agent.LocalSnapshot {
	var s agent.LocalSnapshot
	s.Version = "v"
	s.Grant.GrantID, s.Grant.Mode = "test", "lease"
	s.View.Lifecycle.State = "hosting"
	return s
}

func TestLocalQuitWaitsForCleanup(t *testing.T) {
	for _, kind := range []string{"session", "embedded"} {
		for _, choice := range []string{"quit", "return_first"} {
			for _, fail := range []bool{true, false} {
				b, core, host := newTestBridge(t)
				b.core = hostingPeer{core}
				host.bg.Kind = kind
				if fail {
					core.errs["prepare_shutdown"] = errors.New("cleanup pending")
				}
				got, err := bcall(t, b, "quit_app", `{"choice":"`+choice+`","expectedVersion":"v"}`)
				if err != nil || core.last().method != "prepare_shutdown" {
					t.Fatalf("%s %s: %v %v", kind, choice, err, core.methods())
				}
				if fail {
					if host.quits != 0 || got.(map[string]any)["pending"] != true {
						t.Fatal("quit before local cleanup", got)
					}
					// They may leave all the same, without the same wait again.
					tried := len(core.methods())
					got, err = bcall(t, b, "quit_app", `{"choice":"quit","acceptPending":true,"expectedVersion":"v"}`)
					if err != nil || host.quits != 1 || got.(map[string]any)["quitting"] != true || len(core.methods()) != tried {
						t.Fatal("kept in the program", got, err)
					}
					if got.(map[string]any)["exit"].(agent.ExitStatus).LocalCleaned {
						t.Fatal("claims a cleanup that failed")
					}
				} else if host.quits != 1 || got.(map[string]any)["quitting"] != true {
					t.Fatal("did not quit after cleanup", got)
				}
			}
		}
	}
}

func TestDiagnosticFileReprojectsLegacyReplies(t *testing.T) {
	b, c, h := newTestBridge(t)
	h.savePath = "destination"
	legacy := json.RawMessage(`{"os":"darwin","lifecycle":{"state":"conflict","conflicts":[{"home":"/Volumes/DEMO-ARCHIVE/project/.codex","text":"D:\\private\\foo"}],"statusLine":"\\\\server\\share"},"usage":{"dedicatedHomes":["/private/tmp/project"]},"background":{"kind":"/var/folders","statusText":"do not include"},"logs":[{"detail":"C:/Users/user"}]}`)
	c.results["export_diagnostics"] = legacy
	for _, m := range []string{"export_diagnostics", "export_diagnostics_file"} {
		v, err := bcall(t, b, m, "")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(v)
		if m == "export_diagnostics_file" {
			data = h.saved
		}
		if strings.ContainsAny(string(data), "/\\") || !strings.Contains(string(data), "conflict") || !json.Valid(data) {
			t.Fatal(string(data))
		}
	}
	c.results["preview_report"] = map[string]any{"diagnostics": legacy}
	if _, err := bcall(t, b, "preview_report", "{}"); err == nil {
		t.Fatal("unsafe attachment preview accepted")
	}
	if _, err := bcall(t, b, "submit_report", `{"includeLogs":true}`); err == nil || c.last().method != "preview_report" {
		t.Fatal("unsafe direct submit")
	}
	c.results["export_diagnostics"] = json.RawMessage(`{"lifecycle":"unexpected"}`)
	h.saved = nil
	if _, err := bcall(t, b, "export_diagnostics_file", ""); err == nil || h.saved != nil {
		t.Fatal("invalid reply saved")
	}
}

func TestTargetAndConditionalBridge(t *testing.T) {
	b, c, h := newTestBridge(t)
	for old, method := range map[string]string{"login": "login_at_server", "logout": "logout_if_match", "voluntary_return": "return_if_match", "switch_account": "switch_account_if_match", "update_codex_homes": "set_codex_homes_if_match"} {
		params := `{"expectedVersion":"v","serverUrl":"https://example.test"}`
		if _, err := bcall(t, b, old, params); err != nil || c.last().method != method || string(c.last().params) != params {
			t.Fatal(old, c.last(), err)
		}
		h.untrusted = true
		if _, err := bcall(t, b, method, params); err == nil {
			t.Fatal(method)
		}
		h.untrusted = false
	}
	if _, err := b.LoginAtServer(t.Context(), "https://example.test", "user", "test"); err != nil || c.last().method != "login_at_server" {
		t.Fatal(err)
	}
	c.results["get_snapshot"] = agent.LocalSnapshot{BindingStatus: "none", ServerConfirmed: true, Config: agent.UIConfig{ServerURL: "https://example.test"}}
	v, err := bcall(t, b, "get_snapshot", "")
	first := v.(desktopSnapshot)
	data, _ := json.Marshal(v)
	if err != nil || !first.ServerEditable || first.ServerURL != "https://example.test" || !strings.Contains(string(data), `"serverUrl":"https://example.test"`) || first.HostRevision == 0 {
		t.Fatal(err, string(data))
	}
	c.results["get_snapshot"] = agent.LocalSnapshot{Enrolled: true}
	v, err = bcall(t, b, "get_snapshot", "")
	if err != nil || v.(desktopSnapshot).ServerEditable || v.(desktopSnapshot).HostRevision <= first.HostRevision {
		t.Fatal(err)
	}
}

func TestBridgeReportOutboxAndErrors(t *testing.T) {
	b, c, h := newTestBridge(t)
	b.core = readOnlyPeer{c}
	c.results["get_report_outbox"] = agent.ReportOutbox{Anonymous: true}
	if v, err := b.GetReportOutbox(t.Context()); err != nil || !v.(agent.ReportOutbox).Anonymous {
		t.Fatal(err)
	}
	if _, err := b.DeleteQueuedReport(t.Context(), "r1"); err != nil || string(c.last().params) != `{"id":"r1"}` {
		t.Fatal(err)
	}
	h.untrusted = true
	if _, err := b.DeleteQueuedReport(t.Context(), "r2"); err == nil {
		t.Fatal("untrusted delete")
	}
	h.untrusted = false
	for _, msg := range []string{"反馈请求已被限流（429），请稍后手动重试", "反馈发件箱已满（20 条），本次未保存，请保留草稿并清理队列后重试"} {
		c.errs["submit_report"] = errors.New(msg)
		if _, err := bcall(t, b, "submit_report", "{}"); err == nil || err.Error() != msg {
			t.Fatal(err)
		}
	}
}

func TestSnapshotRevisionPrecedesInterleavedPush(t *testing.T) {
	b, c, _ := newTestBridge(t)
	c.results["get_snapshot"] = agent.LocalSnapshot{}
	var pushed desktopSnapshot
	c.hook = func(string) { pushed = b.presentSnapshot(agent.LocalSnapshot{}, b.revision.Add(1)) }
	result, err := bcall(t, b, "get_snapshot", "")
	if err != nil || result.(desktopSnapshot).HostRevision >= pushed.HostRevision {
		t.Fatal("late response outranked push", err)
	}
	b.core = readOnlyPeer{c}
	if _, err := bcall(t, b, "set_appearance", `{"mode":"dark"}`); err != nil {
		t.Fatal(err)
	}
	v, err := bcall(t, b, "get_snapshot", "")
	if err != nil || !v.(desktopSnapshot).ThemeSessionOnly || v.(desktopSnapshot).Config.Theme != "dark" || pushed.Config.Theme != "dark" {
		t.Fatal("session override lost", err)
	}
}

func TestFreshDesktopServerTarget(t *testing.T) {
	t.Setenv("OLIVER_ACCTS_SERVER_URL", "")
	dir := t.TempDir()
	core, err := agent.NewCore(dir, []string{dir + "/home"})
	if err != nil {
		t.Fatal(err)
	}
	target := loginTarget(core.Snapshot())
	if target.ServerURL != agent.DefaultServerURL || !target.ServerEditable {
		t.Fatal(target)
	}
	if target.ServerURL == "" && target.ServerSource != "unset" {
		t.Fatal(target)
	}
	if target.ServerURL != "" && target.ServerSource != "default" {
		t.Fatal(target)
	}
}

func TestStopAndQuitRequiresMatchingTarget(t *testing.T) {
	b, core, host := newTestBridge(t)
	b.core = hostingPeer{core}
	host.bg = backgroundState{Kind: "service", Connected: true}
	for _, before := range []string{"old", ""} {
		v, err := bcall(t, b, "quit_app", `{"choice":"stop_and_quit","expectedVersion":"`+before+`"}`)
		if err == nil || !strings.Contains(err.Error(), "重新确认") || host.quits != 0 || len(core.methods()) != 0 {
			t.Fatal(v, err, core.methods())
		}
	}
	core.results["stop_hosting_if_match"] = agent.StopResult{LocalCleaned: true}
	if _, err := bcall(t, b, "quit_app", `{"choice":"stop_and_quit","expectedVersion":"v"}`); err != nil || host.quits != 1 || string(core.last().params) != `{"expectedVersion":"v"}` {
		t.Fatal(err, core.last())
	}
}

func TestUnconfirmedLoginSiteNeverFallsBackToCore(t *testing.T) {
	b, c, _ := newTestBridge(t)
	b.fallback.Dir = t.TempDir()
	if _, err := bcall(t, b, "submit_report", `{"kind":"error","category":"login","loginSite":"https://example.invalid"}`); err == nil || len(c.methods()) != 0 {
		t.Fatal(err, c.methods())
	}
}

func TestQuitAnywayRequiresCurrentVersion(t *testing.T) {
	for _, before := range []string{"old", ""} {
		b, core, host := newTestBridge(t)
		b.core = hostingPeer{core}
		host.bg.Kind = "session"
		core.errs["prepare_shutdown"] = errors.New("cleanup pending")
		if _, err := bcall(t, b, "quit_app", `{"choice":"quit","expectedVersion":"v"}`); err != nil {
			t.Fatal(err)
		}
		_, err := bcall(t, b, "quit_app", `{"choice":"quit","expectedVersion":"`+before+`","acceptPending":true}`)
		if err == nil || !strings.Contains(err.Error(), "重新确认") || host.quits != 0 {
			t.Fatal("skipped cleanup for a different session", err)
		}
	}
}

func TestBridgeAnnouncementRoutes(t *testing.T) {
	b, _, host := newTestBridge(t)
	const detail = "announcement:ann_1234567890abcdef12345678"
	for _, section := range []string{"announcements", detail} {
		if _, err := bcall(t, b, "open_window", `{"window":"settings","tab":"accounts","section":"`+section+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	for _, params := range []string{
		`{"window":"settings","tab":"accounts","section":"announcement:other"}`,
		`{"window":"login","tab":"accounts","section":"announcements"}`,
		`{"window":"settings","tab":"general","section":"announcements"}`,
	} {
		if _, err := bcall(t, b, "open_window", params); err == nil {
			t.Errorf("accepted %s", params)
		}
	}
	if !reflect.DeepEqual(host.opened, []string{"settings/accounts/announcements", "settings/accounts/" + detail}) {
		t.Fatal(host.opened)
	}
}

func TestBridgeBulletinBrowserTargets(t *testing.T) {
	b, _, host := newTestBridge(t)
	for _, raw := range []string{
		`{"target":"openai_status","url":"https://example.test/ignored"}`,
		`{"target":"announcement","url":"https://example.test/news"}`,
	} {
		if _, err := bcall(t, b, "open_external", raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{
		`{"target":"announcement","url":"http://localhost/"}`,
		`{"target":"announcement","url":"https://user@example.test/"}`,
		`{"target":"unknown","url":"https://example.test/"}`,
	} {
		if _, err := bcall(t, b, "open_external", raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if !reflect.DeepEqual(host.urls, []string{"https://status.openai.com/", "https://example.test/news"}) {
		t.Fatal(host.urls)
	}
}
