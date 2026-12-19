package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// AccountUpsertInput holds metadata + decrypted tokens to create or re-auth an account.
type AccountUpsertInput struct {
	ReauthAccountID  string // non-empty when re-authenticating an existing account
	Label            string
	Email            string
	ChatGPTAccountID string
	ChatGPTUserID    string
	OrgID            string
	PlanType         string
	ProxyURL         string
	MaxShared        int
	SetMaxShared     bool
	ForceRefresh     bool // coordinator option for imported credentials
	ATExpiresAt      int64
	Bundle           vault.TokenBundle
	SourceKind       string // "login" | "import" | "relogin"
	Detail           string
	Actor            string
}

func (s *Store) rtFingerprint(bundle vault.TokenBundle) string {
	if !bundle.HasRefreshToken() {
		return ""
	}
	return s.vault.Fingerprint("rt", strings.TrimSpace(bundle.RefreshToken))
}

var (
	errAccountManaged = fmt.Errorf("%w: 该账号已托管，请使用“重新登录”", ErrConflict)
	errNotServerToken = fmt.Errorf("%w: 当前刷新权不在服务端，请使用全新登录凭据", ErrConflict)
)

func accountWriteError(err error) error {
	if err != nil && (strings.Contains(err.Error(), "UNIQUE constraint failed: accounts.rt_fingerprint") ||
		strings.Contains(err.Error(), "UNIQUE constraint failed: accounts.chatgpt_account_id")) {
		return errAccountManaged
	}
	return err
}

func checkReauthIdentity(oldAccount, oldUser, newAccount, newUser string) error {
	if (oldAccount != "" && oldAccount != newAccount) || (oldUser != "" && oldUser != newUser) {
		return fmt.Errorf("%w: 重新登录的上游账号身份与原账号不一致", ErrConflict)
	}
	return nil
}

