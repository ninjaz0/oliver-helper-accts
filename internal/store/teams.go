package store

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
)

//go:embed teams.sql
var teamsSchema string

// A team is a number of people who buy the same product at a lower price. Everybody
// pays when they join. Once there are enough, each place becomes an order like any
// other, all of them in one transaction. If there are not enough in time, everybody
// gets the money back. In the interface it is called 拼团.

const (
	teamsKey        = "team_buy" // in shop_settings, as levelsKey
	teamsVersionKey = "team_buy_version"

	teamLength    = 12 // of 31 characters, so about 59 bits
	teamSignups   = 10 // new users for each link
	teamAfterStop = 30 * 60
)

// The states of a team, and of a place in it.
const (
	TeamWaiting = "waiting"
	TeamDone    = "done"
	TeamFailed  = "failed"

	seatRefunded = "refunded"
	seatLeft     = "left"
)

// Why a team has failed.
const (
	teamLate  = "late"
	teamLeft  = "left"
	teamEnded = "ended"
)

var (
	ErrTeamUnknown  = coded(ErrInvalid, "team_invalid", "拼团链接不对，请让朋友重新发一次")
	errTeamFull     = conflict("team_full", "这个团已经满了")
	errTeamOver     = conflict("team_over", "这个团已经结束")
	errTeamMine     = conflict("team_mine", "你已经在拼这件商品了")
	errTeamsClosed  = conflict("teams_closed", "拼团还没有开放")
	errTeamChanged  = conflict("team_changed", "拼团条件有变动，请重新确认")
	errTeamGone     = conflict("team_gone", "这件商品现在不能拼团")
	errTeamNoUse    = conflict("team_no_use", "你的价格更低，请直接购买")
	errTeamNoSignup = conflict("team_no_signup", "这个链接不能注册新账号，请用已有账号登录")
	errNoTeam       = fmt.Errorf("%w: 这个团不存在", ErrNotFound)
)

// TeamClaim makes a purchase one of a team: the one with this code, or a new one.
type TeamClaim struct {
	Code string
	// Offer is the version of the offer that the buyer has seen, for a new team.
	Offer int64
	// terms are those of a payment that has arrived.
	terms *teamTerms
}

// teamTerms are what somebody agrees to on the way to the payment page.
type teamTerms struct {
	id                        string // empty for a new team
	price, floor, need, hours int64
}

type team struct {
	seq                   int64
	id, code              string
	product, name, plan   string
	days, rebateBP        int64
	list, price, floor    int64
	need                  int64
	status, reason        string
	signups               int64
	created, ends, closed int64
}

const teamColumns = `b.seq,b.id,b.code,b.product_id,b.name,b.plan,b.days,b.rebate_bp,b.list,b.price,b.floor,b.need,b.status,b.reason,b.signups,b.created_at,b.ends_at,b.closed_at`

func scanTeam(row interface{ Scan(...any) error }) (t team, err error) {
	err = row.Scan(&t.seq, &t.id, &t.code, &t.product, &t.name, &t.plan, &t.days, &t.rebateBP, &t.list, &t.price, &t.floor, &t.need, &t.status, &t.reason, &t.signups, &t.created, &t.ends, &t.closed)
	return t, err
}

func teamsWhere(q reader, where string, args ...any) (out []team, err error) {
	err = eachRow(q, `SELECT `+teamColumns+` FROM team_buys b `+where, func(rows *sql.Rows) error {
		t, err := scanTeam(rows)
		out = append(out, t)
		return err
	}, args...)
	return out, err
}

