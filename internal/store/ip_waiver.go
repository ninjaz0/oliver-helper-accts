package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

// Going on in spite of a low score, see docs/ip-quality. Only the owner of a
// card can choose that: an account of a pool has other users. The choice alone
// costs nothing. What counts is that the score rule would have paused the
// computer again after it, and that the account is closed within a week of
// that. Wherever this is not certain, the order stays covered.

// ipCoverWindow is how long before an account is closed a use counts.
const ipCoverWindow = 7 * ipDay

// IPNotice is what the user reads before going on.
func IPNotice(score, line int) string {
	return fmt.Sprintf("IP 评分 %d，低于 %d。继续使用后，如果账号被封，不补发、不退款。", score, line)
}

// ipNoticeAge is how long a page or a client may show an older notice.
const ipNoticeAge = 60

// ErrIPChanged refuses an answer to a question that is not asked any more.
var ErrIPChanged = conflict("ip_changed", "状态已变化，请刷新后重试")

// IPContinue is the choice to go on.
type IPContinue struct {
	DeviceID, TenantID string
	// CardID and HeldAt are what the user had on screen.
	CardID string
	HeldAt int64
	// Line is the lowest accepted score that the notice on screen named, or 0
	// from pages and clients that do not say.
	Line int
	// Addr is the address in use at that moment.
	Addr  netip.Addr
	Actor string
}

// ContinueIP lets a computer go on with its card and ends its pause. Choosing
// again changes nothing: the first notice stands.
func (s *Store) ContinueIP(in IPContinue) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	rules, err := readIPRules(tx)
	if err != nil {
		return err
	}
	var name, kind, card, exclusive string
	err = tx.QueryRow(`SELECT d.name,t.user_kind,g.account_id,COALESCE(a.exclusive_id,'') FROM devices d JOIN tenants t ON t.id=d.tenant_id
 JOIN grants g ON g.device_id=d.id AND g.status='active' JOIN accounts a ON a.id=g.account_id
 WHERE d.id=? AND t.id=? AND d.status='active' AND t.status='active'`, in.DeviceID, in.TenantID).Scan(&name, &kind, &card, &exclusive)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 这台电脑没有正在使用的账号，请刷新后重试", ErrNotFound)
	}
	if err != nil {
		return err
	}
	if kind != UserKindExclusive || exclusive == "" {
		return coded(ErrForbidden, "ip_shared", "共用的账号不能继续使用，请换 IP")
	}
	held, err := ipHolds(tx, `WHERE device_id=?`, in.DeviceID)
	if err != nil {
		return err
	}
	var hold *IPHold
	for i := range held {
		if held[i].Rule == IPRegion {
			return conflict("ip_region", held[i].Reason(rules.Line)+"，请换到支持的地区")
		}
		hold = &held[i]
	}
	if hold == nil {
		// It has ended by itself, or this is the second click.
		return nil
	}
	// The record says what the user has read. Whoever does not say what that was
	// may still have the notice from before a change of that line.
	if card != in.CardID || hold.HeldAt != in.HeldAt || in.Line != rules.Line && (in.Line != 0 || now-rules.LineAt < ipNoticeAge) {
		return ErrIPChanged
	}
	if err = s.waiveIPTx(tx, in, name, hold.Score, rules.Line, now); err != nil {
		return err
	}
	if _, err = resumeIPTx(tx, now, "继续使用", in.Actor, `WHERE device_id=? AND rule=?`, in.DeviceID, IPScore); err != nil {
		return err
	}
	return tx.Commit()
}

// ContinueIPSignin lets a computer sign in to a card of its user in spite of a
// low score. Nothing is in use and nothing is paused yet, everything else is as
// with ContinueIP. score and line are those that the user has read.
func (s *Store) ContinueIPSignin(in IPContinue, score, line int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	rules, err := readIPRules(tx)
	if err != nil {
		return err
	}
	if rules.Score != IPPause || line != rules.Line || score >= line {
		return ErrIPChanged
	}
	var name string
	err = tx.QueryRow(`SELECT d.name FROM devices d JOIN tenants t ON t.id=d.tenant_id JOIN exclusive_accounts x ON x.tenant_id=t.id
 WHERE d.id=? AND t.id=? AND x.id=? AND d.status='active' AND t.status='active' AND t.user_kind='exclusive'`, in.DeviceID, in.TenantID, in.CardID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 账号已移除或不再可用，请刷新后重试", ErrNotFound)
	}
	if err != nil {
		return err
	}
	if err = s.waiveIPTx(tx, in, name, score, line, now); err != nil {
		return err
	}
	return tx.Commit()
}

