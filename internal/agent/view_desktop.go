package agent

import (
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Desktop (Wails) presentation fields. The copy rules mirror
// docs/desktop-ui-design.md §5.4, §5.5 and §6.

// GrantExpiryNotifyWindow is how long before a cloud grant ends that the shell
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

func (v *SnapshotView) startActions(accessMode string) []ActionButtonView {
	action := ActionButtonView{ID: "connect", Label: "开启托管", Prominent: true}
	if v.HasActiveLease {
		return []ActionButtonView{action, {ID: "voluntary_return", Label: "归还", Confirm: "归还当前账号并恢复原登录？"}}
	}
	if accessMode == store.AccessPoolFree {
		// Bind the click to the grant shown in this window. On Mac a new
		// helper may handle the click without the idle window's list.
		for _, item := range v.SwitcherItems {
			if item.Source != "cloud" {
				continue
			}
			if action.Params != nil {
				v.ChooseHostingAccount = true
				return []ActionButtonView{}
			}
			action.Params = &ConnectParams{GrantID: item.TargetID}
		}
	}
	return []ActionButtonView{action}
}

func (v *SnapshotView) buildDesktop(s LocalSnapshot, now time.Time) {
	if s.Enrolled && s.ExclusiveState != nil {
		v.ExclusiveState = s.ExclusiveState
		if s.ActiveAccount.Source == "cloud" && s.ActiveAccount.ID == s.Grant.GrantID && !s.OfflineWiped && !s.Grant.ReturnWiped {
			v.InstalledEmail = s.Grant.Email
		}
		v.ExclusivePaused = v.InstalledEmail == "" && (s.Lifecycle.ExclusiveHold || s.Lifecycle.Intent == "stopped")
		if !v.ExclusivePaused && (s.ConnectionState == "online" || s.ConnectionState == "connecting") {
			for _, a := range s.ExclusiveAccounts {
				v.ExclusiveSwitching = v.ExclusiveSwitching || v.Pause == nil && a.IsCurrent && a.Email != v.InstalledEmail
			}
		}
	}
	v.PillTone = pillTone(v.StatusText)
	v.HeaderTitle, v.HeaderSubtitle = "Oliver ACCTS", ""
	if s.Enrolled {
		v.HeaderTitle, v.HeaderSubtitle = v.DeviceDisplayName, strings.TrimSpace(s.Config.TenantName)
		v.Address = s.Address
	}
	v.Lifecycle = lifecycleView(s)
	v.Budgets = budgetViews(s)
	// Only an explicit account action can allocate. Opening the UI or
	// registering the login item cannot stand in for this choice.
	if s.Lifecycle.ProtocolVersion == 2 && s.Enrolled && s.ConnectionState == "disconnected" && v.Lifecycle.CanEnableHosting && !v.IsReturnInFlight && !v.NeedsReturnRetry && s.ActiveAccount.Source != "cloud" {
		v.PrimaryActions = v.startActions(s.TenantAccessMode)
	}
	if s.Lifecycle.WaitingForAccount && s.Enrolled && s.ConnectionState == "disconnected" {
		v.PrimaryActions = []ActionButtonView{{ID: "stop_hosting", Label: "停止等待"}}
		v.SwapControl = SwapControlView{State: "hidden"}
	} else if s.Lifecycle.ProtocolVersion == 2 && s.ConnectionState == "disconnected" && s.OfflineWiped && v.Lifecycle.CanEnableHosting && s.Lifecycle.Intent != "stopped" {
		for _, g := range s.CloudGrants {
			if g.ID != "" && g.ID != s.Grant.GrantID && g.Status == "active" {
				v.Notices = []DesktopNotice{{ID: "new_grant", Priority: NoticePriorityPaused, Tone: "info", Icon: "info", Text: "已有新授权。点击「开启托管」重新核验。"}}
				break
			}
		}
	}
	if v.Shop && s.ExclusiveState == nil && len(s.CloudGrants) == 0 {
		// Nothing to host before the first purchase, and nothing was stopped.
		v.PrimaryActions = slices.DeleteFunc(v.PrimaryActions, func(a ActionButtonView) bool { return a.ID == "connect" })
		if v.Lifecycle.State == "stopped" {
			v.Lifecycle.StatusLine = ""
		}
	}
	v.RestartsDesktop = desktopCannotAsk && s.Enrolled && s.DesktopRunning && v.Lifecycle.CanEnableHosting && s.ActiveAccount.Source != "cloud"
	v.RestoreRestartsDesktop = desktopCannotAsk && s.Enrolled && s.DesktopRunning && s.ActiveAccount.Source == "cloud"
	if v.Notices == nil {
		v.Notices = v.desktopNotices(s, now)
	} else if v.RestartsDesktop && v.ExclusiveState == nil {
		v.Notices = append(v.Notices, DesktopNotice{ID: "desktop_restart", Priority: NoticePriorityHint, Tone: "info", Icon: "info", Text: "ChatGPT 正在运行，切换账号时会自动重启，运行中的任务会中断。"})
	}
	if v.Pause != nil {
		// Nothing here can bring the account back before the address is good.
		v.PrimaryActions = slices.DeleteFunc(v.PrimaryActions, func(a ActionButtonView) bool { return a.ID == "connect" || a.ID == "pull_now" })
	}
	if v.ExclusiveState != nil {
		// The account card has its own sign-in and sign-out buttons.
		v.PrimaryActions = slices.DeleteFunc(v.PrimaryActions, func(a ActionButtonView) bool {
			return a.ID == "connect" || a.ID == "pull_now" || a.ID == "restore_personal"
		})
		for i := range v.Notices {
			v.Notices[i].Text = strings.ReplaceAll(v.Notices[i].Text, "点击「开启托管」重新核验", "点击「一键上号」重新核验")
			v.Notices[i].Text = strings.ReplaceAll(v.Notices[i].Text, "重新开启托管时会核对授权", "重新上号时会核对授权")
		}
	}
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
	case "连接成功":
		return "ok"
	case "连接中", "重连中", "归还中", "清理中", "重开中", "切换中":
		return "busy"
	case "已暂停", "待重试", "已暂清", "待清理", "待退出", "待打开", "等待账号":
		return "warn"
	case "凭证过期", "已失效":
		return "danger"
	default:
		return "idle"
	}
}

