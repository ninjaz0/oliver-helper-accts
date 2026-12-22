package store

import (
	"cmp"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

var errExclusiveIdentity = fmt.Errorf("%w: 该账号已存在于独享账号中", ErrConflict)

const ExclusiveSampleTTL = 60

const (
	// DefaultServiceDays is how long a card serves its owner after delivery.
	DefaultServiceDays = 28
	// stockEndsAt marks a card whose service has not started. Maintenance
	// treats it as live, and delivery replaces it with the real end.
	stockEndsAt = 253402300799
)

// ExclusiveInput is accepted only by the administrator's add endpoint.
type ExclusiveInput struct {
	Line       string `json:"line"`
	Email      string `json:"email"`
	Password   string `json:"password"`
	TOTPSecret string `json:"totpSecret"`
	ValidDays  int64  `json:"validDays"`
}

func (ExclusiveInput) String() string   { return "[REDACTED ExclusiveInput]" }
func (ExclusiveInput) GoString() string { return "[REDACTED ExclusiveInput]" }

func (in *ExclusiveInput) validate(now int64) error {
	if in.ValidDays == 0 {
		in.ValidDays = DefaultServiceDays
	}
	if in.ValidDays < 1 || in.ValidDays > (253402300799-now)/86400 {
		return fmt.Errorf("%w: 有效天数必须为正整数，到期年份不能超过 9999", ErrInvalid)
	}
	if in.Line != "" {
		// A single trailing line ending is common when copying a spreadsheet row.
		in.Line = strings.TrimSuffix(strings.TrimSuffix(in.Line, "\n"), "\r")
		pieces := strings.Split(in.Line, "----")
		if len(pieces) != 3 || strings.ContainsAny(in.Line, "\r\n") || in.Email != "" || in.Password != "" || in.TOTPSecret != "" {
			return fmt.Errorf("%w: 请只粘贴一行账号----密码----2FA密钥，包含额外分隔符时请分栏填写", ErrInvalid)
		}
		in.Email, in.Password, in.TOTPSecret = pieces[0], pieces[1], pieces[2]
		in.Line = ""
	}
	in.Email = strings.TrimSpace(in.Email)
	addr, err := mail.ParseAddress(in.Email)
	if err != nil || addr.Address != in.Email || len(in.Email) > 254 || strings.ContainsAny(in.Email, "\r\n") {
		return fmt.Errorf("%w: 请输入有效的账号邮箱", ErrInvalid)
	}
	if len(in.Password) > 4096 || strings.TrimSpace(in.Password) == "" || strings.IndexFunc(in.Password, unicode.IsControl) >= 0 || strings.ContainsRune(in.Password, utf8.RuneError) {
		return fmt.Errorf("%w: 密码不能为空、过长或包含控制字符", ErrInvalid)
	}
	seed := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(in.TOTPSecret), " ", ""))
	enc := base32.StdEncoding
	if !strings.HasSuffix(seed, "=") {
		enc = enc.WithPadding(base32.NoPadding)
	}
	data, err := enc.DecodeString(seed)
	defer clear(data)
	if err != nil || len(data) < 10 || len(data) > 128 || enc.EncodeToString(data) != seed {
		return fmt.Errorf("%w: 请输入有效的 Base32 验证器密钥，请勿填写当期验证码", ErrInvalid)
	}
	in.TOTPSecret = strings.TrimRight(seed, "=")
	return nil
}

func (s *Store) CreateExclusive(in ExclusiveInput, actor string) (string, error) {
	return s.CreateExclusiveDraft(in, actor, nil)
}