// IPWaived reports whether the user of a computer goes on with a card in spite
// of a low score.
func (s *Store) IPWaived(tenant, device, card string) (waived bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ip_waivers WHERE device_id=? AND card_id=? AND tenant_id=?)`, device, card, tenant).Scan(&waived)
	return waived, err
}

// waiveIPTx writes the choice down: which computer and card, what address and
// score, and what its user has read.
func (s *Store) waiveIPTx(tx *sql.Tx, in IPContinue, name string, score, line int, now int64) error {
	if _, err := tx.Exec(`INSERT INTO ip_waivers(device_id,card_id,tenant_id,device_name,ip,score,notice,actor,at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(device_id,card_id) DO NOTHING`,
		in.DeviceID, in.CardID, in.TenantID, name, addrText(in.Addr), score, IPNotice(score, line), in.Actor, now); err != nil {
		return err
	}
	if err := recordIPChange(tx, IPChange{DeviceID: in.DeviceID, TenantID: in.TenantID, Rule: IPScore, Kind: "continue", Score: score, Actor: in.Actor, At: now}); err != nil {
		return err
	}
	return s.recordAuditTx(tx, in.TenantID, in.Actor, "ip.continue", "exclusive", in.CardID, "「"+name+"」"+IPNotice(score, line), now)
}

func addrText(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}

// IPUse is a time in which the score rule would have paused a computer.
type IPUse struct {
	DeviceID, TenantID, CardID string
	Addr                       netip.Addr
	Score                      int
	From, To                   time.Time
}

// RecordIPUse writes it down, if it lies after the choice to go on. A use that
// goes on makes its record longer.
func (s *Store) RecordIPUse(u IPUse) error {
	from, to := u.From.Unix(), u.To.Unix()
	if !u.Addr.IsValid() || u.CardID == "" || to < from {
		return ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rules, err := readIPRules(tx)
	if err != nil || rules.Score != IPPause || u.Score >= rules.Line {
		return err
	}
	var counts bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM ip_waivers w JOIN grants g ON g.device_id=w.device_id AND g.account_id=w.card_id AND g.status='active'
 WHERE w.device_id=?1 AND w.card_id=?2 AND w.tenant_id=?3 AND w.at<=?4
 AND NOT EXISTS(SELECT 1 FROM ip_holds h WHERE h.device_id=w.device_id)
 AND NOT EXISTS(SELECT 1 FROM ip_passes p WHERE p.tenant_id=?3 AND (p.until=0 OR p.until>?5)))`, u.DeviceID, u.CardID, u.TenantID, from, s.now().Unix()).Scan(&counts); err != nil || !counts {
		return err
	}
	var id, last int64
	err = tx.QueryRow(`SELECT id,last_at FROM ip_uses WHERE device_id=? AND card_id=? AND ip=? AND first_at=?`, u.DeviceID, u.CardID, u.Addr.String(), from).Scan(&id, &last)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.Exec(`INSERT INTO ip_uses(device_id,card_id,tenant_id,ip,score,first_at,last_at) VALUES(?,?,?,?,?,?,?)`, u.DeviceID, u.CardID, u.TenantID, u.Addr.String(), u.Score, from, to)
	case err == nil && to-last < 60:
		return nil // once a minute is enough
	case err == nil:
		_, err = tx.Exec(`UPDATE ip_uses SET last_at=?,score=? WHERE id=?`, to, u.Score, id)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// IPExclusion is why an order is not covered, as it was found when the account
// turned out to be closed.
type IPExclusion struct {
	Device      string `json:"device"`
	ClosedAt    int64  `json:"closedAt"`
	WaivedAt    int64  `json:"waivedAt"`
	WaivedIP    string `json:"waivedIp"`
	WaivedScore int    `json:"waivedScore"`
	Notice      string `json:"notice"`
	UsedIP      string `json:"usedIp"`
	UsedScore   int    `json:"usedScore"`
	UsedFrom    int64  `json:"usedFrom"`
	UsedTo      int64  `json:"usedTo"`
	LiftedAt    int64  `json:"liftedAt,omitempty"`
}