func transitionNotice(s LocalSnapshot) DesktopNotice {
	n := DesktopNotice{ID: "desktop_transition", Priority: NoticePriorityReturn, Tone: "info", Icon: "info", Text: "正在切换账号…"}
	switch s.Lifecycle.DesktopPhase {
	case "install", "personal":
		if s.DesktopRunning {
			n.Text = "正在切换账号，ChatGPT 将自动重新打开。"
		}
	case "cleanup":
		n.Text = "正在恢复原登录…"
	case "reopening":
		n.Text = "正在重新打开 ChatGPT…"
	case "waiting_cleanup":
		n.Text = "ChatGPT 未退出，本机待清理。"
		if s.Lifecycle.HostMode == "none" {
			n.Text = "上次清理未完成，请重新检查。"
		}
		if p := s.Lifecycle.PendingReturn; p != nil && p.ReceiptStatus == "returned" {
			n.Text = "云端已停用，本机待清理。"
		}
		n.ActionLabel = "重试清理"
	case "waiting_install", "waiting_personal":
		n.Text = "ChatGPT 未退出，登录未改动。"
		n.ActionLabel = "重试"
	case "open_failed":
		n.Text = "未能重新打开 ChatGPT。"
		n.ActionLabel = "打开 ChatGPT"
	}
	if n.ActionLabel != "" {
		n.Tone = "warn"
		n.Icon = "alert-triangle"
		n.Action = "retry_desktop"
	}
	if s.returnsAfterPause() {
		// Nobody clicked anything: say why this comes up now.
		n.ActionLabel, n.Text = "恢复", "IP 已合格。ChatGPT 未退出，请先处理它的提示。"
		if desktopCannotAsk {
			n.Text = "IP 已合格。恢复会重启 ChatGPT，运行中的任务会中断。"
		}
		return n
	}
	if desktopCannotAsk && strings.HasPrefix(s.Lifecycle.DesktopPhase, "waiting_") {
		// Closing its window would only hide it.
		n.Text = strings.TrimPrefix(n.Text, "ChatGPT 未退出，") + "重试会重启 ChatGPT 并中断任务，也可自行按 Ctrl+Q 退出。"
	} else if strings.HasPrefix(n.Text, "ChatGPT 未退出") {
		// It asks about unsent work, for example, and does not quit before that.
		n.Text += "它可能弹出了提示，请先处理。"
	}
	return n
}