func (s *Store) CreateExclusiveDraft(in ExclusiveInput, actor string, guard *LoginGuard) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if guard != nil {
		if err := guard.check(tx, "", now); err != nil {
			return "", err
		}
	}
	if err = in.validate(now); err != nil {
		return "", err
	}
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE deleted_at=0 AND trim(email)=? COLLATE NOCASE)`, in.Email).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "", fmt.Errorf("%w: 该邮箱已在原账号列表中，请先核对归属", ErrConflict)
	}
	id := NewID("exc")
	sealed, err := s.vault.SealExclusiveProfile(id, in.Email, in.Password, in.TOTPSecret)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(`INSERT INTO exclusive_accounts(id,email,enc_profile,created_at,ends_at,service_days) VALUES(?,?,?,?,?,?)`, id, in.Email, sealed, now, int64(stockEndsAt), in.ValidDays)
	if err != nil {
		return "", exclusiveWriteErr(err)
	}
	if err = s.recordAuditTx(tx, "", actor, "exclusive.add", "exclusive", id, "独享账号已添加，等待授权", now); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func exclusiveWriteErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: exclusive_accounts.") {
		return errExclusiveIdentity
	}
	return accountWriteError(err)
}

// ExclusiveCard contains display-only metadata. No login material or provider
// identity claims are serialized into the shared dashboard snapshot.
type ExclusiveCard struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	PlanType  string `json:"planType"`
	TenantID  string `json:"tenantId,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	// EndsAt is empty until the card is delivered and its service starts.
	EndsAt          string            `json:"endsAt"`
	ServiceDays     int64             `json:"serviceDays"`
	Status          string            `json:"status"`
	Quota           []ExclusiveWindow `json:"quota,omitempty"`
	AutoCandidate   bool              `json:"autoCandidate"`
	QuotaValidUntil string            `json:"quotaValidUntil,omitempty"`
	QuotaUpdatedAt  string            `json:"quotaUpdatedAt,omitempty"`
	QuotaError      string            `json:"quotaError,omitempty"`
	SampleID        string            `json:"sampleId,omitempty"`
	CanAssign       bool              `json:"canAssign,omitempty"`
	CanDiscard      bool              `json:"canDiscard,omitempty"`
	IsCurrent       bool              `json:"isCurrent,omitempty"`
	Generation      int64             `json:"-"`
	AccountID       string            `json:"-"`
	UserID          string            `json:"-"`
	ATExpiresAt     int64             `json:"-"`
	AuthorizedAt    int64             `json:"-"`

	sampledAt int64
	endsUnix  int64
	hasSample bool
}

type ExclusiveWindow struct {
	Seconds   int64   `json:"seconds"`
	Remaining float64 `json:"remaining"`
	ResetAt   string  `json:"resetAt,omitempty"`
}

func ExclusivePlan(name string) string {
	switch strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(name))) {
	case "plus":
		return "plus"
	case "pro", "prolite", "promax", "pro100", "pro200", "pro500":
		return "pro"
	default:
		return ""
	}
}

// Match windows by duration, never by position or the allowed/limit flags.
func exclusiveWindows(plan string, q QuotaSnapshot, now int64) ([]ExclusiveWindow, string) {
	if plan != "plus" && plan != "pro" {
		return nil, "未识别到 Plus 或 Pro 套餐"
	}
	var out []ExclusiveWindow
	for _, sec := range []int64{18000, 604800} {
		if sec == 18000 && plan == "pro" {
			continue
		}
		primary := q.HasPrimaryWindow && q.PrimaryWindowSeconds == sec
		secondary := q.HasSecondaryWindow && q.SecondaryWindowSeconds == sec
		if primary == secondary {
			return nil, "必需的额度窗口缺失或重复"
		}
		used, reset := q.PrimaryUsedPercent, q.PrimaryResetAt
		if secondary {
			used, reset = q.SecondaryUsedPercent, q.SecondaryResetAt
		}
		if used < 0 || used > 100 || math.IsNaN(used) {
			return nil, "额度百分比无效"
		}
		if reset != "" {
			when, err := time.Parse(time.RFC3339, reset)
			if err != nil || when.Unix() <= now {
				return nil, "额度窗口已重置或时间无效，请重新核验"
			}
		}
		out = append(out, ExclusiveWindow{Seconds: sec, Remaining: 100 - used, ResetAt: reset})
	}
	return out, ""
}

const exclusiveColumns = `id,email,plan_type,COALESCE(tenant_id,''),created_at,ends_at,chatgpt_account_id,chatgpt_user_id,
generation,at_expires_at,authorized_at,needs_relogin,login_verified,quota_json,quota_updated_at,quota_error,sample_id,service_days`

