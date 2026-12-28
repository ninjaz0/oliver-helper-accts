package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// DashboardSnapshot matches the GET /api/state contract in docs/api.md exactly.
type DashboardSnapshot struct {
	AccountLoginFlows bool   `json:"accountLoginFlows,omitempty"`
	Role              string `json:"role"`
	// TenantID is the scoped tenant for tenant sessions; for platform sessions
	// it names the admin's own user account ("" when signed in with admin.key).
	TenantID          string            `json:"tenantId"`
	TenantName        string            `json:"tenantName"`
	ServerTime        string            `json:"serverTime"`
	Summary           SummarySnapshot   `json:"summary"`
	Tenants           []TenantSnapshot  `json:"tenants"`
	SelfTenant        *TenantSnapshot   `json:"selfTenant,omitempty"`
	Pools             []PoolSnapshot    `json:"pools"`
	Accounts          []AccountSnapshot `json:"accounts"`
	ExclusiveAccounts []ExclusiveCard   `json:"exclusiveAccounts,omitempty"`
	// ClientLogin tells the administrator who signs in to cards themselves.
	ClientLogin string `json:"clientLogin,omitempty"`
	// MailWebsites are channels for codes, for the administrator to choose from.
	MailWebsites []MailWebsite     `json:"mailWebsites,omitempty"`
	Devices      []DeviceSnapshot  `json:"devices"`
	Grants       []GrantSnapshot   `json:"grants"`
	TokenEvents  []TokenEventView  `json:"tokenEvents"`
	AuditLogs    []AuditLogView    `json:"auditLogs"`
	SwapRequests []SwapRequestView `json:"swapRequests"`
}

type SummarySnapshot struct {
	TotalAccounts  int `json:"totalAccounts"`
	IdleAccounts   int `json:"idleAccounts"`
	SharedAccounts int `json:"sharedAccounts"`
	LeasedAccounts int `json:"leasedAccounts"`
	AlertAccounts  int `json:"alertAccounts"`
	OnlineDevices  int `json:"onlineDevices"`
	ActiveGrants   int `json:"activeGrants"`
	TotalTenants   int `json:"totalTenants"`

	PendingSwapRequests int `json:"pendingSwapRequests"`
	DeletionAttention   int `json:"deletionAttention,omitempty"`
}

type TenantSnapshot struct {
	UserKind            string `json:"userKind"`
	ExclusiveAutoSwitch bool   `json:"exclusiveAutoSwitch"`
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Username            string `json:"username"`
	HasPassword         bool   `json:"hasPassword"`
	Status              string `json:"status"`
	IsAdmin             bool   `json:"isAdmin"`
	Insider             bool   `json:"insider,omitempty"` // only told to administrators
	PlanName            string `json:"planName"`
	MaxDevices          int    `json:"maxDevices"`
	MaxSharedGrants     int    `json:"maxSharedGrants"`
	MaxLeases           int    `json:"maxLeases"`
	// PoolIDs lists only the currently unexpired pools.
	PoolIDs []string `json:"poolIds"`
	// Pools lists every bound pool including expired ones.
	Pools               []TenantPoolSnapshot `json:"pools"`
	ActiveDevices       int                  `json:"activeDevices"`
	ActiveShared        int                  `json:"activeShared"`
	ActiveLeases        int                  `json:"activeLeases"`
	HasExclusiveHistory bool                 `json:"hasExclusiveHistory,omitempty"`
	CreatedAt           string               `json:"createdAt"`
	TenantModeSnapshot
}

// TenantPoolSnapshot is one tenant x pool binding; ExpiresAt "" means permanent.
type TenantPoolSnapshot struct {
	PoolID    string `json:"poolId"`
	PoolName  string `json:"poolName"`
	ExpiresAt string `json:"expiresAt"`
	Expired   bool   `json:"expired"`
}