func teamTx(q queryRower, id string) (team, error) {
	t, err := scanTeam(q.QueryRow(`SELECT `+teamColumns+` FROM team_buys b WHERE b.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = errNoTeam
	}
	return t, err
}

// plainTeam is a code as it is compared, or "" for what cannot be one.
func plainTeam(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if len(code) != teamLength || strings.Trim(code, inviteAlphabet) != "" {
		return ""
	}
	return code
}

func teamByCodeTx(q queryRower, raw string) (team, error) {
	code := plainTeam(raw)
	if code == "" {
		return team{}, ErrTeamUnknown
	}
	t, err := scanTeam(q.QueryRow(`SELECT `+teamColumns+` FROM team_buys b WHERE b.code=?`, code))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrTeamUnknown
	}
	return t, err
}

// open says why nobody can join any more. at is when somebody went to pay, paid when
// their money arrived. Somebody who went in time has a little longer for that. How long
// it takes to get here does not matter, see SettleTeams.
func (t team) open(at, paid int64) error {
	switch {
	case t.status == TeamDone:
		return errTeamFull
	case t.status != TeamWaiting || at >= t.ends || paid >= t.ends+purchaseGrace:
		return errTeamOver
	}
	return nil
}

// sells reports whether a product as it is now is still what the team buys. If not,
// there is nothing to compare with: the team goes on with what was agreed.
func (t team) sells(p Product) bool {
	return p.Effect == EffectExclusive && p.Plan == t.plan && p.Days == t.days
}

type seat struct {
	id, team, tenant, name string
	cash, bonus            int64
	status                 string
	created, closed        int64
}

const seatColumns = `s.id,s.team_id,s.tenant_id,t.name,s.cash,s.bonus,s.status,s.created_at,s.closed_at FROM team_seats s JOIN tenants t ON t.id=s.tenant_id `

func scanSeat(row interface{ Scan(...any) error }) (v seat, err error) {
	err = row.Scan(&v.id, &v.team, &v.tenant, &v.name, &v.cash, &v.bonus, &v.status, &v.created, &v.closed)
	return v, err
}

func seatsWhere(q reader, where string, args ...any) (out []seat, err error) {
	err = eachRow(q, `SELECT `+seatColumns+where, func(rows *sql.Rows) error {
		v, err := scanSeat(rows)
		out = append(out, v)
		return err
	}, args...)
	return out, err
}

// ---------- offers ----------

type teamSale struct {
	price, need, hours, total, used, version int64
}

// room says whether a team of so many can be started. Those that wait keep their places.
func (v teamSale) room(need int64) bool { return v.total == 0 || v.used+need <= v.total }

// teamSaleTx is what a product can be bought for in a new team, or errTeamGone. used is
// there in any case.
func teamSaleTx(q queryRower, product string) (v teamSale, err error) {
	var active bool
	err = q.QueryRow(`SELECT COALESCE(o.active,0),COALESCE(o.price,0),COALESCE(o.need,0),COALESCE(o.hours,0),COALESCE(o.total,0),COALESCE(o.version,0),
 (SELECT COALESCE(sum(b.need),0) FROM team_buys b WHERE b.product_id=?1 AND b.status IN ('waiting','done')) FROM (SELECT 1) LEFT JOIN team_offers o ON o.product_id=?1`, product).
		Scan(&active, &v.price, &v.need, &v.hours, &v.total, &v.version, &v.used)
	if err == nil && !active {
		err = errTeamGone
	}
	return v, err
}

func (v pricing) floor(product string) int64 { return max(v.floors[product], 1) }

// TeamDeal is what a team costs one user.
type TeamDeal struct {
	Price int64 `json:"price"`
	Need  int64 `json:"need"`
	Hours int64 `json:"hours,omitempty"` // only for a new team
	Offer int64 `json:"offer,omitempty"` // its version, to send back, see TeamClaim
	// What it is compared with, without a level. Not there for whoever must not
	// learn about it, see pricing.bare.
	Base     int64  `json:"base,omitempty"`
	BaseName string `json:"baseName,omitempty"`
}

// deal is nil if this user pays no less in a team.
func (v pricing) deal(p Product, o teamOffer) (*TeamDeal, Quote, error) {
	q, err := v.quote(p, offer{team: &o})
	if err != nil || q.Pay >= q.Own {
		return nil, q, err
	}
	d := &TeamDeal{Price: q.Pay}
	if _, grouped := v.groupPrices[p.ID]; !grouped {
		d.Base, d.BaseName = q.Base, "普通价"
	} else if !v.open || !v.bare(p) {
		d.Base, d.BaseName = q.Base, "原价"
	}
	return d, q, nil
}

// addTeamsTx tells the shop which products this user can start a team for.
func (s *Store) addTeamsTx(q reader, tenant string, list []Product) error {
	v, err := s.pricingTx(q, tenant)
	if err != nil {
		return err
	}
	for i := range list {
		p := &list[i]
		if p.Effect != EffectExclusive {
			continue
		}
		sale, err := teamSaleTx(q, p.ID)
		if errors.Is(err, errTeamGone) || err == nil && !sale.room(sale.need) {
			continue
		}
		if err != nil {
			return err
		}
		if !p.AllowQueue {
			if free, err := cardFreeTx(q, p.Plan, tenant, s.Now().Unix()); err != nil {
				return err
			} else if !free {
				continue
			}
		}
		plain := *p // which has the price of this user already
		if err = q.QueryRow(`SELECT price FROM shop_products WHERE id=?`, p.ID).Scan(&plain.Price); err != nil {
			return err
		}
		d, _, err := v.deal(plain, teamOffer{price: sale.price, floor: v.floor(p.ID)})
		if err != nil {
			return err
		}
		if d != nil {
			d.Need, d.Hours, d.Offer = sale.need, sale.hours, sale.version
			p.Team = d
		}
	}
	return nil
}

// ---------- whose turn it is ----------

// inTimeSQL is true for a payment (u) of the team (b) whose money has arrived in time.
var inTimeSQL = fmt.Sprintf(`(u.status='paid' AND u.created_at<b.ends_at AND u.paid_at<b.ends_at+%d AND u.paid_at<=u.created_at+%d)`, purchaseGrace, topupTTL+purchaseGrace)

var errTeamTurn = conflict("purchase_waiting", "前面的付款还在处理，请稍候再试")

// teamBehindTx reports whether money of somebody else has arrived before and still waits
// for the same thing: a place in this team, or without one, a new team for a product of
// which only so many can be sold. Its order may have had to wait, for maintenance or a
// fault. SettleTeamPayments works them off one after the other. no is the payment that
// wants something now, or empty for a purchase from the balance.
func teamBehindTx(tx *sql.Tx, team, product, no string) (behind bool, err error) {
	const before = ` AND u.no<>?2 AND (?2='' OR e.id<(SELECT x.id FROM topups y CROSS JOIN wallet_entries x ON x.tenant_id=y.tenant_id AND x.kind='topup' AND x.ref=y.no WHERE y.no=?2)))`
	const entry = `CROSS JOIN wallet_entries e ON e.tenant_id=u.tenant_id AND e.kind='topup' AND e.ref=u.no`
	q, id := `SELECT EXISTS(SELECT 1 FROM team_buys b CROSS JOIN team_payments m ON m.team_id=b.id CROSS JOIN topup_purchases p ON p.topup_no=m.topup_no CROSS JOIN topups u ON u.no=m.topup_no `+entry+`
 WHERE b.id=?1 AND b.status='waiting' AND p.status='waiting' AND `+inTimeSQL+before, team
	if team == "" {
		q, id = `SELECT EXISTS(SELECT 1 FROM team_offers o CROSS JOIN topup_purchases p ON p.status='waiting' AND p.product_id=o.product_id CROSS JOIN topups u ON u.no=p.topup_no
 CROSS JOIN team_payments m ON m.topup_no=u.no AND m.team_id='' `+entry+`
 WHERE o.product_id=?1 AND o.total>0 AND u.status='paid' AND u.paid_at<=u.created_at+`+fmt.Sprint(topupTTL+purchaseGrace)+before, product
	}
	err = tx.QueryRow(q, id, no).Scan(&behind)
	return behind, err
}

// teamRounds is how many payments SettleTeamPayments tries at most, and teamRound how
// many of them for one team.
const (
	teamRounds = 50
	teamRound  = 10
)

// SettleTeamPayments does for teams what SettlePurchases does for everything else.
//
// Payments for the same team stand in a line, in the order in which their money came.
// Each line has a turn before any has a second one, and one that has failed goes to the
// back in the next round, so no team waits for the faults of another.
func (s *Store) SettleTeamPayments() error {
	lines, err := s.teamLines()
	if err != nil {
		return err
	}
	var failed error
	for turn, tried := 0, 0; turn < teamRound && len(lines) > 0; turn++ {
		var more []teamLine
		for _, l := range lines {
			if tried++; tried > teamRounds {
				return failed
			}
			waits, err := s.settleTeamPayment(l.key, l.nos[turn])
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", l.nos[turn], err))
			}
			if !waits && turn+1 < len(l.nos) {
				more = append(more, l)
			}
		}
		lines = more
	}
	return failed
}

type teamLine struct {
	key string
	nos []string
}

// teamLines are the payments that wait for a place, by the entries in the ledger: they
// have the order in which money came, also within a second. New teams stand in one line
// if only so many can be sold.
func (s *Store) teamLines() (lines []teamLine, err error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	set, err := s.ShopSettings()
	if err != nil {
		return nil, err
	}
	at, tried := map[string]int{}, map[string]int64{}
	err = eachRow(s.db, `SELECT p.topup_no,CASE WHEN m.team_id<>'' THEN m.team_id WHEN o.total>0 THEN 'new:'||p.product_id ELSE p.topup_no END
 FROM topup_purchases p CROSS JOIN team_payments m ON m.topup_no=p.topup_no CROSS JOIN topups u ON u.no=p.topup_no
 CROSS JOIN wallet_entries e ON e.tenant_id=u.tenant_id AND e.kind='topup' AND e.ref=u.no LEFT JOIN team_offers o ON o.product_id=p.product_id
 WHERE p.status='waiting' AND u.status='paid' ORDER BY e.id`, func(rows *sql.Rows) error {
		var no, key string
		if err := rows.Scan(&no, &key); err != nil {
			return err
		}
		i, ok := at[key]
		if !ok {
			i, at[key] = len(lines), len(lines)
			lines = append(lines, teamLine{key: key})
		}
		lines[i].nos = append(lines[i].nos, no)
		if first, ok := s.teamTried[no]; ok && !set.Paused { // maintenance does not count
			tried[no] = first
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.teamTried = tried
	maps.DeleteFunc(s.teamFaults, func(key string, _ int64) bool { _, ok := at[key]; return !ok })
	slices.SortStableFunc(lines, func(a, b teamLine) int { return cmp.Compare(s.teamFaults[a.key], s.teamFaults[b.key]) })
	return lines, nil
}

// settleTeamPayment tries one payment, and gives it up if it still fails ten minutes
// after its first try. waits is true if it may have its order later.
func (s *Store) settleTeamPayment(line, no string) (waits bool, err error) {
	if err = s.settlePurchase(no); err != nil {
		s.exclusiveMu.Lock()
		defer s.exclusiveMu.Unlock()
		if s.teamTried == nil || s.teamFaults == nil {
			s.teamTried, s.teamFaults = map[string]int64{}, map[string]int64{}
		}
		s.teamFault++
		s.teamFaults[line] = s.teamFault
		now := s.Now().Unix()
		if first, ok := s.teamTried[no]; !ok {
			s.teamTried[no] = now
		} else if now-first >= purchaseGrace {
			err = errors.Join(err, s.giveUpTeamPayment(no))
		}
	}
	if e := s.db.QueryRow(`SELECT status='waiting' FROM topup_purchases WHERE topup_no=?`, no).Scan(&waits); e != nil {
		return true, errors.Join(err, e)
	}
	return waits, err
}

// giveUpTeamPayment leaves the money in the balance, and whoever comes next has the
// place. Nothing happens if the order was placed meanwhile.
func (s *Store) giveUpTeamPayment(no string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var name string
	err = tx.QueryRow(`UPDATE topup_purchases SET status='failed',reason='下单没有成功' WHERE topup_no=?1 AND status='waiting'
 AND EXISTS(SELECT 1 FROM team_payments WHERE topup_no=?1) RETURNING name`, no).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = alertTx(tx, "team_payment", no, fmt.Sprintf("「%s」的一笔拼团付款 10 分钟没能下单，不再重试", name), s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- joining ----------

// takeSeatTx charges the wallet for a place, in a new team or in the one that is
// claimed. The last place turns all of them into orders. The caller holds
// exclusiveMu, commits with commitOrder and delivers with DispatchShop.
func (s *Store) takeSeatTx(tx *sql.Tx, tenant string, in OrderRequest) (seat, error) {
	now, actor := s.Now().Unix(), "tenant:"+tenant
	prior, err := scanSeat(tx.QueryRow(`SELECT `+seatColumns+`WHERE s.tenant_id=? AND s.idem=?`, tenant, in.Idem))
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return prior, err
	}
	set, err := shopSettings(tx)
	if err != nil {
		return seat{}, err
	}
	if set.Paused {
		return seat{}, conflict("shop_paused", "商店维护中，请稍后再试")
	}
	var kind string
	var admin bool
	err = tx.QueryRow(`SELECT user_kind,is_admin FROM tenants WHERE id=? AND status='active'`, tenant).Scan(&kind, &admin)
	if errors.Is(err, sql.ErrNoRows) {
		return seat{}, fmt.Errorf("%w: 账号已停用", ErrForbidden)
	}
	if err != nil {
		return seat{}, err
	}
	if admin {
		return seat{}, fmt.Errorf("%w: 管理员账号不能下单，请使用普通用户", ErrForbidden)
	}
	var t team
	var hours int64 // of a new team
	terms := in.Team.terms
	if in.Team.Code != "" || terms != nil && terms.id != "" {
		if terms != nil {
			t, err = teamTx(tx, terms.id)
		} else {
			t, err = teamByCodeTx(tx, in.Team.Code)
		}
		if err == nil {
			err = t.open(cmp.Or(in.agreed, now), cmp.Or(in.paid, now))
		}
		if err != nil {
			return seat{}, err
		}
		if t.product != in.ProductID {
			return seat{}, fmt.Errorf("%w: 请刷新后重试", ErrInvalid)
		}
	}
	fresh := t.id == ""
	p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1 AND p.deleted_at=0`, in.ProductID))
	sold := err == nil && (fresh || t.sells(p))
	if err != nil && (fresh || !errors.Is(err, ErrNotFound)) {
		return seat{}, err
	}
	prices, err := s.pricingTx(tx, tenant)
	if err != nil {
		return seat{}, err
	}
	if fresh {
		if p.Effect != EffectExclusive {
			return seat{}, errTeamGone
		}
		if in.Seen != nil && in.Seen.Version != p.Version {
			return seat{}, errProductChanged
		}
		if v := in.paidFor; v != nil && (v.name != p.Name || v.effect != p.Effect || v.plan != p.Plan || v.days != p.Days) {
			return seat{}, errProductChanged
		}
		if open, err := featureOpen(tx, teamsKey, tenant); err != nil {
			return seat{}, err
		} else if !open {
			return seat{}, errTeamsClosed
		}
		sale, err := teamSaleTx(tx, p.ID)
		if err != nil {
			return seat{}, err
		}
		if terms == nil && in.Team.Offer != sale.version {
			return seat{}, errTeamChanged
		}
		if terms == nil {
			terms = &teamTerms{price: sale.price, floor: prices.floor(p.ID), need: sale.need, hours: sale.hours}
		}
		if !sale.room(terms.need) {
			return seat{}, errTeamGone
		}
		t = team{id: NewID("team"), product: p.ID, name: p.Name, plan: p.Plan, days: p.Days, rebateBP: p.RebateBP, list: p.Price, price: terms.price, floor: terms.floor, need: terms.need, status: TeamWaiting, created: now}
		if t.rebateBP < 0 {
			t.rebateBP = set.RebateBP
		}
		hours = terms.hours
	}
	priced := p
	if !sold { // it goes on without the product, at the terms that were agreed
		priced = Product{ID: t.product, Effect: EffectExclusive, Price: t.list}
	}
	quote, err := prices.quote(priced, offer{team: &teamOffer{id: t.id, name: fmt.Sprintf("%d 人拼团", t.need), price: t.price, floor: t.floor}})
	if err != nil {
		return seat{}, err
	}
	if quote.Pay != in.Price {
		return seat{}, conflict("price_changed", "商品价格已更新，请确认后重新下单")
	}
	// What was agreed on the way to the payment stays agreed, as in placeOrderTx.
	agreed := in.paidFor != nil && in.paidFor.quote != nil && in.paidFor.quote.List == priced.Price
	if sold && !agreed && quote.Pay >= quote.Own {
		return seat{}, errTeamNoUse
	}
	if t.price = quote.Pay; fresh {
		if t.code, err = newTeamCode(); err != nil {
			return seat{}, err
		}
		t.ends = now + hours*3600
	}
	var mine bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_seats WHERE tenant_id=? AND product_id=? AND status='waiting')`, tenant, t.product).Scan(&mine); err != nil {
		return seat{}, err
	}
	if mine {
		return seat{}, errTeamMine
	}
	limited := Product{ID: t.product}
	if err = tx.QueryRow(`SELECT max_per_user FROM shop_products WHERE id=?`, t.product).Scan(&limited.MaxPerUser); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errTeamGone
		}
		return seat{}, err
	}
	if err = limitTx(tx, tenant, limited); err != nil {
		return seat{}, err
	}
	if err = s.becomeExclusiveTx(tx, tenant, kind, actor, now); err != nil {
		return seat{}, err
	}
	if sold && !p.AllowQueue {
		if free, err := cardFreeTx(tx, p.Plan, tenant, now); err != nil {
			return seat{}, err
		} else if !free {
			return seat{}, errSoldOut
		}
	}
	w, err := walletTx(tx, tenant)
	if err != nil {
		return seat{}, err
	}
	v := seat{id: NewID("ord"), team: t.id, tenant: tenant, bonus: min(w.Bonus, quote.Pay), status: TeamWaiting, created: now}
	if v.cash = quote.Pay - v.bonus; w.Cash < v.cash {
		return seat{}, conflict("insufficient_balance", fmt.Sprintf("余额不足，还差 %s 元", Yuan(v.cash-w.Cash)))
	}
	if fresh {
		if _, err = tx.Exec(`INSERT INTO team_buys(id,code,product_id,name,plan,days,rebate_bp,list,price,floor,need,created_at,ends_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			t.id, t.code, t.product, t.name, t.plan, t.days, t.rebateBP, t.list, t.price, t.floor, t.need, t.created, t.ends); err != nil {
			return seat{}, err
		}
	}
	if _, err = tx.Exec(`INSERT INTO team_seats(id,team_id,tenant_id,product_id,cash,bonus,idem,created_at) VALUES(?,?,?,?,?,?,?,?)`, v.id, t.id, tenant, t.product, v.cash, v.bonus, in.Idem, now); err != nil {
		return seat{}, err
	}
	if err = saveQuoteTx(tx, v.id, quote); err != nil {
		return seat{}, err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "order", ref: v.id, note: fmt.Sprintf("%s · %d 人拼团", t.name, t.need), actor: actor, cash: -v.cash, bonus: -v.bonus}, now); err != nil {
		return seat{}, err
	}
	action := "team.join"
	if fresh {
		action = "team.start"
	}
	if err = s.recordAuditTx(tx, tenant, actor, action, "team", t.id, fmt.Sprintf("%s · 充值余额 %s 元 · 返利余额 %s 元", t.name, Yuan(v.cash), Yuan(v.bonus)), now); err != nil {
		return seat{}, err
	}
	if err = s.fillTeamTx(tx, t, now); err != nil {
		return seat{}, err
	}
	return scanSeat(tx.QueryRow(`SELECT `+seatColumns+`WHERE s.id=?`, v.id))
}

