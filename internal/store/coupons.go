package store

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

//go:embed coupons.sql
var couponsSchema string

// How a coupon reaches a user, besides being given to them.
const (
	CouponByCode    = "code"   // for a password
	CouponForSignup = "signup" // with a new account
	CouponForLapse  = "lapsed" // some days after the service has ended
	CouponForDays   = "days"   // for every so many days of service
)

const (
	couponsKey = "coupons" // in shop_settings, as levelsKey
	// The version counts up with whatever the administrator changes.
	couponsVersionKey = "coupons_version"
	// Since when coupons are open to insiders and to everybody.
	couponsInsidersKey = "coupons_insiders_at"
	couponsAllKey      = "coupons_all_at"

	couponSoon = 3 * 86400  // somebody is told that a coupon ends
	couponLate = 3 * 86400  // what was missed for longer is not made up for
	couponKept = 7 * 86400  // what is left at least if the user did not cancel
	couponPast = 30 * 86400 // coupons that are gone are listed for so long
)

var (
	errCouponNoUse   = conflict("coupon_no_use", "这张优惠券减不了价，请重新选择")
	errCouponUsed    = conflict("coupon_used", "优惠券已用掉，请确认新的价格")
	errCouponExpired = conflict("coupon_expired", "优惠券已过期，请确认新的价格")
	errCouponGone    = conflict("coupon_gone", "优惠券不能用了，请确认新的价格")
	errCouponUnfit   = conflict("coupon_unfit", "这张优惠券不适用，请重新选择")
	errCodeUnknown   = coded(ErrInvalid, "code_unknown", "兑换码不对，请检查后重新输入")
)

// CouponProduct is a product that a coupon is good for, by its name at that time.
type CouponProduct struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// coupon is one that a user has, or had.
type coupon struct {
	id, tenant, name, message string
	amount, min               int64
	only                      []CouponProduct // empty: every product
	created, expires, taken   int64
	told                      int
	used                      int64 // since when an order has it, or 0
}

const couponColumns = `c.id,c.tenant_id,c.name,c.message,c.amount,c.min_own,c.products,c.created_at,c.expires_at,c.taken_at,c.told,
COALESCE((SELECT u.used_at FROM coupon_uses u WHERE u.coupon_id=c.id AND u.returned_at=0),0)`

func scanCoupon(row interface{ Scan(...any) error }, extra ...any) (c coupon, err error) {
	var only []byte
	if err = row.Scan(append([]any{&c.id, &c.tenant, &c.name, &c.message, &c.amount, &c.min, &only, &c.created, &c.expires, &c.taken, &c.told, &c.used}, extra...)...); err != nil {
		return c, err
	}
	return c, json.Unmarshal(only, &c.only)
}

func (c coupon) usable(now int64) bool { return c.used == 0 && c.taken == 0 && c.expires > now }

// fits reports whether a product that costs its buyer own can be bought with it.
func (c coupon) fits(product string, own int64) bool {
	return own >= c.min && (len(c.only) == 0 || slices.ContainsFunc(c.only, func(p CouponProduct) bool { return p.ID == product }))
}

func (c coupon) offer() *couponOffer { return &couponOffer{c.id, c.name, c.amount} }

// couponOfferTx checks that a user can use a coupon for a product that costs them
// own. agreed: a payment was opened with it while that was so. Since then it may
// have run out or been taken back, or coupons may be closed.
func (s *Store) couponOfferTx(q reader, tenant, id, product string, own int64, agreed bool) (*couponOffer, error) {
	c, err := scanCoupon(q.QueryRow(`SELECT `+couponColumns+` FROM coupons c WHERE c.id=? AND c.tenant_id=?`, id, tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errCouponGone
	}
	if err != nil {
		return nil, err
	}
	if c.used != 0 {
		return nil, errCouponUsed
	}
	if !agreed {
		open, err := featureOpen(q, couponsKey, tenant)
		if err != nil {
			return nil, err
		}
		switch {
		case !open || c.taken != 0:
			return nil, errCouponGone
		case c.expires <= s.Now().Unix():
			return nil, errCouponExpired
		}
	}
	if !c.fits(product, own) {
		return nil, errCouponUnfit
	}
	return c.offer(), nil
}

// useCouponTx notes that an order has a coupon. at is when the time of the coupon
// stood still: with the order, or when its payment was opened.
func useCouponTx(tx *sql.Tx, order, coupon string, at int64) error {
	_, err := tx.Exec(`INSERT INTO coupon_uses(order_id,coupon_id,used_at) VALUES(?,?,?)`, order, coupon, at)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: coupon_uses.coupon_id") {
		return errCouponUsed
	}
	return err
}

// returnCouponTx gives the coupon of a cancelled order back, with the time it had
// left. Somebody who did not cancel it themselves may not notice for a while.
func returnCouponTx(tx *sql.Tx, order string, byUser bool, now int64) error {
	var id string
	var used int64
	err := tx.QueryRow(`UPDATE coupon_uses SET returned_at=? WHERE order_id=? AND returned_at=0 RETURNING coupon_id,used_at`, now, order).Scan(&id, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	least := int64(0)
	if !byUser {
		least = now + couponKept
	}
	// Coupons end with a day. A few minutes are not worth an odd time, unless they
	// were its last.
	_, err = tx.Exec(`UPDATE coupons SET expires_at=max(CASE WHEN ?1<3600 AND expires_at>?2 THEN expires_at ELSE expires_at+?1 END,?3) WHERE id=?4`, max(now-used, 0), now, least, id)
	return err
}

// catchUpCoupons runs catchUpCouponsTx for all coupons. It is not enough to do that
// at the start: an older server may still have written something after it.
func (s *Store) catchUpCoupons() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	last, err := s.catchUpCouponsTx(tx, "", s.Now().Unix())
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.couponEvents.Store(last)
	}
	return err
}

