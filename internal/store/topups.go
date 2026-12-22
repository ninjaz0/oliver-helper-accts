package store

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

const (
	TopupPending   = "pending"
	TopupExpired   = "expired"
	TopupPaid      = "paid"
	TopupRefunding = "refunding"
	TopupRefunded  = "refunded"

	topupTTL       = 30 * 60
	topupWatch     = 24 * 3600
	maxOpenTopups  = 3
	topupNoPrefix  = "86"
	topupNoDigits  = 23
	topupUserEvery = 10 // seconds between checks a user may trigger
)

type Topup struct {
	No         string `json:"no"`
	TenantID   string `json:"tenantId,omitempty"`
	TenantName string `json:"tenantName,omitempty"`
	Provider   string `json:"provider"`
	Amount     int64  `json:"amount"`
	Status     string `json:"status"`
	ProviderNo string `json:"providerNo,omitempty"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"`
	PaidAt     string `json:"paidAt,omitempty"`
	Problem    string `json:"problem,omitempty"`

	created, checked int64
}

const topupColumns = `u.no,u.tenant_id,u.provider,u.amount,u.status,u.provider_no,u.created_at,u.paid_at,u.checked_at,u.problem`

func scanTopup(row interface{ Scan(...any) error }, extra ...any) (Topup, error) {
	var t Topup
	var paid int64
	err := row.Scan(append([]any{&t.No, &t.TenantID, &t.Provider, &t.Amount, &t.Status, &t.ProviderNo, &t.created, &paid, &t.checked, &t.Problem}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("%w: 充值单不存在", ErrNotFound)
	}
	t.CreatedAt, t.ExpiresAt, t.PaidAt = FormatTime(t.created), FormatTime(t.created+topupTTL), FormatTime(paid)
	return t, err
}

// newTopupNo is 86, the time in milliseconds and eight random digits.
func newTopupNo(ms int64) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%013d%08d", topupNoPrefix, ms, n.Int64()), nil
}

// IsTopupNo tells this site's numbers from any others.
func IsTopupNo(no string) bool {
	return len(no) == topupNoDigits && strings.HasPrefix(no, topupNoPrefix) && strings.Trim(no, "0123456789") == ""
}

func (s *Store) CreateTopup(tenant, provider string, amount int64, idem string) (Topup, error) {
	idem = strings.TrimSpace(idem)
	if idem == "" || len(idem) > 64 {
		return Topup{}, fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Topup{}, err
	}
	defer tx.Rollback()
	prior, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.tenant_id=? AND u.idem=?`, tenant, idem))
	if err == nil {
		if prior.Amount != amount {
			return Topup{}, shopConflict("order_reused", "请求编号已用于其他金额，请刷新页面")
		}
		return prior, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Topup{}, err
	}
	set, err := shopSettings(tx)
	if err != nil {
		return Topup{}, err
	}
	if set.Paused {
		return Topup{}, shopConflict("shop_paused", "商店维护中，请稍后再试")
	}
	if amount < set.TopupMin || amount > set.TopupMax {
		return Topup{}, fmt.Errorf("%w: 单笔充值金额须在 %s 至 %s 元之间", ErrInvalid, Yuan(set.TopupMin), Yuan(set.TopupMax))
	}
	at := s.Now()
	now := at.Unix()
	var valid bool
	var open int
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=?1 AND status='active' AND is_admin=0),
 (SELECT count(*) FROM topups WHERE tenant_id=?1 AND status='pending' AND created_at>?2)`, tenant, now-topupTTL).Scan(&valid, &open); err != nil {
		return Topup{}, err
	}
	if !valid {
		return Topup{}, fmt.Errorf("%w: 该账号不能充值", ErrForbidden)
	}
	if open >= maxOpenTopups {
		return Topup{}, shopConflict("too_many_topups", "未付款的充值单过多，请先完成付款或等待超时")
	}
	no, err := newTopupNo(at.UnixMilli())
	if err != nil {
		return Topup{}, err
	}
	if _, err = tx.Exec(`INSERT INTO topups(no,tenant_id,provider,amount,status,created_at,next_check_at,idem) VALUES(?,?,?,?,'pending',?,?,?)`, no, tenant, provider, amount, now, now+60, idem); err != nil {
		return Topup{}, err
	}
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
	if err != nil {
		return t, err
	}
	return t, tx.Commit()
}

