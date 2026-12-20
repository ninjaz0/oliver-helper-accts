package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Desktop (Wails) presentation fields. They are additive to SnapshotView so older
// shells keep decoding the snapshot unchanged; the copy rules mirror
// docs/desktop-ui-design.md §5.4, §5.5 and §6.

// GrantExpiryNotifyWindow is how long before a cloud account ends that the shell
// sends a system notification (when NotifyExpiry is enabled).
const GrantExpiryNotifyWindow = 30 * time.Minute

// grantExpiringWindow is when the in-app "expiring soon" notice appears.
const grantExpiringWindow = time.Hour

// ExpiryReminderText describes GrantExpiryNotifyWindow on the preference row.
const ExpiryReminderText = "到期前 30 分钟提醒"

// Notice priorities (lower is more important). 2 and 7 are shell-local
// (operation errors and transient confirmations) and never produced here.
const (
	NoticePriorityReturn   = 1
	NoticePriorityError    = 2
	NoticePriorityAuth     = 3
	NoticePriorityPaused   = 4
	NoticePriorityExpiring = 5
	NoticePriorityHint     = 6
	NoticePriorityInfo     = 7
)

// DesktopNotice is one entry of the system notice queue, sorted by Priority.
type DesktopNotice struct {
	ID          string             `json:"id"`
	Priority    int                `json:"priority"`
	Tone        string             `json:"tone"` // info | success | warn | danger
	Icon        string             `json:"icon,omitempty"`
	Text        string             `json:"text"`
	Action      string             `json:"action,omitempty"` // Core method run by the trailing button.
	ActionLabel string             `json:"actionLabel,omitempty"`
	Stepper     *ReturnStepperView `json:"stepper,omitempty"`
}

// ReturnStepperView drives the three-node return progress bar.
type ReturnStepperView struct {
	Title  string           `json:"title"`
	Failed bool             `json:"failed"`
	Done   bool             `json:"done"`
	Steps  []ReturnStepView `json:"steps"`
}

type ReturnStepView struct {
	Label string `json:"label"`
	State string `json:"state"` // pending | active | done | failed
}

// ComponentView is a row of the "已检测组件" card.
type ComponentView struct {
	ID        string `json:"id"` // codex_cli | desktop_app | embedded_cli
	Title     string `json:"title"`
	Version   string `json:"version,omitempty"`
	State     string `json:"state"` // ok | missing | warn
	StateText string `json:"stateText"`
}

// HomeItemView is a credential directory row.
type HomeItemView struct {
	Path          string `json:"path"`
	DisplayPath   string `json:"displayPath"`
	IsPrimary     bool   `json:"isPrimary"`
	Detail        string `json:"detail"`
	CanSetPrimary bool   `json:"canSetPrimary"`
	CanRemove     bool   `json:"canRemove"`
}

// SettingRowView is a generic enable/explain pair for a settings row.
type SettingRowView struct {
	Enabled bool   `json:"enabled"`
	Detail  string `json:"detail"`
	Warn    bool   `json:"warn,omitempty"`
}

// AccountCardView is the "通用 → 账户" card.
type AccountCardView struct {
	Title      string `json:"title"`
	Detail     string `json:"detail,omitempty"`
	CanLogout  bool   `json:"canLogout"`
	LogoutHint string `json:"logoutHint,omitempty"`
}

func (v *SnapshotView) buildDesktop(s LocalSnapshot, now time.Time) {
	v.PillTone = pillTone(v.StatusText)
	v.HeaderTitle, v.HeaderSubtitle = "Oliver ACCTS", ""
	if s.Enrolled {
		v.HeaderTitle, v.HeaderSubtitle = v.DeviceDisplayName, strings.TrimSpace(s.Config.TenantName)
	}
	v.Notices = v.desktopNotices(s, now)
	v.Components = components(s)
	home, _ := os.UserHomeDir()
	v.HomeItems = v.homeItems(s, home)
	v.Restore = v.restoreRow(s)
	v.AccountCard = v.accountCard(s)
	v.ExpiryReminder = ExpiryReminderText
}

// pillTone maps the status word to the StatusPill tone (design §5.4).
func pillTone(status string) string {
	switch status {
	case "在线":
		return "ok"
	case "连接中", "重连中", "归还中":
		return "busy"
	case "已暂停", "离线", "待重试", "已暂清":
		return "warn"
	case "凭证过期", "已失效":
		return "danger"
	default:
		return "idle"
	}
}

