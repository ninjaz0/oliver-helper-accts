package agent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestDesktopPillTone(t *testing.T) {
	cases := map[string]string{
		"连接成功": "ok", "连接中": "busy", "重连中": "busy", "归还中": "busy", "未登录": "idle",
		"已暂停": "warn", "待重试": "warn", "已暂清": "warn", "凭证过期": "danger", "已失效": "danger",
		"未托管": "idle",
	}
	for status, want := range cases {
		if got := pillTone(status); got != want {
			t.Errorf("pillTone(%q) = %q, want %q", status, got, want)
		}
	}
	v := BuildSnapshotView(LocalSnapshot{Enrolled: true, ConnectionState: "revoked"}, time.Now())
	if v.StatusText != "已失效" || v.PillTone != "danger" {
		t.Errorf("revoked: %q %q", v.StatusText, v.PillTone)
	}
}

func noticeIDs(ns []DesktopNotice) []string {
	ids := make([]string, len(ns))
	for i, n := range ns {
		ids[i] = n.ID
	}
	return ids
}

func TestDesktopNoticeQueue(t *testing.T) {
	now, _ := ParseISO8601("2026-12-20T02:00:00Z")
	soon := "2026-12-20T02:45:00Z"
	base := LocalSnapshot{Enrolled: true, ConnectionState: "online", ActiveAccount: ActiveAccountRef{"cloud", "g"},
		Grant: GrantSnapshot{GrantID: "g", Mode: "share", EndsAt: soon}, TenantAccessMode: "pool_managed", CanRequestSwap: true,
		DesktopRunning: true}

	v := BuildSnapshotView(base, now)
	if got := noticeIDs(v.Notices); !slices.Equal(got, []string{"grant_expiring"}) {
		t.Fatalf("queue = %v", got)
	}
	exp := v.Notices[0]
	if exp.Tone != "warn" || exp.Icon != "hourglass" || exp.Action != "request_swap" || exp.ActionLabel != "申请换号" || exp.Text != "当前授权即将到期，剩 45 分钟。" {
		t.Errorf("expiring = %+v", exp)
	}
	// No swap available → no action button; more than 1h away → no notice.
	s := base
	s.CanRequestSwap = false
	if n := BuildSnapshotView(s, now).Notices[0]; n.Action != "" || n.ActionLabel != "" {
		t.Errorf("swap hidden but action %+v", n)
	}
	s.Grant.EndsAt = "2026-12-20T03:30:00Z"
	if got := noticeIDs(BuildSnapshotView(s, now).Notices); len(got) != 0 {
		t.Errorf("far expiry queue = %v", got)
	}

	// Priorities: return(1) < auth(3) < paused(4) < expiring(5).
	s = base
	s.ConnectionState = "revoked"
	s.PersonalSwitch = true
	s.ReturnStage = "failed"
	got := noticeIDs(BuildSnapshotView(s, now).Notices)
	if !slices.Equal(got, []string{"return", "revoked", "personal_switch"}) {
		t.Errorf("priority queue = %v", got)
	}

}

func TestDesktopReturnStepper(t *testing.T) {
	steps := func(st *ReturnStepperView) string {
		if st == nil {
			return "nil"
		}
		var b []string
		for _, s := range st.Steps {
			b = append(b, s.State)
		}
		return strings.Join(b, ",")
	}
	lease := GrantSnapshot{GrantID: "g", Mode: "lease"}
	cases := []struct {
		name  string
		s     LocalSnapshot
		want  string
		title string
	}{
		{"idle", LocalSnapshot{Enrolled: true, Grant: lease}, "nil", ""},
		{"uploading", LocalSnapshot{Enrolled: true, Grant: lease, ReturnStage: "uploading"}, "active,pending,pending", "正在归还账号"},
		{"wiping", LocalSnapshot{Enrolled: true, Grant: lease, ReturnStage: "wiping"}, "done,active,pending", "正在归还账号"},
		{"confirming", LocalSnapshot{Enrolled: true, Grant: lease, ReturnStage: "confirming"}, "done,active,pending", "正在归还账号"},
		{"done", LocalSnapshot{Enrolled: true, ReturnStage: "done"}, "done,done,done", "已完成归还"},
		{"upload failed", LocalSnapshot{Enrolled: true, Grant: lease, ReturnStage: "failed"}, "failed,pending,pending", "归还未完成，可重试"},
		{"wipe failed", LocalSnapshot{Enrolled: true, Grant: GrantSnapshot{GrantID: "g", Mode: "lease", Returning: true}}, "done,failed,pending", "归还未完成，可重试"},
		{"confirm failed", LocalSnapshot{Enrolled: true, Grant: GrantSnapshot{GrantID: "g", Mode: "lease", Returning: true, ReturnWiped: true}, ReturnStage: "failed"}, "done,done,failed", "归还未完成，可重试"},
	}
	for _, tc := range cases {
		v := BuildSnapshotView(tc.s, time.Now())
		st := v.returnStepper(tc.s)
		if got := steps(st); got != tc.want {
			t.Errorf("%s: steps = %s, want %s", tc.name, got, tc.want)
			continue
		}
		if st == nil {
			continue
		}
		if st.Title != tc.title || st.Failed != strings.Contains(tc.want, "failed") {
			t.Errorf("%s: %+v", tc.name, st)
		}
		if len(v.Notices) == 0 || v.Notices[0].ID != "return" || v.Notices[0].Stepper == nil {
			t.Errorf("%s: return notice missing: %+v", tc.name, v.Notices)
		} else if want := map[bool]string{true: "warn", false: "info"}[st.Failed]; v.Notices[0].Tone != want {
			t.Errorf("%s: tone %q", tc.name, v.Notices[0].Tone)
		}
	}
}

