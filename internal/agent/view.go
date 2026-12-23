package agent

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const SnapshotSchemaVersion = 2

// SnapshotView contains display copy and controls derived from the public snapshot.
type SnapshotView struct {
	*store.ExclusiveState
	// ServerTime is the server clock when the snapshot was built; the UI
	// advances it with a monotonic clock to time expiry and quota resets.
	ServerTime        string                `json:"serverTime,omitempty"`
	InstalledEmail    string                `json:"installedEmail,omitempty"`
	Lifecycle         LifecycleView         `json:"lifecycle"`
	StatusText        string                `json:"statusText"`
	StatusTone        string                `json:"statusTone"`
	TrayTone          string                `json:"trayTone"`
	DeviceDisplayName string                `json:"deviceDisplayName"`
	SwitcherItems     []AccountSwitcherItem `json:"switcherItems"`
	SwapControl       SwapControlView       `json:"swapControl"`
	IsReturnInFlight  bool                  `json:"isReturnInFlight"`
	NeedsReturnRetry  bool                  `json:"needsReturnRetry"`
	HasActiveLease    bool                  `json:"hasActiveLease"`
	HasActiveShare    bool                  `json:"hasActiveShare"`
	HasActiveRental   bool                  `json:"hasActiveRental,omitempty"`
	Notice            *ViewNotice           `json:"notice,omitempty"`
	PrimaryActions    []ActionButtonView    `json:"primaryActions"`

	// Desktop shell fields (view_desktop.go).
	PillTone       string          `json:"pillTone"`
	HeaderTitle    string          `json:"headerTitle"`
	HeaderSubtitle string          `json:"headerSubtitle,omitempty"`
	Notices        []DesktopNotice `json:"notices"`
	Budgets        []BudgetView    `json:"budgets,omitempty"`
	Components     []ComponentView `json:"components"`
	HomeItems      []HomeItemView  `json:"homeItems"`
	Restore        SettingRowView  `json:"restore"`
	AccountCard    AccountCardView `json:"accountCard"`
	ExpiryReminder string          `json:"expiryReminder"`

	// The cloud rows are the start controls when a choice is required.
	ChooseHostingAccount bool `json:"chooseHostingAccount,omitempty"`
	// This device ignores the selected card until the user starts hosting
	// here, so a switch changes only the other devices.
	ExclusivePaused bool `json:"exclusivePaused,omitempty"`
	// The selected card is on its way to this computer.
	ExclusiveSwitching bool `json:"exclusiveSwitching,omitempty"`
	// Taking over the login will cut off tasks running in ChatGPT.
	RestartsDesktop bool `json:"restartsDesktop,omitempty"`
	// So will putting the original login back, which a change of the
	// credential directories does as well before it goes on hosting.
	RestoreRestartsDesktop bool `json:"restoreRestartsDesktop,omitempty"`
}

type AccountSwitcherItem struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	TargetID  string `json:"targetId"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle,omitempty"`
	Tag       string `json:"tag"`
	TagTone   string `json:"tagTone"`
	Remaining string `json:"remaining,omitempty"`
	IsActive  bool   `json:"isActive"`
	IsLease   bool   `json:"isLease"` // For return confirmation only. Display Tag for both cloud modes.
}

type SwapControlView struct {
	State string `json:"state"`
	Label string `json:"label"`
}

type ViewNotice struct {
	Kind        string `json:"kind"`
	Tone        string `json:"tone"`
	Text        string `json:"text"`
	Dismissible bool   `json:"dismissible"`
}

type ActionButtonView struct {
	ID        string         `json:"id"`
	Params    *ConnectParams `json:"params,omitempty"`
	Label     string         `json:"label"`
	Prominent bool           `json:"prominent"`
	Disabled  bool           `json:"disabled"`
	Confirm   string         `json:"confirm"` // Empty if the action runs immediately.
}

func BuildSnapshotView(s LocalSnapshot, now time.Time) SnapshotView {
	g := s.Grant
	v := SnapshotView{
		IsReturnInFlight:  IsReturnInFlight(s),
		NeedsReturnRetry:  NeedsReturnRetry(s),
		HasActiveLease:    g.Mode == "lease" && g.GrantID != "" && !g.ReturnWiped,
		HasActiveShare:    s.ActiveAccount.Source == "cloud" && g.Mode == "share" && g.GrantID != "",
		DeviceDisplayName: deviceDisplayName(s.Config),
		SwitcherItems:     switcherItems(s, now),
		SwapControl:       swapControl(s),
	}
	v.HasActiveRental = v.HasActiveShare && slices.ContainsFunc(s.CloudGrants, func(c store.DeviceGrantView) bool { return c.Rental && c.ID == g.GrantID })
	v.StatusText = v.statusText(s)
	v.StatusTone, v.TrayTone = v.tones(s)
	v.Notice = v.contextualNotice(s)
	v.PrimaryActions = v.primaryActions(s)
	v.buildDesktop(s, now)
	return v
}