// CheckAccountImport protects an already managed refresh token from being
// consumed by a forced import. UpsertAccount rechecks at the write boundary.
func (s *Store) CheckAccountImport(in AccountUpsertInput) error {
	fp := s.rtFingerprint(in.Bundle)
	if in.ReauthAccountID != "" {
		var account, user, owner, oldFP string
		err := s.db.QueryRow(`SELECT chatgpt_account_id, chatgpt_user_id, refresh_owner, rt_fingerprint
			FROM accounts WHERE id=?`, in.ReauthAccountID).Scan(&account, &user, &owner, &oldFP)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if owner != RefreshOwnerServer && fp != "" && fp == oldFP {
			return errNotServerToken
		}
		// RT-only imports may learn the identity during refresh. Require a
		// full match at commit, and reject known contradictions up front.
		if in.ChatGPTAccountID == "" {
			account = ""
		}
		if in.ChatGPTUserID == "" {
			user = ""
		}
		if err := checkReauthIdentity(account, user, in.ChatGPTAccountID, in.ChatGPTUserID); err != nil {
			return err
		}
	}
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE id<>? AND
		((rt_fingerprint<>'' AND rt_fingerprint=?) OR
		 (chatgpt_account_id<>'' AND chatgpt_user_id<>'' AND chatgpt_account_id=? AND chatgpt_user_id=?)))`,
		in.ReauthAccountID, fp, in.ChatGPTAccountID, in.ChatGPTUserID).Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		return errAccountManaged
	}
	return nil
}

// UpsertAccount creates a new managed account or re-authenticates an existing one.
// On re-auth, it returns any previous refresh_token (for best-effort upstream revocation)
// and any device IDs whose grants were invalidated (for push wipe).
func (s *Store) UpsertAccount(in AccountUpsertInput) (accountID string, prevRT string, wipedDevices []string, err error) {
	now := s.now().Unix()
	if in.MaxShared <= 0 {
		in.MaxShared = 5
	}
	if in.MaxShared > 1000 {
		in.MaxShared = 1000
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		if in.Email != "" {
			label = in.Email
		} else {
			label = "ChatGPT 账号"
		}
	}
	if in.ChatGPTAccountID == "" {
		in.ChatGPTAccountID = in.Bundle.ChatGPTAccountID
	}
	if in.Bundle.ChatGPTAccountID != "" && in.Bundle.ChatGPTAccountID != in.ChatGPTAccountID {
		return "", "", nil, fmt.Errorf("%w: 凭据账号身份不一致", ErrConflict)
	}
	in.Bundle.ChatGPTAccountID = in.ChatGPTAccountID
	in.Bundle.RefreshToken = strings.TrimSpace(in.Bundle.RefreshToken)
	fp := s.rtFingerprint(in.Bundle)
	if in.Bundle.AuthMode == "" {
		in.Bundle.AuthMode = "chatgpt"
	}

	tx, err := s.db.Begin()
	if err != nil {
		return "", "", nil, err
	}
	defer tx.Rollback()

	if in.ReauthAccountID != "" {
		accountID = in.ReauthAccountID
		var existingEnc []byte
		var gen int64
		var curLabel, curProxy, oldAccount, oldUser, oldOwner, oldFP string
		var curMax int
		err = tx.QueryRow(
			`SELECT enc_tokens, generation, label, proxy_url, max_shared, chatgpt_account_id, chatgpt_user_id, refresh_owner, rt_fingerprint FROM accounts WHERE id = ?`,
			accountID,
		).Scan(&existingEnc, &gen, &curLabel, &curProxy, &curMax, &oldAccount, &oldUser, &oldOwner, &oldFP)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil, ErrNotFound
		}
		if err != nil {
			return "", "", nil, err
		}
		if err := checkReauthIdentity(oldAccount, oldUser, in.ChatGPTAccountID, in.ChatGPTUserID); err != nil {
			return "", "", nil, err
		}
		if oldOwner != RefreshOwnerServer && fp != "" && fp == oldFP {
			return "", "", nil, errNotServerToken
		}
		if oldBundle, decErr := s.vault.Decrypt(accountID, existingEnc); decErr != nil {
			log.Printf("account %s: previous credentials unreadable during re-login, cannot revoke previous token", accountID)
		} else if oldBundle.HasRefreshToken() && oldBundle.RefreshToken != in.Bundle.RefreshToken && s.rtFingerprint(oldBundle) != fp {
			prevRT = oldBundle.RefreshToken
		}
		if strings.TrimSpace(in.Label) == "" {
			label = curLabel
		}
		if in.ProxyURL == "" || in.ProxyURL == s.redactProxy(curProxy) {
			in.ProxyURL = curProxy
		}
		if !in.SetMaxShared {
			in.MaxShared = curMax
		}
		sealed, err := s.vault.Encrypt(accountID, in.Bundle)
		if err != nil {
			return "", "", nil, err
		}

		// Collect devices holding active/returning grants so caller can send wipe commands.
		rows, err := tx.Query(`SELECT device_id FROM grants WHERE account_id = ? AND status IN ('active','returning')`, accountID)
		if err != nil {
			return "", "", nil, err
		}
		for rows.Next() {
			var did string
			if err := rows.Scan(&did); err != nil {
				rows.Close()
				return "", "", nil, err
			}
			wipedDevices = append(wipedDevices, did)
		}
		if err := rows.Err(); err != nil {
			return "", "", nil, err
		}

		if _, err := tx.Exec(`UPDATE grants SET status = 'revoked' WHERE account_id = ? AND status IN ('active','returning')`, accountID); err != nil {
			return "", "", nil, err
		}
		nextGen := gen + 1
		if _, err := tx.Exec(
			`UPDATE accounts
			 SET label=?, email=?, chatgpt_account_id=?, chatgpt_user_id=?, org_id=?, plan_type=?,
			     mode=?, refresh_owner=?, generation=?, proxy_url=?, has_refresh_token=?, max_shared=?,
			     at_expires_at=?, last_refresh_at=?, last_error='', enc_tokens=?, rt_fingerprint=?, updated_at=?
			 WHERE id=?`,
			label, in.Email, in.ChatGPTAccountID, in.ChatGPTUserID, in.OrgID, in.PlanType,
			ModeIdle, RefreshOwnerServer, nextGen, strings.TrimSpace(in.ProxyURL), boolToInt(in.Bundle.HasRefreshToken()), in.MaxShared,
			in.ATExpiresAt, now, sealed, fp, now, accountID,
		); err != nil {
			return "", "", nil, accountWriteError(err)
		}
		kind := in.SourceKind
		if kind == "" {
			kind = "relogin"
		}
		detail := in.Detail
		if detail == "" {
			detail = fmt.Sprintf("重新登录成功，恢复为 IDLE (Gen #%d)", nextGen)
		}
		if err := s.recordTokenEventTx(tx, accountID, nextGen, "admin", kind, detail, now); err != nil {
			return "", "", nil, err
		}
		if err := s.recordAuditTx(tx, "", in.Actor, "账号重新登录", "account", accountID, label, now); err != nil {
			return "", "", nil, err
		}
		return accountID, prevRT, wipedDevices, tx.Commit()
	}

	accountID = NewID("acc")
	sealed, err := s.vault.Encrypt(accountID, in.Bundle)
	if err != nil {
		return "", "", nil, err
	}
	if _, err := tx.Exec(
		`INSERT INTO accounts(
			id, label, email, chatgpt_account_id, chatgpt_user_id, org_id, plan_type,
			mode, refresh_owner, generation, proxy_url, has_refresh_token, max_shared,
			at_expires_at, last_refresh_at, last_error, quota_json, quota_updated_at,
			enc_tokens, rt_fingerprint, created_at, updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'','',0,?,?,?,?)`,
		accountID, label, in.Email, in.ChatGPTAccountID, in.ChatGPTUserID, in.OrgID, in.PlanType,
		ModeIdle, RefreshOwnerServer, int64(1), strings.TrimSpace(in.ProxyURL), boolToInt(in.Bundle.HasRefreshToken()), in.MaxShared,
		in.ATExpiresAt, now, sealed, fp, now, now,
	); err != nil {
		return "", "", nil, accountWriteError(err)
	}
	kind := in.SourceKind
	if kind == "" {
		kind = "login"
	}
	detail := in.Detail
	if detail == "" {
		detail = fmt.Sprintf("接入成功 (%s)", in.Email)
	}
	if err := s.recordTokenEventTx(tx, accountID, 1, "admin", kind, detail, now); err != nil {
		return "", "", nil, err
	}
	if err := s.recordAuditTx(tx, "", in.Actor, "接入账号", "account", accountID, fmt.Sprintf("%s (%s)", label, in.Email), now); err != nil {
		return "", "", nil, err
	}
	return accountID, "", nil, tx.Commit()
}

// GetAccount loads an account row including encrypted token blob.
func (s *Store) GetAccount(id string) (Account, error) {
	return getAccount(s.db, id)
}

func getAccount(q interface{ QueryRow(string, ...any) *sql.Row }, id string) (Account, error) {
	var a Account
	var hasRT int
	err := q.QueryRow(
		`SELECT id, label, email, chatgpt_account_id, chatgpt_user_id, org_id, plan_type,
		        mode, refresh_owner, generation, proxy_url, has_refresh_token, max_shared,
		        at_expires_at, last_refresh_at, last_error, quota_json, quota_updated_at,
		        enc_tokens, created_at, updated_at
		 FROM accounts WHERE id = ?`, id,
	).Scan(
		&a.ID, &a.Label, &a.Email, &a.ChatGPTAccountID, &a.ChatGPTUserID, &a.OrgID, &a.PlanType,
		&a.Mode, &a.RefreshOwner, &a.Generation, &a.ProxyURL, &hasRT, &a.MaxShared,
		&a.ATExpiresAt, &a.LastRefreshAt, &a.LastError, &a.QuotaJSON, &a.QuotaUpdatedAt,
		&a.EncTokens, &a.CreatedAt, &a.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	a.HasRefreshToken = hasRT != 0
	return a, err
}

// GetAccountTokens decrypts and returns an account's TokenBundle alongside its metadata.
func (s *Store) GetAccountTokens(id string) (Account, vault.TokenBundle, error) {
	a, err := s.GetAccount(id)
	if err != nil {
		return a, vault.TokenBundle{}, err
	}
	b, err := s.vault.Decrypt(a.ID, a.EncTokens)
	return a, b, err
}

// UpdateAccountMeta updates editable settings on an account.
func (s *Store) UpdateAccountMeta(id, label, proxyURL string, maxShared int, poolIDs []string, actor string) error {
	label = strings.TrimSpace(label)
	if label == "" || len([]rune(label)) > 64 {
		return fmt.Errorf("%w: 账号标签需为 1-64 个字符", ErrInvalid)
	}
	if maxShared < 1 || maxShared > 1000 {
		return fmt.Errorf("%w: 共享上限须为 1-1000", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// A snapshot only exposes the proxy origin. Preserve hidden credentials
	// when the administrator submits an unchanged proxy field.
	var curProxy string
	if err := tx.QueryRow(`SELECT proxy_url FROM accounts WHERE id=?`, id).Scan(&curProxy); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if strings.TrimSpace(proxyURL) == s.redactProxy(curProxy) {
		proxyURL = curProxy
	}
	res, err := tx.Exec(`UPDATE accounts SET label=?, proxy_url=?, max_shared=?, updated_at=? WHERE id=?`,
		label, strings.TrimSpace(proxyURL), maxShared, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if poolIDs != nil {
		if _, err := tx.Exec(`DELETE FROM pool_accounts WHERE account_id = ?`, id); err != nil {
			return err
		}
		for _, pid := range poolIDs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO pool_accounts(pool_id, account_id) VALUES(?,?)`, pid, id); err != nil {
				if isForeignKeyErr(err) {
					return fmt.Errorf("%w: 指定的账号池不存在", ErrInvalid)
				}
				return err
			}
		}
	}
	if err := s.recordAuditTx(tx, "", actor, "更新账号配置", "account", id, label, now); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteAccount deletes an account if it has no active/returning grants.