func TestDesktopRunningBeforeInventory(t *testing.T) {
	for _, s := range []LocalSnapshot{{DesktopRunning: true}, {AppInfo: store.AppInfo{DesktopAppRunning: true}}} {
		if got := components(s)[1]; got.State != "ok" || got.StateText != "运行中" {
			t.Errorf("running desktop shown as missing before first probe: %+v", got)
		}
	}
	if got := components(LocalSnapshot{AppInfo: store.AppInfo{CodexHomes: []string{}}})[1]; got.State != "missing" {
		t.Errorf("absent desktop shown as installed: %+v", got)
	}
}

func TestDesktopComponentsAndHomes(t *testing.T) {
	s := LocalSnapshot{
		AppInfo:        store.AppInfo{CodexCLIVersion: "0.50.0", DesktopAppName: "ChatGPT", DesktopAppVersion: "1.2"},
		DesktopRunning: true,
		Homes: []HomeStatus{
			{Path: "/Users/me/.codex", IsPrimary: true, MarkerPhase: "managed", HasBackup: true},
			{Path: "/opt/codex"},
		},
	}
	v := BuildSnapshotView(s, time.Now())
	want := []ComponentView{
		{"codex_cli", "Codex CLI", "0.50.0", "ok", "已安装"},
		{"desktop_app", "ChatGPT 桌面端", "1.2", "ok", "运行中"},
		{"embedded_cli", "内置 CLI", "", "missing", "未检测到"},
	}
	if !slices.Equal(v.Components, want) {
		t.Errorf("components = %+v", v.Components)
	}
	homes := v.homeItems(s, "/Users/me")
	if len(homes) != 2 || homes[0].DisplayPath != "~/.codex" || homes[0].Detail != "已托管 · 含本机备份" || homes[1].Detail != "未托管" {
		t.Fatalf("homes = %+v", homes)
	}
	if homes[0].CanSetPrimary || !homes[1].CanSetPrimary || !homes[0].CanRemove || !homes[1].CanRemove {
		t.Errorf("home actions = %+v", homes)
	}
	// An active lease pins the primary directory.
	s.Grant = GrantSnapshot{GrantID: "g", Mode: "lease"}
	v = BuildSnapshotView(s, time.Now())
	homes = v.homeItems(s, "/Users/me")
	if homes[0].CanRemove || homes[1].CanSetPrimary || !homes[1].CanRemove {
		t.Errorf("lease home actions = %+v", homes)
	}
	s.Homes = s.Homes[:1]
	s.Grant = GrantSnapshot{}
	v = BuildSnapshotView(s, time.Now())
	if h := v.homeItems(s, "/Users/me"); h[0].CanRemove {
		t.Errorf("last directory removable: %+v", h)
	}
	for _, tc := range [][3]string{
		{"/Users/me", "/Users/me", "~"},
		{"/Users/meow/.codex", "/Users/me", "/Users/meow/.codex"},
		{`C:\Users\me\.codex`, `C:\Users\me`, `~\.codex`},
		{"/x", "", "/x"},
	} {
		if got := AbbreviateHome(tc[0], tc[1]); got != tc[2] {
			t.Errorf("AbbreviateHome(%q, %q) = %q", tc[0], tc[1], got)
		}
	}
}