func IsReturnInFlight(s LocalSnapshot) bool {
	return s.ReturnStage == "uploading" || s.ReturnStage == "wiping" || s.ReturnStage == "confirming"
}

func NeedsReturnRetry(s LocalSnapshot) bool {
	return !IsReturnInFlight(s) && (s.ReturnStage == "failed" || (s.Grant.Mode == "lease" && s.Grant.Returning))
}

func (v *SnapshotView) statusText(s LocalSnapshot) string {
	if len(s.Lifecycle.Conflicts) > 0 {
		return "已暂停"
	}
	switch s.Lifecycle.DesktopPhase {
	case "waiting_cleanup":
		return "待清理"
	case "waiting_install", "waiting_personal":
		return "待退出"
	case "open_failed":
		return "待打开"
	case "cleanup":
		return "清理中"
	case "reopening":
		return "重开中"
	case "install", "personal":
		return "切换中"
	}
	switch {
	case !s.Enrolled:
		return "未登录"
	case v.IsReturnInFlight:
		return "归还中"
	case v.NeedsReturnRetry:
		return "待重试"
	case s.PersonalSwitch || len(s.Lifecycle.Conflicts) > 0:
		return "已暂停"
	case s.Lifecycle.WaitingForAccount && s.ConnectionState == "disconnected":
		return "等待账号"
	case s.budgetStopReason() != "":
		return "已暂停"
	case s.OfflineWiped && s.ConnectionState != "online":
		return "已暂清"
	}
	switch s.ConnectionState {
	case "online":
		if s.Lifecycle.ProtocolVersion == 2 {
			if s.ActiveAccount.Source == "cloud" && !s.OfflineWiped {
				return "托管中"
			}
			return "连接中"
		}
		return "在线"
	case "connecting":
		return "连接中"
	case "reconnecting":
		return "重连中"
	case "cert_expired":
		return "凭证过期"
	case "revoked", "login_required":
		return "已失效"
	case "disconnected":
		// v2 reconnects as "reconnecting"; "disconnected" means no stream is
		// running at all (not started, stopped, or ended), which never retries.
		if s.Lifecycle.ProtocolVersion == 2 {
			return "未托管"
		}
		return "离线"
	default:
		return "未登录"
	}
}

func (v *SnapshotView) tones(s LocalSnapshot) (status, tray string) {
	switch {
	case !s.Enrolled:
		return "neutral", "gray"
	case v.IsReturnInFlight || v.NeedsReturnRetry || s.PersonalSwitch || len(s.Lifecycle.Conflicts) > 0 || s.OfflineWiped || s.ConnectionState == "cert_expired" || s.ConnectionState == "reconnecting":
		return "warning", "yellow"
	case s.ConnectionState == "revoked" || s.ConnectionState == "login_required":
		return "danger", "red"
	case s.ConnectionState == "online":
		if v.HasActiveLease {
			return "success", "green"
		}
		return "success", "blue"
	default:
		return "neutral", "gray"
	}
}

func deviceDisplayName(c UIConfig) string {
	if name := firstStr(c.Username, c.DeviceName); name != "" {
		return name
	}
	host, _ := os.Hostname()
	return firstStr(host, "本机")
}

func swapControl(s LocalSnapshot) SwapControlView {
	if s.Enrolled && s.TenantAccessMode == "pool_managed" {
		for _, b := range s.Budgets {
			if b.Managed && b.Status == "waiting" {
				return SwapControlView{State: "hidden"}
			}
		}
		if s.PendingSwap {
			return SwapControlView{"pending", "换号审批中"}
		}
		if s.CanRequestSwap {
			return SwapControlView{"available", "申请换号"}
		}
	}
	return SwapControlView{State: "hidden"}
}

