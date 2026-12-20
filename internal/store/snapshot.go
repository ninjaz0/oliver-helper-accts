package store

import (
	"database/sql"
	"encoding/json"
	"strings"
)

// DashboardSnapshot matches the GET /api/state contract in docs/api.md exactly.
type DashboardSnapshot struct {
	Role          string            `json:"role"`
	TenantID      string            `json:"tenantId"`
	ServerTime    string            `json:"serverTime"`
	AgentEndpoint string            `json:"agentEndpoint"`
	Summary       SummarySnapshot   `json:"summary"`
	Tenants       []TenantSnapshot  `json:"tenants"`
	Pools         []PoolSnapshot    `json:"pools"`
	Accounts      []AccountSnapshot `json:"accounts"`
	Devices       []DeviceSnapshot  `json:"devices"`
	Grants        []GrantSnapshot   `json:"grants"`
	TokenEvents   []TokenEventView  `json:"tokenEvents"`
	AuditLogs     []AuditLogView    `json:"auditLogs"`
	SwapRequests  []SwapRequestView `json:"swapRequests"`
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
}

type TenantSnapshot struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Username        string   `json:"username"`
	HasPassword     bool     `json:"hasPassword"`
	Status          string   `json:"status"`
	PlanName        string   `json:"planName"`
	MaxDevices      int      `json:"maxDevices"`
	MaxSharedGrants int      `json:"maxSharedGrants"`
	MaxLeases       int      `json:"maxLeases"`
	ExpiresAt       string   `json:"expiresAt"`
	PoolIDs         []string `json:"poolIds"`
	ActiveDevices   int      `json:"activeDevices"`
	ActiveShared    int      `json:"activeShared"`
	ActiveLeases    int      `json:"activeLeases"`
	CreatedAt       string   `json:"createdAt"`
	TenantModeSnapshot
}

type PoolSnapshot struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	AccountIDs  []string `json:"accountIds"`
	CreatedAt   string   `json:"createdAt"`

	ShowActiveUsers bool `json:"showActiveUsers"`
}

type AccountSnapshot struct {
	ID               string         `json:"id"`
	Label            string         `json:"label"`
	Email            string         `json:"email"`
	ChatGPTAccountID string         `json:"chatgptAccountId"`
	PlanType         string         `json:"planType"`
	DispatchMode     string         `json:"dispatchMode"`
	Mode             string         `json:"mode"`
	RefreshOwner     string         `json:"refreshOwner"`
	Generation       int64          `json:"generation"`
	ProxyURL         string         `json:"proxyUrl"`
	HasRefreshToken  bool           `json:"hasRefreshToken"`
	MaxShared        int            `json:"maxShared"`
	ActiveGrants     int            `json:"activeGrants"`
	ActiveUsers      int            `json:"activeUsers"`
	ATExpiresAt      string         `json:"atExpiresAt"`
	LastRefreshAt    string         `json:"lastRefreshAt"`
	LastError        string         `json:"lastError"`
	Quota            *QuotaSnapshot `json:"quota"`
	QuotaUpdatedAt   string         `json:"quotaUpdatedAt"`
	PoolIDs          []string       `json:"poolIds"`
	CreatedAt        string         `json:"createdAt"`
	AccountHealthSnapshot
}