func TestDesktopRowsAndHeader(t *testing.T) {
	now := time.Now()
	v := BuildSnapshotView(LocalSnapshot{}, now)
	if v.HeaderTitle != "Oliver ACCTS" || v.HeaderSubtitle != "" || v.AccountCard.Title != "未登录" || v.AccountCard.CanLogout {
		t.Errorf("unenrolled: %+v %+v", v.HeaderTitle, v.AccountCard)
	}
	if v.Restore.Enabled || v.Restore.Detail != "当前未托管，无需恢复。" {
		t.Errorf("restore unmanaged: %+v", v.Restore)
	}
	s := LocalSnapshot{Enrolled: true, ConnectionState: "online", Config: UIConfig{Username: "oliver", TenantName: " Oliver Team "},
		ActiveAccount: ActiveAccountRef{"cloud", "g"}, Grant: GrantSnapshot{GrantID: "g", Mode: "share"}}
	v = BuildSnapshotView(s, now)
	if v.HeaderTitle != "oliver" || v.HeaderSubtitle != "Oliver Team" || !v.AccountCard.CanLogout || v.AccountCard.Detail != "Oliver Team" {
		t.Errorf("enrolled: %q %q %+v", v.HeaderTitle, v.HeaderSubtitle, v.AccountCard)
	}
	if !v.Restore.Enabled {
		t.Errorf("restore share: %+v", v.Restore)
	}
	s.Grant.Mode = "lease"
	v = BuildSnapshotView(s, now)
	if v.AccountCard.CanLogout || v.AccountCard.LogoutHint != "请先归还当前账号" || v.Restore.Enabled || !v.Restore.Warn {
		t.Errorf("lease: %+v %+v", v.AccountCard, v.Restore)
	}
	if v.ExpiryReminder != ExpiryReminderText {
		t.Errorf("expiry reminder = %q", v.ExpiryReminder)
	}
}