func (s *Store) DeleteAccount(id, actor string) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var label string
	if err := tx.QueryRow(`SELECT label FROM accounts WHERE id=?`, id).Scan(&label); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	var active int
	if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE account_id=? AND status IN ('active','returning')`, id).Scan(&active); err != nil {
		return err
	}
	if active > 0 {
		return fmt.Errorf("%w: 账号存在活跃授权或归还中租约，请先收回", ErrConflict)
	}
	if _, err := tx.Exec(`DELETE FROM accounts WHERE id=?`, id); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, "", actor, "删除账号", "account", id, label, now); err != nil {
		return err
	}
	return tx.Commit()
}

// CommitServerRefresh atomically saves a server-side token refresh using CAS on generation and refresh_owner='server'.
func (s *Store) CommitServerRefresh(accountID string, expectedGen int64, bundle vault.TokenBundle, email, chatgptAccID, planType string, atExpiresAt int64, detail string) (int64, error) {
	now := s.now().Unix()
	sealed, err := s.vault.Encrypt(accountID, bundle)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	nextGen := expectedGen + 1
	res, err := tx.Exec(
		`UPDATE accounts
		 SET enc_tokens=?, rt_fingerprint=?, generation=?, has_refresh_token=?, at_expires_at=?, last_refresh_at=?, last_error='',
		     email=CASE WHEN ?<>'' THEN ? ELSE email END,
		     chatgpt_account_id=CASE WHEN ?<>'' THEN ? ELSE chatgpt_account_id END,
		     plan_type=CASE WHEN ?<>'' THEN ? ELSE plan_type END,
		     updated_at=?
		 WHERE id=? AND generation=? AND refresh_owner=? AND mode IN ('idle','shared')`,
		sealed, s.rtFingerprint(bundle), nextGen, boolToInt(bundle.HasRefreshToken()), atExpiresAt, now,
		email, email, chatgptAccID, chatgptAccID, planType, planType,
		now, accountID, expectedGen, RefreshOwnerServer,
	)
	if err != nil {
		return 0, accountWriteError(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, ErrGenerationConflict
	}
	if detail == "" {
		detail = fmt.Sprintf("服务端续签成功 (Gen #%d)", nextGen)
	}
	if err := s.recordTokenEventTx(tx, accountID, nextGen, RefreshOwnerServer, "refresh", detail, now); err != nil {
		return 0, err
	}
	return nextGen, tx.Commit()
}

// MarkAccountNeedsRelogin never lets a delayed OAuth failure quarantine a new login.
func (s *Store) MarkAccountNeedsRelogin(accountID string, expectedGen int64, reason string) error {
	now := s.now().Unix()
	reason = s.sanitizeText(reason)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gen int64
	var label string
	err = tx.QueryRow(`UPDATE accounts SET mode=?, last_error=?, updated_at=?
		WHERE id=? AND refresh_owner='server' AND (?<=0 OR generation=?)
		RETURNING generation, label`, ModeNeedsRelogin, reason, now, accountID, expectedGen, expectedGen).Scan(&gen, &label)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrGenerationConflict
	}
	if err != nil {
		return err
	}
	if err := s.recordTokenEventTx(tx, accountID, gen, RefreshOwnerServer, "error", reason, now); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, "", "scheduler", "账号需重新登录", "account", accountID, fmt.Sprintf("%s: %s", label, reason), now); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordAccountTransientError records a non-terminal refresh error for this generation only.
func (s *Store) RecordAccountTransientError(accountID string, expectedGen int64, reason string) error {
	res, err := s.db.Exec(`UPDATE accounts SET last_error=?, updated_at=? WHERE id=? AND refresh_owner='server'
		AND (?<=0 OR generation=?)`, s.sanitizeText(reason), s.now().Unix(), accountID, expectedGen, expectedGen)
	return requireOne(res, err)
}

func requireOne(res sql.Result, err error) error {
	if err != nil {
		return accountWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrGenerationConflict
	}
	return nil
}

// MarkAccountLeaseLost transitions a leased account to lease_lost and revokes its active lease grant.
// Returns the deviceID that held the lease (if any) so the hub can queue a wipe/revoke notification.
func (s *Store) MarkAccountLeaseLost(accountID, reason, actor string) (string, error) {
	now := s.now().Unix()
	if strings.TrimSpace(reason) == "" {
		reason = "租约设备失联或被管理员强制标记失联"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var mode, label string
	var gen int64
	if err := tx.QueryRow(`SELECT mode, label, generation FROM accounts WHERE id=?`, accountID).Scan(&mode, &label, &gen); errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	if mode != ModeLeased {
		return "", fmt.Errorf("%w: 仅独占租约中的账号可标记为失联", ErrConflict)
	}
	var deviceID, tenantID string
	_ = tx.QueryRow(`SELECT device_id, tenant_id FROM grants WHERE account_id=? AND kind='lease' AND status IN ('active','returning') LIMIT 1`, accountID).Scan(&deviceID, &tenantID)
	if _, err := tx.Exec(`UPDATE grants SET status='revoked' WHERE account_id=? AND status IN ('active','returning')`, accountID); err != nil {
		return "", err
	}
	// Set refresh_owner to 'none' so scheduler never touches the possibly-compromised RT until admin re-logins.
	if _, err := tx.Exec(
		`UPDATE accounts SET mode=?, refresh_owner=?, last_error=?, updated_at=? WHERE id=?`,
		ModeLeaseLost, RefreshOwnerNone, truncateErr(reason), now, accountID,
	); err != nil {
		return "", err
	}
	if err := s.recordTokenEventTx(tx, accountID, gen, actor, "error", "租约失联: "+truncateErr(reason), now); err != nil {
		return "", err
	}
	if err := s.recordAuditTx(tx, tenantID, actor, "标记租约失联", "account", accountID, fmt.Sprintf("%s: %s", label, truncateErr(reason)), now); err != nil {
		return "", err
	}
	return deviceID, tx.Commit()
}

// SaveAccountQuota stores the latest /backend-api/wham/usage snapshot.
func (s *Store) SaveAccountQuota(accountID string, q QuotaSnapshot) error {
	now := s.now().Unix()
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE accounts SET quota_json=?, quota_updated_at=?, updated_at=? WHERE id=?`,
		string(raw), now, now, accountID)
	return err
}