type DeviceSnapshot struct {
	ID              string  `json:"id"`
	TenantID        string  `json:"tenantId"`
	TenantName      string  `json:"tenantName"`
	Name            string  `json:"name"`
	OS              string  `json:"os"`
	Arch            string  `json:"arch"`
	Hostname        string  `json:"hostname"`
	CertFingerprint string  `json:"certFingerprint"`
	Status          string  `json:"status"`
	Online          bool    `json:"online"`
	LastSeenAt      string  `json:"lastSeenAt"`
	AppInfo         AppInfo `json:"appInfo"`
	CreatedAt       string  `json:"createdAt"`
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
	Status            string `json:"status"`
	StartsAt          string `json:"startsAt"`
	EndsAt            string `json:"endsAt"`
	LastAckGeneration int64  `json:"lastAckGeneration"`
	LastPushAt        string `json:"lastPushAt"`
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
func (s *Store) BuildSnapshot(role, tenantID, agentEndpoint string, onlineFn func(deviceID string) bool) (DashboardSnapshot, error) {
	now := s.now().Unix()
	onlineCutoff := now - 45
	isOnline := func(deviceID, status string, lastSeen int64) bool {
		if status != "active" {
			return false
		}
		if onlineFn != nil && onlineFn(deviceID) {
			return true
		}
		return lastSeen >= onlineCutoff
	}

	snap := DashboardSnapshot{
		Role:          role,
		TenantID:      tenantID,
		ServerTime:    FormatTime(now),
		AgentEndpoint: agentEndpoint,
		Tenants:       []TenantSnapshot{},
		Pools:         []PoolSnapshot{},
		Accounts:      []AccountSnapshot{},
		Devices:       []DeviceSnapshot{},
		Grants:        []GrantSnapshot{},
		TokenEvents:   []TokenEventView{},
		AuditLogs:     []AuditLogView{},
		SwapRequests:  []SwapRequestView{},
	}

	// Scope membership and account data to the same SQLite snapshot.
	tx, err := s.db.Begin()
	if err != nil {
		return snap, err
	}
	defer tx.Rollback()
	// Map tenant -> pools and pool -> accounts
	tenantPools := map[string][]string{}
	rows, err := tx.Query(`SELECT tenant_id, pool_id FROM tenant_pools WHERE ?='' OR tenant_id=?`, tenantID, tenantID)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var tid, pid string
		if err := rows.Scan(&tid, &pid); err != nil {
			rows.Close()
			return snap, err
		}
		tenantPools[tid] = append(tenantPools[tid], pid)
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}
	poolAccounts := map[string][]string{}
	accountPools := map[string][]string{}
	rows, err = tx.Query(`SELECT pool_id, account_id FROM pool_accounts
		WHERE ?='' OR pool_id IN (SELECT pool_id FROM tenant_pools WHERE tenant_id=?)`, tenantID, tenantID)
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

	// Tenants
	tRows, err := tx.Query(
		`SELECT t.id, t.name, t.username, (t.password_hash <> ''), t.status, t.plan_name, t.max_devices, t.max_shared_grants, t.max_leases, t.expires_at, t.created_at,
		        (SELECT count(*) FROM devices d WHERE d.tenant_id=t.id AND d.status='active'),
		        (SELECT count(*) FROM grants g WHERE g.tenant_id=t.id AND g.kind='share' AND g.status IN ('active','standby','returning')),
		        (SELECT count(*) FROM grants g WHERE g.tenant_id=t.id AND g.kind='lease' AND g.status IN ('active','returning'))
		 FROM tenants t WHERE (? = '' OR t.id = ?) ORDER BY t.created_at DESC`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for tRows.Next() {
		var ts TenantSnapshot
		var exp, created int64
		if err := tRows.Scan(&ts.ID, &ts.Name, &ts.Username, &ts.HasPassword, &ts.Status, &ts.PlanName, &ts.MaxDevices, &ts.MaxSharedGrants, &ts.MaxLeases, &exp, &created,
			&ts.ActiveDevices, &ts.ActiveShared, &ts.ActiveLeases); err != nil {
			tRows.Close()
			return snap, err
		}
		ts.ExpiresAt = FormatTime(exp)
		ts.CreatedAt = FormatTime(created)
		ts.PoolIDs = nonNilStrings(tenantPools[ts.ID])
		snap.Tenants = append(snap.Tenants, ts)
	}
	if err := tRows.Err(); err != nil {
		return snap, err
	}
	snap.Summary.TotalTenants = len(snap.Tenants)

	// Pools
	var pRows *sql.Rows
	if tenantID == "" {
		pRows, err = tx.Query(`SELECT id, name, description, created_at FROM pools ORDER BY created_at DESC`)
	} else {
		pRows, err = tx.Query(`SELECT p.id, p.name, p.description, p.created_at FROM pools p JOIN tenant_pools tp ON tp.pool_id = p.id WHERE tp.tenant_id = ? ORDER BY p.created_at DESC`, tenantID)
	}
	if err != nil {
		return snap, err
	}
	for pRows.Next() {
		var ps PoolSnapshot
		var created int64
		if err := pRows.Scan(&ps.ID, &ps.Name, &ps.Description, &created); err != nil {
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
			        (SELECT count(DISTINCT g.tenant_id) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')),
			        a.at_expires_at, a.last_refresh_at, a.last_error, a.quota_json, a.quota_updated_at, a.created_at
			 FROM accounts a ORDER BY a.created_at DESC`,
		)
	} else {
		aRows, err = tx.Query(
			`SELECT a.id, a.label, a.email, a.chatgpt_account_id, a.plan_type, a.dispatch_mode, a.mode, a.refresh_owner, a.generation,
			        '', a.has_refresh_token, a.max_shared,
			        (SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.tenant_id=? AND g.status IN ('active','standby','returning')),
			        (SELECT count(DISTINCT g.tenant_id) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')),
			        a.at_expires_at, a.last_refresh_at, a.last_error, a.quota_json, a.quota_updated_at, a.created_at
			 FROM accounts a
			 WHERE a.id IN (
			   SELECT pa.account_id FROM pool_accounts pa JOIN tenant_pools tp ON tp.pool_id = pa.pool_id WHERE tp.tenant_id = ?
			   UNION SELECT single_account_id FROM tenants WHERE id = ? AND access_mode = 'single' AND single_account_id <> '')
			 ORDER BY a.created_at DESC`, tenantID, tenantID, tenantID,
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
			as.ProxyURL = s.redactProxy(as.ProxyURL)
			as.LastError = s.sanitizeText(as.LastError)
		} else {
			as.LastError = ""
			if as.Mode == ModeNeedsRelogin || as.Mode == ModeLeaseLost {
				as.LastError = "账号凭据异常，等待平台管理员处理"
			}
		}
		as.HasRefreshToken = hasRT != 0
		as.ATExpiresAt = FormatTime(atExp)
		as.LastRefreshAt = FormatTime(lastRef)
		as.QuotaUpdatedAt = FormatTime(qUpd)
		as.CreatedAt = FormatTime(created)
		as.PoolIDs = nonNilStrings(accountPools[as.ID])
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
			snap.Summary.SharedAccounts++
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
		`SELECT d.id, d.tenant_id, t.name, d.name, d.os, d.arch, d.hostname, d.cert_fingerprint, d.status, d.last_seen_at, d.app_info_json, d.created_at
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
		var fp sql.NullString
		var lastSeen, created int64
		var appRaw string
		if err := dRows.Scan(&ds.ID, &ds.TenantID, &ds.TenantName, &ds.Name, &ds.OS, &ds.Arch, &ds.Hostname, &fp, &ds.Status, &lastSeen, &appRaw, &created); err != nil {
			dRows.Close()
			return snap, err
		}
		ds.CertFingerprint = fp.String
		ds.LastSeenAt = FormatTime(lastSeen)
		ds.CreatedAt = FormatTime(created)
		ds.Online = isOnline(ds.ID, ds.Status, lastSeen)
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
		        g.kind, g.status, g.starts_at, g.ends_at, g.last_ack_generation, g.last_push_at
		 FROM grants g
		 JOIN tenants t ON t.id = g.tenant_id
		 JOIN accounts a ON a.id = g.account_id
		 JOIN devices d ON d.id = g.device_id
		 WHERE (? = '' OR g.tenant_id = ?)
		   AND g.status IN ('active','standby','returning')
		 ORDER BY CASE g.status WHEN 'active' THEN 0 WHEN 'returning' THEN 1 ELSE 2 END, g.ends_at ASC`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for gRows.Next() {
		var gs GrantSnapshot
		var starts, ends, lastPush int64
		if err := gRows.Scan(&gs.ID, &gs.TenantID, &gs.TenantName, &gs.AccountID, &gs.AccountLabel, &gs.AccountEmail,
			&gs.DeviceID, &gs.DeviceName, &gs.Kind, &gs.Status, &starts, &ends, &gs.LastAckGeneration, &lastPush); err != nil {
			gRows.Close()
			return snap, err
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
			`SELECT e.id, e.account_id, a.label, e.generation, e.source, e.kind, e.detail, e.at
			 FROM token_events e JOIN accounts a ON a.id = e.account_id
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

	// Audit logs
	lRows, err := tx.Query(
		`SELECT id, tenant_id, actor, action, target_type, target_id, detail, at
		 FROM audit_logs WHERE (? = '' OR tenant_id = ?)
		 ORDER BY at DESC, rowid DESC LIMIT 200`, tenantID, tenantID,
	)
	if err != nil {
		return snap, err
	}
	for lRows.Next() {
		var lv AuditLogView
		var at int64
		if err := lRows.Scan(&lv.ID, &lv.TenantID, &lv.Actor, &lv.Action, &lv.TargetType, &lv.TargetID, &lv.Detail, &at); err != nil {
			lRows.Close()
			return snap, err
		}
		lv.Detail = s.sanitizeText(lv.Detail)
		lv.At = FormatTime(at)
		snap.AuditLogs = append(snap.AuditLogs, lv)
	}
	if err := lRows.Err(); err != nil {
		return snap, err
	}
	if err := s.decorateSnapshotTx(tx, &snap, tenantID); err != nil {
		return snap, err
	}
	return snap, nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