func (v *SnapshotView) desktopNotices(s LocalSnapshot, now time.Time) []DesktopNotice {
	out := []DesktopNotice{}
	l := v.Lifecycle
	add := func(id, tone, text string) {
		out = append(out, DesktopNotice{ID: id, Priority: NoticePriorityReturn, Tone: tone, Icon: "alert-circle", Text: text})
	}
	if l.ReadOnly {
		add("lifecycle_readonly", "danger", l.ReadOnlyText)
	}
	if len(l.Conflicts) > 0 {
		add("lifecycle_conflict", "danger", l.Conflicts[0].Text)
		if !l.ReadOnly && s.Lifecycle.ProtocolVersion == 2 {
			return out
		}
	}
	if l.DesktopPhase != "" {
		out = []DesktopNotice{transitionNotice(s)}
		if v.Pause != nil {
			out = append(out, pauseNotice(v.Pause))
		}
		return out
	}
	if p := l.PendingReturn; p != nil {
		add("lifecycle_pending_return", p.Tone, p.Text)
		if s.Lifecycle.ProtocolVersion == 2 {
			return out
		}
	}
	if st := v.returnStepper(s); st != nil {
		tone := "info"
		if st.Failed {
			tone = "warn"
		}
		out = append(out, DesktopNotice{ID: "return", Priority: NoticePriorityReturn, Tone: tone, Text: st.Title, Stepper: st})
	}
	if s.Enrolled {
		switch s.ConnectionState {
		case "login_required":
			out = append(out, DesktopNotice{ID: "login_required", Priority: NoticePriorityAuth, Tone: "danger", Icon: "alert-circle", Text: errStateUnauthorized.Error()})
		case "revoked":
			out = append(out, DesktopNotice{ID: "revoked", Priority: NoticePriorityAuth, Tone: "danger", Icon: "alert-circle", Text: "登录已失效，已恢复原登录。"})
		case "cert_expired":
			out = append(out, DesktopNotice{ID: "cert_expired", Priority: NoticePriorityAuth, Tone: "danger", Icon: "alert-circle", Text: "登录凭证已过期，本地登录未受影响。"})
		}
		switch {
		case s.PersonalSwitch:
			out = append(out, DesktopNotice{ID: "personal_switch", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: "检测到账号已切换，已暂停同步。"})
		case s.Usage != nil && s.Usage.NeedsNewSession && v.HasActiveShare:
			out = append(out, DesktopNotice{ID: "usage_identity_gap", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: "旧对话的用量无法归属。请在当前账号下新建对话。"})
		case v.Pause != nil:
			out = append(out, pauseNotice(v.Pause))
		case s.awaitsServer():
			out = append(out, DesktopNotice{ID: "offline_wiped", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: offlineWipedText(s)})
		}
		if n, ok := v.expiringNotice(s, now); ok {
			out = append(out, n)
		} else if s.UsageCheckPending && s.Usage != nil && !s.Usage.NeedsNewSession && v.HasActiveShare {
			n := DesktopNotice{ID: "usage_check", Priority: NoticePriorityPaused, Tone: "info", Icon: "info",
				Text: "正在核验用量采集。若持续无法确认，托管可能暂停。"}
			switch s.Usage.PartialReason {
			case "compressed_in_window":
				n.Tone, n.Icon = "warn", "alert-triangle"
				n.Text = "部分用量记录已压缩，无法核验。请在「通用」中导出诊断并联系管理员。"
			case "sync_error":
				n.Tone, n.Icon = "warn", "alert-triangle"
				n.Text = "用量暂未同步，正在重试。请检查网络连接。"
			case "collector_error":
				n.Tone, n.Icon = "warn", "alert-triangle"
				n.Text = "本机用量采集失败，托管可能暂停。请在「通用」中导出诊断并联系管理员。"
			}
			out = append(out, n)
		}
		// Why the last start or connection failed. Cards and notices above
		// already explain revocation, expiry, conflicts, pending returns and
		// read-only mode, and an online stream has no failure to report.
		switch s.ConnectionState {
		case "revoked", "login_required", "cert_expired", "online":
		default:
			if l.ReadOnly || len(l.Conflicts) > 0 || l.PendingReturn != nil {
				break
			}
			// A later grant refresh supersedes an earlier empty allocation.
			if s.LastError == errNoGrant.Error() && slices.ContainsFunc(s.CloudGrants, selectableGrant) {
				break
			}
			if s.budgetStopReason() != "" || s.LastError == errBudgetWait.Error() {
				break
			}
			if s.LastError == errBudgetExhausted.Error() && slices.ContainsFunc(s.Budgets, func(b RemoteBudget) bool { return b.Status == "exhausted" }) {
				break
			}
			if text := UserErrorText(s.LastError); text != "" {
				// A generic retry hint must not displace the specific reason.
				if text == genericOperationErrorText && slices.ContainsFunc(out, func(n DesktopNotice) bool { return n.ID == "ip_pause" }) {
					break
				}
				out = append(out, DesktopNotice{ID: "last_error", Priority: NoticePriorityError, Tone: "warn", Icon: "alert-triangle", Text: text})
			}
		}
	}
	if v.RestartsDesktop && v.ExclusiveState == nil { // The exclusive card says so at its button.
		out = append(out, DesktopNotice{ID: "desktop_restart", Priority: NoticePriorityHint, Tone: "info", Icon: "info", Text: "ChatGPT 正在运行，切换账号时会自动重启，运行中的任务会中断。"})
	}
	slices.SortStableFunc(out, func(a, b DesktopNotice) int { return a.Priority - b.Priority })
	return out
}