func (v *SnapshotView) desktopNotices(s LocalSnapshot, now time.Time) []DesktopNotice {
	out := []DesktopNotice{}
	if st := v.returnStepper(s); st != nil {
		tone := "info"
		if st.Failed {
			tone = "warn"
		}
		out = append(out, DesktopNotice{ID: "return", Priority: NoticePriorityReturn, Tone: tone, Text: st.Title, Stepper: st})
	}
	if s.Enrolled {
		switch s.ConnectionState {
		case "revoked":
			out = append(out, DesktopNotice{ID: "revoked", Priority: NoticePriorityAuth, Tone: "danger", Icon: "alert-circle", Text: "登录已失效，已恢复原登录。"})
		case "cert_expired":
			out = append(out, DesktopNotice{ID: "cert_expired", Priority: NoticePriorityAuth, Tone: "danger", Icon: "alert-circle", Text: "登录凭证已过期，本地登录未受影响。"})
		}
		switch {
		case s.PersonalSwitch:
			out = append(out, DesktopNotice{ID: "personal_switch", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: "检测到账号已切换，已暂停同步。"})
		case s.OfflineWiped:
			out = append(out, DesktopNotice{ID: "offline_wiped", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: "已断线，暂清托管登录，重连后自动恢复。"})
		case s.ConnectionState == "disconnected":
			out = append(out, DesktopNotice{ID: "offline", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: "已离线，网络恢复后会自动重连。"})
		}
		if n, ok := v.expiringNotice(s, now); ok {
			out = append(out, n)
		}
	}
	if s.DesktopHint && s.DesktopRunning {
		out = append(out, DesktopNotice{ID: "desktop_hint", Priority: NoticePriorityHint, Tone: "info", Icon: "info", Text: "ChatGPT 正在运行，未生效请重启。", Action: "dismiss_desktop_hint", ActionLabel: "知道了"})
	}
	slices.SortStableFunc(out, func(a, b DesktopNotice) int { return a.Priority - b.Priority })
	return out
}

func (v *SnapshotView) expiringNotice(s LocalSnapshot, now time.Time) (DesktopNotice, bool) {
	g := s.Grant
	if s.ActiveAccount.Source != "cloud" || g.GrantID == "" || v.IsReturnInFlight || v.NeedsReturnRetry {
		return DesktopNotice{}, false
	}
	end, ok := ParseISO8601(g.EndsAt)
	if !ok {
		return DesktopNotice{}, false
	}
	rem := end.Sub(now)
	if rem <= 0 || rem > grantExpiringWindow {
		return DesktopNotice{}, false
	}
	n := DesktopNotice{ID: "grant_expiring", Priority: NoticePriorityExpiring, Tone: "warn", Icon: "hourglass",
		Text: "当前账号即将到期，" + FormatRemaining(g.EndsAt, now) + "。"}
	if v.SwapControl.State == "available" {
		n.Action, n.ActionLabel = "request_swap", v.SwapControl.Label
	}
	return n, true
}

// returnStepper maps returnStage onto the three nodes 上传 / 清理 / 完成 (design §5.6).
func (v *SnapshotView) returnStepper(s LocalSnapshot) *ReturnStepperView {
	states := [3]string{"pending", "pending", "pending"}
	st := &ReturnStepperView{Title: "正在归还账号"}
	switch {
	case v.NeedsReturnRetry:
		st.Title, st.Failed = "归还未完成，可重试", true
		failed := 0
		switch {
		case s.Grant.ReturnWiped:
			failed = 2
		case s.Grant.Returning:
			failed = 1
		}
		for i := range failed {
			states[i] = "done"
		}
		states[failed] = "failed"
	case s.ReturnStage == "uploading":
		states[0] = "active"
	case s.ReturnStage == "wiping" || s.ReturnStage == "confirming":
		states = [3]string{"done", "active", "pending"}
	case s.ReturnStage == "done":
		st.Title, st.Done = "已完成归还", true
		states = [3]string{"done", "done", "done"}
	default:
		return nil
	}
	for i, label := range [3]string{"上传", "清理", "完成"} {
		st.Steps = append(st.Steps, ReturnStepView{Label: label, State: states[i]})
	}
	return st
}