func offlineWipedText(s LocalSnapshot) string {
	if s.Lifecycle.WaitingForAccount {
		return "同池有可用账号后将重新核对额度并继续托管。"
	}
	switch s.budgetStopReason() {
	case "budget_unavailable":
		return "用量或额度未通过核验，托管已暂停。请联系管理员核对采集状态。已打开的 ChatGPT 会话可能仍可使用。"
	case "budget_check":
		return "服务端已根据额度检查结果暂停托管。请联系管理员核对原因。已打开的 ChatGPT 会话可能仍可使用。"
	case "budget_exhausted":
		return "个人额度已用尽，托管已暂停。额度恢复后请重新开启托管。"
	}
	if s.Lifecycle.ProtocolVersion == 2 && s.ConnectionState == "disconnected" {
		return "已暂时移除托管登录。重新开启托管时会核对授权。"
	}
	if s.Lifecycle.ProtocolVersion == 2 {
		return "已暂时移除托管登录，联网后自动核验。"
	}
	return "已断线，暂清托管登录，重连后自动恢复。"
}

func (v *SnapshotView) contextualNotice(s LocalSnapshot) *ViewNotice {
	if len(s.Lifecycle.Conflicts) > 0 || s.Lifecycle.DesktopPhase != "" {
		return nil
	}
	switch {
	case v.NeedsReturnRetry:
		return &ViewNotice{"return_retry", "warning", "归还中断，请点击重试完成归还。", false}
	case s.ConnectionState == "login_required":
		return &ViewNotice{"login_required", "danger", errStateUnauthorized.Error(), false}
	case s.ConnectionState == "cert_expired":
		return &ViewNotice{"cert_expired", "warning", "登录凭证已过期，本地登录未受影响。", false}
	case s.ConnectionState == "revoked":
		return &ViewNotice{"revoked", "danger", "登录已失效，已恢复原登录。", false}
	case s.PersonalSwitch:
		return &ViewNotice{"personal_switch", "warning", "检测到账号已切换，已暂停同步。", false}
	case s.OfflineWiped:
		return &ViewNotice{"offline_wiped", "warning", offlineWipedText(s), false}
	case s.DesktopHint && s.DesktopRunning && s.Lifecycle.ProtocolVersion != 2:
		return &ViewNotice{"desktop_hint", "accent", "ChatGPT 正在运行，未生效请重启。", true}
	default:
		return nil
	}
}

// IDs match Core methods. The shell additionally gates actions on readiness and local busy state.
func (v *SnapshotView) primaryActions(s LocalSnapshot) []ActionButtonView {
	switch {
	case len(s.Lifecycle.Conflicts) > 0 || s.Lifecycle.DesktopPhase != "":
		// The conflict card has the recovery actions. The Core would reject
		// the normal account operations until the files have been rechecked.
		return []ActionButtonView{}
	case v.NeedsReturnRetry:
		return []ActionButtonView{{ID: "voluntary_return", Label: "重试归还", Prominent: true}}
	case !s.Enrolled || s.ConnectionState == "login_required" || s.ConnectionState == "revoked" || s.ConnectionState == "cert_expired":
		label := "登录"
		if s.Enrolled {
			label = "重新登录"
		}
		return []ActionButtonView{{ID: "login", Label: label, Prominent: true}}
	case v.HasActiveLease:
		return []ActionButtonView{
			{ID: "pull_now", Label: "同步", Disabled: v.IsReturnInFlight},
			{ID: "voluntary_return", Label: "归还", Prominent: true, Disabled: v.IsReturnInFlight, Confirm: "归还当前账号并恢复原登录？"},
		}
	case v.HasActiveShare:
		return []ActionButtonView{{ID: "pull_now", Label: "刷新"}, {ID: "restore_personal", Label: "退出托管"}}
	default:
		return []ActionButtonView{{ID: "pull_now", Label: "同步"}}
	}
}

func planTitle(plan string) string {
	start := true
	return strings.Map(func(r rune) rune {
		first := start
		start = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		if first {
			return unicode.ToTitle(r)
		}
		return unicode.ToLower(r)
	}, plan)
}

func selectableGrant(g store.DeviceGrantView) bool {
	return g.ID != "" && (g.Kind == store.GrantShare && (g.Status == store.GrantStatusActive || g.Status == store.GrantStatusStandby) ||
		g.Kind == store.GrantLease && g.Status == store.GrantStatusActive)
}

