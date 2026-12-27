package store

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

type Wallet struct {
	Cash  int64 `json:"cash"`
	Bonus int64 `json:"bonus"`
	Owed  int64 `json:"owed,omitempty"`
}

type WalletEntry struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Cash       int64  `json:"cash"`
	Bonus      int64  `json:"bonus"`
	CashAfter  int64  `json:"cashAfter"`
	BonusAfter int64  `json:"bonusAfter"`
	Ref        string `json:"ref"`
	Note       string `json:"note,omitempty"`
	Actor      string `json:"actor,omitempty"`
	At         string `json:"at"`
	TenantID   string `json:"tenantId,omitempty"`
}

type walletMove struct {
	tenant, kind, ref, note, actor string
	cash, bonus                    int64
}

// moveWalletTx changes a balance and records it. It is the only writer of
// wallets, so each balance always equals the sum of its entries.
func moveWalletTx(tx *sql.Tx, m walletMove, now int64) (Wallet, error) {
	var w Wallet
	if _, err := tx.Exec(`INSERT INTO wallets(tenant_id) VALUES(?) ON CONFLICT DO NOTHING`, m.tenant); err != nil {
		return w, err
	}
	err := tx.QueryRow(`UPDATE wallets SET cash=cash+?1,bonus=bonus+?2 WHERE tenant_id=?3 AND cash+?1>=0 AND bonus+?2>=0 RETURNING cash,bonus,owed`,
		m.cash, m.bonus, m.tenant).Scan(&w.Cash, &w.Bonus, &w.Owed)
	if errors.Is(err, sql.ErrNoRows) {
		return w, conflict("insufficient_balance", "账户余额不足")
	}
	if err != nil {
		return w, err
	}
	_, err = tx.Exec(`INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,note,actor,at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		m.tenant, m.kind, m.cash, m.bonus, w.Cash, w.Bonus, m.ref, m.note, m.actor, now)
	return w, err
}

func walletTx(q queryRower, tenant string) (Wallet, error) {
	var w Wallet
	err := q.QueryRow(`SELECT cash,bonus,owed FROM wallets WHERE tenant_id=?`, tenant).Scan(&w.Cash, &w.Bonus, &w.Owed)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return w, err
}

func (s *Store) Wallet(tenant string) (Wallet, error) { return walletTx(s.db, tenant) }

// WalletEntries pages backwards from before (0 = newest). An empty tenant
// lists everybody and is meant for the administrator.
func (s *Store) WalletEntries(tenant string, before int64, limit int) ([]WalletEntry, error) {
	rows, err := s.db.Query(`SELECT id,kind,cash,bonus,cash_after,bonus_after,ref,note,actor,at,tenant_id FROM wallet_entries
 WHERE (?1='' OR tenant_id=?1) AND (?2=0 OR id<?2) ORDER BY id DESC LIMIT ?3`, tenant, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WalletEntry{}
	for rows.Next() {
		var e WalletEntry
		var at int64
		if err := rows.Scan(&e.ID, &e.Kind, &e.Cash, &e.Bonus, &e.CashAfter, &e.BonusAfter, &e.Ref, &e.Note, &e.Actor, &at, &e.TenantID); err != nil {
			return nil, err
		}
		e.At = FormatTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MaxAdjust bounds one manual change so that a slip of the keyboard stays small.
const MaxAdjust = 1_000_000

// AdjustWallet is the administrator's manual credit or debit.
func (s *Store) AdjustWallet(tenant string, cash, bonus int64, reason, idem, actor string) (Wallet, error) {
	reason, idem = strings.TrimSpace(reason), strings.TrimSpace(idem)
	if reason == "" || len([]rune(reason)) > 200 {
		return Wallet{}, fmt.Errorf("%w: 请填写原因，最多 200 个字符", ErrInvalid)
	}
	if idem == "" || len(idem) > 64 {
		return Wallet{}, fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	if cash == 0 && bonus == 0 || max(cash, -cash) > MaxAdjust || max(bonus, -bonus) > MaxAdjust {
		return Wallet{}, fmt.Errorf("%w: 单次调整金额须在 0.01 至 10000 元之间", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Wallet{}, err
	}
	defer tx.Rollback()
	now, ref := s.Now().Unix(), "adj:"+idem
	var done bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM wallet_entries WHERE kind='adjust' AND ref=? AND tenant_id=?)`, ref, tenant).Scan(&done); err != nil {
		return Wallet{}, err
	}
	if done {
		return walletTx(tx, tenant)
	}
	var known bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=?)`, tenant).Scan(&known); err != nil {
		return Wallet{}, err
	}
	if !known {
		return Wallet{}, fmt.Errorf("%w: 用户不存在", ErrNotFound)
	}
	w, err := moveWalletTx(tx, walletMove{tenant: tenant, kind: "adjust", ref: ref, note: reason, actor: actor, cash: cash, bonus: bonus}, now)
	if err != nil {
		return w, err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "wallet.adjust", "tenant", tenant, fmt.Sprintf("充值余额 %+d 分，返利余额 %+d 分 · %s", cash, bonus, reason), now); err != nil {
		return w, err
	}
	return w, tx.Commit()
}

// WalletMismatches lists users whose balance differs from their entries. It is
// always empty unless the database was edited by hand or restored in part.
func (s *Store) WalletMismatches() ([]string, error) {
	return s.queryIDs(`SELECT w.tenant_id FROM wallets w LEFT JOIN wallet_entries e ON e.tenant_id=w.tenant_id
 GROUP BY w.tenant_id HAVING w.cash<>COALESCE(sum(e.cash),0) OR w.bonus<>COALESCE(sum(e.bonus),0)`)
}

// --- Invitations ---

type InviteCode struct {
	Code     string `json:"code"`
	TenantID string `json:"tenantId,omitempty"`
	Owner    string `json:"owner,omitempty"`
	Note     string `json:"note,omitempty"`
	// PriceGroup is joined by everybody who registers with this official code.
	PriceGroup string `json:"priceGroup,omitempty"`
	MaxUses    int64  `json:"maxUses"`
	Used       int64  `json:"used"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
	Status     string `json:"status"`
	CreatedAt  string `json:"createdAt"`
}

const inviteAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789" // no I, L, O, 0 or 1

func newInviteCode() (string, error) {
	b := make([]byte, 10)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(inviteAlphabet))))
		if err != nil {
			return "", err
		}
		b[i] = inviteAlphabet[n.Int64()]
	}
	return string(b), nil
}

func normalizeInvite(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
}

var errInvite = coded(ErrInvalid, "invite_invalid", "邀请码无效或已停用")

// useInviteTx claims one use. Every refusal reads the same on purpose.
func useInviteTx(tx *sql.Tx, raw string, now int64) (code, inviter, group string, err error) {
	code = normalizeInvite(raw)
	err = tx.QueryRow(`UPDATE invite_codes SET used=used+1 WHERE code=? AND status='active' AND (max_uses=0 OR used<max_uses) AND (expires_at=0 OR expires_at>?)
 AND (tenant_id IS NULL OR EXISTS(SELECT 1 FROM tenants t WHERE t.id=tenant_id AND t.status='active')) RETURNING COALESCE(tenant_id,''),price_group`, code, now).Scan(&inviter, &group)
	if errors.Is(err, sql.ErrNoRows) {
		err = errInvite
	}
	return code, inviter, group, err
}

// ensureInviteTx gives a user the one personal code, unless there is one
// already. A code the administrator disabled stays disabled.
func ensureInviteTx(tx *sql.Tx, tenant string, now int64) error {
	code, err := newInviteCode()
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO invite_codes(code,tenant_id,created_at) SELECT ?,?,? WHERE NOT EXISTS(SELECT 1 FROM invite_codes WHERE tenant_id=?2 AND status<>'replaced')`, code, tenant, now)
	return err
}

func (s *Store) scanInvites(where string, args ...any) ([]InviteCode, error) {
	rows, err := s.db.Query(`SELECT c.code,COALESCE(c.tenant_id,''),COALESCE(t.name,''),c.note,c.price_group,c.max_uses,c.used,c.expires_at,c.status,c.created_at
 FROM invite_codes c LEFT JOIN tenants t ON t.id=c.tenant_id `+where+` ORDER BY c.created_at DESC,c.rowid DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InviteCode{}
	for rows.Next() {
		var c InviteCode
		var exp, at int64
		if err := rows.Scan(&c.Code, &c.TenantID, &c.Owner, &c.Note, &c.PriceGroup, &c.MaxUses, &c.Used, &exp, &c.Status, &at); err != nil {
			return nil, err
		}
		c.ExpiresAt, c.CreatedAt = FormatTime(exp), FormatTime(at)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) InviteCodes() ([]InviteCode, error) { return s.scanInvites("") }

type InviteInput struct {
	TenantID   string `json:"tenantId"` // empty for an official code
	PriceGroup string `json:"priceGroup"`
	Note       string `json:"note"`
	MaxUses    int64  `json:"maxUses"`
	ExpiresAt  int64  `json:"expiresAt"`
}

func (in InviteInput) validate(now int64) error {
	if in.MaxUses < 0 || in.MaxUses > 1_000_000 || len([]rune(in.Note)) > 100 || in.ExpiresAt < 0 || in.ExpiresAt != 0 && in.ExpiresAt <= now {
		return fmt.Errorf("%w: 请检查邀请码的人数上限、备注和有效期", ErrInvalid)
	}
	if in.PriceGroup != "" && (in.TenantID != "" || in.MaxUses == 0 || in.ExpiresAt == 0) {
		return fmt.Errorf("%w: 只有官方邀请码可以绑定价格组，并且必须设置人数上限和有效期", ErrInvalid)
	}
	return nil
}

func requireGroupTx(tx *sql.Tx, id string) error {
	if id == "" {
		return nil
	}
	var known bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM price_groups WHERE id=?)`, id).Scan(&known); err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("%w: 价格组不存在", ErrInvalid)
	}
	return nil
}

// CreateInvite issues an official code, or opens or replaces a user's own one.
func (s *Store) CreateInvite(in InviteInput, actor string) (string, error) {
	now := s.Now().Unix()
	if err := in.validate(now); err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owner any
	if in.TenantID != "" {
		owner = in.TenantID
		var valid bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=? AND is_admin=0)`, in.TenantID).Scan(&valid); err != nil {
			return "", err
		}
		if !valid {
			return "", fmt.Errorf("%w: 请选择普通用户", ErrInvalid)
		}
		if _, err = tx.Exec(`UPDATE invite_codes SET status='replaced' WHERE tenant_id=? AND status<>'replaced'`, in.TenantID); err != nil {
			return "", err
		}
	}
	if err = requireGroupTx(tx, in.PriceGroup); err != nil {
		return "", err
	}
	code, err := newInviteCode()
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(`INSERT INTO invite_codes(code,tenant_id,price_group,note,max_uses,expires_at,created_at) VALUES(?,?,?,?,?,?,?)`, code, owner, in.PriceGroup, strings.TrimSpace(in.Note), in.MaxUses, in.ExpiresAt, now); err != nil {
		return "", err
	}
	if err = s.recordAuditTx(tx, in.TenantID, actor, "invite.create", "invite", code, strings.TrimSpace(in.Note), now); err != nil {
		return "", err
	}
	return code, tx.Commit()
}