type PoolSnapshot struct {
	Version     int64    `json:"version,omitempty"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	AccountIDs  []string `json:"accountIds"`
	CreatedAt   string   `json:"createdAt"`

	ShowActiveUsers bool `json:"showActiveUsers"`
}

// TenantAccountName is how an account is shown to tenants and their devices:
// the detected login email. The admin label is an internal note that never
// leaves platform-admin views.
func TenantAccountName(email string) string {
	if e := strings.TrimSpace(email); e != "" {
		return e
	}
	return "ChatGPT 账号"
}

type AccountSnapshot struct {
	ID               string `json:"id"`
	Label            string `json:"label"`
	Email            string `json:"email"`
	ChatGPTAccountID string `json:"chatgptAccountId"`
	PlanType         string `json:"planType"`
	DispatchMode     string `json:"dispatchMode"`
	Mode             string `json:"mode"`
	RefreshOwner     string `json:"refreshOwner"`
	Generation       int64  `json:"generation"`
	ProxyURL         string `json:"proxyUrl"`
	ProxyRev         string `json:"proxyRev,omitempty"` // Differs if the proxy does, even if only in the login hidden above.
	HasRefreshToken  bool   `json:"hasRefreshToken"`
	MaxShared        int    `json:"maxShared"`
	ActiveGrants     int    `json:"activeGrants"`
	ActiveUsers      int    `json:"activeUsers"`
	// ATExpiresAt is the internal access-token rotation deadline; "" in tenant views.
	ATExpiresAt string `json:"atExpiresAt"`
	// AvailableUntil is when the tenant's valid pools stop covering the account
	// ("" = permanent). Only set in tenant views.
	AvailableUntil string         `json:"availableUntil"`
	LastRefreshAt  string         `json:"lastRefreshAt"`
	LastError      string         `json:"lastError"`
	Quota          *QuotaSnapshot `json:"quota"`
	QuotaUpdatedAt string         `json:"quotaUpdatedAt"`
	PoolIDs        []string       `json:"poolIds"`
	CreatedAt      string         `json:"createdAt"`
	AccountHealthSnapshot
}

type DeviceSnapshot struct {
	ActiveGrants    int `json:"activeGrants"`
	StandbyGrants   int `json:"standbyGrants"`
	ReturningGrants int `json:"returningGrants"`

	ID         string  `json:"id"`
	TenantID   string  `json:"tenantId"`
	TenantName string  `json:"tenantName"`
	Name       string  `json:"name"`
	OS         string  `json:"os"`
	Arch       string  `json:"arch"`
	Hostname   string  `json:"hostname"`
	Status     string  `json:"status"`
	Online     bool    `json:"online"`
	Hosting    bool    `json:"hosting"`
	LocalState string  `json:"localState,omitempty"`
	LastSeenAt string  `json:"lastSeenAt"`
	AppInfo    AppInfo `json:"appInfo"`
	CreatedAt  string  `json:"createdAt"`
	// The exclusive card this computer uses, for an exclusive owner.
	ExclusiveCurrentID     string `json:"exclusiveCurrentId,omitempty"`
	ExclusiveAllExhausted  bool   `json:"exclusiveAllExhausted,omitempty"`
	ExclusiveDeliveryState string `json:"exclusiveDeliveryState,omitempty"` // selected | pending_sync | confirmed | revoked
	ExclusiveConfirmedAt   string `json:"exclusiveConfirmedAt,omitempty"`
	// Why and when this computer last changed cards. Empty if it never has.
	ExclusiveLastSwitchReason string `json:"exclusiveLastSwitchReason,omitempty"`
	ExclusiveLastSwitchAt     string `json:"exclusiveLastSwitchAt,omitempty"`
	// ExclusiveNeedsLogin are the cards nobody has signed in to on this computer.
	ExclusiveNeedsLogin []string `json:"exclusiveNeedsLogin,omitempty"`
	// SignsIn: its client can sign in to cards itself.
	SignsIn bool `json:"signsIn,omitempty"`
}

type GrantSnapshot struct {
	ID                string `json:"id"`
	TenantID          string `json:"tenantId"`
	TenantName        string `json:"tenantName"`
	AccountID         string `json:"accountId"`
	AccountLabel      string `json:"accountLabel"`
	AccountEmail      string `json:"accountEmail"`
	DeviceID          string `json:"deviceId"`
	DeviceName        string `json:"deviceName"`
	DeviceOnline      bool   `json:"deviceOnline"`
	Kind              string `json:"kind"`
	Rental            bool   `json:"rental,omitempty"`
	Status            string `json:"status"`
	StartsAt          string `json:"startsAt"`
	EndsAt            string `json:"endsAt"`
	LastAckGeneration int64  `json:"lastAckGeneration"`
	LastPushAt        string `json:"lastPushAt"`
	ViaPool           bool   `json:"viaPool"`
	FollowPoolExpiry  bool   `json:"followPoolExpiry"`
}

type TokenEventView struct {
	ID           string `json:"id"`
	AccountID    string `json:"accountId"`
	AccountLabel string `json:"accountLabel"`
	Generation   int64  `json:"generation"`
	Source       string `json:"source"`
	Kind         string `json:"kind"`
	Detail       string `json:"detail"`
	At           string `json:"at"`
}

type AuditLogView struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenantId"`
	Actor      string `json:"actor"`
	Action     string `json:"action"`
	TargetType string `json:"targetType"`
	TargetID   string `json:"targetId"`
	Detail     string `json:"detail"`
	At         string `json:"at"`
}