func newTeamCode() (string, error) {
	b := make([]byte, teamLength)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(inviteAlphabet))))
		if err != nil {
			return "", err
		}
		b[i] = inviteAlphabet[n.Int64()]
	}
	return string(b), nil
}

// fillTeamTx makes the orders if everybody is there. Whoever cannot get an account
// any more, suspended, an administrator or in a pool by now, is paid back first and leaves a place.
func (s *Store) fillTeamTx(tx *sql.Tx, t team, now int64) error {
	seats, err := seatsWhere(tx, `WHERE s.team_id=? AND s.status='waiting' ORDER BY s.seq`, t.id)
	if err != nil || int64(len(seats)) < t.need {
		return err
	}
	lost, err := seatsWhere(tx, `WHERE s.team_id=? AND s.status='waiting' AND NOT (t.is_admin=0 AND `+exclusiveOwnerSQL+`) ORDER BY s.seq`, t.id, now)
	if err != nil {
		return err
	}
	for _, v := range lost {
		if err = s.payBackSeatTx(tx, t, v, seatLeft, "不能继续拼团，已退款", "system", now); err != nil {
			return err
		}
	}
	if len(lost) > 0 {
		return nil
	}
	for _, v := range seats {
		if _, err = tx.Exec(`INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,idem) VALUES(?,?,?,?,'exclusive',?,?,?,?,?,'queued',?,?)`,
			v.id, v.tenant, t.product, t.name, t.plan, t.days, t.rebateBP, v.cash, v.bonus, now, "team:"+v.id); err != nil {
			return err
		}
		if err = requireOne(tx.Exec(`UPDATE team_seats SET status='done',closed_at=? WHERE id=? AND status='waiting'`, now, v.id)); err != nil {
			return err
		}
		if err = orderEventTx(tx, v.id, OrderQueued, "system", fmt.Sprintf("%d 人拼成", t.need), now); err != nil {
			return err
		}
		if err = s.recordAuditTx(tx, v.tenant, "system", "shop.order", "order", v.id, fmt.Sprintf("%s · 拼团 · 充值余额 %s 元 · 返利余额 %s 元", t.name, Yuan(v.cash), Yuan(v.bonus)), now); err != nil {
			return err
		}
	}
	return requireOne(tx.Exec(`UPDATE team_buys SET status='done',closed_at=? WHERE id=? AND status='waiting'`, now, t.id))
}