// UpdateInvite changes the limits of a code or switches it on or off.
func (s *Store) UpdateInvite(code string, in InviteInput, enabled bool, actor string) error {
	now := s.Now().Unix()
	if err := in.validate(now); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = requireGroupTx(tx, in.PriceGroup); err != nil {
		return err
	}
	var owned bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM invite_codes WHERE code=? AND tenant_id IS NOT NULL)`, code).Scan(&owned); err != nil {
		return err
	}
	if owned && in.PriceGroup != "" {
		return fmt.Errorf("%w: 用户的邀请码不能绑定价格组", ErrInvalid)
	}
	status := "disabled"
	if enabled {
		status = "active"
	}
	var tenant string
	err = tx.QueryRow(`UPDATE invite_codes SET note=?,price_group=?,max_uses=?,expires_at=?,status=? WHERE code=? AND status<>'replaced' RETURNING COALESCE(tenant_id,'')`,
		strings.TrimSpace(in.Note), in.PriceGroup, in.MaxUses, in.ExpiresAt, status, code).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 邀请码不存在或已更换", ErrNotFound)
	}
	if err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "invite.update", "invite", code, fmt.Sprintf("状态 %s，上限 %d", status, in.MaxUses), now); err != nil {
		return err
	}
	return tx.Commit()
}

type InviteView struct {
	ShareCode string        `json:"shareCode,omitempty"`
	Code      string        `json:"code,omitempty"`
	Status    string        `json:"status,omitempty"`
	MaxUses   int64         `json:"maxUses"`
	Used      int64         `json:"used"`
	Invited   int64         `json:"invited"`
	Pending   int64         `json:"pending"`
	Earned    int64         `json:"earned"`
	RebateBP  int64         `json:"rebateBp"` // products may have their own
	Days      int64         `json:"rebateDays"`
	Rebates   []RebateEntry `json:"rebates"`
	// Goal is nil while rewards for inviting are not open to this user.
	Goal *InviteGoal `json:"goal,omitempty"`
}

// RebateEntry tells an inviter what was earned, not what was bought.
type RebateEntry struct {
	Invitee string `json:"invitee"`
	Amount  int64  `json:"amount"`
	Status  string `json:"status"`
	DueAt   string `json:"dueAt"`
}

func maskName(name string) string {
	r := []rune(name)
	if len(r) == 0 {
		return "***"
	}
	return string(r[:1]) + "***"
}

func (s *Store) Invite(tenant string) (InviteView, error) {
	v := InviteView{Rebates: []RebateEntry{}}
	// Preserve the code and status for the invite page, even after the last
	// use. Only offer a code for sharing if registration can still accept it.
	var expires int64
	var active bool
	err := s.db.QueryRow(`SELECT c.code,c.status,c.max_uses,c.used,c.expires_at,t.status='active'
 FROM invite_codes c JOIN tenants t ON t.id=c.tenant_id
 WHERE c.tenant_id=? AND c.status<>'replaced' ORDER BY c.created_at DESC,c.rowid DESC LIMIT 1`, tenant).
		Scan(&v.Code, &v.Status, &v.MaxUses, &v.Used, &expires, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	if active && v.Status == "active" && (v.MaxUses == 0 || v.Used < v.MaxUses) && (expires == 0 || expires > s.Now().Unix()) {
		v.ShareCode = v.Code
	}
	set, err := s.ShopSettings()
	if err != nil {
		return v, err
	}
	v.RebateBP, v.Days = set.RebateBP, set.RebateDays
	if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM tenants WHERE invited_by=?1),
 COALESCE((SELECT sum(amount) FROM rebates WHERE tenant_id=?1 AND status='pending'),0),
 COALESCE((SELECT sum(amount) FROM rebates WHERE tenant_id=?1 AND status='paid'),0)`, tenant).Scan(&v.Invited, &v.Pending, &v.Earned); err != nil {
		return v, err
	}
	rows, err := s.db.Query(`SELECT t.name,r.amount,r.status,r.due_at FROM rebates r JOIN shop_orders o ON o.id=r.order_id LEFT JOIN gift_codes g ON g.order_id=o.id JOIN tenants t ON t.id=COALESCE(g.buyer_id,o.tenant_id)
 WHERE r.tenant_id=? ORDER BY r.due_at DESC,r.order_id LIMIT 100`, tenant)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var e RebateEntry
		var due int64
		if err = rows.Scan(&e.Invitee, &e.Amount, &e.Status, &due); err != nil {
			return v, err
		}
		e.Invitee, e.DueAt = maskName(e.Invitee), FormatTime(due)
		v.Rebates = append(v.Rebates, e)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return v, err
	}
	v.Goal, err = s.inviteGoal(tenant)
	return v, err
}