func (v *SnapshotView) expiringNotice(s LocalSnapshot, now time.Time) (DesktopNotice, bool) {
	if s.ActiveAccount.Source != "cloud" || v.IsReturnInFlight || v.NeedsReturnRetry {
		return DesktopNotice{}, false
	}
	expiry := s.CurrentGrantExpiry()
	end, ok := ParseISO8601(expiry.EndsAt)
	if !ok {
		return DesktopNotice{}, false
	}
	rem := end.Sub(now)
	if rem <= 0 || rem > grantExpiringWindow || s.Renewed() {
		return DesktopNotice{}, false
	}
	n := DesktopNotice{ID: "grant_expiring", Priority: NoticePriorityExpiring, Tone: "warn", Icon: "hourglass",
		Text: "当前授权即将到期，" + FormatRemaining(expiry.EndsAt, now) + "。"}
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
	title := "桌面应用"
	switch strings.ToLower(strings.TrimSpace(a.DesktopAppName)) {
	case "codex":
		title = "Codex 桌面端"
	case "chatgpt":
		title = "ChatGPT 桌面端"
	}
	desk := ComponentView{ID: "desktop_app", Title: title, Version: a.DesktopAppVersion, State: "ok", StateText: "已安装"}
	switch {
	case s.DesktopRunning || a.DesktopAppRunning:
		desk.StateText = "运行中"
	case a.DesktopAppName == "" && a.DesktopAppVersion == "":
		desk.State, desk.StateText = "missing", "未安装"
	}
	emb := ComponentView{ID: "embedded_cli", Title: "内置 CLI", Version: a.DesktopEmbeddedCLIVersion, State: "ok", StateText: "已安装"}
	if a.DesktopEmbeddedCLIVersion == "" {
		emb.State, emb.StateText = "missing", "未安装"
	}
	rows := []ComponentView{cli, desk, emb}
	for i, row := range rows {
		if row.State == "missing" {
			rows[i].StateText = "未检测到"
			if s.InventoryStatus == "not_probed" {
				rows[i].State = "unknown"
				rows[i].StateText = "未探测"
			}
		}
	}
	if s.DesktopUnknown && desk.State == "missing" {
		rows[1].State, rows[1].StateText = "warn", "探测失败"
	}
	if cli.Version == "" {
		switch s.CLIProbeStatus {
		case "timeout":
			rows[0].State, rows[0].StateText = "warn", "探测超时"
		case "empty", "failed":
			rows[0].State, rows[0].StateText = "warn", "探测失败"
		}
	}
	return rows
}