func scanExclusive(row interface{ Scan(...any) error }, now int64) (ExclusiveCard, error) {
	var a ExclusiveCard
	var created, ends, sampled int64
	var raw string
	var relogin bool
	err := row.Scan(&a.ID, &a.Email, &a.PlanType, &a.TenantID, &created, &ends, &a.AccountID, &a.UserID, &a.Generation, &a.ATExpiresAt, &a.AuthorizedAt, &relogin, new(any), &raw, &sampled, &a.QuotaError, &a.SampleID, &a.ServiceDays)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.sampledAt, a.endsUnix, a.hasSample = sampled, ends, a.SampleID != ""
	a.CreatedAt, a.EndsAt, a.QuotaUpdatedAt = FormatTime(created), serviceEnd(ends), FormatTime(sampled)
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &a.Quota); err != nil {
			return a, err
		}
		valid := a.Quota[:0]
		for _, w := range a.Quota {
			if w.ResetAt != "" {
				if t, e := time.Parse(time.RFC3339, w.ResetAt); e != nil || t.Unix() <= now {
					if a.QuotaError == "" {
						a.QuotaError = "额度已重置，请重新核验"
					}
					continue
				}
			}
			valid = append(valid, w)
		}
		a.Quota = valid
	}
	switch {
	case ends <= now:
		a.Status = "expired"
	case a.Generation == 0:
		a.Status = "pending"
	case relogin:
		a.Status = "needs_relogin"
	case a.TenantID != "":
		a.Status = "assigned"
	case a.ATExpiresAt <= now:
		// The scheduler renews it. The card cannot be delivered meanwhile.
		a.Status = "renewing"
	default:
		a.Status = "ready"
		a.CanAssign = true
	}
	reason, trusted := a.quotaState(now)
	a.AutoCandidate = trusted && reason == ""
	if trusted || a.CanAssign && sampled > 0 {
		deadline := min(sampled+ExclusiveSampleTTL, ends, a.ATExpiresAt)
		for _, w := range a.Quota {
			if w.ResetAt != "" {
				if t, e := time.Parse(time.RFC3339, w.ResetAt); e == nil && t.Unix() > 0 && t.Unix() < deadline {
					deadline = t.Unix()
				}
			}
		}
		a.QuotaValidUntil = FormatTime(deadline)
	}
	if !a.CanAssign {
		a.SampleID = ""
	}
	a.CanDiscard = a.Generation == 0 && a.TenantID == ""
	return a, nil
}

// serviceEnd hides the placeholder of a card that is still in stock.
func serviceEnd(ends int64) string {
	if ends == stockEndsAt {
		return ""
	}
	return FormatTime(ends)
}

func (s *Store) Exclusive(id string) (ExclusiveCard, error) {
	a, err := scanExclusive(s.db.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), s.Now().Unix())
	if errors.Is(err, ErrNotFound) {
		err = deletedOrMissing(s.db, id)
	}
	return a, err
}