// catchUpCouponsTx notes what an older server has done with orders and payments
// that have a coupon, this one or any. It knew nothing of coupons, but it kept to
// the prices that were agreed, so it may have sold a renewal, and it may have
// cancelled orders. Both leave an event of the order, so only those since the last
// time are looked at. last is where to go on once this is committed.
func (s *Store) catchUpCouponsTx(tx *sql.Tx, coupon string, now int64) (last int64, err error) {
	var any bool
	if err = tx.QueryRow(`SELECT COALESCE((SELECT max(id) FROM shop_order_events),0),EXISTS(SELECT 1 FROM coupons)`).Scan(&last, &any); err != nil || !any {
		return last, err
	}
	after := s.couponEvents.Load()
	// What was cancelled comes first: its coupon may have been sold again since.
	if err = returnCancelledTx(tx, coupon, after); err != nil {
		return last, err
	}
	type sale struct {
		order, payment, coupon string
		at, cancelled          int64
	}
	var sold []sale
	if err = eachRow(tx, `SELECT o.id,u.no,q.coupon_id,u.created_at,CASE WHEN o.status='cancelled' THEN o.closed_at ELSE 0 END
 FROM shop_order_events e JOIN shop_orders o ON o.id=e.order_id JOIN topup_purchases p ON p.topup_no=substr(o.idem,7) AND p.order_id=o.id AND p.status='placed'
 JOIN price_quotes q ON q.ref=p.topup_no JOIN topups u ON u.no=p.topup_no
 WHERE e.id>?2 AND e.status='queued' AND o.idem LIKE 'topup:%' AND q.coupon_id<>'' AND (?1='' OR q.coupon_id=?1) AND NOT EXISTS(SELECT 1 FROM coupon_uses c WHERE c.order_id=o.id) ORDER BY o.seq`, func(rows *sql.Rows) error {
		var v sale
		err := rows.Scan(&v.order, &v.payment, &v.coupon, &v.at, &v.cancelled)
		sold = append(sold, v)
		return err
	}, coupon, after); err != nil {
		return last, err
	}
	for _, v := range sold { // in the order in which they were sold
		res, err := tx.Exec(`INSERT INTO coupon_uses(order_id,coupon_id,used_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, v.order, v.coupon, v.at)
		if err != nil {
			return last, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			err = usedTwiceTx(tx, v.order, v.coupon, v.at, v.cancelled, now)
		} else if v.cancelled != 0 {
			err = returnCancelledTx(tx, v.coupon, after)
		}
		if err != nil {
			return last, err
		}
		if _, err := tx.Exec(`INSERT INTO price_quotes(ref,list,base,own,pay,kind,kind_id,kind_name,coupon_id,coupon_name,coupon_off)
 SELECT ?,list,base,own,pay,kind,kind_id,kind_name,coupon_id,coupon_name,coupon_off FROM price_quotes WHERE ref=? ON CONFLICT DO NOTHING`, v.order, v.payment); err != nil {
			return last, err
		}
	}
	return last, nil
}

// returnCancelledTx gives the coupons of orders back that an older server has
// cancelled since that event.
func returnCancelledTx(tx *sql.Tx, coupon string, after int64) error {
	type end struct {
		order  string
		at     int64
		byUser bool
	}
	var ended []end
	if err := eachRow(tx, `SELECT o.id,o.closed_at,e.actor='tenant:'||o.tenant_id
 FROM shop_order_events e JOIN coupon_uses u ON u.order_id=e.order_id JOIN shop_orders o ON o.id=e.order_id
 WHERE e.id>?2 AND e.status='cancelled' AND u.returned_at=0 AND o.status='cancelled' AND (?1='' OR u.coupon_id=?1) ORDER BY e.id`, func(rows *sql.Rows) error {
		var v end
		err := rows.Scan(&v.order, &v.at, &v.byUser)
		ended = append(ended, v)
		return err
	}, coupon, after); err != nil {
		return err
	}
	for _, v := range ended {
		if err := returnCouponTx(tx, v.order, v.byUser, v.at); err != nil {
			return err
		}
	}
	return nil
}

// usedTwiceTx notes an order whose coupon is in another one already. Both prices
// stand. The coupon has done more than it should, so it never comes back, and the
// administrator hears of it.
func usedTwiceTx(tx *sql.Tx, order, coupon string, at, cancelled, now int64) error {
	if _, err := tx.Exec(`INSERT INTO coupon_uses(order_id,coupon_id,used_at,returned_at) VALUES(?,?,?,?)`, order, coupon, at, cmp.Or(cancelled, now)); err != nil || cancelled != 0 {
		return err
	}
	var user, name, other string
	if err := tx.QueryRow(`UPDATE coupons SET taken_at=max(taken_at,?1) WHERE id=?2 RETURNING name,(SELECT t.name FROM tenants t WHERE t.id=tenant_id),(SELECT u.order_id FROM coupon_uses u WHERE u.coupon_id=?2 AND u.returned_at=0)`, now, coupon).
		Scan(&name, &user, &other); err != nil {
		return err
	}
	return alertTx(tx, "coupon_twice", coupon, clip(fmt.Sprintf("%s的一张%s用在了两个订单：%s、%s。两单都按约定的价格成交", user, name, other, order), 300), now)
}

// ---------- for the user ----------

// What has become of a coupon.
const (
	CouponOpen     = "open"
	CouponUsed     = "used"
	CouponExpired  = "expired"
	CouponTaken    = "taken"
	CouponUnlisted = "unlisted" // nothing it is good for is on sale
)

// CouponView is a coupon as its user sees it.
type CouponView struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Message   string   `json:"message,omitempty"`
	Amount    int64    `json:"amount"`
	Min       int64    `json:"min,omitempty"`
	Only      []string `json:"only,omitempty"`
	ExpiresAt string   `json:"expiresAt"`
	State     string   `json:"state"`
	At        string   `json:"at,omitempty"` // when it was used or taken back
	// Tell is what the user has not been told yet: "new" or "soon".
	Tell string `json:"tell,omitempty"`
}

// CouponFit is what a product costs with one of the coupons.
type CouponFit struct {
	ID    string `json:"id"`
	Off   int64  `json:"off"`
	Price int64  `json:"price"`
}

func couponsOf(q reader, tenant string) (out []coupon, err error) {
	err = eachRow(q, `SELECT `+couponColumns+` FROM coupons c WHERE c.tenant_id=? ORDER BY c.amount DESC,c.expires_at,c.created_at,c.id`, func(rows *sql.Rows) error {
		c, err := scanCoupon(rows)
		out = append(out, c)
		return err
	}, tenant)
	return out, err
}

// couponFits lists the coupons that lower the price of a product, the best one
// first: what saves most, then the smaller coupon, then the one that ends first.
func (v pricing) couponFits(p Product, list []coupon, now int64) ([]CouponFit, error) {
	if len(list) == 0 {
		return nil, nil
	}
	plain, err := v.quote(p, offer{})
	if err != nil {
		return nil, err
	}
	type fit struct {
		CouponFit
		of coupon
	}
	var fits []fit
	for _, c := range list {
		if !c.usable(now) || !c.fits(p.ID, plain.Own) {
			continue
		}
		q, err := v.quote(p, offer{coupon: c.offer()})
		if errors.Is(err, errCouponNoUse) {
			continue
		}
		if err != nil {
			return nil, err
		}
		fits = append(fits, fit{CouponFit{c.id, q.CouponOff, q.Pay}, c})
	}
	slices.SortStableFunc(fits, func(a, b fit) int {
		return cmp.Or(cmp.Compare(b.Off, a.Off), cmp.Compare(a.of.amount, b.of.amount), cmp.Compare(a.of.expires, b.of.expires))
	})
	out := make([]CouponFit, len(fits))
	for i, f := range fits {
		out[i] = f.CouponFit
	}
	return out, nil
}

func (c coupon) view(now int64) CouponView {
	v := CouponView{ID: c.id, Name: c.name, Message: c.message, Amount: c.amount, Min: c.min, ExpiresAt: FormatTime(c.expires), State: CouponOpen}
	for _, p := range c.only {
		v.Only = append(v.Only, p.Name)
	}
	switch {
	case c.used != 0:
		v.State, v.At = CouponUsed, FormatTime(c.used)
	case c.taken != 0:
		v.State, v.At = CouponTaken, FormatTime(c.taken)
	case c.expires <= now:
		v.State, v.At = CouponExpired, FormatTime(c.expires)
	}
	return v
}

// couponViews leaves out what has been gone for a while.
func couponViews(list []coupon, listed []Product, now int64) []CouponView {
	onSale := func(p CouponProduct) bool {
		return slices.ContainsFunc(listed, func(x Product) bool { return x.ID == p.ID })
	}
	out := []CouponView{}
	for _, c := range list {
		v := c.view(now)
		if v.State != CouponOpen {
			gone := map[string]int64{CouponUsed: c.used, CouponTaken: c.taken, CouponExpired: c.expires}[v.State]
			if gone > now-couponPast {
				out = append(out, v)
			}
			continue
		}
		if len(c.only) > 0 {
			v.Only = nil
			for _, p := range c.only {
				if onSale(p) {
					v.Only = append(v.Only, p.Name)
				}
			}
			if v.Only == nil {
				v.Only, v.State = []string{c.only[0].Name}, CouponUnlisted
			}
		}
		if v.State == CouponOpen {
			switch {
			case c.told&1 == 0:
				v.Tell = "new"
			case c.told&2 == 0 && c.expires <= now+couponSoon:
				v.Tell = "soon"
			}
		}
		out = append(out, v)
	}
	return out
}

// SeenCoupons remembers that the user knows about these coupons, and also that they
// end if that is soon.
func (s *Store) SeenCoupons(tenant string, ids []string) error {
	if len(ids) > 200 {
		return fmt.Errorf("%w: 请刷新页面", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	for _, id := range ids {
		if _, err = tx.Exec(`UPDATE coupons SET told=told|1|CASE WHEN expires_at<=? THEN 2 ELSE 0 END WHERE id=? AND tenant_id=?`, now+couponSoon, id, tenant); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CouponPrice is what one product costs this user with one of their coupons.
type CouponPrice struct {
	Price int64 `json:"price"` // without it
	Off   int64 `json:"off"`
	Pay   int64 `json:"pay"`
}

// QuoteCoupon looks at a price without buying anything. The normal price is not in
// the answer, not everybody may see it.
func (s *Store) QuoteCoupon(tenant, product, coupon string) (v CouponPrice, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1 AND p.deleted_at=0`, product))
	if err != nil {
		return v, err
	}
	q, err := s.priceTx(tx, tenant, p, coupon, false)
	return CouponPrice{q.Own, q.CouponOff, q.Pay}, err
}