func TestDesktopViewJSONKeys(t *testing.T) {
	now, _ := ParseISO8601("2026-12-20T02:00:00Z")
	s := LocalSnapshot{Enrolled: true, ConnectionState: "revoked", ReturnStage: "failed", DesktopRunning: true,
		Grant: GrantSnapshot{GrantID: "g", Mode: "lease", EndsAt: "2026-12-20T02:30:00Z"}, ActiveAccount: ActiveAccountRef{"cloud", "g"}}
	s.Lifecycle = LifecycleSnapshot{Intent: "auto", PendingReturn: &PendingReturn{GrantID: "private grant", AccountID: "private account", ReceiptStatus: "lease_lost"}, Conflicts: map[string]string{"~/.codex": "private diagnostic"}}
	raw, err := json.Marshal(BuildSnapshotView(s, now))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"notice":`) {
		t.Fatal("obsolete single notice")
	}
	var view struct {
		Lifecycle  json.RawMessage `json:"lifecycle"`
		Notices    json.RawMessage `json:"notices"`
		Components json.RawMessage `json:"components"`
		HomeItems  json.RawMessage `json:"homeItems"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	desktop := string(view.Lifecycle) + string(view.Notices) + string(view.Components) + string(view.HomeItems)
	for _, bad := range []string{`"mode"`, `"kind"`, "grant", "lease", "share", "CODEX_HOME", "epoch", "intent", "private", "A/B"} {
		if strings.Contains(strings.ReplaceAll(desktop, `"grant_expiring"`, ""), bad) {
			t.Errorf("unexpected %q in %s", bad, desktop)
		}
	}
	for _, want := range []string{`"pillTone":"warn"`, `"notices":[`, `"stepper":{`, `"components":[`, `"homeItems":[`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
}

func TestLoginErrorText(t *testing.T) {
	const broken = "网络连接中断，请检查网络或代理后重试。"
	const timeout = "连接服务器超时，请检查网络或代理后重试。"
	cases := map[string]string{
		"账号或密码错误":    "账号或密码错误，如忘记请联系管理员。",
		"登录失败 (401)": "账号或密码错误，如忘记请联系管理员。",
		"":           "登录失败，请稍后重试。",
		"Post \"x\": dial tcp: connection refused": "无法连接服务器，请检查网络后重试。",
		"context deadline exceeded":                timeout,
		"设备数量已达上限":                                 "设备数量已达上限",
		// The v0.2.1 report: the first login after logout showed the raw error.
		`Post "https://accts.nevas.dev/agent/v1/login": EOF`:                                                                              broken,
		`Post "https://accts.nevas.dev/agent/v1/login": unexpected EOF`:                                                                   broken,
		`Post "https://accts.nevas.dev/agent/v1/login": read tcp 10.0.0.2:5555->1.2.3.4:443: read: connection reset by peer`:              broken,
		`Post "https://accts.nevas.dev/agent/v1/login": write tcp 10.0.0.2:5555->1.2.3.4:443: write: broken pipe`:                         broken,
		`Post "https://accts.nevas.dev/agent/v1/login": tls: handshake failure`:                                                           broken,
		`Post "https://accts.nevas.dev/agent/v1/login": tls: failed to verify certificate: x509: certificate signed by unknown authority`: broken,
		`Post "https://accts.nevas.dev/agent/v1/login": proxyconnect tcp: dial tcp 127.0.0.1:7890: connect: connection refused`:           "代理连接失败，请检查系统代理设置后重试。",
		`Post "https://accts.nevas.dev/agent/v1/login": dial tcp 1.2.3.4:443: i/o timeout`:                                                timeout,
		`Post "https://accts.nevas.dev/agent/v1/login": net/http: request canceled (Client.Timeout exceeded while awaiting headers)`:      timeout,
		`Post "https://accts.nevas.dev/agent/v1/login": http: server gave HTTP response to HTTPS client`:                                  "登录失败，请稍后重试。",
		"json: cannot unmarshal string into Go value":                                                                                     "登录失败，请稍后重试。",
		"服务端返回登录信息不完整":                                                                                                                    "服务端返回登录信息不完整",
	}
	for in, want := range cases {
		if got := LoginErrorText(in); got != want {
			t.Errorf("LoginErrorText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLifecycleView(t *testing.T) {
	for _, tc := range []struct {
		l           LifecycleSnapshot
		state, line string
		allowed     bool
	}{
		{LifecycleSnapshot{}, "idle", "", true},
		{LifecycleSnapshot{Intent: "stopped"}, "stopped", "托管已停止", true},
		{LifecycleSnapshot{Phase: "active"}, "hosting", "正在托管", true},
		{LifecycleSnapshot{StopProgress: "running"}, "stopping", "正在停止托管…", false},
		{LifecycleSnapshot{PendingReturn: &PendingReturn{Stage: "uploading"}}, "pending_return", pendingHint, false},
		{LifecycleSnapshot{PendingReturn: &PendingReturn{Stage: "confirming"}}, "pending_return", "归还结果待核实", false},
		{LifecycleSnapshot{PendingReturn: &PendingReturn{Stage: "isolated"}}, "pending_return", lostHint, false},
		{LifecycleSnapshot{Conflicts: map[string]string{"a": busyLogin}}, "conflict", busyLogin, false},
		{LifecycleSnapshot{ProtocolVersion: 1}, "incompatible", "后台版本不兼容，请重新安装 Oliver ACCTS", false},
		{LifecycleSnapshot{ServerUpgradeRequired: true}, "server_upgrade", "服务端需要升级", false},
	} {
		v := BuildSnapshotView(LocalSnapshot{Lifecycle: tc.l}, time.Time{})
		l := v.Lifecycle
		if l.State != tc.state || l.StatusLine != tc.line || l.CanEnableHosting != tc.allowed || l.Conflicts == nil {
			t.Errorf("%s: %+v", tc.state, l)
		}
		if !tc.allowed && tc.state != "stopping" && (len(v.Notices) == 0 || v.Notices[0].Text != tc.line) {
			t.Errorf("notices: %+v", v.Notices)
		}
	}
}

func TestStartActionUsesDisplayedCloudGrants(t *testing.T) {
	first := store.DeviceGrantView{ID: "g1", AccountID: "a1", Kind: "share", Status: "standby"}
	second := store.DeviceGrantView{ID: "g2", AccountID: "a2", Kind: "share", Status: "active"}
	lease := store.DeviceGrantView{ID: "lease", Kind: "lease", Status: "active"}
	closed := store.DeviceGrantView{ID: "closed", Kind: "lease", Status: "returning"}
	for _, tt := range []struct {
		name, mode string
		grants     []store.DeviceGrantView
		target     string
		choose     bool
	}{
		{"personal only", store.AccessPoolFree, nil, "", false},
		{"one standby", store.AccessPoolFree, []store.DeviceGrantView{first}, "g1", false},
		{"one active", store.AccessPoolFree, []store.DeviceGrantView{second}, "g2", false},
		{"one exclusive", store.AccessPoolFree, []store.DeviceGrantView{lease}, "lease", false},
		{"ignore closed", store.AccessPoolFree, []store.DeviceGrantView{closed, first}, "g1", false},
		{"explicit choice", store.AccessPoolFree, []store.DeviceGrantView{first, second}, "", true},
		{"single policy", store.AccessSingle, []store.DeviceGrantView{first}, "", false},
		{"managed policy", store.AccessPoolManaged, []store.DeviceGrantView{first, second}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := LocalSnapshot{
				Enrolled: true, ConnectionState: "disconnected", TenantAccessMode: tt.mode,
				Lifecycle:   LifecycleSnapshot{ProtocolVersion: 2, HostMode: "none", Intent: "stopped"},
				CloudGrants: tt.grants, Grant: GrantSnapshot{GrantID: "old", Mode: "share"},
				PersonalAccounts: []PersonalSlotMeta{{ID: "personal"}}, LastError: errNoGrant.Error(),
			}
			v := BuildSnapshotView(s, time.Now())
			if v.ChooseHostingAccount != tt.choose || slices.Contains(noticeIDs(v.Notices), "last_error") != (len(tt.grants) == 0) {
				t.Fatalf("choice=%v notices=%v", v.ChooseHostingAccount, v.Notices)
			}
			if tt.choose {
				if len(v.PrimaryActions) != 0 || len(v.SwitcherItems) != 3 {
					t.Fatal("ambiguous start must use the visible rows")
				}
				return
			}
			if len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "connect" {
				t.Fatal(v.PrimaryActions)
			}
			p := v.PrimaryActions[0].Params
			if (p == nil) != (tt.target == "") || p != nil && p.GrantID != tt.target {
				t.Fatalf("params=%+v, want grant %q", p, tt.target)
			}
		})
	}
}

func TestLifecycleNoticeIDsAndExplicitStart(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, HostMode: "none", Intent: "stopped"}}
	v := BuildSnapshotView(s, time.Now())
	if len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "connect" || v.PrimaryActions[0].Label != "开启托管" {
		t.Fatal(v.PrimaryActions)
	}
	s.Lifecycle.ServerUpgradeRequired = true
	s.Lifecycle.Conflicts = map[string]string{"~/.codex": busyLogin}
	s.Lifecycle.PendingReturn = &PendingReturn{}
	v = BuildSnapshotView(s, time.Now())
	ids := noticeIDs(v.Notices)
	for _, id := range []string{"lifecycle_readonly", "lifecycle_conflict", "lifecycle_pending_return"} {
		if !slices.Contains(ids, id) {
			t.Fatalf("missing %s: %v", id, ids)
		}
	}
}

func TestUserErrorText(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "",
		errNoGrant.Error(): errNoGrant.Error(),
		errVerdict.Error(): errVerdict.Error(),
		"设备数量已达上限":         "设备数量已达上限",
		"服务端地址必须使用 HTTPS，只有显式允许的本机回环地址可使用 HTTP":                                                                          "服务端地址必须使用 HTTPS，只有显式允许的本机回环地址可使用 HTTP",
		`failed to WebSocket dial: failed to send handshake request: Get "https://accts.nevas.dev/agent/v2/stream": EOF`: "网络连接中断，请检查网络或代理后重试。",
		`检查目标云端账号失败: Get "https://accts.nevas.dev/agent/v1/state": proxyconnect tcp: EOF`:                                "代理连接失败，请检查系统代理设置后重试。",
		`检查目标云端账号失败: Get "https://accts.nevas.dev/agent/v1/state": http: server closed idle connection`:                  "检查目标云端账号失败，请稍后重试。",
		"failed to WebSocket dial: expected handshake response status code 101 but got 502":                              "与服务器的连接已断开，请稍后重试。",
		`failed to get reader: received close frame: status = StatusCode(4004) and reason = ""`:                          "与服务器的连接已断开，请稍后重试。",
		"WS 4002 JWT":                 "操作未完成，请稍后重试。",
		"lease grant dispatch failed": "操作未完成，请稍后重试。",
		"授权 grant g-123 已失效":          "操作未完成，请稍后重试。",
		"同步失败 (v2): lease mismatch":   "操作未完成，请稍后重试。",
		"读取本地授权状态失败: open /Users/a/x: permission denied": "读取本地授权状态失败，请稍后重试。",
		"no CODEX_HOME configured": "操作未完成，请稍后重试。",
		`Get "https://accts.nevas.dev/x": dial tcp: lookup accts.nevas.dev: no such host`: "无法连接服务器，请检查网络后重试。",
		`Get "https://accts.nevas.dev/x": net/http: TLS handshake timeout`:                "连接服务器超时，请检查网络或代理后重试。",
	} {
		got := UserErrorText(in)
		if got != want {
			t.Errorf("UserErrorText(%q) = %q, want %q", in, got, want)
		}
		for _, bad := range []string{"WS", "4001", "4002", "JWT", "EOF", "mTLS", "dial tcp", "://", `Post "`, `Get "`, "lease", "grant", "dispatch", "v1", "v2"} {
			if strings.Contains(got, bad) {
				t.Errorf("UserErrorText(%q) leaks %q: %q", in, bad, got)
			}
		}
	}
}

