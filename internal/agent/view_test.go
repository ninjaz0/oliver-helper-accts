package agent

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestViewStatus(t *testing.T) {
	for _, tc := range []struct{ state, text, tone, tray string }{
		{"unenrolled", "未登录", "neutral", "gray"},
		{"disconnected", "未托管", "neutral", "gray"},
		{"connecting", "连接中", "neutral", "gray"},
		{"online", "连接中", "success", "blue"},
		{"reconnecting", "重连中", "warning", "yellow"},
		{"cert_expired", "凭证过期", "warning", "yellow"},
		{"revoked", "已失效", "danger", "red"},
		{"unknown", "未登录", "neutral", "gray"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			v := BuildSnapshotView(LocalSnapshot{Enrolled: tc.state != "unenrolled", ConnectionState: tc.state, LastError: "WS 4002 JWT"}, time.Time{})
			if v.StatusText != tc.text || v.StatusTone != tc.tone || v.TrayTone != tc.tray {
				t.Fatalf("unexpected status: %+v", v)
			}
			for _, bad := range []string{"WS", "4002", "4001", "JWT", "marker", "Gen", "mTLS", "return_uploaded"} {
				if strings.Contains(v.StatusText, bad) {
					t.Errorf("internal text %q", bad)
				}
			}
		})
	}
}

func TestViewReturnAndActions(t *testing.T) {
	sync := ActionButtonView{ID: "pull_now", Label: "同步"}
	ret := ActionButtonView{ID: "voluntary_return", Label: "归还", Prominent: true, Confirm: "归还当前账号并恢复原登录？"}
	retry := ActionButtonView{ID: "voluntary_return", Label: "重试归还", Prominent: true}
	for _, tc := range []struct {
		stage                           string
		returning, wiped, flight, retry bool
		text, tray                      string
	}{
		{"", false, false, false, false, "连接中", "green"},
		{"uploading", true, false, true, false, "归还中", "yellow"},
		{"wiping", true, false, true, false, "归还中", "yellow"},
		{"confirming", true, true, true, false, "归还中", "yellow"},
		{"failed", true, true, false, true, "待重试", "yellow"},
		{"failed", false, false, false, true, "待重试", "yellow"},
		{"", true, false, false, true, "待重试", "yellow"},
		{"done", false, true, false, false, "连接中", "blue"},
	} {
		s := LocalSnapshot{Enrolled: true, ConnectionState: "online", Grant: GrantSnapshot{GrantID: "g", Mode: "lease", Returning: tc.returning, ReturnWiped: tc.wiped}, ReturnStage: tc.stage}
		if tc.wiped {
			s.ActiveAccount = ActiveAccountRef{"personal", "p"}
		}
		v := BuildSnapshotView(s, time.Time{})
		want := []ActionButtonView{sync, ret}
		if tc.retry {
			want = []ActionButtonView{retry}
		} else if tc.wiped {
			want = want[:1]
		} else if tc.flight {
			want[0].Disabled = true
			want[1].Disabled = true
		}
		if v.IsReturnInFlight != tc.flight || v.NeedsReturnRetry != tc.retry || v.HasActiveLease == tc.wiped || v.HasActiveShare ||
			v.StatusText != tc.text || v.TrayTone != tc.tray || (v.StatusTone == "warning") != (tc.flight || tc.retry) ||
			!slices.Equal(v.PrimaryActions, want) {
			t.Errorf("%+v: got %+v", tc, v)
		}
	}
}

func TestViewPrimaryActions(t *testing.T) {
	for _, tc := range []struct {
		state, source, id string
		share             bool
		want              []ActionButtonView
	}{
		{"unenrolled", "", "", false, []ActionButtonView{{ID: "login", Label: "登录", Prominent: true}}},
		{"revoked", "cloud", "g", true, []ActionButtonView{{ID: "login", Label: "重新登录", Prominent: true}}},
		{"cert_expired", "", "", false, []ActionButtonView{{ID: "login", Label: "重新登录", Prominent: true}}},
		{"online", "cloud", "g", true, []ActionButtonView{{ID: "pull_now", Label: "刷新"},
			{ID: "restore_personal", Label: "退出托管"}}},
		{"online", "personal", "g", false, []ActionButtonView{{ID: "pull_now", Label: "同步"}}},
		{"online", "cloud", "", false, []ActionButtonView{{ID: "pull_now", Label: "同步"}}},
	} {
		s := LocalSnapshot{Enrolled: tc.state != "unenrolled", ConnectionState: tc.state, Grant: GrantSnapshot{GrantID: tc.id, Mode: "share"}, ActiveAccount: ActiveAccountRef{Source: tc.source}}
		v := BuildSnapshotView(s, time.Time{})
		s.CloudGrants = []store.DeviceGrantView{{ID: "g", Rental: true}, {ID: "other"}}
		if rental := BuildSnapshotView(s, time.Time{}).HasActiveRental; rental != tc.share || v.HasActiveRental {
			t.Errorf("%+v: rental %v", tc, rental)
		}
		if v.HasActiveShare != tc.share || v.HasActiveLease || !slices.Equal(v.PrimaryActions, tc.want) || (tc.state == "online" && v.TrayTone != "blue") {
			t.Errorf("%+v: got %+v", tc, v)
		}
	}
}