// ---------- giving them out ----------

// couponEnd is the end of the last day, in Beijing: "9 日到期" holds all day long.
func couponEnd(now, days int64) int64 {
	const beijing, day = 8 * 3600, 86400
	return (now+beijing+days*day+day-1)/day*day - beijing
}

// couponKind is an activity.
type couponKind struct {
	id, way, name, code string
	amount, min, days   int64
	products            string
	total, perUser      int64
	after, again, every int64
	active              bool
	created, changed    int64
}

const couponKindColumns = `k.id,k.way,k.name,k.code,k.amount,k.min_own,k.days,k.products,k.total,k.per_user,k.after_days,k.again_days,k.every_days,k.active,k.created_at,k.changed_at`

func scanCouponKind(row interface{ Scan(...any) error }, extra ...any) (k couponKind, err error) {
	return k, row.Scan(append([]any{&k.id, &k.way, &k.name, &k.code, &k.amount, &k.min, &k.days, &k.products, &k.total, &k.perUser, &k.after, &k.again, &k.every, &k.active, &k.created, &k.changed}, extra...)...)
}

// issueTx gives a user a coupon of an activity, once for each reason.
func (k couponKind) issueTx(tx *sql.Tx, tenant, key string, now int64, told int) error {
	_, err := tx.Exec(`INSERT INTO coupons(id,tenant_id,kind_id,key,name,amount,min_own,products,created_at,expires_at,told) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(tenant_id,kind_id,key) DO NOTHING`,
		NewID("cpn"), tenant, k.id, key, k.name, k.amount, k.min, k.products, now, couponEnd(now, k.days), told)
	return err
}