// The owner's query must use the tenant index. Administrators see history.
func listExclusive(tx *sql.Tx, admin bool, tenantID string, now int64) ([]ExclusiveCard, error) {
	var rows *sql.Rows
	var err error
	switch {
	case admin:
		rows, err = tx.Query(`SELECT ` + exclusiveColumns + ` FROM exclusive_accounts ORDER BY created_at DESC,rowid DESC`)
	case tenantID != "":
		rows, err = tx.Query(`SELECT `+exclusiveColumns+` FROM exclusive_accounts
        WHERE tenant_id=? AND ends_at>? AND EXISTS(SELECT 1 FROM tenants WHERE id=? AND status='active')
        ORDER BY created_at DESC,rowid DESC`, tenantID, now, tenantID)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExclusiveCard
	for rows.Next() {
		a, err := scanExclusive(rows, now)
		if err != nil {
			return nil, err
		}
		if !admin {
			a.CreatedAt = ""
			a.SampleID = ""
			a.CanAssign = false
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ExclusiveTokens is for server-side maintenance and the AT-only delivery adapter.
func (s *Store) ExclusiveTokens(a ExclusiveCard) (vault.TokenBundle, error) {
	var enc []byte
	err := s.db.QueryRow(`SELECT enc_tokens FROM exclusive_accounts
        WHERE id=? AND generation=? AND ends_at>? AND needs_relogin=0 AND enc_tokens IS NOT NULL`, a.ID, a.Generation, s.Now().Unix()).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		if cause := deletedOrMissing(s.db, a.ID); cause != ErrNotFound {
			return vault.TokenBundle{}, cause
		}
		return vault.TokenBundle{}, fmt.Errorf("%w: 登录已变更或失效，请刷新列表", ErrConflict)
	}
	if err != nil {
		return vault.TokenBundle{}, err
	}
	return s.vault.Decrypt(a.ID, enc)
}

// SaveExclusiveLogin commits the rotated credential before any usage request.
// Only the provider's server-side code exchange or refresh can call this.
func (s *Store) SaveExclusiveLogin(id string, generation int64, in AccountUpsertInput) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), now)
	if errors.Is(err, ErrNotFound) {
		return deletedOrMissing(tx, id)
	}
	if err != nil {
		return err
	}
	if in.Login != nil {
		if err := in.Login.check(tx, "", now); err != nil {
			return err
		}
		if a.Status != "pending" && a.Status != "needs_relogin" {
			return fmt.Errorf("%w: 账号已授权或已到期，请刷新列表", ErrConflict)
		}
		// The login itself confirms the plan. Nothing checks it again before
		// the card is delivered.
		if ExclusivePlan(in.PlanType) == "" && (a.PlanType == "" || strings.TrimSpace(in.PlanType) != "") {
			return fmt.Errorf("%w: 授权须确认 Plus 或 Pro 套餐，请核对工作区后重试", ErrInvalid)
		}
	}
	if a.Generation != generation || a.Status == "expired" {
		return fmt.Errorf("%w: 账号已到期或授权已变更", ErrConflict)
	}
	if !strings.EqualFold(a.Email, strings.TrimSpace(in.Email)) || in.ChatGPTAccountID == "" || in.ChatGPTUserID == "" || in.ChatGPTAccountID != in.Bundle.ChatGPTAccountID {
		return fmt.Errorf("%w: 登录身份与录入账号不匹配，请核对授权页的账号", ErrConflict)
	}
	if err = checkReauthIdentity(a.AccountID, a.UserID, in.ChatGPTAccountID, in.ChatGPTUserID); err != nil {
		return err
	}
	if !in.Bundle.HasRefreshToken() || in.Bundle.AccessToken == "" || in.ATExpiresAt <= now {
		return fmt.Errorf("%w: 未获得有效的可续签授权，请重新授权", ErrInvalid)
	}
	fp := s.rtFingerprint(in.Bundle)
	var conflict bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE deleted_at=0 AND (trim(email)=? COLLATE NOCASE OR rt_fingerprint=?
        OR (chatgpt_account_id=? AND (chatgpt_user_id='' OR chatgpt_user_id=?))))`,
		a.Email, fp, in.ChatGPTAccountID, in.ChatGPTUserID).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict {
		return fmt.Errorf("%w: 原账号列表已管理该身份，请先核对归属", ErrConflict)
	}
	sealed, err := s.vault.Encrypt(id, in.Bundle)
	if err != nil {
		return err
	}
	// A new login or a different plan must not inherit the previous windows.
	// A token without a plan keeps the known one. The background usage check
	// still withdraws a card whose subscription ended.
	plan := cmp.Or(ExclusivePlan(in.PlanType), a.PlanType)
	keepReading := in.SourceKind == "refresh" && plan != "" && plan == a.PlanType && a.QuotaUpdatedAt != ""
	_, err = tx.Exec(`UPDATE exclusive_accounts SET chatgpt_account_id=?,chatgpt_user_id=?,plan_type=?,enc_tokens=?,
		rt_fingerprint=?,generation=generation+1,at_expires_at=?,authorized_at=?,needs_relogin=0,
		login_verified=1,
		quota_json=CASE WHEN ? THEN quota_json ELSE '' END,
		quota_updated_at=CASE WHEN ? THEN quota_updated_at ELSE 0 END,
		quota_error=CASE WHEN ? THEN '授权已更新，等待重新核验额度' ELSE '' END,
		sample_id='',checked_at=0 WHERE id=?`,
		in.ChatGPTAccountID, in.ChatGPTUserID, plan, sealed, fp, in.ATExpiresAt, now, keepReading, keepReading, keepReading, id)
	if err != nil {
		return exclusiveWriteErr(err)
	}
	if in.SourceKind != "refresh" {
		if err = resumeOrderTx(tx, id, now); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, a.TenantID, in.Actor, "exclusive."+in.SourceKind, "exclusive", id, "独享授权已更新", now); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE accounts SET generation=?,at_expires_at=?,updated_at=? WHERE exclusive_id=?`, generation+1, in.ATExpiresAt, now, id); err != nil {
		return err
	}
	return s.commitExclusive(tx, a.TenantID, id, true)
}

