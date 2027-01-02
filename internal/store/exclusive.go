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
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

var errExclusiveIdentity = fmt.Errorf("%w: 该账号已存在于独享账号中", ErrConflict)

// ExclusiveSampleTTL is how long a reading counts for automatic switching.
const ExclusiveSampleTTL = 60

const (
	// DefaultServiceDays is how long a card serves its owner after delivery, and
	// what the shop sells. An administrator can enter a card with fewer days left
	// and assign it by hand, but the shop never delivers one, see stockSQL.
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
	InboxURL   string `json:"inboxUrl"`
	// MailSource is the channel that InboxURL is for, see inbox.ChannelOf. Without
	// one a link is a link, and otherwise it is up to the administrator.
	MailSource string `json:"mailSource"`
	// Plan puts the card in stock at once, to be signed in to by its buyer.
	// Without it the card waits for the administrator's authorization.
	Plan      string `json:"plan"`
	ValidDays int64  `json:"validDays"`
	HideInfo  bool   `json:"hideInfo,omitempty"`
	Note      string `json:"note"` // see cleanNote
}

func (ExclusiveInput) String() string   { return "[REDACTED ExclusiveInput]" }
func (ExclusiveInput) GoString() string { return "[REDACTED ExclusiveInput]" }

func (in *ExclusiveInput) validate() error {
	if in.ValidDays == 0 {
		in.ValidDays = DefaultServiceDays
	}
	if err := CheckServiceDays(in.ValidDays); err != nil {
		return err
	}
	if in.Line != "" {
		// A single trailing line ending is common when copying a spreadsheet row.
		in.Line = strings.TrimSuffix(strings.TrimSuffix(in.Line, "\n"), "\r")
		pieces, ok := splitLine(in.Line)
		if !ok || in.Email != "" || in.Password != "" || in.TOTPSecret != "" || in.InboxURL != "" {
			return fmt.Errorf("%w: 请只粘贴一行账号----密码----2FA密钥，后面可以再加----取信链接，包含额外分隔符时请分栏填写", ErrInvalid)
		}
		in.Email, in.Password, in.TOTPSecret, in.InboxURL = pieces[0], pieces[1], pieces[2], pieces[3]
		in.Line = ""
	}
	in.Email = strings.TrimSpace(in.Email)
	addr, err := mail.ParseAddress(in.Email)
	if err != nil || addr.Address != in.Email || len(in.Email) > 254 || strings.ContainsAny(in.Email, "\r\n") {
		return fmt.Errorf("%w: 请输入有效的账号邮箱", ErrInvalid)
	}
	if err = checkInboxOwner(in.InboxURL, in.Email); err != nil {
		return err
	}
	if in.Plan != "" && in.Plan != "plus" && in.Plan != "pro" {
		return fmt.Errorf("%w: 请选择 Plus 或 Pro", ErrInvalid)
	}
	if err = checkPassword(in.Password); err != nil {
		return err
	}
	if err = checkProofKey(in.MailSource, strings.TrimSpace(in.TOTPSecret)); err != nil {
		return err
	}
	if in.TOTPSecret, err = cleanSeed(in.TOTPSecret); err != nil {
		return err
	}
	if in.Note, err = cleanNote(in.Note); err != nil {
		return err
	}
	in.MailSource, in.InboxURL, err = cleanMailSource(in.MailSource, in.InboxURL)
	return err
}

// CheckServiceDays limits what an administrator can enter.
func CheckServiceDays(days int64) error {
	if days < 1 || days > DefaultServiceDays {
		return fmt.Errorf("%w: 有效天数请填 1 到 %d 的整数", ErrInvalid, DefaultServiceDays)
	}
	return nil
}

func checkPassword(p string) error {
	if len(p) > 4096 || strings.TrimSpace(p) == "" || strings.IndexFunc(p, unicode.IsControl) >= 0 || strings.ContainsRune(p, utf8.RuneError) {
		return fmt.Errorf("%w: 密码不能为空、过长或包含控制字符", ErrInvalid)
	}
	return nil
}