// v2: "disconnected" means no stream runs (never started or stopped). It is
// 「未托管」 with a start button, not 「离线」 with an auto-reconnect promise.
func TestV2NotHostingView(t *testing.T) {
	now := time.Now()
	for _, hostMode := range []string{"session", "none", "background", "embedded"} {
		s := LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, HostMode: hostMode, Intent: "stopped"},
			CloudGrants: []store.DeviceGrantView{{ID: "g", Kind: "share", Status: "standby", Email: "a@example.com"}}}
		v := BuildSnapshotView(s, now)
		if v.StatusText != "未托管" || v.PillTone != "idle" || v.StatusTone != "neutral" {
			t.Errorf("%s: status %q %q %q", hostMode, v.StatusText, v.PillTone, v.StatusTone)
		}
		if len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "connect" || v.PrimaryActions[0].Label != "开启托管" {
			t.Errorf("%s: actions %+v", hostMode, v.PrimaryActions)
		}
		if ids := noticeIDs(v.Notices); slices.Contains(ids, "offline") || len(ids) != 0 {
			t.Errorf("%s: notices %v", hostMode, ids)
		}
		if v.Lifecycle.StopProgress != "" || len(v.SwitcherItems) != 1 {
			t.Errorf("%s: stop %q items %d", hostMode, v.Lifecycle.StopProgress, len(v.SwitcherItems))
		}
	}

	// A real v2 network outage is 「重连中」 (busy) without the offline promise.
	s := LocalSnapshot{Enrolled: true, ConnectionState: "reconnecting", Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, Intent: "auto", Phase: "active"}}
	if v := BuildSnapshotView(s, now); v.StatusText != "重连中" || v.PillTone != "busy" || slices.Contains(noticeIDs(v.Notices), "offline") {
		t.Errorf("reconnecting: %q %q %v", v.StatusText, v.PillTone, noticeIDs(v.Notices))
	}
	// Paused states keep their own words and notices.
	s = LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", OfflineWiped: true, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}}
	if v := BuildSnapshotView(s, now); v.StatusText != "已暂清" || !slices.Equal(noticeIDs(v.Notices), []string{"offline_wiped"}) {
		t.Errorf("offline wiped: %q %v", v.StatusText, noticeIDs(v.Notices))
	}
	// Without a sign-in nothing comes back by itself.
	for state, want := range map[string]string{"revoked": "已失效", "login_required": "已失效", "cert_expired": "凭证过期"} {
		s = LocalSnapshot{Enrolled: true, ConnectionState: state, OfflineWiped: true, Pause: &AddressPause{Text: "x"}, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}}
		if v := BuildSnapshotView(s, now); v.StatusText != want || !slices.Equal(noticeIDs(v.Notices), []string{state}) {
			t.Errorf("%s after a pause: %q %v", state, v.StatusText, noticeIDs(v.Notices))
		}
	}
	s = LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", PersonalSwitch: true, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}}
	if v := BuildSnapshotView(s, now); v.StatusText != "已暂停" || !slices.Equal(noticeIDs(v.Notices), []string{"personal_switch"}) {
		t.Errorf("personal switch: %q %v", v.StatusText, noticeIDs(v.Notices))
	}
	// Not logged in stays 「未登录」.
	if v := BuildSnapshotView(LocalSnapshot{ConnectionState: "unenrolled", Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}}, now); v.StatusText != "未登录" {
		t.Errorf("unenrolled: %q", v.StatusText)
	}
}