// --- Settings ---

type ShopSettings struct {
	Paused     bool  `json:"paused"`
	RebateBP   int64 `json:"rebateBp"`
	RebateDays int64 `json:"rebateDays"`
	TopupMin   int64 `json:"topupMin"`
	TopupMax   int64 `json:"topupMax"`
	// AutoReissue replaces accounts that were blocked or lost their
	// subscription, AutoReissueDaily of them within 24 hours at most.
	AutoReissue      bool  `json:"autoReissue"`
	AutoReissueDaily int64 `json:"autoReissueDaily"`
	// ClientShop says who may buy in the desktop client, see ClientShopOff.
	ClientShop int64 `json:"clientShop"`
	// ClientCodes lets clients top up by scanning a code. It counts only for those
	// who have the client shop.
	ClientCodes bool `json:"clientCodes"`
}

func shopSettings(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) (ShopSettings, error) {
	v := ShopSettings{RebateBP: 1000, RebateDays: 7, TopupMin: 100, TopupMax: 200_000, AutoReissueDaily: 5}
	rows, err := q.Query(`SELECT key,value FROM shop_settings`)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err = rows.Scan(&k, &n); err != nil {
			return v, err
		}
		switch k {
		case "paused":
			v.Paused = n != 0
		case "rebate_bp":
			v.RebateBP = n
		case "rebate_days":
			v.RebateDays = n
		case "topup_min":
			v.TopupMin = n
		case "topup_max":
			v.TopupMax = n
		case "auto_reissue":
			v.AutoReissue = n != 0
		case "auto_reissue_daily":
			v.AutoReissueDaily = n
		case "client_shop":
			v.ClientShop = n
		case "client_codes":
			v.ClientCodes = n != 0
		}
	}
	return v, rows.Err()
}