func components(s LocalSnapshot) []ComponentView {
	a := s.AppInfo
	cli := ComponentView{ID: "codex_cli", Title: "Codex CLI", Version: a.CodexCLIVersion, State: "ok", StateText: "已安装"}
	if a.CodexCLIVersion == "" {
		cli.State, cli.StateText = "missing", "未安装"
	}
	desk := ComponentView{ID: "desktop_app", Title: "ChatGPT 桌面端", Version: a.DesktopAppVersion, State: "ok", StateText: "已安装"}
	switch {
	case a.DesktopAppName == "" && a.DesktopAppVersion == "":
		desk.State, desk.StateText = "missing", "未安装"
	case s.DesktopRunning || a.DesktopAppRunning:
		desk.StateText = "运行中"
	}
	emb := ComponentView{ID: "embedded_cli", Title: "内置 CLI", Version: a.DesktopEmbeddedCLIVersion, State: "ok", StateText: "已安装"}
	if a.DesktopEmbeddedCLIVersion == "" {
		emb.State, emb.StateText = "missing", "未安装"
	}
	return []ComponentView{cli, desk, emb}
}

func (v *SnapshotView) homeItems(s LocalSnapshot, userHome string) []HomeItemView {
	out := make([]HomeItemView, 0, len(s.Homes))
	lease := v.HasActiveLease || v.NeedsReturnRetry || v.IsReturnInFlight
	for _, h := range s.Homes {
		detail := "未托管"
		if h.MarkerPhase != "" {
			detail = "已托管"
		}
		if h.HasBackup {
			detail += " · 含本机备份"
		}
		out = append(out, HomeItemView{
			Path: h.Path, DisplayPath: AbbreviateHome(h.Path, userHome), IsPrimary: h.IsPrimary, Detail: detail,
			CanSetPrimary: !h.IsPrimary && !lease,
			CanRemove:     len(s.Homes) > 1 && !(h.IsPrimary && lease),
		})
	}
	return out
}

// AbbreviateHome renders paths under the user's home directory as ~/….
func AbbreviateHome(path, home string) string {
	home = strings.TrimRight(home, `/\`)
	if home == "" || path == "" {
		return path
	}
	if path == home {
		return "~"
	}
	for _, sep := range []string{"/", `\`} {
		if strings.HasPrefix(path, home+sep) {
			return "~" + string(filepath.Separator) + path[len(home)+1:]
		}
	}
	return path
}

func (v *SnapshotView) restoreRow(s LocalSnapshot) SettingRowView {
	managed := s.ActiveAccount.Source == "cloud" || s.Grant.GrantID != "" ||
		slices.ContainsFunc(s.Homes, func(h HomeStatus) bool { return h.MarkerPhase != "" })
	switch {
	case !managed:
		return SettingRowView{Detail: "当前未托管，无需恢复。"}
	case v.HasActiveLease || v.NeedsReturnRetry || v.IsReturnInFlight:
		return SettingRowView{Detail: "请先归还当前账号", Warn: true}
	default:
		return SettingRowView{Enabled: true, Detail: "退出当前托管并恢复本机备份。"}
	}
}

func (v *SnapshotView) accountCard(s LocalSnapshot) AccountCardView {
	if !s.Enrolled {
		return AccountCardView{Title: "未登录"}
	}
	c := AccountCardView{Title: v.DeviceDisplayName, Detail: strings.TrimSpace(s.Config.TenantName), CanLogout: true}
	if v.HasActiveLease || v.NeedsReturnRetry || v.IsReturnInFlight {
		c.CanLogout, c.LogoutHint = false, "请先归还当前账号"
	}
	return c
}

// LoginErrorText turns a login failure into the copy shown under the password field.
func LoginErrorText(msg string) string {
	msg = strings.TrimSpace(msg)
	switch {
	case msg == "":
		return "登录失败，请稍后重试。"
	case strings.Contains(msg, "账号或密码错误"), strings.Contains(msg, "(401)"), strings.Contains(msg, "(403)"):
		return "账号或密码错误，如忘记请联系管理员。"
	case strings.Contains(msg, "请输入账号和密码"):
		return "请输入账号和密码"
	case strings.Contains(msg, "context deadline exceeded"), strings.Contains(msg, "Client.Timeout"):
		return "连接服务器超时，请检查网络后重试。"
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "no such host"), strings.Contains(msg, "network is unreachable"):
		return "无法连接服务器，请检查网络后重试。"
	}
	return msg
}