func TestViewNames(t *testing.T) {
	host, _ := os.Hostname()
	for _, tc := range []struct{ user, device, want string }{
		{"  oliver2  ", "Oliver-MBP", "oliver2"},
		{"", "Work-MBP", "Work-MBP"},
		{"  ", "  Studio-Mac  ", "Studio-Mac"},
		{"", "", firstStr(host, "本机")},
	} {
		if got := BuildSnapshotView(LocalSnapshot{Config: UIConfig{Username: tc.user, DeviceName: tc.device}}, time.Time{}).DeviceDisplayName; got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestViewSwap(t *testing.T) {
	for _, tc := range []struct {
		snapshot string
		want     SwapControlView
	}{
		{`{"enrolled":true}`, SwapControlView{State: "hidden"}},
		{`{"enrolled":true,"tenantAccessMode":"pool_managed","canRequestSwap":true}`, SwapControlView{"available", "申请换号"}},
		{`{"enrolled":true,"tenantAccessMode":"pool_managed","canRequestSwap":true,"pendingSwap":true}`, SwapControlView{"pending", "换号审批中"}},
		{`{"enrolled":true,"tenantAccessMode":"pool_managed"}`, SwapControlView{State: "hidden"}},
		{`{"enrolled":true,"tenantAccessMode":"single","canRequestSwap":true}`, SwapControlView{State: "hidden"}},
		{`{"tenantAccessMode":"pool_managed","canRequestSwap":true,"pendingSwap":true}`, SwapControlView{State: "hidden"}},
	} {
		var res SwapIPCResult
		if err := json.Unmarshal([]byte(`{"status":"pending","autoSwapped":false,"message":"已提交换号申请，等待管理员审批","snapshot":`+tc.snapshot+"}"), &res); err != nil {
			t.Fatal(err)
		}
		if got := BuildSnapshotView(res.Snapshot, time.Time{}).SwapControl; got != tc.want || res.Status != "pending" || res.AutoSwapped || res.Message != "已提交换号申请，等待管理员审批" {
			t.Errorf("%s: got %+v", tc.snapshot, got)
		}
	}
}

func TestV2SwitcherUsesOnlyOpenCloudGrants(t *testing.T) {
	now := time.Now()
	old := store.DeviceGrantView{ID: "old", Kind: "share", Status: "active", Email: "old@example.test"}
	replacement := store.DeviceGrantView{ID: "next", Kind: "share", Status: "active", Email: "new@example.test"}
	other := store.DeviceGrantView{ID: "other", Kind: "share", Status: "standby"}
	for _, tc := range []struct {
		name   string
		grants []store.DeviceGrantView
		want   []string
	}{
		{"recalled", []store.DeviceGrantView{}, []string{"personal:local"}},
		{"replaced", []store.DeviceGrantView{replacement, other}, []string{"cloud:next", "cloud:other", "personal:local"}},
		{"still assigned after cleanup", []store.DeviceGrantView{old}, []string{"cloud:old", "personal:local"}},
		{"closed entries", []store.DeviceGrantView{
			{ID: "old", Kind: "share", Status: "revoked"}, {ID: "expired", Kind: "share", Status: "expired"},
			{ID: "leaving", Kind: "lease", Status: "returning"}, other,
		}, []string{"cloud:other", "personal:local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := LocalSnapshot{Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}, Enrolled: true, ConnectionState: "disconnected",
				Grant: GrantSnapshot{GrantID: old.ID, Mode: old.Kind, Email: old.Email}, OfflineWiped: true,
				CloudGrants: tc.grants, PersonalAccounts: []PersonalSlotMeta{{ID: "local"}},
			}
			var ids []string
			for _, item := range BuildSnapshotView(s, now).SwitcherItems {
				ids = append(ids, item.ID)
				if item.IsActive {
					t.Fatal("unconfirmed account shown as active")
				}
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("switcher = %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestViewSwitcher(t *testing.T) {
	now, _ := ParseISO8601("2026-12-20T02:00:00Z")
	const end = "2026-12-20T07:00:00Z"
	s := LocalSnapshot{Enrolled: true, Config: UIConfig{Username: "oliver"}, ActiveAccount: ActiveAccountRef{"cloud", "grt_1"},
		Grant:            GrantSnapshot{GrantID: "grt_1", Mode: "lease", Email: "me@example.com", PlanType: "PLUS", EndsAt: end},
		CloudGrants:      []store.DeviceGrantView{{ID: "grt_1", Kind: "lease", Status: "active", Email: "me@example.com", Label: "Work", EndsAt: end}, {ID: "g2", Kind: "share", Status: "active", Label: "Other", PlanType: "team"}},
		PersonalAccounts: []PersonalSlotMeta{{ID: "p1", Email: "me@example.com", PlanType: "plus", ChatGPTAccountID: "123456789"}, {ID: "p2", Email: "me@example.com", ChatGPTAccountID: "abcdefghijk"}},
	}
	v := BuildSnapshotView(s, now)
	want := []AccountSwitcherItem{
		{"cloud:grt_1", "cloud", "grt_1", "me@example.com", "Work", "云端", "accent", "剩 5 小时", true, true},
		{"cloud:g2", "cloud", "g2", "Other", "Team", "云端", "accent", "长期有效", false, false},
		{"personal:p1", "personal", "p1", "me@example.com", "Plus · 12345678", "本机", "neutral", "", false, false},
		{"personal:p2", "personal", "p2", "me@example.com", "abcdefgh", "本机", "neutral", "", false, false},
	}
	if !slices.Equal(v.SwitcherItems, want) || v.DeviceDisplayName != "oliver" || v.SwapControl.State != "hidden" {
		t.Errorf("switcher: %+v", v)
	}
	for _, disk := range []bool{true, false} {
		snap := LocalSnapshot{PersonalAccounts: []PersonalSlotMeta{{ID: "p", Email: "me@example.com", PlanType: "plus", IsActiveOnDisk: disk}}}
		if !disk {
			snap.ActiveAccount = ActiveAccountRef{"personal", "p"}
		}
		items := BuildSnapshotView(snap, now).SwitcherItems
		if !slices.Equal(items, []AccountSwitcherItem{{"personal:p", "personal", "p", "me@example.com", "Plus", "本机", "neutral", "", true, false}}) {
			t.Errorf("unenrolled: %+v", items)
		}
	}
	items := BuildSnapshotView(LocalSnapshot{CloudGrants: []store.DeviceGrantView{{ID: "g", Kind: "share", Status: "active"}}, PersonalAccounts: []PersonalSlotMeta{{ID: "a"}, {ID: "b", ChatGPTAccountID: "123456789"}}}, now).SwitcherItems
	if len(items) != 3 || items[0].Title != "云端账号" || items[1].Title != "本机账号" || items[2].Title != "本机账号 (12345678)" {
		t.Errorf("fallback: %+v", items)
	}
}

func TestViewRemaining(t *testing.T) {
	now, ok := ParseISO8601("2026-12-20T02:00:00Z")
	if !ok {
		t.Fatal("invalid UTC")
	}
	for raw, want := range map[string]string{
		"":                              "",
		"bad":                           "",
		"2026-12-20T02:00:00Z":          "已过期",
		"2026-12-20T03:00:59.234+01:00": "不足 1 分钟",
		"2026-12-20T02:01:00Z":          "剩 1 分钟",
		"2026-12-20T03:00:00Z":          "剩 1 小时",
		"2026-12-22T01:59:59Z":          "剩 47 小时 59 分",
		"2026-12-22T02:00:00Z":          "剩 2 天",
	} {
		if got := FormatRemaining(raw, now); got != want {
			t.Errorf("%q: %q want %q", raw, got, want)
		}
	}
}

func TestViewUpdate(t *testing.T) {
	for b, want := range map[int64]string{
		-1:        "0 KB",
		0:         "0 KB",
		1:         "1 KB",
		2560:      "3 KB",
		389120:    "380 KB",
		1 << 20:   "1.0 MB",
		12687769:  "12.1 MB",
		201 << 19: "101 MB",
		1 << 30:   "1.0 GB",
	} {
		if got := FormatBytes(b); got != want {
			t.Errorf("%d: %q want %q", b, got, want)
		}
	}
}

func TestViewJSON(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ConnectionState: "online", LastError: "private diagnostic", Grant: GrantSnapshot{GrantID: "g", Mode: "lease", ChatGPTUserID: "private user ID"}}
	for _, snap := range []LocalSnapshot{{}, s} {
		raw, err := json.Marshal(BuildSnapshotView(snap, time.Time{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{`"lease"`, `"share"`, `"mode"`, `"kind"`, "private diagnostic", "private user ID", `"notice"`} {
			if strings.Contains(string(raw), bad) {
				t.Errorf("unexpected %q in %s", bad, raw)
			}
		}
		if !strings.Contains(string(raw), `"switcherItems":[`) || !strings.Contains(string(raw), `"primaryActions":[`) {
			t.Errorf("expected arrays in %s", raw)
		}
	}
}