// welcomeTx gives a new user the coupon for it, however they have signed up.
func welcomeTx(tx *sql.Tx, tenant string, now int64) error {
	open, err := featureOpen(tx, couponsKey, tenant)
	if err != nil || !open {
		return err
	}
	k, err := scanCouponKind(tx.QueryRow(`SELECT ` + couponKindColumns + ` FROM coupon_kinds k WHERE k.way='signup' AND k.active=1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return k.issueTx(tx, tenant, "signup", now, 1) // the shop shows it, there is nothing to announce
}

// service is one order of an account, as long as it lasted.
type service struct {
	status                      string
	paid, started, ends, closed int64
	turns                       []turn
}

// turn is when the clock of an order stood still, or went on. Some events only
// repeat what was so before.
type turn struct {
	at   int64
	runs bool
}

type span struct{ from, to int64 }

// served lists when an account was there to be used. Whenever the clock of an
// order goes on, its end moves, so the end alone does not say how much that was.
func (o service) served(now int64) (out []span) {
	if o.started == 0 {
		return nil
	}
	end := min(o.ends, now)
	if o.closed != 0 {
		end = min(end, o.closed)
	}
	from, runs := o.started, true
	for _, t := range append(slices.Clone(o.turns), turn{end, false}) {
		switch to := min(t.at, end); {
		case t.runs == runs:
			continue
		case t.runs:
			from = max(t.at, o.started) // a renewal may be there before its term
		case to > from:
			out = append(out, span{from, to})
		}
		runs = t.runs
	}
	return out
}

// lapsedAt is when a user has lost the last service without buying another, or 0.
func lapsedAt(orders []service) (last int64) {
	for _, o := range orders {
		if o.status == OrderQueued || o.status == OrderActive || o.status == OrderAftersale {
			return 0
		}
		// Up to 0.6.0 a renewal was done at once and extended another order.
		if o.status == OrderEnded && o.closed == o.ends {
			last = max(last, o.ends)
		}
	}
	for _, o := range orders {
		if o.status != OrderCancelled && o.paid > last {
			return 0
		}
	}
	return last
}

// milestones lists when a user has had service for every so many days. Time in
// which two accounts ran counts once.
func milestones(orders []service, every, now int64) (at []int64) {
	var spans []span
	for _, o := range orders {
		spans = append(spans, o.served(now)...)
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	var total, covered int64
	next := every * 86400
	for _, v := range spans {
		from, to := max(v.from, covered), v.to
		for ; to > from && total+to-from >= next; next += every * 86400 {
			at = append(at, from+next-total)
		}
		if to > from {
			total, covered = total+to-from, to
		}
	}
	return at
}

// issueCoupons gives out what is due by itself. Only what has happened since the
// activity began and coupons were open to a user counts, so neither opening them nor
// making somebody an insider sends a coupon for what was before. After a change of
// the rule, only those count who reach it from then on.
func (s *Store) issueCoupons() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	set, err := couponSettingsTx(tx)
	if err != nil || set.open == FeatureOff {
		return err
	}
	var kinds []couponKind
	if err = eachRow(tx, `SELECT `+couponKindColumns+` FROM coupon_kinds k WHERE k.active=1 AND k.way IN ('lapsed','days')`, func(rows *sql.Rows) error {
		k, err := scanCouponKind(rows)
		kinds = append(kinds, k)
		return err
	}); err != nil || len(kinds) == 0 {
		return err
	}
	since := map[string]int64{}
	// Every change of who is an insider leaves a record, also on an older server. If
	// there is none, nobody knows since when, and what is due may be from before.
	if err = eachRow(tx, `SELECT id,insider,CASE WHEN insider=1 THEN COALESCE((SELECT max(a.at) FROM audit_logs a WHERE a.tenant_id=tenants.id AND a.action='tenant.insider'),?2) ELSE 0 END
 FROM tenants WHERE is_admin=0 AND status='active' AND (insider=1 OR ?1=2)`, func(rows *sql.Rows) error {
		var id string
		var insider bool
		var at int64
		err := rows.Scan(&id, &insider, &at)
		from := set.allAt
		if insider {
			// Once coupons are open to everybody that counts for insiders as well.
			if at = max(at, set.insidersAt); set.open != FeatureOn || at < from {
				from = at
			}
		}
		since[id] = from
		return err
	}, set.open, now+1); err != nil {
		return err
	}
	turns := map[string][]turn{}
	if slices.ContainsFunc(kinds, func(k couponKind) bool { return k.way == CouponForDays }) {
		if turns, err = turnsTx(tx); err != nil {
			return err
		}
	}
	orders := map[string][]service{}
	if err = eachRow(tx, `SELECT id,tenant_id,status,paid_at,started_at,ends_at,closed_at FROM shop_orders WHERE effect IN ('exclusive','exclusive_renew')`, func(rows *sql.Rows) error {
		var order, id string
		var o service
		err := rows.Scan(&order, &id, &o.status, &o.paid, &o.started, &o.ends, &o.closed)
		o.turns = turns[order]
		orders[id] = append(orders[id], o)
		return err
	}); err != nil {
		return err
	}
	due := func(at, since int64) bool { return at >= since && at <= now && at > now-couponLate }
	for _, k := range kinds {
		for id, list := range orders {
			from, there := since[id]
			if !there {
				continue
			}
			from = max(from, k.created)
			reached := max(from, k.changed)
			if k.way == CouponForDays {
				for i, at := range milestones(list, k.every, now) {
					if !due(at, reached) {
						continue
					}
					if err = k.issueTx(tx, id, fmt.Sprintf("days:%d", int64(i+1)*k.every), now, 0); err != nil {
						return err
					}
				}
				continue
			}
			end := lapsedAt(list)
			if end < from || !due(end+k.after*86400, reached) {
				continue
			}
			// Accounts that were given by hand and pools have no order.
			var served bool
			if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts WHERE tenant_id=?1 AND ends_at>?2) OR EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=?1 AND (expires_at=0 OR expires_at>?2))
 OR EXISTS(SELECT 1 FROM coupons c JOIN coupon_kinds k ON k.id=c.kind_id WHERE c.tenant_id=?1 AND k.way='lapsed' AND c.created_at>?3)`, id, now, now-k.again*86400).Scan(&served); err != nil {
				return err
			}
			if served {
				continue
			}
			if err = k.issueTx(tx, id, fmt.Sprintf("ended:%d", end), now, 0); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// turnsTx lists for each order that was ever paused when its clock stood still and
// went on. An account that was lost but not covered at first is paused as of the
// moment it was lost, see CoverOrder.
func turnsTx(q reader) (map[string][]turn, error) {
	out := map[string][]turn{}
	err := eachRow(q, `SELECT e.order_id,e.status='active',CASE WHEN e.status='active' THEN e.at ELSE
 min(e.at,COALESCE((SELECT min(x.closed_at) FROM ip_exclusions x WHERE x.order_id=e.order_id AND x.lifted_at=e.at),e.at)) END
 FROM shop_order_events e WHERE e.status IN ('active','aftersale') AND e.order_id IN (SELECT order_id FROM shop_order_events WHERE status='aftersale') ORDER BY e.id`, func(rows *sql.Rows) error {
		var order string
		var t turn
		err := rows.Scan(&order, &t.runs, &t.at)
		out[order] = append(out[order], t)
		return err
	})
	return out, err
}

// ---------- codes ----------

// couponCode is how a password is compared: nobody remembers its case or spaces.
func couponCode(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r >= '！' && r <= '～' {
			r -= '！' - '!' // full width, as Chinese keyboards type them
		}
		if !unicode.IsSpace(r) && r != '-' {
			b.WriteRune(unicode.ToUpper(r))
		}
	}
	return b.String()
}

func validCouponCode(code string) bool {
	n := 0
	for _, r := range code {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
		n++
	}
	return n >= 4 && n <= 20
}

// IsCodeError reports whether a code was wrong, the only failure that counts as
// guessing.
func IsCodeError(err error) bool { return errors.Is(err, errCodeUnknown) }

// CodesOpen reports whether there is anything that a code could stand for. If not,
// every code is wrong, and trying one is no guess.
func (s *Store) CodesOpen(tenant string) (bool, error) {
	if known, err := s.GiftsKnown(); err != nil || known {
		return known, err
	}
	return featureOpen(s.db, couponsKey, tenant)
}

func (s *Store) couponByCodeTx(q reader, tenant, raw string) (k couponKind, err error) {
	var active bool
	if err = q.QueryRow(`SELECT status='active' AND is_admin=0 FROM tenants WHERE id=?`, tenant).Scan(&active); err != nil {
		return k, err
	}
	if !active {
		return k, coded(ErrForbidden, "account_suspended", "这个账号不能领取优惠券")
	}
	open, err := featureOpen(q, couponsKey, tenant)
	if err != nil {
		return k, err
	}
	code := couponCode(raw)
	if !open || !validCouponCode(code) {
		return k, errCodeUnknown
	}
	k, err = scanCouponKind(q.QueryRow(`SELECT `+couponKindColumns+` FROM coupon_kinds k WHERE k.way='code' AND k.code=? ORDER BY k.active DESC,k.created_at DESC,k.id LIMIT 1`, code))
	if errors.Is(err, sql.ErrNoRows) {
		return k, errCodeUnknown
	}
	if err != nil {
		return k, err
	}
	var all, mine int64
	if err = q.QueryRow(`SELECT count(*),COALESCE(sum(tenant_id=?),0) FROM coupons WHERE kind_id=?`, tenant, k.id).Scan(&all, &mine); err != nil {
		return k, err
	}
	switch {
	case !k.active:
		return k, conflict("code_ended", "这个活动已经结束")
	case mine >= k.perUser:
		return k, conflict("code_claimed", "你已经领过了")
	case all >= k.total:
		return k, conflict("code_gone", "这个口令已经领完了")
	}
	return k, nil
}

// sample is what a user would get now.
func (k couponKind) sample(now int64) (v CouponView, err error) {
	c := coupon{name: k.name, amount: k.amount, min: k.min, expires: couponEnd(now, k.days)}
	err = json.Unmarshal([]byte(k.products), &c.only)
	return c.view(now), err
}

// LookCoupon says what a password is good for, without taking it.
func (s *Store) LookCoupon(tenant, code string) (v CouponView, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	k, err := s.couponByCodeTx(tx, tenant, code)
	if err != nil {
		return v, err
	}
	return k.sample(s.Now().Unix())
}

// ClaimCoupon takes a coupon for a password. The same request again gets the same
// one, so a lost answer costs nothing.
func (s *Store) ClaimCoupon(tenant, code, idem string) (v CouponView, err error) {
	if !webID(idem) {
		return v, fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	now, key := s.Now().Unix(), "code:"+idem
	claimed := func() (c coupon, err error) {
		return scanCoupon(tx.QueryRow(`SELECT `+couponColumns+` FROM coupons c JOIN coupon_kinds k ON k.id=c.kind_id WHERE c.tenant_id=? AND c.key=? AND k.way='code' AND k.code=?`, tenant, key, couponCode(code)))
	}
	c, err := claimed()
	if errors.Is(err, sql.ErrNoRows) {
		var k couponKind
		if k, err = s.couponByCodeTx(tx, tenant, code); err != nil {
			return v, err
		}
		if err = k.issueTx(tx, tenant, key, now, 1); err != nil {
			return v, err
		}
		c, err = claimed()
	}
	if err != nil {
		return v, err
	}
	return c.view(now), tx.Commit()
}

// ---------- settings ----------

type couponSettings struct{ open, version, insidersAt, allAt int64 }

func couponSettingsTx(q reader) (v couponSettings, err error) {
	err = eachRow(q, `SELECT key,value FROM shop_settings WHERE key IN (?,?,?,?)`, func(rows *sql.Rows) error {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		*map[string]*int64{couponsKey: &v.open, couponsVersionKey: &v.version, couponsInsidersKey: &v.insidersAt, couponsAllKey: &v.allAt}[key] = n
		return nil
	}, couponsKey, couponsVersionKey, couponsInsidersKey, couponsAllKey)
	return v, err
}

func setShopTx(tx *sql.Tx, key string, n int64) error {
	_, err := tx.Exec(`INSERT INTO shop_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, n)
	return err
}

// changeCoupons runs a change of the administrator if nobody else has made one
// since version was read.
func (s *Store) changeCoupons(version int64, change func(tx *sql.Tx, set couponSettings, now int64) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := couponSettingsTx(tx)
	if err != nil {
		return err
	}
	if set.version != version {
		return conflict("coupons_changed", "优惠券设置已被修改，请刷新后重试")
	}
	if err = setShopTx(tx, couponsVersionKey, version+1); err != nil {
		return err
	}
	if err = change(tx, set, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenCoupons says for whom coupons are there, see FeatureOff.
func (s *Store) OpenCoupons(open, version int64, actor string) error {
	if open < FeatureOff || open > FeatureOn {
		return fmt.Errorf("%w: 请选择对谁开放", ErrInvalid)
	}
	return s.changeCoupons(version, func(tx *sql.Tx, set couponSettings, now int64) error {
		if err := setShopTx(tx, couponsKey, open); err != nil {
			return err
		}
		if open != FeatureOff && set.open == FeatureOff {
			if err := setShopTx(tx, couponsInsidersKey, now); err != nil {
				return err
			}
		}
		if open == FeatureOn && set.open != FeatureOn {
			if err := setShopTx(tx, couponsAllKey, now); err != nil {
				return err
			}
		}
		return s.recordAuditTx(tx, "", actor, "coupons.open", "shop", "", []string{"不开放", "只给内测用户", "所有人"}[open], now)
	})
}

// CouponInput is an activity as the administrator writes it. What does not belong
// to its way has to be 0.
type CouponInput struct {
	Way, Name, Code     string
	Amount, Min, Days   int64
	Products            []string // none for every product
	Total, PerUser      int64
	After, Again, Every int64
}

func (in *CouponInput) check() error {
	in.Name = strings.TrimSpace(in.Name)
	bad := func(text string) error { return fmt.Errorf("%w: %s", ErrInvalid, text) }
	switch {
	case in.Name == "" || len([]rune(in.Name)) > 20:
		return bad("名称须为 1-20 个字符")
	case in.Amount < 1 || in.Amount > 10_000_000:
		return bad("请检查减多少")
	case in.Min < 0 || in.Min > 10_000_000:
		return bad("请检查满多少可用")
	case in.Days < 1 || in.Days > 365:
		return bad("有效期须为 1-365 天")
	}
	between := func(n, low, high int64) bool { return n >= low && n <= high }
	code := in.Way == CouponByCode
	switch {
	case code && !between(in.Total, 1, 100_000), !code && in.Total != 0:
		return bad("总共几张须为 1-100000")
	case code && !between(in.PerUser, 1, 100), !code && in.PerUser != 0:
		return bad("每人几张须为 1-100")
	case in.Way == CouponForLapse && !between(in.After, 1, 90), in.Way != CouponForLapse && in.After != 0:
		return bad("到期后几天须为 1-90")
	case in.Way == CouponForLapse && !between(in.Again, 1, 1000), in.Way != CouponForLapse && in.Again != 0:
		return bad("隔多久再发须为 1-1000 天")
	case in.Way == CouponForDays && !between(in.Every, 10, 1000), in.Way != CouponForDays && in.Every != 0:
		return bad("每用满多少天须为 10-1000")
	}
	return nil
}

// couponScopeTx is the JSON of the products that a coupon is good for.
func couponScopeTx(q reader, ids []string) (string, error) {
	only := []CouponProduct{}
	for _, id := range ids {
		if slices.ContainsFunc(only, func(p CouponProduct) bool { return p.ID == id }) {
			continue
		}
		p := CouponProduct{ID: id}
		err := q.QueryRow(`SELECT name FROM shop_products WHERE id=? AND deleted_at=0`, id).Scan(&p.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: 商品不存在，请刷新后重试", ErrInvalid)
		}
		if err != nil {
			return "", err
		}
		only = append(only, p)
	}
	raw, err := json.Marshal(only)
	return string(raw), err
}

func couponDetail(name string, amount, min, days int64) string {
	return fmt.Sprintf("%s · 减 %s 元 · 满 %s 元 · %d 天", name, Yuan(amount), Yuan(min), days)
}

// AddCoupons starts an activity.
func (s *Store) AddCoupons(in CouponInput, version int64, actor string) error {
	if err := in.check(); err != nil {
		return err
	}
	switch in.Way {
	case CouponByCode:
		if in.Code = couponCode(in.Code); !validCouponCode(in.Code) {
			return fmt.Errorf("%w: 口令须为 4-20 个字母、数字或汉字", ErrInvalid)
		}
	case CouponForSignup, CouponForLapse, CouponForDays:
		if in.Code != "" {
			return fmt.Errorf("%w: 只有口令活动才有口令", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: 请选择怎么发", ErrInvalid)
	}
	return s.changeCoupons(version, func(tx *sql.Tx, _ couponSettings, now int64) error {
		only, err := couponScopeTx(tx, in.Products)
		if err != nil {
			return err
		}
		id := NewID("cpk")
		_, err = tx.Exec(`INSERT INTO coupon_kinds(id,way,name,code,amount,min_own,days,products,total,per_user,after_days,again_days,every_days,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, in.Way, in.Name, in.Code, in.Amount, in.Min, in.Days, only, in.Total, in.PerUser, in.After, in.Again, in.Every, now)
		if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: coupon_kinds.") {
			if in.Way == CouponByCode {
				return conflict("code_taken", "这个口令正在用，请换一个")
			}
			return conflict("way_taken", "这种券已经在自动发了，请编辑它，或先停用")
		}
		if err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "coupons.add", "coupon", id, couponDetail(in.Name, in.Amount, in.Min, in.Days), now)
	})
}