// ---------- giving up ----------

// payBackSeatTx returns what a place has cost, once.
func (s *Store) payBackSeatTx(tx *sql.Tx, t team, v seat, status, note, actor string, now int64) error {
	if err := requireOne(tx.Exec(`UPDATE team_seats SET status=?,closed_at=? WHERE id=? AND status='waiting'`, status, now, v.id)); err != nil {
		return err
	}
	if _, err := moveWalletTx(tx, walletMove{tenant: v.tenant, kind: "order_refund", ref: v.id, note: t.name + " · " + note, actor: actor, cash: v.cash, bonus: v.bonus}, now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, v.tenant, actor, "team.refund", "team", t.id, fmt.Sprintf("%s · %s · 充值余额 %s 元 · 返利余额 %s 元", t.name, note, Yuan(v.cash), Yuan(v.bonus)), now)
}

// failTeamTx ends a team and pays everybody back who is in it.
func (s *Store) failTeamTx(tx *sql.Tx, t team, reason, note, actor string, now int64) error {
	seats, err := seatsWhere(tx, `WHERE s.team_id=? AND s.status='waiting' ORDER BY s.seq`, t.id)
	if err != nil {
		return err
	}
	for _, v := range seats {
		if err = s.payBackSeatTx(tx, t, v, seatRefunded, note, actor, now); err != nil {
			return err
		}
	}
	return requireOne(tx.Exec(`UPDATE team_buys SET status='failed',reason=?,closed_at=? WHERE id=? AND status='waiting'`, reason, now, t.id))
}