func cleanMailSource(kind, address string) (string, string, error) {
	address = strings.TrimSpace(address)
	if kind == "" {
		if kind = inbox.Person; address != "" {
			kind = inbox.Link
		}
	}
	if kind == inbox.Visit { // a page from before the list of websites, see oldVisitTx
		return kind, "", nil
	}
	method, ok := inbox.ChannelOf(kind)
	if !ok {
		return "", "", fmt.Errorf("%w: 请选择取码渠道", ErrInvalid)
	}
	c := inbox.MethodOf(method)
	if c.Check == nil {
		return kind, "", nil
	}
	if address == "" {
		return "", "", fmt.Errorf("%w: 请填写取码渠道的地址", ErrInvalid)
	}
	clean, err := c.Check(address)
	if err != nil {
		return "", "", fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	return kind, clean, nil
}

// A link stays where every version of the server looks for it.
func setMailSource(p *vault.ExclusiveProfile, kind, address string) {
	p.Inbox, p.Source, p.SourceURL = "", "", ""
	switch kind {
	case inbox.Link:
		p.Inbox = address
	case inbox.Person:
	default:
		p.Source, p.SourceURL = kind, address
	}
}

// mailSource returns a card's channel. old is what oldVisitTx says.
func mailSource(p vault.ExclusiveProfile, old string) (channel, address string) {
	source := p.Source
	if source == inbox.Visit {
		source = old
	}
	switch {
	case p.Inbox != "":
		return inbox.Link, p.Inbox
	case source != "":
		if _, known := inbox.ChannelOf(source); known {
			return source, p.SourceURL
		}
	}
	return inbox.Person, ""
}

func cleanSeed(secret string) (string, error) {
	seed := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	enc := base32.StdEncoding
	if !strings.HasSuffix(seed, "=") {
		enc = enc.WithPadding(base32.NoPadding)
	}
	data, err := enc.DecodeString(seed)
	defer clear(data)
	if err != nil || len(data) < 10 || len(data) > 128 || enc.EncodeToString(data) != seed {
		return "", fmt.Errorf("%w: 请输入有效的 Base32 验证器密钥，请勿填写当期验证码", ErrInvalid)
	}
	return strings.TrimRight(seed, "="), nil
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
	if err = in.validate(); err != nil {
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
	profile := vault.ExclusiveProfile{Password: in.Password, TOTPSecret: in.TOTPSecret}
	setMailSource(&profile, in.MailSource, in.InboxURL)
	sealed, err := s.vault.SealExclusiveProfile(id, in.Email, profile)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(`INSERT INTO exclusive_accounts(id,email,enc_profile,has_inbox,plan_type,created_at,ends_at,service_days,note,hide_info) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, in.Email, sealed, profile.Inbox != "", in.Plan, now, int64(stockEndsAt), in.ValidDays, in.Note, in.HideInfo)
	if err != nil {
		return "", exclusiveWriteErr(err)
	}
	detail := "独享账号已添加，等待授权"
	if in.Plan != "" {
		detail = "独享账号已入库，" + in.Plan + "，由用户首次登录时验证"
	}
	detail += fmt.Sprintf("，有效 %d 天", in.ValidDays)
	if in.HideInfo {
		if err = reserveAliasTx(tx, id); err != nil {
			return "", err
		}
		detail += "，已隐藏账号信息"
	}
	if err = s.recordAuditTx(tx, "", actor, "exclusive.add", "exclusive", id, detail, now); err != nil {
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
	ID             string `json:"id"`
	Email          string `json:"email"`
	HideInfo       bool   `json:"hideInfo,omitempty"`
	DisplayName    string `json:"displayName,omitempty"`    // for support
	PasswordViewed bool   `json:"passwordViewed,omitempty"` // administrator only
	PlanType       string `json:"planType"`
	TenantID       string `json:"tenantId,omitempty"`
	CreatedAt      string `json:"createdAt,omitempty"`
	// EndsAt is empty until the card is delivered and its service starts.
	EndsAt          string            `json:"endsAt"`
	ServiceDays     int64             `json:"serviceDays"`
	Status          string            `json:"status"`
	QuotaForecast   *QuotaForecast    `json:"quotaForecast,omitempty"`
	Quota           []ExclusiveWindow `json:"quota,omitempty"`
	AutoCandidate   bool              `json:"autoCandidate"`
	QuotaValidUntil string            `json:"quotaValidUntil,omitempty"`
	QuotaUpdatedAt  string            `json:"quotaUpdatedAt,omitempty"`
	QuotaError      string            `json:"quotaError,omitempty"`
	// LastQuota is the last complete reading as it was, for display only. Quota
	// lacks the windows that have been reset since.
	LastQuota []ExclusiveWindow `json:"lastQuota,omitempty"`
	// QuotaFailed: the last check did not work. A window that has been reset
	// also sets QuotaError, but nothing is wrong then. In a snapshot, checks
	// must have gone on failing, see unreadable.
	QuotaFailed bool `json:"quotaFailed,omitempty"`
	// SigninLost: OpenAI has ended the last sign-in to a delivered card, that of
	// a computer or that of the server. Without a new one nothing goes on. Not
	// set if there never was one, or if somebody has signed out.
	SigninLost bool   `json:"signinLost,omitempty"`
	SampleID   string `json:"sampleId,omitempty"`
	CanAssign  bool   `json:"canAssign,omitempty"`
	CanDiscard bool   `json:"canDiscard,omitempty"`
	// CanMove: the service is over and the card may go into a pool. Only in an
	// administrator's snapshot, see movableTx.
	CanMove   bool `json:"canMove,omitempty"`
	IsCurrent bool `json:"isCurrent,omitempty"`
	// Login says how the card reaches the computer that asks, see reach.
	Login        string `json:"login,omitempty"`
	LoginVersion int64  `json:"loginVersion,omitempty"`
	// Renewed: a paid renewal brings another account when this one ends.
	Renewed bool `json:"renewed,omitempty"`
	// VerifiedAt is empty until somebody has signed in to the card.
	VerifiedAt string `json:"verifiedAt,omitempty"`
	// Fault is why OpenAI refused the account itself.
	Fault   string `json:"fault,omitempty"`
	FaultAt string `json:"faultAt,omitempty"`
	// For the administrator only.
	LoginNote    string            `json:"loginNote,omitempty"`
	HasInbox     bool              `json:"hasInbox,omitempty"`
	MailSource   string            `json:"mailSource,omitempty"`  // only for an administrator
	MailGone     bool              `json:"mailGone,omitempty"`    // its channel is not there anymore
	ServerLogin  string            `json:"serverLogin,omitempty"` // '' | active | expired | broken
	Logins       []DeviceLoginView `json:"logins,omitempty"`
	Note         string            `json:"note,omitempty"` // only in an administrator's snapshot, see addNotesTx
	Generation   int64             `json:"-"`
	AccountID    string            `json:"-"`
	UserID       string            `json:"-"`
	ATExpiresAt  int64             `json:"-"`
	AuthorizedAt int64             `json:"-"`

	sampledAt  int64 // the last complete reading
	checkedAt  int64
	readMs     int64 // when the last check began
	dueAt      int64 // see nextReading
	endsUnix   int64
	startedAt  int64 // start of service, including manual assignments
	orderSeq   int64 // the last order it was sold with: two sales to one buyer can start in the same second
	hasSample  bool
	failed     bool // the last check
	loginID    string
	relogin    bool // the server's own login stopped working
	computers  bool // some computer has its own login and may still use it
	clients    bool // the owner may sign in on a computer
	mode       string
	faultCount int
	now        int64
}

// serverReady: the server can deliver the card itself, once its token is current.
func (a *ExclusiveCard) serverReady() bool { return a.Generation > 0 && !a.relogin }

// ServiceStartedAt is used to exclude history from an earlier assignment.
func (a ExclusiveCard) ServiceStartedAt() int64 { return a.startedAt }

// QuotaForecast is for display only, never for automatic switching.
type QuotaForecast struct {
	Seconds    int64  `json:"seconds"`
	EmptyAt    string `json:"emptyAt"`
	ValidUntil string `json:"validUntil"`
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

var exclusiveColumns = `id,email,hide_info,CASE WHEN hide_info THEN ` + aliasSQL("exclusive_accounts.id") + ` ELSE '' END,plan_type,COALESCE(tenant_id,''),created_at,ends_at,chatgpt_account_id,chatgpt_user_id,
generation,at_expires_at,authorized_at,needs_relogin,quota_json,quota_updated_at,quota_error,sample_id,service_days,
checked_at,quota_due_at,quota_read_ms,verified_at,fault,fault_at,fault_count,login_note,has_inbox,` + clientLoginModeSQL + `,
COALESCE((SELECT t.insider FROM tenants t WHERE t.id=exclusive_accounts.tenant_id),0),
EXISTS(SELECT 1 FROM exclusive_logins WHERE exclusive_logins.card_id=exclusive_accounts.id AND exclusive_logins.tenant_id=exclusive_accounts.tenant_id
 AND exclusive_logins.state='active' AND ` + loginHolderSQL + `),
EXISTS(SELECT 1 FROM exclusive_logins WHERE exclusive_logins.card_id=exclusive_accounts.id AND exclusive_logins.tenant_id=exclusive_accounts.tenant_id
 AND exclusive_logins.state='broken' AND ` + loginHolderSQL + `),
EXISTS(SELECT 1 FROM exclusive_logins WHERE exclusive_logins.card_id=exclusive_accounts.id AND exclusive_logins.tenant_id=exclusive_accounts.tenant_id),service_started_at,` + cardRenewalSQL + `,
COALESCE((SELECT max(o.seq) FROM shop_orders o WHERE o.card_id=exclusive_accounts.id AND o.card_id<>''),0)`

func scanExclusive(row interface{ Scan(...any) error }, now int64) (ExclusiveCard, error) {
	var a ExclusiveCard
	var created, ends, sampled, verified, faultAt int64
	var raw string
	var insider, signedIn bool // signedIn: on some computer of the owner, at any time
	err := row.Scan(&a.ID, &a.Email, &a.HideInfo, &a.DisplayName, &a.PlanType, &a.TenantID, &created, &ends, &a.AccountID, &a.UserID, &a.Generation, &a.ATExpiresAt, &a.AuthorizedAt, &a.relogin, &raw, &sampled, &a.QuotaError, &a.SampleID, &a.ServiceDays,
		&a.checkedAt, &a.dueAt, &a.readMs, &verified, &a.Fault, &faultAt, &a.faultCount, &a.LoginNote, &a.HasInbox, &a.mode, &insider, &a.computers, &a.SigninLost, &signedIn, &a.startedAt, &a.Renewed, &a.orderSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	// Without stock in the last minutes, the service is about to stop.
	a.Renewed = a.Renewed && ends > now+handoverLead
	a.sampledAt, a.endsUnix, a.hasSample, a.failed, a.now = sampled, ends, a.SampleID != "", a.QuotaError != "", now
	a.QuotaFailed = a.failed
	a.CreatedAt, a.EndsAt, a.QuotaUpdatedAt = FormatTime(created), serviceEnd(ends), FormatTime(sampled)
	a.VerifiedAt, a.FaultAt = FormatTime(verified), FormatTime(faultAt)
	a.clients = a.mode == ClientLoginOn || a.mode == ClientLoginTest && insider
	switch {
	case a.Generation == 0:
	case a.relogin:
		a.ServerLogin = "broken"
	case a.ATExpiresAt <= now:
		a.ServerLogin = "expired"
	default:
		a.ServerLogin = "active"
	}
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &a.Quota); err != nil {
			return a, err
		}
		a.LastQuota = slices.Clone(a.Quota)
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
	case a.Fault != "":
		a.Status = "fault"
	case ends <= now:
		a.Status = "expired"
	case a.TenantID != "" && (a.serverReady() || a.clients || a.computers):
		a.Status = "assigned"
	case a.TenantID == "" && a.PlanType != "" && !a.relogin && a.mode != ClientLoginOff:
		// Its buyer signs in to it. A login that the server has as well only
		// serves computers that cannot.
		a.Status, a.CanAssign = "ready", true
	case a.Generation == 0 && a.PlanType == "":
		a.Status = "pending"
	case a.Generation == 0 && a.TenantID == "":
		a.Status = "unverified"
	case !a.serverReady():
		a.Status = "needs_relogin"
	case a.ATExpiresAt <= now:
		// The scheduler renews it. The card cannot be delivered meanwhile.
		a.Status = "renewing"
	default:
		a.Status = "ready"
		a.CanAssign = true
	}
	a.SigninLost = (a.SigninLost || a.ServerLogin == "broken" && !signedIn) && a.Status == "assigned" && !a.computers && !a.serverReady()
	a.judgeQuota()
	a.CanDiscard = a.Generation == 0 && a.TenantID == ""
	return a, nil
}

// judgeQuota decides how long pages show the last reading. It depends on how
// the card reaches the computer that asks.
func (a *ExclusiveCard) judgeQuota() {
	now := a.now
	limit, known := a.quotaState(now, quotaShown)
	a.AutoCandidate = known && limit == ""
	a.QuotaValidUntil = ""
	if known || a.CanAssign && a.sampledAt > 0 {
		deadline := min(a.sampledAt+quotaShown, a.endsUnix)
		if !a.computers {
			deadline = min(deadline, a.ATExpiresAt)
		}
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
			a.forOwner()
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// forOwner drops what only the administrator may know about a card.
func (a *ExclusiveCard) forOwner() {
	if a.HideInfo {
		a.Email = a.DisplayName
		if a.QuotaError != "" {
			a.QuotaError = "暂时无法读取额度"
		}
	}
	a.DisplayName, a.PasswordViewed = "", false
	a.CreatedAt, a.SampleID, a.LoginNote, a.ServerLogin, a.VerifiedAt = "", "", "", "", ""
	a.CanAssign, a.CanDiscard, a.HasInbox = false, false, false
	a.Logins = nil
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
		if a.serverReady() || a.endsUnix <= now {
			return fmt.Errorf("%w: 账号已授权或已到期，请刷新列表", ErrConflict)
		}
		// The login itself confirms the plan. Nothing checks it again before
		// the card is delivered.
		if ExclusivePlan(in.PlanType) == "" && (a.PlanType == "" || strings.TrimSpace(in.PlanType) != "") {
			return fmt.Errorf("%w: 授权须确认 Plus 或 Pro 套餐，请核对工作区后重试", ErrInvalid)
		}
	}
	if a.Generation != generation || a.endsUnix <= now {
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
	if in.SourceKind == "refresh" && a.TenantID != "" {
		plan = cmp.Or(a.PlanType, plan) // what was delivered: the check that follows compares it
	}
	keepReading := in.SourceKind == "refresh" && plan != "" && plan == a.PlanType && a.QuotaUpdatedAt != ""
	_, err = tx.Exec(`UPDATE exclusive_accounts SET chatgpt_account_id=?,chatgpt_user_id=?,plan_type=?,enc_tokens=?,
		rt_fingerprint=?,generation=generation+1,at_expires_at=?,authorized_at=?,needs_relogin=0,
		verified_at=CASE WHEN verified_at=0 THEN ? ELSE verified_at END,
		fault=CASE WHEN ? THEN fault ELSE '' END,fault_count=CASE WHEN ? THEN fault_count ELSE 0 END,
		quota_json=CASE WHEN ? THEN quota_json ELSE '' END,
		quota_updated_at=CASE WHEN ? THEN quota_updated_at ELSE 0 END,
		quota_error=CASE WHEN ? THEN '授权已更新，等待重新核验额度' ELSE '' END,
		sample_id='',checked_at=0 WHERE id=?`,
		in.ChatGPTAccountID, in.ChatGPTUserID, plan, sealed, fp, in.ATExpiresAt, now, now, in.SourceKind == "refresh", in.SourceKind == "refresh", keepReading, keepReading, keepReading, id)
	if err != nil {
		return exclusiveWriteErr(err)
	}
	if in.SourceKind != "refresh" {
		if _, err = tx.Exec(`UPDATE exclusive_accounts SET signin_turn=signin_turn+1 WHERE id=?`, id); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, a.TenantID, in.Actor, "exclusive."+in.SourceKind, "exclusive", id, "独享授权已更新", now); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE accounts SET generation=?,at_expires_at=?,updated_at=? WHERE exclusive_id=?`, generation+1, in.ATExpiresAt, now, id); err != nil {
		return err
	}
	if err = s.commitExclusive(tx, a.TenantID, id, true); err == nil && in.SourceKind != "refresh" {
		s.forgetFailures(id)
	}
	return err
}

// Store only a normalized set of relevant windows. Readings are for display and
// automatic switching. They never decide whether a card can be delivered.
// The boolean reports whether the new sample was complete and committed.
func (s *Store) SaveExclusiveQuota(a ExclusiveCard, plan string, q QuotaSnapshot, problem string, relogin bool) (bool, error) {
	now := s.Now().Unix()
	named := strings.TrimSpace(plan) != ""
	plan = ExclusivePlan(plan)
	other := named && a.PlanType != "" && plan != a.PlanType
	if other && (plan != "" || problem == "") {
		problem = "额度与登录套餐不一致，请重新授权"
	}
	if other || plan == "" {
		plan = a.PlanType
	}
	relogin = relogin || other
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
	before, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, a.ID), now)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	// The answer is about the card as it was when the server asked.
	if err == nil && (before.PlanType != a.PlanType || before.TenantID != a.TenantID || before.startedAt != a.startedAt || before.orderSeq != a.orderSeq) {
		return false, fmt.Errorf("%w: 账号已重新交付或修改，请刷新列表", ErrConflict)
	}
	readAt, due := s.readTime(q), int64(0)
	if !relogin && before.outdated(readAt) {
		return true, nil // a computer has read it meanwhile
	}
	if sample != "" {
		due = before.nextReading(windows, now)
	}
	err = requireOne(tx.Exec(`UPDATE exclusive_accounts SET plan_type=?,needs_relogin=?,quota_error=?,sample_id=?,checked_at=?,quota_due_at=?,quota_read_ms=?,
        quota_json=CASE WHEN ?<>'' THEN ? ELSE quota_json END,
        quota_updated_at=CASE WHEN ?<>'' THEN ? ELSE quota_updated_at END
        WHERE id=? AND generation=? AND ends_at>? AND needs_relogin=0 AND enc_tokens IS NOT NULL`,
		plan, relogin, problem, sample, now, due, readAt, sample, raw, sample, readAt/1000, a.ID, a.Generation, now))
	if err != nil {
		return false, quotaWriteError(tx, a.ID, err)
	}
	if a, err = scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, a.ID), now); err != nil {
		return false, err
	}
	// Suspension hides a computer until the user is enabled again. A confirmed
	// verdict on the account must still hold the order after that.
	lost, openLogin := other || relogin && problem == NoteBlocked, false
	if lost && a.Status == "needs_relogin" {
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE card_id=? AND tenant_id=? AND state IN ('active','broken'))`, a.ID, a.TenantID).Scan(&openLogin); err != nil {
			return false, err
		}
	}
	switch {
	case relogin && a.Status == "needs_relogin" && !openLogin:
		if _, err = s.loseOrderTx(tx, a.ID, problem, lost, true, now); err != nil {
			return false, err
		}
	case lost && (a.Status == "assigned" || openLogin):
		// Computers go on without the server's login, but not with another plan
		// or an account that is gone.
		fault := "plan"
		if !other {
			fault = "blocked"
		}
		if err = s.faultTx(tx, a, fault, true, now); err != nil {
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
	if err != nil {
		return false, err
	}
	if sample == "" {
		s.noteFailure(&before, failedServer, true)
		return false, nil
	}
	s.forgetFailures(a.ID)
	s.tellQuota(&before, readAt, windows)
	return true, nil
}

// AssignExclusive gives a card in stock to a user and starts its service.
func (s *Store) AssignExclusive(id, tenantID, actor string) error {
	return s.AssignExclusiveDays(id, tenantID, 0, actor)
}

// AssignExclusiveDays fails if the card no longer has the days that the
// administrator has agreed to. 0 takes any.
func (s *Store) AssignExclusiveDays(id, tenantID string, days int64, actor string) error {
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
		return conflict("tenant_ineligible", "请选择可登录、没有旧授权的个人独享用户")
	}
	if a.TenantID != "" {
		if a.TenantID == tenantID && a.Status != "expired" {
			return nil
		}
		return conflict("already_assigned", "账号已有归属")
	}
	if days != 0 && days != a.ServiceDays {
		return conflict("days_changed", fmt.Sprintf("有效天数已改为 %d 天，请重新确认后再分配", a.ServiceDays))
	}
	if !a.CanAssign {
		return conflict("not_assignable", "账号未完成授权、需要重新授权或正在续签，暂时不能分配")
	}
	if !a.serverReady() || a.ATExpiresAt <= now {
		clients, err := buyerSignsIn(tx, tenantID)
		if err != nil {
			return err
		}
		if !clients {
			return conflict("client_login_only", "这个账号要在用户电脑上登录，该用户还没有开启。请先开启，或由管理员授权账号")
		}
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
	if err := s.defaultExclusiveAutoTx(tx, tenantID, now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, tenantID, actor, "exclusive.assign", "exclusive", id, "独享账号已分配，服务到期 "+FormatTime(ends), now)
}

// serverServesSQL is true for a card (alias exclusive_accounts) that still needs
// the server's own login: some computer of its owner cannot sign in by itself,
// or has not done so yet. Parameter: now.
const serverServesSQL = `CASE WHEN tenant_id IS NULL THEN ` + clientLoginModeSQL + `<>'on'
 WHEN NOT EXISTS(SELECT 1 FROM tenants t WHERE t.id=exclusive_accounts.tenant_id AND ` + clientLoginSQL + `) THEN 1
 ELSE EXISTS(SELECT 1 FROM devices d WHERE d.tenant_id=exclusive_accounts.tenant_id AND d.status='active' AND d.client_login=0
   AND max(d.last_seen_at,d.last_client_seen_at)>?-604800)
  OR EXISTS(SELECT 1 FROM grants g WHERE g.account_id=exclusive_accounts.id AND g.status IN ('active','standby')
   AND NOT EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.card_id=g.account_id AND l.device_id=g.device_id AND l.state='active')) END`

// ExclusiveDue lists only server-held authorizations that need maintenance.
// Short-lived access tokens are renewed at most once per third of their TTL.
func (s *Store) ExclusiveDue(lead, stale int64) ([]string, error) {
	now := s.Now().Unix()
	rows, err := s.db.Query(`SELECT id FROM exclusive_accounts WHERE ends_at>? AND enc_tokens IS NOT NULL AND needs_relogin=0 AND fault=''
        AND (at_expires_at-?<=min(?,max(1,(at_expires_at-authorized_at)/3))
            OR checked_at=0 OR checked_at<=?-CASE WHEN quota_error<>'' THEN min(?,?) ELSE ? END
            OR (quota_error='' AND quota_json<>'' AND EXISTS(
                SELECT 1 FROM json_each(NULLIF(quota_json,'')) AS w WHERE unixepoch(json_extract(w.value,'$.resetAt'))<=?
            )))
        AND (`+serverServesSQL+`)
        ORDER BY checked_at,id`, now, now, lead, now, stale, quotaRetry, stale, now, now)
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