func switcherItems(s LocalSnapshot, now time.Time) []AccountSwitcherItem {
	items := make([]AccountSwitcherItem, 0, len(s.CloudGrants)+len(s.PersonalAccounts))
	addCloud := func(g store.DeviceGrantView) {
		title, sub := g.Email, planTitle(g.PlanType)
		if title == "" {
			title = g.Label
		}
		if title == "" {
			title = "云端账号"
		}
		if g.Label != "" && g.Email != "" && g.Label != g.Email {
			sub = g.Label
		}
		remaining := FormatRemaining(g.EndsAt, now)
		if g.EndsAt == "" && selectableGrant(g) {
			remaining = "长期有效"
		}
		items = append(items, AccountSwitcherItem{
			ID: "cloud:" + g.ID, Source: "cloud", TargetID: g.ID, Title: title, Subtitle: sub,
			Tag: "云端", TagTone: "accent", Remaining: remaining,
			IsActive: s.ActiveAccount.Source == "cloud" && s.ActiveAccount.ID == g.ID,
			IsLease:  g.Kind == "lease",
		})
	}
	// v2 keeps the previous grant on disk for cleanup, recovery and returns.
	// Only the device's open assignments belong in the switcher. Older
	// snapshots can still deliver the live account before the first list.
	g := s.Grant
	if s.Lifecycle.ProtocolVersion != 2 && !s.OfflineWiped && !g.Returning && !g.ReturnWiped &&
		g.GrantID != "" && s.ActiveAccount.Source == "cloud" && s.ActiveAccount.ID == g.GrantID &&
		!slices.ContainsFunc(s.CloudGrants, func(c store.DeviceGrantView) bool { return c.ID == g.GrantID }) {
		addCloud(store.DeviceGrantView{ID: g.GrantID, Email: g.Email, PlanType: g.PlanType, Kind: g.Mode, EndsAt: g.EndsAt})
	}
	for _, g := range s.CloudGrants {
		if selectableGrant(g) || (s.Lifecycle.ProtocolVersion != 2 && g.Status == "" && g.ID != "") {
			addCloud(g)
		}
	}
	counts := make(map[string]int)
	for _, p := range s.PersonalAccounts {
		if p.Email != "" {
			counts[p.Email]++
		}
	}
	for _, p := range s.PersonalAccounts {
		title, sub := p.Email, planTitle(p.PlanType)
		id := []rune(p.ChatGPTAccountID)
		prefix := string(id[:min(8, len(id))])
		if title == "" {
			title = "本机账号"
			if prefix != "" {
				title += " (" + prefix + ")"
			}
		} else if counts[p.Email] > 1 && prefix != "" {
			if sub != "" {
				sub += " · "
			}
			sub += prefix
		}
		items = append(items, AccountSwitcherItem{
			ID: "personal:" + p.ID, Source: "personal", TargetID: p.ID, Title: title, Subtitle: sub,
			Tag: "本机", TagTone: "neutral",
			IsActive: p.IsActiveOnDisk || (s.ActiveAccount.Source == "personal" && s.ActiveAccount.ID == p.ID),
		})
	}
	return items
}

func ParseISO8601(raw string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	return t, err == nil
}

func FormatRemaining(iso string, now time.Time) string {
	target, ok := ParseISO8601(iso)
	if !ok {
		return ""
	}
	sec := int64(target.Sub(now) / time.Second)
	minutes, hours := sec/60, sec/3600
	switch {
	case sec <= 0:
		return "已过期"
	case sec < 60:
		return "不足 1 分钟"
	case minutes < 60:
		return fmt.Sprintf("剩 %d 分钟", minutes)
	case hours >= 48:
		return fmt.Sprintf("剩 %d 天", hours/24)
	case minutes%60 != 0:
		return fmt.Sprintf("剩 %d 小时 %d 分", hours, minutes%60)
	default:
		return fmt.Sprintf("剩 %d 小时", hours)
	}
}

func FormatBytes(b int64) string {
	kb := float64(b) / 1024
	mb := kb / 1024
	switch {
	case b <= 0:
		return "0 KB"
	case kb < 1024:
		return fmt.Sprintf("%d KB", max(1, int(math.Round(kb))))
	case mb < 100:
		return fmt.Sprintf("%.1f MB", mb)
	case mb < 1024:
		return fmt.Sprintf("%.0f MB", math.Round(mb))
	default:
		return fmt.Sprintf("%.1f GB", mb/1024)
	}
}

func UpdateSizeLabel(res UpdateCheckResult) string {
	if res.IsIncremental {
		return "增量 " + FormatBytes(res.DownloadBytes)
	}
	return "全量 " + FormatBytes(res.DownloadBytes)
}

func UpdateStageText(p UpdateProgress) string {
	switch p.Stage {
	case "checking":
		return "正在检查更新…"
	case "downloading":
		if p.Detail == "" {
			return "下载更新文件…"
		}
	case "verifying":
		return "校验完整性…"
	case "installing":
		return "正在准备重启…"
	case "relaunching":
		return "正在重启更新…"
	case "failed":
		if p.Detail == "" {
			return "更新失败"
		}
	}
	return p.Detail
}