// ListRefreshCandidates returns server-owned idle/shared accounts that have a real RT
// whose AT is within max(lead, TTL/3), or has unknown expiry and has cooled down.
func (s *Store) ListRefreshCandidates(refreshLeadSeconds int64) ([]Account, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(
		`SELECT id, label, email, chatgpt_account_id, chatgpt_user_id, org_id, plan_type,
		        mode, refresh_owner, generation, proxy_url, has_refresh_token, max_shared,
		        at_expires_at, last_refresh_at, last_error, quota_json, quota_updated_at,
		        enc_tokens, created_at, updated_at
		 FROM accounts
		 WHERE refresh_owner = ? AND mode IN ('idle','shared') AND has_refresh_token = 1
		   AND ((at_expires_at = 0 AND last_refresh_at <= ?)
		        OR (at_expires_at > 0 AND at_expires_at - ? <= MAX(?, (at_expires_at - last_refresh_at) / 3)))`,
		RefreshOwnerServer, now-600, now, refreshLeadSeconds,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

// ListQuotaCandidates returns accounts eligible for /wham/usage polling.
func (s *Store) ListQuotaCandidates(staleSeconds int64) ([]Account, error) {
	cutoff := s.now().Unix() - staleSeconds
	rows, err := s.db.Query(
		`SELECT id, label, email, chatgpt_account_id, chatgpt_user_id, org_id, plan_type,
		        mode, refresh_owner, generation, proxy_url, has_refresh_token, max_shared,
		        at_expires_at, last_refresh_at, last_error, quota_json, quota_updated_at,
		        enc_tokens, created_at, updated_at
		 FROM accounts
		 WHERE mode IN ('idle','shared','leased') AND (quota_updated_at = 0 OR quota_updated_at <= ?)`,
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

func scanAccounts(rows *sql.Rows) ([]Account, error) {
	var out []Account
	for rows.Next() {
		var a Account
		var hasRT int
		if err := rows.Scan(
			&a.ID, &a.Label, &a.Email, &a.ChatGPTAccountID, &a.ChatGPTUserID, &a.OrgID, &a.PlanType,
			&a.Mode, &a.RefreshOwner, &a.Generation, &a.ProxyURL, &hasRT, &a.MaxShared,
			&a.ATExpiresAt, &a.LastRefreshAt, &a.LastError, &a.QuotaJSON, &a.QuotaUpdatedAt,
			&a.EncTokens, &a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			return nil, err
		}
		a.HasRefreshToken = hasRT != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

func truncateErr(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 240 {
		return string(r[:240])
	}
	return s
}