// Store only a normalized set of relevant windows. Readings are for display and
// automatic switching. They never decide whether a card can be delivered.
// The boolean reports whether the new sample was complete and committed.
func (s *Store) SaveExclusiveQuota(a ExclusiveCard, plan string, q QuotaSnapshot, problem string, relogin bool) (bool, error) {
	now := s.Now().Unix()
	plan = ExclusivePlan(plan)
	if plan == "" {
		plan = a.PlanType
	}
	if plan != a.PlanType && a.PlanType != "" {
		problem = "额度与登录套餐不一致，请重新授权"
		relogin = true
		plan = a.PlanType
	}
	windows, reason := exclusiveWindows(plan, q, now)
	if problem == "" {
		problem = reason
	}
	var sample, raw string
	if problem == "" && !relogin {
		encoded, err := json.Marshal(windows)
		if err != nil {
			return false, err
		}
		sample = NewID("sample")
		raw = string(encoded)
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	err = requireOne(tx.Exec(`UPDATE exclusive_accounts SET plan_type=?,needs_relogin=?,quota_error=?,sample_id=?,checked_at=?,
        quota_json=CASE WHEN ?<>'' THEN ? ELSE quota_json END,
        quota_updated_at=CASE WHEN ?<>'' THEN ? ELSE quota_updated_at END
        WHERE id=? AND generation=? AND ends_at>? AND needs_relogin=0 AND enc_tokens IS NOT NULL`,
		plan, relogin, problem, sample, now, sample, raw, sample, now, a.ID, a.Generation, now))
	if err != nil {
		return false, quotaWriteError(tx, a.ID, err)
	}
	if err = tx.QueryRow(`SELECT coalesce(tenant_id,'') FROM exclusive_accounts WHERE id=?`, a.ID).Scan(&a.TenantID); err != nil {
		return false, err
	}
	if relogin {
		if err = pauseOrderTx(tx, a.ID, problem, now); err != nil {
			return false, err
		}
	}
	// The caller evaluates the owner after any other sample. A verdict that
	// ends delivery must close the grants in this transaction.
	if relogin {
		err = s.commitExclusive(tx, a.TenantID, "", true)
	} else {
		err = tx.Commit()
	}
	return sample != "" && err == nil, err
}

// AssignExclusive gives a card in stock to a user and starts its service. The
// third argument is the quota sample that older consoles still send.
func (s *Store) AssignExclusive(id, tenantID, _, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), now)
	if errors.Is(err, ErrNotFound) {
		return deletedOrMissing(tx, id)
	}
	if err != nil {
		return err
	}
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants t WHERE t.id=? AND `+exclusiveOwnerSQL+`)`, tenantID, now).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return conflict("tenant_ineligible", "请选择可登录、没有旧授权的个人独享普通用户")
	}
	if a.TenantID != "" {
		if a.TenantID == tenantID && a.Status != "expired" {
			return nil
		}
		return conflict("already_assigned", "账号已有归属")
	}
	if !a.CanAssign {
		return conflict("not_assignable", "账号未完成授权、需要重新授权或正在续签，暂时不能分配")
	}
	if err = s.deliverCardTx(tx, id, tenantID, now, now+a.ServiceDays*86400, actor); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenantID, "", true)
}

// deliverCardTx hands a card in stock to its owner until ends. The caller holds
// exclusiveMu, has checked the owner and commits through commitExclusive.
func (s *Store) deliverCardTx(tx *sql.Tx, id, tenantID string, now, ends int64, actor string) error {
	if err := requireOne(tx.Exec(`UPDATE exclusive_accounts SET tenant_id=?,ends_at=?,service_started_at=? WHERE id=? AND tenant_id IS NULL AND ends_at>?`, tenantID, ends, now, id, now)); err != nil {
		return err
	}
	// New provisioning after all earlier cards expired starts a new selection.
	if _, err := tx.Exec(`UPDATE devices SET exclusive_current_id='' WHERE tenant_id=? AND exclusive_current_id<>'' AND NOT EXISTS(SELECT 1 FROM exclusive_accounts WHERE tenant_id=? AND id<>? AND ends_at>?)`, tenantID, tenantID, id, now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, tenantID, actor, "exclusive.assign", "exclusive", id, "独享账号已分配，服务到期 "+FormatTime(ends), now)
}

func (s *Store) DiscardExclusiveDraft(id, actor string) error {
	if !IsExclusiveID(id) {
		return ErrConflict
	}
	_, err := s.runAccountDeletion(id, actor, DeletionInput{}, legacyDraftDeletion)
	return err
}

// ExclusiveDue lists only server-held authorizations that need maintenance.
// Short-lived access tokens are renewed at most once per third of their TTL.
func (s *Store) ExclusiveDue(lead, stale int64) ([]string, error) {
	now := s.Now().Unix()
	rows, err := s.db.Query(`SELECT id FROM exclusive_accounts WHERE ends_at>? AND enc_tokens IS NOT NULL AND needs_relogin=0
        AND (at_expires_at-?<=min(?,max(1,(at_expires_at-authorized_at)/3))
            OR checked_at=0 OR checked_at<=?-CASE WHEN quota_error<>'' THEN min(?,120)
            WHEN EXISTS(SELECT 1 FROM tenants t WHERE t.id=exclusive_accounts.tenant_id AND t.exclusive_auto_switch=1 AND t.status='active') THEN min(?,?) ELSE ? END
            OR (quota_error='' AND quota_json<>'' AND EXISTS(
                SELECT 1 FROM json_each(NULLIF(quota_json,'')) AS w WHERE unixepoch(json_extract(w.value,'$.resetAt'))<=?
            )))
        ORDER BY checked_at,id`, now, now, lead, now, stale, stale, ExclusiveSampleTTL, stale, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