func (v *SnapshotView) homeItems(s LocalSnapshot, userHome string) []HomeItemView {
	out := make([]HomeItemView, 0, len(s.Homes))
	lease := v.HasActiveLease || v.NeedsReturnRetry || v.IsReturnInFlight
	for _, h := range s.Homes {
		detail := "未托管"
		if _, conflict := s.Lifecycle.Conflicts[h.Path]; conflict {
			detail = "已暂停"
		} else if h.MarkerPhase != "" {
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
			return "~" + sep + path[len(home)+1:]
		}
	}
	return path
}

func (v *SnapshotView) restoreRow(s LocalSnapshot) SettingRowView {
	if len(v.Lifecycle.Conflicts) > 0 {
		return SettingRowView{Detail: "请先在「账号」中处理本机冲突", Warn: true}
	}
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
	}
	if text, ok := networkErrorText(msg); ok {
		return text
	}
	if leaksInternals(msg) {
		return "登录失败，请稍后重试。"
	}
	return msg
}

const genericOperationErrorText = "操作未完成，请稍后重试。"

// UserErrorText turns a background or operation failure into copy safe for the
// desktop UI. Chinese messages from the server or Core pass through unchanged;
// raw transport errors, URLs and protocol terms never reach the user.
func UserErrorText(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	if text, ok := networkErrorText(msg); ok {
		return text
	}
	if !leaksInternals(msg) {
		// 「读取…失败: open /path: …」 keeps the Chinese summary only.
		if i := strings.IndexAny(msg, ":："); i > 0 && !hasHan(msg[i:]) && hasHan(msg[:i]) {
			return strings.TrimRight(strings.TrimSpace(msg[:i]), "，。,.") + "，请稍后重试。"
		}
		return msg
	}
	if i := strings.IndexAny(msg, ":："); i > 0 {
		if prefix := strings.TrimSpace(msg[:i]); hasHan(prefix) && !leaksInternals(prefix) {
			return strings.TrimRight(prefix, "，。,.") + "，请稍后重试。"
		}
	}
	for _, m := range []string{"close frame", "StatusCode(", "status code", "WebSocket", "websocket"} {
		if strings.Contains(msg, m) {
			return "与服务器的连接已断开，请稍后重试。"
		}
	}
	for _, m := range rawErrorMarkers {
		if strings.Contains(msg, m) {
			return "连接服务器失败，请稍后重试。"
		}
	}
	return genericOperationErrorText
}