// LeaveTeam pays one place back. The others stay. The last one ends the team. It names
// the place, so asking again after joining once more does not give up the new one.
func (s *Store) LeaveTeam(id, place, tenant string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := teamTx(tx, id)
	if err != nil {
		return err
	}
	v, err := scanSeat(tx.QueryRow(`SELECT `+seatColumns+`WHERE s.id=? AND s.team_id=? AND s.tenant_id=?`, place, id, tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return errNoTeam
	}
	if err != nil {
		return err
	}
	switch v.status {
	case TeamDone:
		return conflict("team_done", "已经拼成了，请到订单里处理")
	case seatLeft, seatRefunded:
		return nil
	}
	now, actor := s.Now().Unix(), "tenant:"+tenant
	if err = s.payBackSeatTx(tx, t, v, seatLeft, "退出拼团", actor, now); err != nil {
		return err
	}
	var left bool
	if err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM team_seats WHERE team_id=? AND status='waiting')`, id).Scan(&left); err != nil {
		return err
	}
	if left {
		if err = s.failTeamTx(tx, t, teamLeft, "", actor, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EndTeam is for the administrator.
func (s *Store) EndTeam(id, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := teamTx(tx, id)
	if err != nil {
		return err
	}
	switch t.status {
	case TeamFailed:
		return nil
	case TeamDone:
		return conflict("team_done", "这个团已经拼成，请在订单里处理")
	}
	now := s.Now().Unix()
	if err = s.failTeamTx(tx, t, teamEnded, "拼团已结束，已退款", actor, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "team.end", "team", t.id, t.name, now); err != nil {
		return err
	}
	return tx.Commit()
}

// lateTeamsSQL are the teams whose time is up. One that somebody went to pay for
// before the end waits a little longer for the money, and for money that has arrived in
// time until it has a place or giveUpTeamPayment ends that. CROSS JOIN starts from the few
// payments of the team instead of all there ever were. Parameter: now.
var lateTeamsSQL = `WHERE b.status='waiting' AND b.ends_at<=?1 AND NOT EXISTS(
 SELECT 1 FROM team_payments m CROSS JOIN topup_purchases p ON p.topup_no=m.topup_no CROSS JOIN topups u ON u.no=m.topup_no
 WHERE m.team_id=b.id AND p.status='waiting' AND (` + inTimeSQL + fmt.Sprintf(`
 OR u.status IN ('pending','expired') AND u.created_at<b.ends_at AND ?1<b.ends_at+%d AND ?1<=u.created_at+%d))`, purchaseGrace, topupTTL+purchaseGrace)

// SettleTeams pays back the teams that did not fill up in time, after SettlePurchases
// had its turn: a payment that has arrived in time holds its team until then. Nothing
// ends while the shop is closed, as nobody can join then.
func (s *Store) SettleTeams() error {
	set, err := s.ShopSettings()
	if err != nil || set.Paused {
		return err
	}
	due, err := teamsWhere(s.db, lateTeamsSQL+` ORDER BY b.ends_at LIMIT 50`, s.Now().Unix())
	if err != nil {
		return err
	}
	var failed error
	for _, t := range due {
		if err := s.settleTeam(t.id); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", t.id, err))
		}
	}
	return failed
}

func (s *Store) settleTeam(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	// Somebody may have joined since, or the shop was closed.
	due, err := teamsWhere(tx, lateTeamsSQL+` AND b.id=?2`, now, id)
	if err != nil || len(due) == 0 {
		return err
	}
	if set, err := shopSettings(tx); err != nil || set.Paused {
		return err
	}
	if err = s.failTeamTx(tx, due[0], teamLate, "没拼成，已退款", "system", now); err != nil {
		return err
	}
	return tx.Commit()
}

// reopenTeamsTx gives teams some time after the shop was closed.
func reopenTeamsTx(tx *sql.Tx, now int64) error {
	_, err := tx.Exec(`UPDATE team_buys SET ends_at=?1 WHERE status='waiting' AND ends_at<?1`, now+teamAfterStop)
	return err
}

// ---------- registering ----------

// TeamsKnown reports whether there was ever a team. Before that every code is wrong.
func (s *Store) TeamsKnown() (yes bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_buys)`).Scan(&yes)
	return yes, err
}