func TestLastErrorNotice(t *testing.T) {
	now := time.Now()
	base := LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", LastError: errNoGrant.Error(), Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, HostMode: "session", Intent: "session"}}
	v := BuildSnapshotView(base, now)
	if len(v.Notices) != 1 || v.Notices[0].ID != "last_error" || v.Notices[0].Priority != NoticePriorityError || v.Notices[0].Tone != "warn" || v.Notices[0].Text != errNoGrant.Error() {
		t.Fatalf("last error notice = %+v", v.Notices)
	}
	raw := base
	raw.LastError = `failed to WebSocket dial: failed to send handshake request: Get "https://accts.nevas.dev/agent/v2/stream": EOF`
	if n := BuildSnapshotView(raw, now).Notices; len(n) != 1 || n[0].Text != "网络连接中断，请检查网络或代理后重试。" {
		t.Fatalf("raw error notice = %+v", n)
	}
	// Ranked above paused notices, below the return stepper.
	paused := base
	paused.PersonalSwitch = true
	paused.ReturnStage = "uploading"
	if got := noticeIDs(BuildSnapshotView(paused, now).Notices); !slices.Equal(got, []string{"return", "last_error", "personal_switch"}) {
		t.Errorf("order = %v", got)
	}
	for name, mut := range map[string]func(*LocalSnapshot){
		"not enrolled": func(s *LocalSnapshot) { s.Enrolled = false },
		"online":       func(s *LocalSnapshot) { s.ConnectionState = "online" },
		"revoked":      func(s *LocalSnapshot) { s.ConnectionState = "revoked" },
		"cert expired": func(s *LocalSnapshot) { s.ConnectionState = "cert_expired" },
		"conflict": func(s *LocalSnapshot) {
			s.Lifecycle.Conflicts = map[string]string{"/h": busyLogin}
			s.LastError = busyLogin
		},
		"pending": func(s *LocalSnapshot) {
			s.Lifecycle.PendingReturn = &PendingReturn{Stage: "uploading"}
			s.LastError = pendingHint
		},
		"read only": func(s *LocalSnapshot) { s.Lifecycle.ServerUpgradeRequired = true; s.LastError = oldServer },
		"blank":     func(s *LocalSnapshot) { s.LastError = "  " },
	} {
		s := base
		mut(&s)
		if slices.Contains(noticeIDs(BuildSnapshotView(s, now).Notices), "last_error") {
			t.Errorf("%s: duplicate last_error notice", name)
		}
	}
}