var errNoCouponKind = fmt.Errorf("%w: 活动不存在或已停用，请刷新", ErrNotFound)

// ChangeCoupons changes what an activity gives out from now on. How it does and its
// password stay. With another number of days it only looks at who reaches that later.
func (s *Store) ChangeCoupons(id string, in CouponInput, version int64, actor string) error {
	return s.changeCoupons(version, func(tx *sql.Tx, _ couponSettings, now int64) error {
		err := tx.QueryRow(`SELECT way FROM coupon_kinds WHERE id=? AND active=1`, id).Scan(&in.Way)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoCouponKind
		}
		if err != nil {
			return err
		}
		if err = in.check(); err != nil {
			return err
		}
		only, err := couponScopeTx(tx, in.Products)
		if err != nil {
			return err
		}
		if err = requireOne(tx.Exec(`UPDATE coupon_kinds SET name=?6,amount=?7,min_own=?8,days=?9,products=?10,total=?11,per_user=?12,after_days=?1,again_days=?2,every_days=?3,
 changed_at=CASE WHEN after_days<>?1 OR again_days<>?2 OR every_days<>?3 THEN ?4 ELSE changed_at END WHERE id=?5 AND active=1`,
			in.After, in.Again, in.Every, now, id, in.Name, in.Amount, in.Min, in.Days, only, in.Total, in.PerUser)); err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "coupons.update", "coupon", id, couponDetail(in.Name, in.Amount, in.Min, in.Days), now)
	})
}