// networkErrorText maps Go transport failures (including proxy errors) to copy.
func networkErrorText(msg string) (string, bool) {
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(msg, sub) {
				return true
			}
		}
		return false
	}
	switch {
	case has("proxyconnect"):
		return "代理连接失败，请检查系统代理设置后重试。", true
	case has("context deadline exceeded", "Client.Timeout", "i/o timeout", "TLS handshake timeout", "timeout awaiting response headers"):
		return "连接服务器超时，请检查网络或代理后重试。", true
	case has("connection refused", "no such host", "network is unreachable", "host is unreachable", "no route to host"):
		return "无法连接服务器，请检查网络后重试。", true
	case has("EOF", "connection reset", "broken pipe", "tls:", "x509:"):
		return "网络连接中断，请检查网络或代理后重试。", true
	}
	return "", false
}

// rawErrorMarkers identify Go transport errors and URLs.
var rawErrorMarkers = []string{"://", "dial tcp", "dial udp", "read tcp", "write tcp", "lookup ", `Post "`, `Get "`, `Put "`, `Delete "`, "close frame", "StatusCode(", "status code", "WebSocket", "websocket"}

// protocolTerms are internal words that must not appear in user copy
// (docs/lifecycle-ui-contract.md: no A/B, lease, grant, epoch, intent …).
var protocolTerms = map[string]bool{
	"ws": true, "wss": true, "jwt": true, "eof": true, "mtls": true, "tls": true, "x509": true,
	"v1": true, "v2": true, "lease": true, "leases": true, "grant": true, "grants": true, "grantid": true,
	"dispatch": true, "epoch": true, "intent": true, "marker": true, "rt": true,
	"4001": true, "4002": true, "4003": true, "4004": true,
}