// teamInviterTx: whoever registers with the link of a team was invited by the one who
// has started it, if that user has a code to invite with. Somebody who never had one
// brings friends all the same, but earns nothing from them. Somebody whose code was
// stopped or used up brings nobody: the link is only good for those with an account.
func teamInviterTx(tx *sql.Tx, raw string, now int64) (t team, code, inviter string, err error) {
	if t, err = teamByCodeTx(tx, raw); err != nil {
		return t, "", "", err
	}
	if err = t.open(now, now); err != nil {
		return t, "", "", err
	}
	var active, has bool
	err = tx.QueryRow(`SELECT t.status='active',COALESCE((SELECT c.code FROM invite_codes c WHERE c.tenant_id=t.id AND c.status='active'),''),
 EXISTS(SELECT 1 FROM invite_codes c WHERE c.tenant_id=t.id) FROM team_seats s JOIN tenants t ON t.id=s.tenant_id WHERE s.team_id=? ORDER BY s.seq LIMIT 1`, t.id).Scan(&active, &code, &has)
	if err != nil {
		return t, "", "", err
	}
	if !active || has && code == "" || t.signups >= teamSignups {
		return t, "", "", errTeamNoSignup
	}
	if code != "" {
		if _, inviter, _, err = useInviteTx(tx, code, now); errors.Is(err, errInvite) {
			return t, "", "", errTeamNoSignup
		} else if err != nil {
			return t, "", "", err
		}
	}
	return t, code, inviter, requireOne(tx.Exec(`UPDATE team_buys SET signups=signups+1 WHERE id=?`, t.id))
}

// ---------- for the user ----------

// TeamPerson is somebody who has paid. Others are only known by a letter.
type TeamPerson struct {
	Name string `json:"name"`
	Me   bool   `json:"me,omitempty"`
}

// TeamView is a team as a user sees it.
type TeamView struct {
	ID        string       `json:"id"`
	Code      string       `json:"code"`
	ProductID string       `json:"productId"`
	Name      string       `json:"name"`
	Plan      string       `json:"plan"`
	Days      int64        `json:"days"`
	Price     int64        `json:"price"`
	Need      int64        `json:"need"`
	People    []TeamPerson `json:"people"`
	Status    string       `json:"status"`
	EndsAt    string       `json:"endsAt"`
	// Closing: the time is up, but a payment is on its way.
	Closing bool `json:"closing,omitempty"`
	// Ended: the administrator has ended it.
	Ended bool `json:"ended,omitempty"`

	// For whoever is or was in it. Seat is their place, to leave it. Order is the number
	// of their order, once there is one.
	In      bool   `json:"in,omitempty"`
	Left    bool   `json:"left,omitempty"` // they may join again as long as it waits
	Started bool   `json:"started,omitempty"`
	At      string `json:"at,omitempty"`
	Seat    string `json:"seat,omitempty"`
	Order   string `json:"order,omitempty"`

	// For everybody else, and after it has failed. Own is what they pay without a team,
	// 0 if it is not for sale. Deal is not there if that is no more than the price of the team.
	Own  int64     `json:"own,omitempty"`
	Deal *TeamDeal `json:"deal,omitempty"`
}

// TeamCover is all that somebody with the link and no account gets to know.
type TeamCover struct {
	Code    string       `json:"code"`
	Name    string       `json:"name"`
	Plan    string       `json:"plan"`
	Days    int64        `json:"days"`
	Price   int64        `json:"price"`
	List    int64        `json:"list,omitempty"` // the normal price, if it is more
	Need    int64        `json:"need"`
	People  []TeamPerson `json:"people"`
	Status  string       `json:"status"`
	EndsAt  string       `json:"endsAt"`
	Now     string       `json:"now"` // for a page whose clock is wrong
	Closing bool         `json:"closing,omitempty"`
}

func (s *Store) teamViewTx(q reader, t team, tenant string, now int64) (v TeamView, err error) {
	v = TeamView{ID: t.id, Code: t.code, ProductID: t.product, Name: t.name, Plan: t.plan, Days: t.days, Price: t.price, Need: t.need, People: []TeamPerson{},
		Status: t.status, EndsAt: FormatTime(t.ends), Closing: t.status == TeamWaiting && now >= t.ends, Ended: t.reason == teamEnded}
	seats, err := seatsWhere(q, `WHERE s.team_id=? ORDER BY s.seq`, t.id)
	if err != nil {
		return v, err
	}
	for i, p := range seats {
		me := p.tenant == tenant
		if me {
			v.In, v.At, v.Seat, v.Order = p.status != seatLeft, FormatTime(p.created), p.id, ""
			v.Started = i == 0
			if p.status == TeamDone {
				v.Order = p.id
			}
		}
		if p.status != seatLeft {
			name := p.name
			if !me {
				name = string([]rune(name)[:min(1, len([]rune(name)))])
			}
			v.People = append(v.People, TeamPerson{Name: name, Me: me})
		}
	}
	v.Left = v.At != "" && !v.In
	return v, nil
}

// Teams are those a user has paid for, the one they joined last first.
func (s *Store) Teams(tenant string) ([]TeamView, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return s.teamsTx(tx, tenant, `ORDER BY (SELECT max(s.seq) FROM team_seats s WHERE s.team_id=b.id AND s.tenant_id=?1) DESC LIMIT 100`)
}