func TestDesktopShowsOneRecoveryAction(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", DesktopRunning: true, OfflineWiped: true, LastError: busyLogin,
		Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, Intent: "stopped", PendingReturn: &PendingReturn{ReceiptStatus: "returned"}, StopProgress: "unconfirmed"}}
	for phase, action := range map[string]string{"waiting_cleanup": "重试清理", "waiting_install": "重试", "waiting_personal": "重试", "open_failed": "打开 ChatGPT", "install": "", "cleanup": "", "reopening": ""} {
		s.Lifecycle.DesktopPhase = phase
		v := BuildSnapshotView(s, time.Now())
		if len(v.Notices) != 1 || v.Notices[0].ID != "desktop_transition" || v.Notices[0].ActionLabel != action || v.Lifecycle.CanEnableHosting || v.Lifecycle.StatusLine != "" || len(v.PrimaryActions) > 0 {
			t.Fatalf("%s: unexpected notices %+v", phase, v.Notices)
		}
		if phase == "waiting_cleanup" && !strings.Contains(v.Notices[0].Text, "云端已停用") {
			t.Fatal("cloud receipt missing")
		}
		if phase == "install" && !strings.Contains(v.Notices[0].Text, "自动重新打开") {
			t.Fatal("restart not announced")
		}
	}
	s.Lifecycle.Conflicts = map[string]string{"/test": changedLogin}
	v := BuildSnapshotView(s, time.Now())
	if len(v.Notices) != 1 || v.Notices[0].ID != "lifecycle_conflict" || v.Lifecycle.DesktopPhase != "" {
		t.Fatal("ownership should take priority")
	}
	s = LocalSnapshot{Enrolled: true, DesktopRunning: true, ConnectionState: "online", ActiveAccount: ActiveAccountRef{Source: "cloud", ID: "g"}, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, Phase: "active"}}
	v = BuildSnapshotView(s, time.Now())
	if v.StatusText != "连接成功" || len(v.Notices) != 0 {
		t.Fatal("running alone produced a warning")
	}
}

// Where ChatGPT cannot ask about running tasks itself, say so beforehand.
func TestDesktopWarnsAboutTasksWhereItCannotAsk(t *testing.T) {
	defer func(v bool) { desktopCannotAsk = v }(desktopCannotAsk)
	idle := LocalSnapshot{Enrolled: true, DesktopRunning: true, ConnectionState: "disconnected", Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, Intent: "stopped"}}
	waiting := idle
	waiting.Lifecycle.DesktopPhase = "waiting_cleanup"
	hosting := LocalSnapshot{Enrolled: true, DesktopRunning: true, ConnectionState: "online", ActiveAccount: ActiveAccountRef{Source: "cloud", ID: "g"}, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2, Phase: "active"}}
	closed := idle
	closed.DesktopRunning = false
	for _, desktopCannotAsk = range []bool{true, false} {
		for name, tc := range map[string]struct {
			s    LocalSnapshot
			warn bool
		}{"idle": {idle, true}, "waiting": {waiting, true}, "hosting": {hosting, false}, "closed": {closed, false}} {
			want := tc.warn && desktopCannotAsk
			v := BuildSnapshotView(tc.s, time.Now())
			if warned := len(v.Notices) == 1 && strings.Contains(v.Notices[0].Text, "中断"); warned != want {
				t.Errorf("%s, cannotAsk=%v: %+v", name, desktopCannotAsk, v.Notices)
			}
			if v.RestoreRestartsDesktop != (name == "hosting" && desktopCannotAsk) {
				t.Errorf("%s, cannotAsk=%v: restoring restarts: %v", name, desktopCannotAsk, v.RestoreRestartsDesktop)
			}
			tc.s.ExclusiveState = &store.ExclusiveState{UserKind: store.UserKindExclusive}
			if v = BuildSnapshotView(tc.s, time.Now()); v.RestartsDesktop != (want && name == "idle") || name == "idle" && len(v.Notices) != 0 {
				t.Errorf("exclusive %s, cannotAsk=%v: %v %+v", name, desktopCannotAsk, v.RestartsDesktop, v.Notices)
			}
		}
	}
}