const couponLeftSQL = `taken_at=0 AND expires_at>? AND NOT EXISTS(SELECT 1 FROM coupon_uses u WHERE u.coupon_id=coupons.id AND u.returned_at=0)`

// StopCoupons ends an activity. With take, what nobody has used is taken back.
func (s *Store) StopCoupons(id string, take bool, version int64, actor string) error {
	return s.changeCoupons(version, func(tx *sql.Tx, _ couponSettings, now int64) error {
		var name string
		err := tx.QueryRow(`UPDATE coupon_kinds SET active=0 WHERE id=? AND active=1 RETURNING name`, id).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoCouponKind
		}
		if err != nil {
			return err
		}
		if take {
			res, err := tx.Exec(`UPDATE coupons SET taken_at=? WHERE kind_id=? AND `+couponLeftSQL, now, id, now)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			name += fmt.Sprintf(" · 收回 %d 张", n)
		}
		return s.recordAuditTx(tx, "", actor, "coupons.stop", "coupon", id, name, now)
	})
}

// CouponGift is given to some users by hand.
type CouponGift struct {
	Users             []string
	Message           string
	Amount, Min, Days int64
	Products          []string // none for every product
}

const giftCouponName = "补偿券"

// GiveCoupons gives each of these users one coupon. The same request again does
// nothing more.
func (s *Store) GiveCoupons(in CouponGift, idem string, version int64, actor string) error {
	terms := CouponInput{Name: giftCouponName, Amount: in.Amount, Min: in.Min, Days: in.Days}
	if err := terms.check(); err != nil {
		return err
	}
	in.Message = strings.TrimSpace(in.Message)
	in.Users = slices.Clone(in.Users)
	slices.Sort(in.Users)
	in.Users = slices.Compact(in.Users)
	switch {
	case !webID(idem):
		return fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	case len(in.Users) == 0 || len(in.Users) > 500:
		return fmt.Errorf("%w: 请选择 1-500 位用户", ErrInvalid)
	case len([]rune(in.Message)) > 60:
		return fmt.Errorf("%w: 写给客户的话最多 60 个字符", ErrInvalid)
	}
	key, err := in.key(idem)
	if err != nil {
		return err
	}
	again, err := s.givenBefore(idem, key)
	if err != nil || again {
		return err
	}
	return s.changeCoupons(version, func(tx *sql.Tx, _ couponSettings, now int64) error {
		only, err := couponScopeTx(tx, in.Products)
		if err != nil {
			return err
		}
		k := couponKind{name: terms.Name, amount: in.Amount, min: in.Min, days: in.Days, products: only}
		for _, id := range in.Users {
			var name string
			var active bool
			err := tx.QueryRow(`SELECT name,status='active' FROM tenants WHERE id=? AND is_admin=0`, id).Scan(&name, &active)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: 用户不存在，请刷新", ErrNotFound)
			}
			if err != nil {
				return err
			}
			if !active {
				return conflict("account_suspended", name+"已停用，不能发券")
			}
			open, err := featureOpen(tx, couponsKey, id)
			if err != nil {
				return err
			}
			if !open {
				return conflict("coupons_closed", "优惠券没有对"+name+"开放，发了也看不到")
			}
			if err = k.issueTx(tx, id, key, now, 0); err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE coupons SET message=? WHERE tenant_id=? AND kind_id='' AND key=?`, in.Message, id, key); err != nil {
				return err
			}
			detail := couponDetail(terms.Name, in.Amount, in.Min, in.Days)
			if in.Message != "" {
				detail += " · " + in.Message
			}
			if err = s.recordAuditTx(tx, id, actor, "coupons.give", "tenant", id, detail, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// key is why these coupons are given: the request with everything it says, so that
// a number that is used for something else is found out. A coupon alone does not say
// it all, its end may have moved.
func (in CouponGift) key(idem string) (string, error) {
	in.Products = slices.Clone(in.Products)
	slices.Sort(in.Products)
	in.Products = append([]string{}, slices.Compact(in.Products)...)
	raw, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("gift:%s:%x", idem, sha256.Sum256(raw)), nil
}

// givenBefore recognizes a request that went through although its answer got lost.
func (s *Store) givenBefore(idem, key string) (bool, error) {
	var before string
	err := s.db.QueryRow(`SELECT key FROM coupons WHERE kind_id='' AND key>=? AND key<? LIMIT 1`, "gift:"+idem+":", "gift:"+idem+";").Scan(&before)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && before != key {
		err = conflict("request_reused", "请求编号已用过，请重新打开窗口")
	}
	return err == nil, err
}

// TakeCoupon takes a coupon back that has not been used. A payment that was opened
// with it still counts.
func (s *Store) TakeCoupon(id string, version int64, actor string) error {
	return s.changeCoupons(version, func(tx *sql.Tx, _ couponSettings, now int64) error {
		var tenant, name string
		err := tx.QueryRow(`UPDATE coupons SET taken_at=? WHERE id=? AND `+couponLeftSQL+` RETURNING tenant_id,name`, now, id, now).Scan(&tenant, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return conflict("coupon_gone", "这张券已经用掉、过期或收回，请刷新")
		}
		if err != nil {
			return err
		}
		return s.recordAuditTx(tx, tenant, actor, "coupons.take", "coupon", id, name, now)
	})
}

// ---------- for the administrator ----------

// CouponAdmin is everything about coupons.
type CouponAdmin struct {
	Open     int64             `json:"open"`
	Version  int64             `json:"version"`
	Sum      CouponStats       `json:"sum"`
	Kinds    []CouponKind      `json:"kinds"`
	Given    []GivenCoupon     `json:"given"`
	Products []CouponProduct   `json:"products"`
	Users    []CouponRecipient `json:"users"`
	// Unfloored names products on sale without a lowest price.
	Unfloored []string `json:"unfloored"`
}

// CouponStats counts coupons, and what became of the orders they went into.
type CouponStats struct {
	Issued  int64 `json:"issued"`
	Usable  int64 `json:"usable"`
	Used    int64 `json:"used"`
	Expired int64 `json:"expired"`
	Off     int64 `json:"off"`
	Paid    int64 `json:"paid"` // less what was refunded
}

type CouponKind struct {
	CouponStats
	ID       string          `json:"id"`
	Way      string          `json:"way"`
	Name     string          `json:"name"`
	Code     string          `json:"code,omitempty"`
	Amount   int64           `json:"amount"`
	Min      int64           `json:"min"`
	Days     int64           `json:"days"`
	Products []CouponProduct `json:"products"`
	Total    int64           `json:"total"`
	PerUser  int64           `json:"perUser"`
	After    int64           `json:"after"`
	Again    int64           `json:"again"`
	Every    int64           `json:"every"`
	Active   bool            `json:"active"`
}

// GivenCoupon is a coupon with the user who has it.
type GivenCoupon struct {
	CouponView
	User      string `json:"user"`
	CreatedAt string `json:"createdAt"`
	Order     string `json:"order,omitempty"` // the name of what it was used for
}

type CouponRecipient struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Open bool   `json:"open"` // coupons are there for this user
}

// A page shows so many coupons.
const couponPage = 200

const couponStatsSQL = `count(*),COALESCE(sum(u.order_id IS NULL AND c.taken_at=0 AND c.expires_at>?1),0),count(u.order_id),COALESCE(sum(u.order_id IS NULL AND c.taken_at=0 AND c.expires_at<=?1),0),
 COALESCE(sum(q.coupon_off),0),COALESCE(sum(o.cash+o.bonus-o.refunded_cash-o.refunded_bonus),0)
 FROM coupons c LEFT JOIN coupon_uses u ON u.coupon_id=c.id AND u.returned_at=0 LEFT JOIN price_quotes q ON q.ref=u.order_id LEFT JOIN shop_orders o ON o.id=u.order_id`

func (v *CouponStats) into() []any {
	return []any{&v.Issued, &v.Usable, &v.Used, &v.Expired, &v.Off, &v.Paid}
}

func (s *Store) Coupons() (v CouponAdmin, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	set, err := couponSettingsTx(tx)
	if err != nil {
		return v, err
	}
	v.Open, v.Version, v.Kinds, v.Products, v.Users, v.Unfloored = set.open, set.version, []CouponKind{}, []CouponProduct{}, []CouponRecipient{}, []string{}
	if err = tx.QueryRow(`SELECT `+couponStatsSQL, now).Scan(v.Sum.into()...); err != nil {
		return v, err
	}
	stats := map[string]CouponStats{}
	if err = eachRow(tx, `SELECT c.kind_id,`+couponStatsSQL+` GROUP BY c.kind_id`, func(rows *sql.Rows) error {
		var id string
		var n CouponStats
		err := rows.Scan(append([]any{&id}, n.into()...)...)
		stats[id] = n
		return err
	}, now); err != nil {
		return v, err
	}
	if err = eachRow(tx, `SELECT `+couponKindColumns+` FROM coupon_kinds k ORDER BY k.active DESC,k.created_at DESC,k.id`, func(rows *sql.Rows) error {
		k, err := scanCouponKind(rows)
		if err != nil {
			return err
		}
		out := CouponKind{CouponStats: stats[k.id], ID: k.id, Way: k.way, Name: k.name, Code: k.code, Amount: k.amount, Min: k.min, Days: k.days, Total: k.total, PerUser: k.perUser, After: k.after, Again: k.again, Every: k.every, Active: k.active}
		err = json.Unmarshal([]byte(k.products), &out.Products)
		v.Kinds = append(v.Kinds, out)
		return err
	}); err != nil {
		return v, err
	}
	if v.Given, err = givenCoupons(tx, "", now); err != nil {
		return v, err
	}
	products, err := s.products(tx, true, "")
	if err != nil {
		return v, err
	}
	floors, err := floorsOf(tx)
	if err != nil {
		return v, err
	}
	for _, p := range products {
		v.Products = append(v.Products, CouponProduct{p.ID, p.Name})
		if p.Listed && floors[p.ID] == 0 {
			v.Unfloored = append(v.Unfloored, p.Name)
		}
	}
	err = eachRow(tx, `SELECT id,name,?1=2 OR ?1=1 AND insider=1 FROM tenants WHERE is_admin=0 AND status='active' ORDER BY name,id`, func(rows *sql.Rows) error {
		var u CouponRecipient
		err := rows.Scan(&u.ID, &u.Name, &u.Open)
		v.Users = append(v.Users, u)
		return err
	}, set.open)
	return v, err
}

// givenCoupons lists the last coupons of an activity, or those given by hand.
func givenCoupons(q reader, kind string, now int64) ([]GivenCoupon, error) {
	out := []GivenCoupon{}
	err := eachRow(q, `SELECT `+couponColumns+`,t.name,COALESCE((SELECT o.name FROM coupon_uses u JOIN shop_orders o ON o.id=u.order_id WHERE u.coupon_id=c.id AND u.returned_at=0),'')
 FROM coupons c JOIN tenants t ON t.id=c.tenant_id WHERE c.kind_id=? ORDER BY c.created_at DESC,c.id LIMIT ?`, func(rows *sql.Rows) error {
		var v GivenCoupon
		c, err := scanCoupon(rows, &v.User, &v.Order)
		if err != nil {
			return err
		}
		v.CreatedAt, v.CouponView = FormatTime(c.created), c.view(now)
		out = append(out, v)
		return nil
	}, kind, couponPage)
	return out, err
}

// CouponsOfKind lists who has got the coupons of an activity.
func (s *Store) CouponsOfKind(id string) ([]GivenCoupon, error) {
	if id == "" {
		return nil, errNoCouponKind
	}
	return givenCoupons(s.db, id, s.Now().Unix())
}

// CouponLimit says for whom a coupon would take off less than it says, because of
// the lowest price of a product.
type CouponLimit struct {
	Users   int    `json:"users"`
	User    string `json:"user,omitempty"` // the one who gets least
	Product string `json:"product,omitempty"`
	Off     int64  `json:"off"`
}

// LimitedCoupons looks at the products on sale for these users, or for everybody.
func (s *Store) LimitedCoupons(amount, min int64, products, users []string) (v CouponLimit, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	list, err := s.products(tx, true, "")
	if err != nil {
		return v, err
	}
	set, err := couponUsersTx(tx)
	if err != nil {
		return v, err
	}
	c := coupon{amount: amount, min: min}
	for _, id := range products {
		c.only = append(c.only, CouponProduct{ID: id})
	}
	// Those who pay the same everywhere are looked at once.
	type limit struct {
		product string
		off     int64
	}
	known := map[string]*limit{}
	for _, u := range set {
		if len(users) > 0 && !slices.Contains(users, u.id) {
			continue
		}
		worst, there := known[u.pays]
		if !there {
			prices, err := s.pricingTx(tx, u.id)
			if err != nil {
				return v, err
			}
			for _, p := range list {
				if !p.Listed || prices.floors[p.ID] == 0 {
					continue
				}
				plain, err := prices.quote(p, offer{})
				if err != nil {
					return v, err
				}
				if !c.fits(p.ID, plain.Own) {
					continue
				}
				q, err := prices.quote(p, offer{coupon: c.offer()})
				if err != nil && !errors.Is(err, errCouponNoUse) {
					return v, err
				}
				if q.CouponOff < amount && (worst == nil || q.CouponOff < worst.off) {
					worst = &limit{p.Name, q.CouponOff}
				}
			}
			known[u.pays] = worst
		}
		if worst == nil {
			continue
		}
		v.Users++
		if v.User == "" || worst.off < v.Off {
			v.User, v.Product, v.Off = u.name, worst.product, worst.off
		}
	}
	return v, nil
}

// couponUser is somebody who can buy. pays is the same for all who pay the same.
type couponUser struct{ id, name, pays string }

func couponUsersTx(q reader) (out []couponUser, err error) {
	levels, _, err := levelsOf(q)
	if err != nil {
		return nil, err
	}
	users, err := levelUsers(q, levels)
	if err != nil {
		return nil, err
	}
	ranks := map[string]int{}
	for _, u := range users {
		ranks[u.ID] = u.Rank
	}
	err = eachRow(q, `SELECT id,name,price_group,insider FROM tenants WHERE is_admin=0 AND status='active' ORDER BY name,id`, func(rows *sql.Rows) error {
		var u couponUser
		var group string
		var insider bool
		err := rows.Scan(&u.id, &u.name, &group, &insider)
		u.pays = fmt.Sprint(group, "|", ranks[u.id], "|", insider)
		out = append(out, u)
		return err
	})
	return out, err
}