func (s *Store) ShopSettings() (ShopSettings, error) { return shopSettings(s.db) }

func (s *Store) SaveShopSettings(v ShopSettings, actor string) error {
	if v.RebateBP < 0 || v.RebateBP > 5000 || v.RebateDays < 0 || v.RebateDays > 90 || v.TopupMin < 1 || v.TopupMax < v.TopupMin || v.TopupMax > 5_000_000 {
		return fmt.Errorf("%w: 返利比例须在 0–50%%，到账天数 0–90 天，充值上限不超过 50000 元且不低于下限", ErrInvalid)
	}
	if v.AutoReissueDaily < 1 || v.AutoReissueDaily > 1000 {
		return fmt.Errorf("%w: 24 小时自动补发上限须为 1-1000 单", ErrInvalid)
	}
	if v.ClientShop < ClientShopOff || v.ClientShop > ClientShopOn {
		return fmt.Errorf("%w: 请选择客户端商店对谁开放", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, err := shopSettings(tx)
	if err != nil {
		return err
	}
	for k, n := range map[string]int64{"paused": int64(boolToInt(v.Paused)), "rebate_bp": v.RebateBP, "rebate_days": v.RebateDays, "topup_min": v.TopupMin, "topup_max": v.TopupMax,
		"auto_reissue": int64(boolToInt(v.AutoReissue)), "auto_reissue_daily": v.AutoReissueDaily, "client_shop": v.ClientShop, "client_codes": int64(boolToInt(v.ClientCodes))} {
		if _, err = tx.Exec(`INSERT INTO shop_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, n); err != nil {
			return err
		}
	}
	if before.Paused && !v.Paused {
		if err = reopenTeamsTx(tx, s.Now().Unix()); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, "", actor, "shop.settings", "shop", "", fmt.Sprintf("%+v", v), s.Now().Unix()); err != nil {
		return err
	}
	if before.AutoReissue != v.AutoReissue {
		detail := "已关闭"
		if v.AutoReissue {
			detail = fmt.Sprintf("已打开，24 小时最多 %d 单", v.AutoReissueDaily)
		}
		if err = s.recordAuditTx(tx, "", actor, "shop.auto_reissue", "shop", "", detail, s.Now().Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