// BuildSnapshot constructs a role-scoped state snapshot without ever exposing encrypted or plain tokens.
func (s *Store) BuildSnapshot(role, tenantID string, onlineFn func(deviceID string) bool) (DashboardSnapshot, error) {
	return s.BuildViewerSnapshot(role, tenantID, "", onlineFn)
}

// BuildViewerSnapshot keeps the signed-in administrator's own portal profile
// separate from the customer directory. Only the authenticated session sets self.
func (s *Store) BuildViewerSnapshot(role, tenantID, self string, onlineFn func(string) bool) (DashboardSnapshot, error) {
	if role != "platform" {
		self = ""
	}
	current := s.now()
	now := current.Unix()
	onlineCutoff := now - 45

	snap := DashboardSnapshot{
		Role:         role,
		TenantID:     tenantID,
		ServerTime:   current.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano),
		Tenants:      []TenantSnapshot{},
		Pools:        []PoolSnapshot{},
		Accounts:     []AccountSnapshot{},
		Devices:      []DeviceSnapshot{},
		Grants:       []GrantSnapshot{},
		TokenEvents:  []TokenEventView{},
		AuditLogs:    []AuditLogView{},
		SwapRequests: []SwapRequestView{},
	}

	// Scope membership and account data to the same SQLite snapshot.
	tx, err := s.db.Begin()
	if err != nil {
		return snap, err
	}
	defer tx.Rollback()
	if role == "platform" {
		err = tx.QueryRow(`SELECT count(*) FROM account_deletions WHERE ` + attentionSQL).Scan(&snap.Summary.DeletionAttention)
		if err != nil {
			return snap, err
		}
	}
	snap.ExclusiveAccounts, err = listExclusive(tx, role == "platform", tenantID, now)
	if err != nil {
		return snap, err
	}
	if role == "platform" {
		if err = addLoginsTx(tx, snap.ExclusiveAccounts, now); err != nil {
			return snap, err
		}
		snap.MailWebsites = mailWebsites()
		if err = s.addMailSourcesTx(tx, snap.ExclusiveAccounts); err != nil {
			return snap, err
		}
		if err = addNotesTx(tx, snap.ExclusiveAccounts); err != nil {
			return snap, err
		}
		if err = movableTx(tx, snap.ExclusiveAccounts); err != nil {
			return snap, err
		}
		if err = tx.QueryRow(`SELECT ` + clientLoginModeSQL).Scan(&snap.ClientLogin); err != nil {
			return snap, err
		}
	}
	// Map tenant -> pools and pool -> accounts. A tenant view only sees its unexpired pools.
	tenantPools := map[string][]string{}
	tenantPoolViews := map[string][]TenantPoolSnapshot{}
	activePoolExp := map[string]int64{} // tenant view: unexpired pool -> expires_at (0 = permanent)
	rows, err := tx.Query(`SELECT tp.tenant_id, tp.pool_id, p.name, tp.expires_at FROM tenant_pools tp JOIN pools p ON p.id = tp.pool_id
		WHERE ?='' OR tp.tenant_id=? ORDER BY p.created_at DESC`, tenantID, tenantID)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var tid, pid, pname string
		var exp int64
		if err := rows.Scan(&tid, &pid, &pname, &exp); err != nil {
			rows.Close()
			return snap, err
		}
		expired := exp > 0 && exp <= now
		tenantPoolViews[tid] = append(tenantPoolViews[tid], TenantPoolSnapshot{PoolID: pid, PoolName: pname, ExpiresAt: FormatTime(exp), Expired: expired})
		if !expired {
			tenantPools[tid] = append(tenantPools[tid], pid)
			if tenantID != "" {
				activePoolExp[pid] = exp
			}
		}
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}
	poolAccounts := map[string][]string{}
	accountPools := map[string][]string{}
	rows, err = tx.Query(`SELECT pool_id, account_id FROM pool_accounts
		WHERE ?='' OR pool_id IN (SELECT pool_id FROM tenant_pools WHERE tenant_id=? AND (expires_at = 0 OR expires_at > ?))`, tenantID, tenantID, now)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var pid, aid string
		if err := rows.Scan(&pid, &aid); err != nil {
			rows.Close()
			return snap, err
		}
		poolAccounts[pid] = append(poolAccounts[pid], aid)
		accountPools[aid] = append(accountPools[aid], pid)
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}

	byOwner := map[string][]*ExclusiveCard{}
	for i := range snap.ExclusiveAccounts {
		a := &snap.ExclusiveAccounts[i]
		a.QuotaFailed = a.QuotaFailed && s.unreadable(a, now)
		if a.TenantID != "" {
			byOwner[a.TenantID] = append(byOwner[a.TenantID], a)
		}
	}
	// Tenants
	selfIndex := -1
	tRows, err := tx.Query(
		`SELECT t.id, t.name, t.username, (t.password_hash <> ''), t.status, t.is_admin, t.plan_name, t.max_devices, t.max_shared_grants, t.max_leases, t.created_at,
		        (SELECT count(*) FROM devices d WHERE d.tenant_id=t.id AND d.status='active'),
		        (SELECT count(*) FROM grants g WHERE g.tenant_id=t.id AND g.account_id NOT IN (SELECT id FROM accounts WHERE exclusive_id IS NOT NULL) AND g.kind='share' AND g.rental=0 AND g.status IN ('active','standby','returning')),
		        (SELECT count(*) FROM grants g WHERE g.tenant_id=t.id AND (g.kind='lease' OR g.rental=1) AND g.status IN ('active','returning')),
		        EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.tenant_id=t.id), t.user_kind, t.exclusive_auto_switch, t.insider, coalesce(dir.dedicated,0)
		 FROM tenants t LEFT JOIN administrator_directory dir ON dir.tenant_id=t.id
         WHERE (coalesce(dir.dedicated,0)=0 OR t.id=?) AND (? = '' OR t.id = ?) ORDER BY t.created_at DESC`, self, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for tRows.Next() {
		var ts TenantSnapshot
		var dedicated bool
		var created int64
		if err := tRows.Scan(&ts.ID, &ts.Name, &ts.Username, &ts.HasPassword, &ts.Status, &ts.IsAdmin, &ts.PlanName, &ts.MaxDevices, &ts.MaxSharedGrants, &ts.MaxLeases, &created,
			&ts.ActiveDevices, &ts.ActiveShared, &ts.ActiveLeases, &ts.HasExclusiveHistory, &ts.UserKind, &ts.ExclusiveAutoSwitch, &ts.Insider, &dedicated); err != nil {
			tRows.Close()
			return snap, err
		}
		ts.CreatedAt = FormatTime(created)
		ts.Insider = ts.Insider && role == "platform"
		ts.PoolIDs = nonNilStrings(tenantPools[ts.ID])
		ts.Pools = tenantPoolViews[ts.ID]
		if ts.Pools == nil {
			ts.Pools = []TenantPoolSnapshot{}
		}
		if dedicated {
			selfIndex = len(snap.Tenants)
		}
		snap.Tenants = append(snap.Tenants, ts)
	}
	if err := tRows.Err(); err != nil {
		return snap, err
	}
	if role != "platform" && len(snap.Tenants) == 1 {
		if err = movedHistoryTx(tx, &snap.Tenants[0]); err != nil {
			return snap, err
		}
	}
	snap.Summary.TotalTenants = len(snap.Tenants)

	// Pools
	var pRows *sql.Rows
	if tenantID == "" {
		pRows, err = tx.Query(`SELECT id, name, description, created_at, version FROM pools ORDER BY created_at DESC`)
	} else {
		pRows, err = tx.Query(`SELECT p.id, p.name, p.description, p.created_at, 0 FROM pools p JOIN tenant_pools tp ON tp.pool_id = p.id
			WHERE tp.tenant_id = ? AND (tp.expires_at = 0 OR tp.expires_at > ?) ORDER BY p.created_at DESC`, tenantID, now)
	}
	if err != nil {
		return snap, err
	}
	for pRows.Next() {
		var ps PoolSnapshot
		var created int64
		if err := pRows.Scan(&ps.ID, &ps.Name, &ps.Description, &created, &ps.Version); err != nil {
			pRows.Close()
			return snap, err
		}
		ps.AccountIDs = nonNilStrings(poolAccounts[ps.ID])
		ps.CreatedAt = FormatTime(created)
		snap.Pools = append(snap.Pools, ps)
	}
	if err := pRows.Err(); err != nil {
		return snap, err
	}

	// Accounts
	var aRows *sql.Rows
	if tenantID == "" {
		aRows, err = tx.Query(
			`SELECT a.id, a.label, a.email, a.chatgpt_account_id, a.plan_type, a.dispatch_mode, a.mode, a.refresh_owner, a.generation,
			        a.proxy_url, a.has_refresh_token, a.max_shared,
			        (SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')),
			        (SELECT count(DISTINCT g.tenant_id) FROM grants g WHERE g.account_id=a.id AND g.status='active'),
			        a.at_expires_at, a.last_refresh_at, a.last_error, a.quota_json, a.quota_updated_at, a.created_at
			 FROM accounts a WHERE a.deleted_at=0 AND a.exclusive_id IS NULL ORDER BY a.created_at DESC`,
		)
	} else {
		aRows, err = tx.Query(
			`SELECT a.id, a.label, a.email, a.chatgpt_account_id, a.plan_type, a.dispatch_mode, a.mode, a.refresh_owner, a.generation,
			        '', a.has_refresh_token, a.max_shared,
			        (SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.tenant_id=? AND g.status IN ('active','standby','returning')),
			        (SELECT count(DISTINCT g.tenant_id) FROM grants g WHERE g.account_id=a.id AND g.status='active'),
			        a.at_expires_at, a.last_refresh_at, a.last_error, a.quota_json, a.quota_updated_at, a.created_at
			 FROM accounts a
			 WHERE a.deleted_at=0 AND a.exclusive_id IS NULL AND a.id IN (
			   SELECT pa.account_id FROM pool_accounts pa JOIN tenant_pools tp ON tp.pool_id = pa.pool_id
			   WHERE tp.tenant_id = ? AND (tp.expires_at = 0 OR tp.expires_at > ?)
			   UNION SELECT single_account_id FROM tenants WHERE id = ? AND access_mode = 'single' AND single_account_id <> '')
			 ORDER BY a.created_at DESC`, tenantID, tenantID, now, tenantID,
		)
	}
	if err != nil {
		return snap, err
	}
	for aRows.Next() {
		var as AccountSnapshot
		var hasRT int
		var atExp, lastRef, qUpd, created int64
		var qJSON string
		if err := aRows.Scan(
			&as.ID, &as.Label, &as.Email, &as.ChatGPTAccountID, &as.PlanType, &as.DispatchMode, &as.Mode, &as.RefreshOwner, &as.Generation,
			&as.ProxyURL, &hasRT, &as.MaxShared, &as.ActiveGrants, &as.ActiveUsers,
			&atExp, &lastRef, &as.LastError, &qJSON, &qUpd, &created,
		); err != nil {
			aRows.Close()
			return snap, err
		}
		if tenantID == "" {
			if as.ProxyURL != "" {
				as.ProxyRev = s.vault.Fingerprint("proxy", as.ProxyURL)[:16]
			}
			as.ProxyURL = s.redactProxy(as.ProxyURL)
			as.LastError = s.sanitizeText(as.LastError)
		} else {
			as.Label = TenantAccountName(as.Email)
			as.LastError = ""
			if as.Mode == ModeNeedsRelogin || as.Mode == ModeLeaseLost {
				as.LastError = "账号凭据异常，等待平台管理员处理"
			}
		}
		as.HasRefreshToken = hasRT != 0
		as.PoolIDs = nonNilStrings(accountPools[as.ID])
		if tenantID == "" {
			as.ATExpiresAt = FormatTime(atExp)
		} else {
			// Tenants see the real pool availability, never the internal AT rotation clock.
			var until int64
			for _, pid := range as.PoolIDs {
				exp := activePoolExp[pid]
				if exp == 0 {
					until = 0
					break
				}
				until = max(until, exp)
			}
			as.AvailableUntil = FormatTime(until)
		}
		as.LastRefreshAt = FormatTime(lastRef)
		as.QuotaUpdatedAt = FormatTime(qUpd)
		as.CreatedAt = FormatTime(created)
		if qJSON != "" {
			var q QuotaSnapshot
			if json.Unmarshal([]byte(qJSON), &q) == nil {
				as.Quota = &q
			}
		}
		snap.Summary.TotalAccounts++
		switch as.Mode {
		case ModeIdle:
			snap.Summary.IdleAccounts++
		case ModeShared:
			if as.DispatchMode == GrantLease {
				snap.Summary.LeasedAccounts++
			} else {
				snap.Summary.SharedAccounts++
			}
		case ModeLeased:
			snap.Summary.LeasedAccounts++
		case ModeNeedsRelogin, ModeLeaseLost:
			snap.Summary.AlertAccounts++
		}
		snap.Accounts = append(snap.Accounts, as)
	}
	if err := aRows.Err(); err != nil {
		return snap, err
	}

	// Devices
	dRows, err := tx.Query(
		`SELECT d.id, d.tenant_id, t.name, d.name, d.os, d.arch, d.hostname, d.status,
		        max(d.last_seen_at, d.last_client_seen_at), d.app_info_json, d.created_at, d.last_client_seen_at, d.client_local_state, d.dispatch_enabled, d.exclusive_current_id,d.exclusive_switch_reason,d.exclusive_switch_at,d.client_login,
 (SELECT count(*) FROM grants g WHERE g.device_id=d.id AND g.status='active'),
 (SELECT count(*) FROM grants g WHERE g.device_id=d.id AND g.status='standby'),
 (SELECT count(*) FROM grants g WHERE g.device_id=d.id AND g.status='returning')
		 FROM devices d JOIN tenants t ON t.id = d.tenant_id
		 WHERE (? = '' OR d.tenant_id = ?)
		 ORDER BY d.created_at DESC`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	deviceOnlineMap := map[string]bool{}
	for dRows.Next() {
		var ds DeviceSnapshot
		var lastSeen, created, clientSeen, switched int64
		var enabled bool
		var appRaw string
		if err := dRows.Scan(&ds.ID, &ds.TenantID, &ds.TenantName, &ds.Name, &ds.OS, &ds.Arch, &ds.Hostname, &ds.Status, &lastSeen, &appRaw, &created, &clientSeen, &ds.LocalState, &enabled, &ds.ExclusiveCurrentID, &ds.ExclusiveLastSwitchReason, &switched, &ds.SignsIn, &ds.ActiveGrants, &ds.StandbyGrants, &ds.ReturningGrants); err != nil {
			dRows.Close()
			return snap, err
		}
		if switched > 0 {
			ds.ExclusiveLastSwitchAt = FormatTime(switched)
		}
		ds.LastSeenAt = FormatTime(lastSeen)
		ds.CreatedAt = FormatTime(created)
		ds.Hosting = ds.Status == "active" && onlineFn != nil && onlineFn(ds.ID)
		ds.Online = ds.Status == "active" && (ds.Hosting || lastSeen >= onlineCutoff)
		// Client reports are informational. Never infer a completed cleanup
		// from a stale report, a disabled dispatch flag or a closed websocket.
		if ds.Hosting || ds.Status != "active" {
			ds.LocalState = ""
		} else if clientSeen < onlineCutoff && ds.LocalState != "" {
			ds.LocalState = "unconfirmed"
		} else if ds.LocalState == "cleanup" && !enabled {
			ds.LocalState = "stopped_cleanup"
		}
		deviceOnlineMap[ds.ID] = ds.Online
		if ds.Online {
			snap.Summary.OnlineDevices++
		}
		if appRaw != "" {
			_ = json.Unmarshal([]byte(appRaw), &ds.AppInfo)
		}
		if ds.AppInfo.CodexHomes == nil {
			ds.AppInfo.CodexHomes = []string{}
		}
		snap.Devices = append(snap.Devices, ds)
	}
	if err := dRows.Err(); err != nil {
		return snap, err
	}
	autoSwitch := map[string]bool{} // active exclusive owners
	for _, ts := range snap.Tenants {
		if ts.UserKind == UserKindExclusive && ts.Status == "active" {
			autoSwitch[ts.ID] = ts.ExclusiveAutoSwitch
		}
	}
	type exclDelivery struct {
		accountID string
		ackGen    int64
		cardGen   int64
		lastPush  int64
		lastAck   int64
		status    string
	}
	exclByDevice := map[string]exclDelivery{}
	exRows, err := tx.Query(
		`SELECT g.device_id, g.account_id, g.last_ack_generation, `+deliveredVersionSQL("g", "x")+`, g.last_push_at, g.last_ack_at, g.status
		 FROM grants g
		 JOIN exclusive_accounts x ON x.id = g.account_id
		 WHERE (? = '' OR g.tenant_id = ?) AND g.status IN ('active','returning')`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for exRows.Next() {
		var devID string
		var d exclDelivery
		if err := exRows.Scan(&devID, &d.accountID, &d.ackGen, &d.cardGen, &d.lastPush, &d.lastAck, &d.status); err != nil {
			exRows.Close()
			return snap, err
		}
		exclByDevice[devID] = d
	}
	if err := exRows.Err(); err != nil {
		return snap, err
	}
	for i := range snap.Devices {
		ds := &snap.Devices[i]
		auto, exclusive := autoSwitch[ds.TenantID]
		if !exclusive {
			ds.ExclusiveCurrentID, ds.ExclusiveLastSwitchReason, ds.ExclusiveLastSwitchAt = "", "", ""
			continue
		}
		if ds.Status != "active" {
			ds.ExclusiveCurrentID = ""
			ds.ExclusiveDeliveryState = "revoked"
			continue
		}
		// The owner's list omits an expired selection that still decides the choice.
		choice, err := ownerChoiceTx(tx, ds.TenantID, ds.ID, ds.ExclusiveCurrentID, auto, byOwner[ds.TenantID], now)
		if err != nil {
			return snap, err
		}
		ds.ExclusiveCurrentID = choice.current
		ds.ExclusiveAllExhausted = auto && choice.exhausted
		ds.ExclusiveNeedsLogin = choice.locked
		if ds.ExclusiveCurrentID == "" {
			continue
		}
		del, hasDel := exclByDevice[ds.ID]
		switch {
		case hasDel && del.accountID == ds.ExclusiveCurrentID && del.status == GrantStatusActive && del.ackGen > 0 && del.ackGen == del.cardGen:
			ds.ExclusiveDeliveryState = "confirmed"
			ds.ExclusiveConfirmedAt = FormatTime(del.lastAck)
		case hasDel && del.accountID == ds.ExclusiveCurrentID && del.lastPush > 0:
			ds.ExclusiveDeliveryState = "pending_sync"
		default:
			ds.ExclusiveDeliveryState = "selected"
		}
	}
	if tenantID != "" {
		for i := range snap.Accounts {
			owner := &snap.Accounts[i].RefreshOwner
			if id, ok := strings.CutPrefix(*owner, "device:"); ok {
				if _, own := deviceOnlineMap[id]; !own {
					*owner = "leased_other"
				}
			}
		}
	}

	// Grants (active & returning first, then standby)
	gRows, err := tx.Query(
		`SELECT g.id, g.tenant_id, t.name, g.account_id, a.label, a.email, g.device_id, d.name,
		        g.kind, g.rental, g.status, g.starts_at, g.ends_at, g.last_ack_generation, g.last_push_at, g.via_pool, g.follow_pool_expiry
		 FROM grants g
		 JOIN tenants t ON t.id = g.tenant_id
		 JOIN accounts a ON a.id = g.account_id
		 JOIN devices d ON d.id = g.device_id
		 WHERE a.deleted_at=0 AND a.exclusive_id IS NULL AND (? = '' OR g.tenant_id = ?)
		   AND g.status IN ('active','standby','returning')
		 ORDER BY CASE g.status WHEN 'active' THEN 0 WHEN 'returning' THEN 1 ELSE 2 END, CASE WHEN g.ends_at = 0 THEN 1 ELSE 0 END, g.ends_at ASC`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for gRows.Next() {
		var gs GrantSnapshot
		var starts, ends, lastPush int64
		if err := gRows.Scan(&gs.ID, &gs.TenantID, &gs.TenantName, &gs.AccountID, &gs.AccountLabel, &gs.AccountEmail,
			&gs.DeviceID, &gs.DeviceName, &gs.Kind, &gs.Rental, &gs.Status, &starts, &ends, &gs.LastAckGeneration, &lastPush, &gs.ViaPool, &gs.FollowPoolExpiry); err != nil {
			gRows.Close()
			return snap, err
		}
		if tenantID != "" {
			gs.AccountLabel = TenantAccountName(gs.AccountEmail)
		}
		gs.DeviceOnline = deviceOnlineMap[gs.DeviceID]
		gs.StartsAt = FormatTime(starts)
		gs.EndsAt = FormatTime(ends)
		gs.LastPushAt = FormatTime(lastPush)
		snap.Summary.ActiveGrants++
		snap.Grants = append(snap.Grants, gs)
	}
	if err := gRows.Err(); err != nil {
		return snap, err
	}

	// Token events (platform only or visible accounts)
	if tenantID == "" {
		eRows, err := tx.Query(
			`SELECT e.id, e.account_id, CASE WHEN a.deleted_at<>0 THEN '已删除 · '||COALESCE(NULLIF(a.email,''),a.label) ELSE a.label END, e.generation, e.source, e.kind, e.detail, e.at
			 FROM token_events e JOIN accounts a ON a.id = e.account_id
			 WHERE a.exclusive_id IS NULL
			 ORDER BY e.at DESC, e.rowid DESC LIMIT 150`,
		)
		if err != nil {
			return snap, err
		}
		for eRows.Next() {
			var ev TokenEventView
			var at int64
			if err := eRows.Scan(&ev.ID, &ev.AccountID, &ev.AccountLabel, &ev.Generation, &ev.Source, &ev.Kind, &ev.Detail, &at); err != nil {
				eRows.Close()
				return snap, err
			}
			ev.Detail = s.sanitizeText(ev.Detail)
			ev.At = FormatTime(at)
			snap.TokenEvents = append(snap.TokenEvents, ev)
		}
		if err := eRows.Err(); err != nil {
			return snap, err
		}
	}

	// Audit logs are an administrator-only record. Tenant snapshots (portal,
	// desktop helper) always carry an empty list so no activity history leaks.
	if role == "platform" {
		snap.AuditLogs, _, err = s.auditLogsTx(tx, HistoryFilter{TenantID: tenantID, Limit: 200}, false)
		if err != nil {
			return snap, err
		}
	}
	if err := s.decorateSnapshotTx(tx, &snap, tenantID); err != nil {
		return snap, err
	}
	if selfIndex >= 0 {
		selfProfile := snap.Tenants[selfIndex]
		snap.SelfTenant = &selfProfile
		snap.Tenants = append(snap.Tenants[:selfIndex], snap.Tenants[selfIndex+1:]...)
		snap.Summary.TotalTenants = len(snap.Tenants)
	}
	return snap, nil
}

// auditRows appends the rows to out and closes them.
func (s *Store) auditRows(rows *sql.Rows, out []AuditLogView) ([]AuditLogView, error) {
	defer rows.Close()
	for rows.Next() {
		var lv AuditLogView
		var at int64
		if err := rows.Scan(&lv.ID, &lv.TenantID, &lv.Actor, &lv.Action, &lv.TargetType, &lv.TargetID, &lv.Detail, &at); err != nil {
			return out, err
		}
		lv.Detail = s.sanitizeText(lv.Detail)
		lv.At = FormatTime(at)
		out = append(out, lv)
	}
	return out, rows.Err()
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