// leaksInternals reports text that is not user copy: no Chinese at all, a raw
// transport error, or a protocol term.
func leaksInternals(msg string) bool {
	if !hasHan(msg) {
		return true
	}
	for _, m := range rawErrorMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	word := func(r rune) bool { return r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') }
	for _, w := range strings.FieldsFunc(msg, func(r rune) bool { return !word(r) }) {
		if protocolTerms[strings.ToLower(w)] {
			return true
		}
	}
	return false
}

func hasHan(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0
}

type LifecycleView struct {
	DesktopPhase     string             `json:"desktopPhase,omitempty"`
	State            string             `json:"state"`
	StatusLine       string             `json:"statusLine"`
	StopProgress     string             `json:"stopProgress"`
	StopProgressText string             `json:"stopProgressText"`
	PendingReturn    *PendingReturnView `json:"pendingReturn"`
	Conflicts        []ConflictView     `json:"conflicts"`
	LongOfflineHint  string             `json:"longOfflineHint"`
	ReadOnly         bool               `json:"readOnly"`
	ReadOnlyText     string             `json:"readOnlyText"`
	CanEnableHosting bool               `json:"canEnableHosting"`
}
type PendingReturnView struct {
	Text         string `json:"text"`
	Tone         string `json:"tone"`
	CanRetry     bool   `json:"canRetry"`
	ContactAdmin bool   `json:"contactAdmin"`
}
type ConflictView struct {
	Home string `json:"home"`
	Text string `json:"text"`
}

func lifecycleView(s LocalSnapshot) LifecycleView {
	l := s.Lifecycle
	v := LifecycleView{State: "idle", Conflicts: []ConflictView{}}
	if l.Intent == "stopped" {
		v.State = "stopped"
		v.StatusLine = "托管已停止"
	}
	if l.Phase == "active" || l.Phase == "hosting" {
		v.State = "hosting"
		v.StatusLine = "正在托管"
	}
	if s.Grant.Mode == "lease" && s.Grant.GrantID != "" || l.PendingReturn != nil {
		v.LongOfflineHint = "长时间离线可能需要重新授权，建议先归还"
	}
	switch l.StopProgress {
	case "running", "restoring", "stopping":
		v.StopProgress = "running"
		v.StopProgressText = "正在停止托管…"
		v.State = "stopping"
		v.StatusLine = v.StopProgressText
	case "unconfirmed", "unknown", "failed":
		v.StopProgress = "unconfirmed"
		v.StopProgressText = "尚未确认停止"
	case "returned", "done":
		v.StopProgress = "done"
		v.StopProgressText = "已停止托管"
	}
	if p := l.PendingReturn; p != nil {
		r := &PendingReturnView{Text: pendingHint, Tone: "warn", CanRetry: true}
		if p.Stage == "confirming" {
			r.Text = "归还结果待核实"
		}
		if p.Stage == "isolated" || p.ReceiptStatus == "lease_lost" {
			r.Text = lostHint
			r.Tone = "danger"
			r.CanRetry = false
			r.ContactAdmin = true
		}
		v.State = "pending_return"
		v.StatusLine = r.Text
		v.PendingReturn = r
	}
	home, _ := os.UserHomeDir()
	for _, path := range slices.Sorted(maps.Keys(l.Conflicts)) {
		reason := l.Conflicts[path]
		switch reason {
		case busyLogin, badState:
		default:
			reason = changedLogin
		}
		v.Conflicts = append(v.Conflicts, ConflictView{AbbreviateHome(path, home), reason})
	}
	if len(v.Conflicts) > 0 {
		v.State = "conflict"
		v.StatusLine = v.Conflicts[0].Text
	}
	switch {
	case slices.ContainsFunc(v.Conflicts, func(c ConflictView) bool { return c.Text == badState }):
		v.State = "incompatible"
		v.ReadOnlyText = badState
	case l.Phase == "incompatible" || l.ProtocolVersion != 0 && l.ProtocolVersion != 2:
		v.State = "incompatible"
		v.ReadOnlyText = "后台版本不兼容，请重新安装 Oliver ACCTS"
	case l.ServerUpgradeRequired:
		v.State = "server_upgrade"
		v.ReadOnlyText = "服务端需要升级"
	}
	v.ReadOnly = v.ReadOnlyText != ""
	if v.ReadOnly {
		v.StatusLine = v.ReadOnlyText
		if v.PendingReturn != nil {
			v.PendingReturn.CanRetry = false
		}
	}
	if !v.ReadOnly && len(v.Conflicts) == 0 && l.DesktopPhase != "" {
		v.DesktopPhase = l.DesktopPhase
		v.StatusLine = ""
		v.StopProgress, v.StopProgressText = "", ""
		v.LongOfflineHint = ""
	}
	v.CanEnableHosting = v.DesktopPhase == "" && !v.ReadOnly && len(v.Conflicts) == 0 && v.PendingReturn == nil && v.StopProgress != "running"
	return v
}

// SanitizedLifecycleDiagnostic projects only known states and booleans.
// Free-form text and display paths must never enter a diagnostic attachment.
func SanitizedLifecycleDiagnostic(v LifecycleView) LifecycleView {
	out := LifecycleView{ReadOnly: v.ReadOnly, CanEnableHosting: v.CanEnableHosting, Conflicts: make([]ConflictView, len(v.Conflicts))}
	switch v.State {
	case "idle", "stopped", "hosting", "stopping", "pending_return", "conflict", "incompatible", "server_upgrade":
		out.State = v.State
	}
	switch v.StopProgress {
	case "running", "unconfirmed", "done":
		out.StopProgress = v.StopProgress
	}
	switch v.DesktopPhase {
	case "waiting_cleanup", "open_failed", "waiting_apply", "closing", "opening":
		out.DesktopPhase = v.DesktopPhase
	}
	for i, item := range v.Conflicts {
		switch item.Text {
		case busyLogin, badState, changedLogin:
			out.Conflicts[i].Text = item.Text
		}
	}
	if p := v.PendingReturn; p != nil {
		out.PendingReturn = &PendingReturnView{CanRetry: p.CanRetry, ContactAdmin: p.ContactAdmin}
	}
	return out
}