func (s *Store) teamsTx(q reader, tenant, rest string) ([]TeamView, error) {
	list, err := teamsWhere(q, `WHERE EXISTS(SELECT 1 FROM team_seats s WHERE s.team_id=b.id AND s.tenant_id=?1) `+rest, tenant)
	out := []TeamView{}
	for _, t := range list {
		v, err := s.teamViewTx(q, t, tenant, s.Now().Unix())
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, err
}

// productOfTeam is what the team buys as it is sold now, or ErrNotFound.
func productOfTeam(q queryRower, t team) (Product, error) {
	p, err := scanProduct(q.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1 AND p.deleted_at=0`, t.product))
	if err == nil && !t.sells(p) {
		err = ErrNotFound
	}
	return p, err
}

// CoverOfTeam is what somebody with the link sees before signing in.
func (s *Store) CoverOfTeam(code string) (c TeamCover, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	t, err := teamByCodeTx(tx, code)
	if err != nil {
		return c, err
	}
	v, err := s.teamViewTx(tx, t, "", s.Now().Unix())
	if err != nil {
		return c, err
	}
	c = TeamCover{Code: v.Code, Name: v.Name, Plan: v.Plan, Days: v.Days, Price: v.Price, Need: v.Need, People: v.People, Status: v.Status, EndsAt: v.EndsAt, Now: FormatTime(s.Now().Unix()), Closing: v.Closing}
	p, err := productOfTeam(tx, t)
	if errors.Is(err, ErrNotFound) {
		return c, nil
	}
	if p.Price > t.price {
		c.List = p.Price
	}
	return c, err
}

// LookTeam is what a user with the link sees.
func (s *Store) LookTeam(tenant, code string) (v TeamView, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	t, err := teamByCodeTx(tx, code)
	if err != nil {
		return v, err
	}
	if v, err = s.teamViewTx(tx, t, tenant, s.Now().Unix()); err != nil || v.In && t.status != TeamFailed {
		return v, err
	}
	p, err := productOfTeam(tx, t)
	if errors.Is(err, ErrNotFound) {
		// It goes on all the same, there is just nothing to compare it with.
		v.Deal = &TeamDeal{Price: t.price, Need: t.need}
		return v, nil
	}
	if err != nil {
		return v, err
	}
	prices, err := s.pricingTx(tx, tenant)
	if err != nil {
		return v, err
	}
	d, q, err := prices.deal(p, teamOffer{price: t.price, floor: t.floor})
	if v.Own = q.Own; d != nil {
		d.Need = t.need
		v.Deal = d
	}
	return v, err
}

// teamOfSeat is the answer to whoever has just joined.
func (s *Store) teamOfSeat(q reader, id string) (*TeamView, error) {
	var teamID, tenant string
	err := q.QueryRow(`SELECT team_id,tenant_id FROM team_seats WHERE id=?`, id).Scan(&teamID, &tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := teamTx(q, teamID)
	if err != nil {
		return nil, err
	}
	v, err := s.teamViewTx(q, t, tenant, s.Now().Unix())
	return &v, err
}

// ---------- payments ----------

func saveTeamPaymentTx(tx *sql.Tx, no string, v teamTerms) error {
	_, err := tx.Exec(`INSERT INTO team_payments(topup_no,team_id,price,floor,need,hours) VALUES(?,?,?,?,?,?)`, no, v.id, v.price, v.floor, v.need, v.hours)
	return err
}

// teamPaymentTx is nil for a payment that is for no team.
func teamPaymentTx(q queryRower, no string) (*teamTerms, error) {
	var v teamTerms
	err := q.QueryRow(`SELECT team_id,price,floor,need,hours FROM team_payments WHERE topup_no=?`, no).Scan(&v.id, &v.price, &v.floor, &v.need, &v.hours)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

// termsOfSeatTx is what a payment for this place would have to remember.
func termsOfSeatTx(tx *sql.Tx, v seat, joined bool) (out purchaseTerms, err error) {
	t, err := teamTx(tx, v.team)
	if err != nil {
		return out, err
	}
	out = purchaseTerms{name: t.name, effect: EffectExclusive, plan: t.plan, days: t.days, rebateBP: t.rebateBP}
	out.team = &teamTerms{price: t.price, floor: t.floor, need: t.need, hours: (t.ends - t.created) / 3600}
	if joined {
		out.team.id = t.id
	}
	out.quote, err = quoteOf(tx, v.id)
	return out, err
}

// ---------- the administrator ----------

type teamSettings struct{ open, version int64 }

func teamSettingsTx(q reader) (v teamSettings, err error) {
	err = eachRow(q, `SELECT key,value FROM shop_settings WHERE key IN (?,?)`, func(rows *sql.Rows) error {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		*map[string]*int64{teamsKey: &v.open, teamsVersionKey: &v.version}[key] = n
		return nil
	}, teamsKey, teamsVersionKey)
	return v, err
}

// changeTeams runs a change of the administrator if nobody else has made one since
// version was read.
func (s *Store) changeTeams(version int64, change func(tx *sql.Tx, now int64) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := teamSettingsTx(tx)
	if err != nil {
		return err
	}
	if set.version != version {
		return conflict("teams_changed", "拼团设置已被修改，请刷新后重试")
	}
	if err = setShopTx(tx, teamsVersionKey, version+1); err != nil {
		return err
	}
	if err = change(tx, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenTeams says who may start a team, see FeatureOff. Those that wait go on.
func (s *Store) OpenTeams(open, version int64, actor string) error {
	if open < FeatureOff || open > FeatureOn {
		return fmt.Errorf("%w: 请选择对谁开放", ErrInvalid)
	}
	return s.changeTeams(version, func(tx *sql.Tx, now int64) error {
		if err := setShopTx(tx, teamsKey, open); err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "teams.open", "shop", "", []string{"不开放", "只给内测用户", "所有人"}[open], now)
	})
}

// TeamOffer is a product and what it costs a team, for the administrator.
type TeamOffer struct {
	ProductID string `json:"productId"`
	Name      string `json:"name"`
	List      int64  `json:"list"`
	Floor     int64  `json:"floor,omitempty"`
	Listed    bool   `json:"listed"`
	Active    bool   `json:"active"`
	Price     int64  `json:"price,omitempty"` // 0 if it was never set
	Need      int64  `json:"need,omitempty"`
	Hours     int64  `json:"hours,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Sold      int64  `json:"sold"`
	Held      int64  `json:"held"` // places of teams that wait
}

type TeamAdmin struct {
	Open    int64       `json:"open"`
	Version int64       `json:"version"`
	Waiting int64       `json:"waiting"`
	Offers  []TeamOffer `json:"offers"`
}

func (s *Store) TeamAdmin() (v TeamAdmin, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	set, err := teamSettingsTx(tx)
	if err != nil {
		return v, err
	}
	v = TeamAdmin{Open: set.open, Version: set.version, Offers: []TeamOffer{}}
	if err = tx.QueryRow(`SELECT count(*) FROM team_buys WHERE status='waiting'`).Scan(&v.Waiting); err != nil {
		return v, err
	}
	err = eachRow(tx, `SELECT p.id,p.name,p.price,p.listed,COALESCE(f.price,0),COALESCE(o.active,0),COALESCE(o.price,0),COALESCE(o.need,0),COALESCE(o.hours,0),COALESCE(o.total,0),
 (SELECT COALESCE(sum(need),0) FROM team_buys b WHERE b.product_id=p.id AND b.status='done'),(SELECT COALESCE(sum(need),0) FROM team_buys b WHERE b.product_id=p.id AND b.status='waiting')
 FROM shop_products p LEFT JOIN team_offers o ON o.product_id=p.id LEFT JOIN product_floors f ON f.product_id=p.id WHERE p.deleted_at=0 AND p.effect='exclusive' ORDER BY p.sort,p.created_at,p.id`, func(rows *sql.Rows) error {
		var o TeamOffer
		err := rows.Scan(&o.ProductID, &o.Name, &o.List, &o.Listed, &o.Floor, &o.Active, &o.Price, &o.Need, &o.Hours, &o.Total, &o.Sold, &o.Held)
		v.Offers = append(v.Offers, o)
		return err
	})
	return v, err
}

type TeamOfferInput struct {
	Active                    bool
	Price, Need, Hours, Total int64
}

// SaveTeamOffer says what a product costs from now on in a new team.
func (s *Store) SaveTeamOffer(product string, in TeamOfferInput, version int64, actor string) error {
	if in.Need < 2 || in.Need > 10 || in.Hours < 1 || in.Hours > 72 {
		return fmt.Errorf("%w: 成团人数须为 2 至 10，时限须为 1 至 72 小时", ErrInvalid)
	}
	if in.Total != 0 && (in.Total < in.Need || in.Total > 1_000_000) {
		return fmt.Errorf("%w: 最多卖几份不能少于一个团的人数", ErrInvalid)
	}
	return s.changeTeams(version, func(tx *sql.Tx, now int64) error {
		p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.deleted_at=0`, product))
		if err != nil {
			return err
		}
		if p.Effect != EffectExclusive {
			return errTeamGone
		}
		floors, err := floorsOf(tx)
		if err != nil {
			return err
		}
		if low := max(floors[p.ID], 1); in.Price < low || in.Price >= p.Price {
			return fmt.Errorf("%w: 拼团价须低于普通价 %s 元，不低于最低成交价 %s 元", ErrInvalid, Yuan(p.Price), Yuan(low))
		}
		// What was sold and what waits cannot be taken back.
		if sale, err := teamSaleTx(tx, p.ID); err != nil && !errors.Is(err, errTeamGone) {
			return err
		} else if in.Total > 0 && in.Total < sale.used {
			return fmt.Errorf("%w: 已卖和进行中的团一共占了 %d 份，最多卖几份不能比这少", ErrInvalid, sale.used)
		}
		if _, err = tx.Exec(`INSERT INTO team_offers(product_id,active,price,need,hours,total) VALUES(?,?,?,?,?,?)
 ON CONFLICT(product_id) DO UPDATE SET active=excluded.active,price=excluded.price,need=excluded.need,hours=excluded.hours,total=excluded.total,
 version=version+(price<>excluded.price OR need<>excluded.need OR hours<>excluded.hours)`, p.ID, in.Active, in.Price, in.Need, in.Hours, in.Total); err != nil {
			return err
		}
		state := "停用"
		if in.Active {
			state = "启用"
		}
		return s.recordAuditTx(tx, "", actor, "teams.offer", "product", p.ID, fmt.Sprintf("%s · %s · %s 元 · %d 人 · %d 小时 · 最多 %d 份", p.Name, state, Yuan(in.Price), in.Need, in.Hours, in.Total), now)
	})
}

// TeamRow is a team for the administrator.
type TeamRow struct {
	Seq     int64    `json:"seq"`
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Need    int64    `json:"need"`
	People  []string `json:"people"`
	Signups int64    `json:"signups,omitempty"`
	Paid    int64    `json:"paid"` // by those who are in it, also if it went back
	Status  string   `json:"status"`
	Reason  string   `json:"reason,omitempty"`
	At      string   `json:"at"`
	EndsAt  string   `json:"endsAt"`
}

// TeamList pages backwards through the teams in one state, or all of them.
func (s *Store) TeamList(status string, before int64, limit int) ([]TeamRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	list, err := teamsWhere(tx, `WHERE (?1='' OR b.status=?1) AND (?2=0 OR b.seq<?2) ORDER BY b.seq DESC LIMIT ?3`, status, before, limit)
	if err != nil {
		return nil, err
	}
	out := []TeamRow{}
	for _, t := range list {
		r := TeamRow{Seq: t.seq, ID: t.id, Name: t.name, Need: t.need, People: []string{}, Signups: t.signups, Status: t.status, Reason: t.reason, At: FormatTime(t.created), EndsAt: FormatTime(t.ends)}
		seats, err := seatsWhere(tx, `WHERE s.team_id=? AND s.status<>'left' ORDER BY s.seq`, t.id)
		if err != nil {
			return nil, err
		}
		for _, v := range seats {
			r.People, r.Paid = append(r.People, v.name), r.Paid+v.cash+v.bonus
		}
		out = append(out, r)
	}
	return out, nil
}