// excludeOrderTx decides whether the order behind a card that was just found
// closed is covered. It decides once. An order that is not covered goes on
// until its end: no replacement, no refund, no stopped clock.
func excludeOrderTx(tx *sql.Tx, card string, now int64) (bool, error) {
	var order, tenant string
	err := tx.QueryRow(`SELECT id,tenant_id FROM shop_orders WHERE card_id=? AND status='active' AND ends_at>?`, card, now).Scan(&order, &tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var lifted int64
	err = tx.QueryRow(`SELECT lifted_at FROM ip_exclusions WHERE order_id=? AND card_id=?`, order, card).Scan(&lifted)
	if err == nil {
		return lifted == 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var x IPExclusion
	var device string
	err = tx.QueryRow(`SELECT u.device_id,w.device_name,w.at,w.ip,w.score,w.notice,u.ip,u.score,u.first_at,u.last_at
 FROM ip_uses u JOIN ip_waivers w ON w.device_id=u.device_id AND w.card_id=u.card_id AND w.tenant_id=u.tenant_id
 WHERE u.card_id=? AND u.tenant_id=? AND u.last_at>=? AND u.first_at>=w.at AND u.last_at<=? ORDER BY u.last_at DESC,u.id DESC LIMIT 1`, card, tenant, now-ipCoverWindow, now).
		Scan(&device, &x.Device, &x.WaivedAt, &x.WaivedIP, &x.WaivedScore, &x.Notice, &x.UsedIP, &x.UsedScore, &x.UsedFrom, &x.UsedTo)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(`INSERT INTO ip_exclusions(order_id,card_id,device_id,device_name,closed_at,waived_at,waived_ip,waived_score,notice,used_ip,used_score,used_from,used_to)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, order, card, device, x.Device, now, x.WaivedAt, x.WaivedIP, x.WaivedScore, x.Notice, x.UsedIP, x.UsedScore, x.UsedFrom, x.UsedTo); err != nil {
		return false, err
	}
	return true, orderEventTx(tx, order, OrderActive, "system", NoteBlocked+"，用低分 IP 继续使用，不在质保内", now)
}

// OrderExclusion returns why an order is or was not covered, or nil.
func (s *Store) OrderExclusion(order string) (*IPExclusion, error) {
	var x IPExclusion
	err := s.db.QueryRow(`SELECT device_name,closed_at,waived_at,waived_ip,waived_score,notice,used_ip,used_score,used_from,used_to,lifted_at FROM ip_exclusions WHERE order_id=? ORDER BY closed_at DESC LIMIT 1`, order).
		Scan(&x.Device, &x.ClosedAt, &x.WaivedAt, &x.WaivedIP, &x.WaivedScore, &x.Notice, &x.UsedIP, &x.UsedScore, &x.UsedFrom, &x.UsedTo, &x.LiftedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &x, err
}

// CoverOrder lets an order into after-sales that was not covered. Its clock
// stops as of the moment the account was found closed.
func (s *Store) CoverOrder(id, actor string) error {
	return s.withOrder(id, func(tx *sql.Tx, o Order, now int64) error {
		if !o.Excluded {
			return conflict("covered", "这个订单已按售后处理，请刷新页面")
		}
		if o.Status != OrderActive {
			return conflict("not_delivered", "这个订单已结束，不能再按售后处理")
		}
		var closed int64
		if err := tx.QueryRow(`SELECT closed_at FROM ip_exclusions WHERE order_id=? AND card_id=?`, id, o.CardID).Scan(&closed); err != nil {
			return err
		}
		if err := requireOne(tx.Exec(`UPDATE ip_exclusions SET lifted_at=?,lifted_by=? WHERE order_id=? AND card_id=? AND lifted_at=0`, now, actor, id, o.CardID)); err != nil {
			return err
		}
		if _, err := pauseOrderTx(tx, o.CardID, NoteBlocked+"，管理员改为按售后处理", now); err != nil {
			return err
		}
		if err := requireOne(tx.Exec(`UPDATE shop_orders SET paused_at=? WHERE id=? AND status='aftersale'`, min(closed, now), id)); err != nil {
			return err
		}
		return s.recordAuditTx(tx, o.TenantID, actor, "shop.cover", "order", id, o.Name, now)
	})
}

// expireIPWaiversTx forgets who went on once half a year has passed since the
// last order with that card ended.
func expireIPWaiversTx(tx *sql.Tx, now int64) error {
	const open = `NOT EXISTS(SELECT 1 FROM shop_orders o WHERE (o.card_id=%[1]s.card_id OR o.last_card_id=%[1]s.card_id OR EXISTS(SELECT 1 FROM ip_exclusions e WHERE e.order_id=o.id AND e.card_id=%[1]s.card_id))
 AND (o.status IN ('queued','active','aftersale') OR max(o.ends_at,o.closed_at)>?1))`
	for _, table := range []string{"ip_uses", "ip_waivers"} {
		at := "at"
		if table == "ip_uses" {
			at = "last_at"
		}
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE `+at+`<?1 AND `+fmt.Sprintf(open, table), now-ipHistory); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`DELETE FROM ip_exclusions WHERE closed_at<?1 AND EXISTS(SELECT 1 FROM shop_orders o WHERE o.id=ip_exclusions.order_id
 AND o.status NOT IN ('queued','active','aftersale') AND max(o.ends_at,o.closed_at)<=?1)`, now-ipHistory)
	return err
}

// IPUses lists the uses that count, of one user or of all.
func (s *Store) IPUses(tenant string, limit int) ([]IPUse, error) {
	rows, err := s.db.Query(`SELECT device_id,tenant_id,card_id,ip,score,first_at,last_at FROM ip_uses WHERE ?1='' OR tenant_id=?1 ORDER BY last_at DESC,id DESC LIMIT ?2`, tenant, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IPUse
	for rows.Next() {
		var u IPUse
		var ip string
		var from, to int64
		if err := rows.Scan(&u.DeviceID, &u.TenantID, &u.CardID, &ip, &u.Score, &from, &to); err != nil {
			return nil, err
		}
		u.Addr, _ = netip.ParseAddr(ip)
		u.From, u.To = time.Unix(from, 0), time.Unix(to, 0)
		out = append(out, u)
	}
	return out, rows.Err()
}