func TestExclusiveCardOwnsTheAccountActions(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ConnectionState: "online", ExclusiveState: &store.ExclusiveState{
		UserKind: store.UserKindExclusive, ExclusiveCurrentID: "a",
		ExclusiveAccounts: []store.ExclusiveCard{{ID: "a", Email: "a@example.test", IsCurrent: true}, {ID: "b", Email: "b@example.test"}},
	}}
	s.Lifecycle.ProtocolVersion, s.Lifecycle.Intent = 2, "auto"
	v := BuildSnapshotView(s, time.Now())
	if len(v.PrimaryActions) != 0 || !v.ExclusiveSwitching {
		t.Fatal(v.PrimaryActions, v.ExclusiveSwitching)
	}
	s.Grant = GrantSnapshot{GrantID: "g", Mode: "share", Email: "a@example.test"}
	s.ActiveAccount = ActiveAccountRef{Source: "cloud", ID: "g"}
	if v = BuildSnapshotView(s, time.Now()); len(v.PrimaryActions) != 0 || v.ExclusiveSwitching || v.InstalledEmail != "a@example.test" {
		t.Fatal(v.PrimaryActions, v.ExclusiveSwitching, v.InstalledEmail)
	}
	s.ConnectionState = "revoked"
	if v = BuildSnapshotView(s, time.Now()); len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "login" {
		t.Fatal("login action removed", v.PrimaryActions)
	}
}

// A login, a stop and a switch to a personal login all wait for the user.
func TestExclusivePausedUntilSignIn(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ExclusiveState: &store.ExclusiveState{UserKind: store.UserKindExclusive}}
	s.Lifecycle.Intent = "stopped"
	if !BuildSnapshotView(s, time.Now()).ExclusivePaused {
		t.Fatal("stopped device not shown as paused")
	}
	s.Lifecycle.Intent = "auto"
	if BuildSnapshotView(s, time.Now()).ExclusivePaused {
		t.Fatal("hosting device shown as paused")
	}
	s.Lifecycle.ExclusiveHold = true
	if !BuildSnapshotView(s, time.Now()).ExclusivePaused {
		t.Fatal("personal switch not shown as paused")
	}
}

func TestWindowsOfflineWipeNewGrantKeepsRestartWarning(t *testing.T) {
	prev := desktopCannotAsk
	desktopCannotAsk = true
	defer func() { desktopCannotAsk = prev }()
	s := LocalSnapshot{
		Enrolled:        true,
		DesktopRunning:  true,
		ConnectionState: "disconnected",
		OfflineWiped:    true,
		Grant:           GrantSnapshot{GrantID: "old"},
		CloudGrants:     []store.DeviceGrantView{{ID: "new", Kind: "share", Status: "active", Email: "next@example.test"}},
		Lifecycle:       LifecycleSnapshot{ProtocolVersion: 2, Intent: "auto", HostMode: "embedded"},
	}
	v := BuildSnapshotView(s, time.Now())
	ids := noticeIDs(v.Notices)
	if !v.RestartsDesktop || !slices.Contains(ids, "new_grant") || !slices.Contains(ids, "desktop_restart") {
		t.Fatalf("expected both new_grant and desktop_restart notices, got restarts=%v ids=%v", v.RestartsDesktop, ids)
	}
}

func TestNoExpiryNoticeForARenewedAccount(t *testing.T) {
	now, _ := ParseISO8601("2026-12-20T02:00:00Z")
	s := LocalSnapshot{Enrolled: true, ConnectionState: "online", ActiveAccount: ActiveAccountRef{"cloud", "g"},
		Grant:          GrantSnapshot{GrantID: "g", AccountID: "a", Mode: "share", EndsAt: "2026-12-20T02:45:00Z"},
		ExclusiveState: &store.ExclusiveState{UserKind: store.UserKindExclusive, ExclusiveAccounts: []store.ExclusiveCard{{ID: "a", Renewed: true}}}}
	has := func() bool { return slices.Contains(noticeIDs(BuildSnapshotView(s, now).Notices), "grant_expiring") }
	if has() {
		t.Fatal("warned about an account that has a successor")
	}
	if s.ExclusiveAccounts[0].Renewed = false; !has() {
		t.Fatal("no warning")
	}
}

// "Not found" would ask somebody to install ChatGPT a second time.
func TestComponentsSayWhenDesktopIsUnknown(t *testing.T) {
	desktop := func(s LocalSnapshot) ComponentView {
		s.InventoryStatus = "probed"
		return components(s)[1]
	}
	if c := desktop(LocalSnapshot{DesktopUnknown: true}); c.State != "warn" || c.StateText != "探测失败" {
		t.Error(c)
	}
	if c := desktop(LocalSnapshot{}); c.State != "missing" || c.StateText != "未检测到" {
		t.Error(c)
	}
	if c := desktop(LocalSnapshot{DesktopUnknown: true, DesktopRunning: true}); c.State != "ok" || c.StateText != "运行中" {
		t.Error(c)
	}
}