// Topup reads one record. An empty tenant skips the ownership check.
func (s *Store) Topup(no, tenant string) (Topup, error) {
	return scanTopup(s.db.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?1 AND (?2='' OR u.tenant_id=?2)`, no, tenant))
}

// Topups lists the newest records, or those with a problem.
func (s *Store) Topups(tenant string, attention bool, offset, limit int) ([]Topup, error) {
	rows, err := s.db.Query(`SELECT `+topupColumns+`,t.name FROM topups u JOIN tenants t ON t.id=u.tenant_id
 WHERE (?1='' OR u.tenant_id=?1) AND (?2=0 OR u.problem<>'' OR u.status='refunding') ORDER BY u.created_at DESC,u.no DESC LIMIT ?3 OFFSET ?4`, tenant, boolToInt(attention), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Topup{}
	for rows.Next() {
		var name string
		t, err := scanTopup(rows, &name)
		if err != nil {
			return nil, err
		}
		t.TenantName = name
		if tenant != "" {
			t.TenantID, t.TenantName, t.Problem = "", "", ""
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Payment is a payment the provider has confirmed.
type Payment struct {
	No, Provider, ProviderNo string
	Amount                   int64
}

// CreditTopup books a confirmed payment exactly once. Repeated confirmations
// succeed without a second credit. A mismatch is kept for the administrator.
func (s *Store) CreditTopup(p Payment) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, p.No))
	if err != nil {
		return false, err
	}
	now := s.Now().Unix()
	problem := ""
	switch {
	case p.Provider != t.Provider || p.ProviderNo == "":
		problem = "支付通道或通道单号不符"
	case p.Amount != t.Amount:
		problem = fmt.Sprintf("实付 %s 元，与充值单金额不符", Yuan(p.Amount))
	case t.ProviderNo != "" && t.ProviderNo != p.ProviderNo:
		problem = "同一充值单收到两笔不同的付款"
	}
	if problem != "" {
		if _, err = tx.Exec(`UPDATE topups SET problem=? WHERE no=?`, problem, p.No); err != nil {
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		return false, shopConflict("payment_mismatch", problem)
	}
	if t.Status != TopupPending && t.Status != TopupExpired {
		return false, nil
	}
	if err = requireOne(tx.Exec(`UPDATE topups SET status='paid',provider_no=?,paid_at=?,checked_at=?,next_check_at=?,checks=0,problem='' WHERE no=? AND status IN ('pending','expired')`,
		p.ProviderNo, now, now, now+86400, p.No)); err != nil {
		return false, err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: t.TenantID, kind: "topup", ref: t.No, note: "支付宝充值", actor: "system", cash: t.Amount}, now); err != nil {
		return false, err
	}
	if err = s.recordAuditTx(tx, t.TenantID, "system", "wallet.topup", "topup", t.No, Yuan(t.Amount)+" 元", now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DueTopups lists records to ask the provider about.
func (s *Store) DueTopups(limit int) ([]Topup, error) {
	rows, err := s.db.Query(`SELECT `+topupColumns+` FROM topups u WHERE u.next_check_at>0 AND u.next_check_at<=? ORDER BY u.next_check_at LIMIT ?`, s.Now().Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Topup
	for rows.Next() {
		t, err := scanTopup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ClaimTopupCheck reports whether a user's request may ask the provider now.
func (s *Store) ClaimTopupCheck(no, tenant string) (bool, error) {
	now := s.Now().Unix()
	res, err := s.db.Exec(`UPDATE topups SET checked_at=? WHERE no=? AND tenant_id=? AND status IN ('pending','expired') AND checked_at<=?`, now, no, tenant, now-topupUserEvery)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// TopupChecked schedules the next question after one that found no payment.
// Unpaid records are asked about after 1, 3, 10 and 30 minutes, then hourly
// for a day. A paid one is compared once more on the next day.
func (s *Store) TopupChecked(no, problem string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
	if err != nil {
		return err
	}
	now := s.Now().Unix()
	status, next := t.Status, int64(0)
	if status == TopupPending || status == TopupExpired {
		age := now - t.created
		if age >= topupTTL {
			status = TopupExpired
		}
		switch {
		case age < 180:
			next = t.created + 180
		case age < 600:
			next = t.created + 600
		case age < topupTTL:
			next = t.created + topupTTL
		case age < topupWatch:
			next = now + 3600
		}
	}
	if _, err = tx.Exec(`UPDATE topups SET status=?,checked_at=?,next_check_at=?,checks=checks+1,problem=CASE WHEN ?<>'' THEN ? ELSE problem END WHERE no=?`, status, now, next, problem, problem, no); err != nil {
		return err
	}
	return tx.Commit()
}

// RetryTopupCheck postpones a question the provider did not answer.
func (s *Store) RetryTopupCheck(no string) error {
	now := s.Now().Unix()
	_, err := s.db.Exec(`UPDATE topups SET checks=checks+1,next_check_at=?+60*min(60,1<<min(checks,6)) WHERE no=?`, now, no)
	return err
}

// RecheckAllTopups asks about every recent unpaid record at once, for use
// after maintenance during which notices were not accepted.
func (s *Store) RecheckAllTopups() error {
	now := s.Now().Unix()
	_, err := s.db.Exec(`UPDATE topups SET next_check_at=? WHERE status IN ('pending','expired') AND created_at>?`, now, now-7*86400)
	return err
}

// BeginTopupRefund takes the money out of the wallet before the provider is
// asked to return it, so it cannot be spent meanwhile.
func (s *Store) BeginTopupRefund(no, reason, actor string) (Topup, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len([]rune(reason)) > 200 {
		return Topup{}, fmt.Errorf("%w: 请填写退款原因，最多 200 个字符", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Topup{}, err
	}
	defer tx.Rollback()
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
	if err != nil {
		return t, err
	}
	if t.Status != TopupPaid {
		return t, shopConflict("not_refundable", "只有已到账且未退款的充值单可以退款")
	}
	now := s.Now().Unix()
	if _, err = moveWalletTx(tx, walletMove{tenant: t.TenantID, kind: "topup_refund", ref: no, note: reason, actor: actor, cash: -t.Amount}, now); err != nil {
		var c *CodedError
		if errors.As(err, &c) {
			return t, shopConflict("already_spent", "这笔充值已被使用，充值余额不足以全额退款")
		}
		return t, err
	}
	if err = requireOne(tx.Exec(`UPDATE topups SET status='refunding',next_check_at=0 WHERE no=? AND status='paid'`, no)); err != nil {
		return t, err
	}
	if err = s.recordAuditTx(tx, t.TenantID, actor, "wallet.topup_refund", "topup", no, Yuan(t.Amount)+" 元 · "+reason, now); err != nil {
		return t, err
	}
	return t, tx.Commit()
}

// FinishTopupRefund records the verdict. Only a clear refusal returns the
// money to the wallet; an unclear result stays in refunding for a person.
func (s *Store) FinishTopupRefund(no string, refunded bool, note, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
	if err != nil {
		return err
	}
	if t.Status != TopupRefunding {
		return shopConflict("not_refunding", "该充值单没有等待确认的退款")
	}
	now, status := s.Now().Unix(), TopupRefunded
	if !refunded {
		status = TopupPaid
		if _, err = moveWalletTx(tx, walletMove{tenant: t.TenantID, kind: "topup_refund_undo", ref: no, note: note, actor: actor, cash: t.Amount}, now); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`UPDATE topups SET status=?,problem='' WHERE no=?`, status, no); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, t.TenantID, actor, "wallet.topup_refund_result", "topup", no, status+" · "+note, now); err != nil {
		return err
	}
	return tx.Commit()
}
