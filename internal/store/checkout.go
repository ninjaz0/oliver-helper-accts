package store

import (
	"cmp"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
)

//go:embed client_shop.sql
var clientShopSchema string

// Buyer is who asks. A computer is checked again inside the transaction that
// takes the money, with everything that may have changed since the request came in.
type Buyer struct {
	Tenant string
	// Of a computer: itself and the login it used. Both are empty for the website,
	// whose session the caller has checked.
	Device, TokenHash string
	// The password was confirmed when the tenant had this KeyVersion, and counts
	// until this time. Only purchases of a computer need it.
	KeyVersion, ConfirmedUntil int64
}

func (b Buyer) web() bool { return b.Device == "" }

// Checkout is one request to pay: from the balance (Amount 0), into the balance
// (no Buy), or for a product with what the balance lacks.
type Checkout struct {
	Idem   string
	Amount int64
	Buy    *OrderRequest // its Idem is not used
	// Checked is an unpaid payment for the same purpose, about which the caller
	// has asked the provider just now. It ends if another one is made.
	Checked *OpenPaymentError
	// Asked are those the provider was asked about before that one. A purchase with
	// a coupon can take the place of two.
	Asked []string
	// Way says how a computer wants to top up: in the browser, or WayCode.
	Way string
	// Instead is the payment whose code has run out in front of the user. If it
	// has been paid after all, it is the answer.
	Instead string
	// Fresh reports whether the code of a payment can still be shown.
	Fresh func(no string) bool
	// Made is the reserved payment whose code is there now. NoCode says that there
	// is none, so that this becomes a payment in the browser. Before that, everything
	// is looked at once more: some seconds have passed.
	Made   string
	NoCode bool
}

// WayCode is a payment that is scanned from the window. A payment has a code or
// a page, never both: the user could pay each of them.
const WayCode = "code"

// gotPage marks a request for a code that was answered with a page.
const gotPage = " got=page"

// byCode is true for payments that have a code. Only the request knows it.
const byCode = `EXISTS(SELECT 1 FROM client_requests r WHERE r.tenant_id=u.tenant_id AND r.topup_no=u.no AND r.what LIKE '% way=code')`

// CheckoutResult has the order or the payment. A payment may also be an earlier
// one: the same request again, or the same purchase that is still open.
type CheckoutResult struct {
	Order *Order
	Team  *TeamView // instead of an order, for a place in a team
	Topup *Topup
	Ended bool // CloseRequest only: nothing came of the request, and nothing will
	// Reserved: the payment only has its number. The caller gets a code for it and
	// comes again with Made or NoCode. Money for this number is credited whatever
	// happens in between, and until then the request has no answer.
	Reserved bool
	// Instead is the payment that this one takes the place of. It stays open until
	// there is something else to pay, and goes with the second request: it may be
	// paid in between, and if nobody can say, the next request asks about it first.
	Instead string

	seat string
}

// OpenPaymentError names an unpaid payment for the same purpose. Before another
// takes its place, the provider has to say that nobody has paid it.
type OpenPaymentError struct {
	No string
	// ByCode: the provider has made it already. That it knows of no such payment
	// is no answer then.
	ByCode bool
	after  int64 // the last order of all when the first of them was found
}

func (e *OpenPaymentError) Error() string { return "还有一笔未付款的付款单" }

// SeenShop is what the user had in front of them. Something else has happened
// since if an order for the same product is newer, or if anything about the
// product was edited. Older websites do not send it.
type SeenShop struct {
	After   string `json:"after"`   // the last order of the user, empty if there was none
	Version int64  `json:"version"` // of the product
}

var (
	errAlreadyBought  = conflict("already_bought", "已经买过这件商品，请看过订单再选择")
	errProductChanged = conflict("product_changed", "商品有变动，请重新选择")
)

var errRequestEnded = conflict("request_ended", "这次请求已取消，请重新发起")

func (c *Checkout) check(b Buyer) error {
	c.Idem = strings.TrimSpace(c.Idem)
	if !webID(c.Idem) || !b.web() && !hexID(c.Idem) {
		return fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	if c.Buy != nil && (c.Buy.ProductID == "" || len(c.Buy.Coupon) > 64) {
		return fmt.Errorf("%w: 请重新选择商品", ErrInvalid)
	}
	if c.Buy != nil && c.Buy.Team != nil && (!b.web() || c.Buy.Coupon != "" || c.Buy.ParentID != "") {
		return conflict("offer_conflict", "这几种优惠不能一起使用")
	}
	// A computer buys from the balance only. Paying for a product is for the website.
	if c.Amount < 0 || c.Amount == 0 && c.Buy == nil || c.Amount > 0 && c.Buy != nil && !b.web() {
		return fmt.Errorf("%w: 请检查付款金额", ErrInvalid)
	}
	if c.Way != "" && (c.Way != WayCode || b.web() || c.Buy != nil) {
		return fmt.Errorf("%w: 请重新选择付款方式", ErrInvalid)
	}
	return nil
}

// RequestNote remembers what a request has found, see Payment.For.
type RequestNote struct{ tenant, device, idem, what string }

// Note is for a request whose earlier payment turns out to be paid. That is its
// answer then, also if it comes again: there is nothing more to pay.
func (c Checkout) Note(b Buyer) *RequestNote {
	return &RequestNote{b.Tenant, b.Device, strings.TrimSpace(c.Idem), c.what()}
}

// webID is any number a website may send. Those the server makes itself contain
// a colon, so nobody can ask for one of them.
func webID(s string) bool {
	return s != "" && len(s) <= 64 && strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_") == ""
}

func hexID(s string) bool { return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == "" }

func (c Checkout) what() string {
	v := fmt.Sprintf("amount=%d", c.Amount)
	if c.Buy != nil {
		v += fmt.Sprintf(" product=%s parent=%s price=%d", c.Buy.ProductID, c.Buy.ParentID, c.Buy.Price)
		if c.Buy.Coupon != "" { // or a request to an older server would not be the same
			v += " coupon=" + c.Buy.Coupon
		}
		if c.Buy.Team != nil {
			if v += " team=" + cmp.Or(plainTeam(c.Buy.Team.Code), TeamNew); c.Buy.Team.Code == "" {
				v += fmt.Sprintf(" offer=%d", c.Buy.Team.Offer)
			}
		}
	}
	if c.Way != "" {
		v += " way=" + c.Way
	}
	return v
}

// Checkout does everything that belongs to one request in a single transaction:
// who asks, whether it was asked before, whether the shop is still what the user
// saw, the payment it takes the place of, a trial of the order, the order or
// payment itself and the note that it was made. It happens
// as a whole or not at all. Nothing in it talks to the provider.
func (s *Store) Checkout(b Buyer, provider string, c Checkout) (CheckoutResult, error) {
	if err := c.check(b); err != nil {
		return CheckoutResult{}, err
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return CheckoutResult{}, err
	}
	defer s.rollbackTx(tx)
	if err = b.identify(tx); err != nil {
		return CheckoutResult{}, err
	}
	switch v, what, err := s.requestTx(tx, b.Tenant, c.Idem); {
	case err != nil && !errors.Is(err, ErrNotFound):
		return CheckoutResult{}, err
	case err == nil && v.Ended:
		return CheckoutResult{}, errRequestEnded
	case err == nil && strings.TrimSuffix(what, gotPage) != c.what():
		return CheckoutResult{}, conflict("order_reused", "请求编号已用于其他金额或商品，请刷新页面")
	case err == nil:
		return v, nil // buys nothing, so the confirmation need not be valid any more
	}
	if b.web() && c.Amount == 0 {
		// Older websites only recorded the order. A retry must not cancel a
		// payment opened since, even if there is no request record yet.
		o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.tenant_id=? AND o.idem=?`, b.Tenant, c.Idem))
		if err == nil {
			if o.ProductID != c.Buy.ProductID || o.ParentID != c.Buy.ParentID {
				return CheckoutResult{}, conflict("order_reused", "请求编号已用于其他订单，请刷新页面")
			}
			return CheckoutResult{Order: &o}, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return CheckoutResult{}, err
		}
	}
	if b.web() && c.Amount > 0 {
		// A request that an older server has answered. It kept the number only here.
		t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.tenant_id=? AND u.idem=?`, b.Tenant, c.Idem))
		if err == nil {
			if t.Amount != c.Amount || (t.Purchase == nil) != (c.Buy == nil) || c.Buy != nil && (t.Purchase.ProductID != c.Buy.ProductID || t.Purchase.ParentID != c.Buy.ParentID || t.Purchase.Price != c.Buy.Price || t.Purchase.Coupon != c.Buy.Coupon || (t.Purchase.Team != "") != (c.Buy.Team != nil)) {
				return CheckoutResult{}, conflict("order_reused", "请求编号已用于其他金额或商品，请刷新页面")
			}
			return CheckoutResult{Topup: &t}, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return CheckoutResult{}, err
		}
	}
	now := s.Now().Unix()
	if err = b.mayPay(tx, c.Buy != nil, now); err != nil {
		return CheckoutResult{}, err
	}
	if c.Buy != nil && c.Buy.ParentID == "" {
		// Its money is here and the order follows within seconds. Until then the
		// balance looks as if there were something to spend. A renewal needs no
		// such rule, an order has only one.
		var busy bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM topups u JOIN topup_purchases p ON p.topup_no=u.no
 WHERE u.tenant_id=? AND u.status='paid' AND p.status='waiting' AND p.product_id=?)`, b.Tenant, c.Buy.ProductID).Scan(&busy); err != nil {
			return CheckoutResult{}, err
		}
		if busy {
			return CheckoutResult{}, conflict("purchase_waiting", "上一笔付款已到账，正在下单，请稍候")
		}
		if err = c.stillWanted(tx, b.Tenant); err != nil {
			return CheckoutResult{}, err
		}
	}
	if c.Buy != nil && c.Buy.Team != nil {
		var t team
		if c.Buy.Team.Code != "" {
			if t, err = teamByCodeTx(tx, c.Buy.Team.Code); err != nil {
				return CheckoutResult{}, err
			}
		}
		if behind, err := teamBehindTx(tx, t.id, c.Buy.ProductID, ""); err != nil {
			return CheckoutResult{}, err
		} else if behind {
			return CheckoutResult{}, errTeamTurn
		}
	}
	var v CheckoutResult
	delivered := false
	switch {
	case c.Amount == 0:
		v, delivered, err = s.orderFromBalanceTx(tx, b, c, now)
	default:
		v, err = s.openPaymentTx(tx, b, provider, c, now)
	}
	if err != nil {
		return CheckoutResult{}, err
	}
	if v.Reserved {
		return v, tx.Commit()
	}
	order, no, what := "", "", c.what()
	if v.Order != nil {
		order = v.Order.ID
	} else if v.Team != nil {
		order = v.seat // that of the order it becomes
	} else {
		no = v.Topup.No
		if c.Way == WayCode && !v.Topup.ByCode && v.Topup.Status == TopupPending {
			what += gotPage
		}
	}
	if _, err = tx.Exec(`INSERT INTO client_requests(tenant_id,idem,device_id,what,order_id,topup_no,after_order,created_at) VALUES(?,?,?,?,?,?,(SELECT COALESCE(MAX(seq),0) FROM shop_orders),?)`,
		b.Tenant, c.Idem, b.Device, what, order, no, now); err != nil {
		return CheckoutResult{}, err
	}
	if err = s.commitOrder(tx, b.Tenant, delivered); err != nil {
		return CheckoutResult{}, err
	}
	return v, nil
}

const (
	// closedMax new numbers can be ended by one computer within closedWindow
	// seconds. Asking about the same one again always works.
	closedMax    = 30
	closedWindow = 600
	// closedKept is for how long an ended number is remembered. Nothing that was
	// sent before can still arrive after that.
	closedKept = 90 * 86400

	// endedRequest is true for a row of client_requests that only says so. A
	// registration has neither an order nor a payment, but it names what it was.
	endedRequest = `what='' AND order_id='' AND topup_no=''`
)

// CloseRequest settles a request whose answer was lost. Either it went through,
// then this is the answer, or it never will: if it is still on its way, Checkout
// refuses it from now on. This spends nothing, so it works for suspended users
// as well, and for any computer of the user.
func (s *Store) CloseRequest(b Buyer, idem string) (CheckoutResult, error) {
	if idem = strings.TrimSpace(idem); !hexID(idem) {
		return CheckoutResult{}, fmt.Errorf("%w: 请求编号无效", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return CheckoutResult{}, err
	}
	defer tx.Rollback()
	if err = b.identify(tx); err != nil {
		return CheckoutResult{}, err
	}
	v, _, err := s.requestTx(tx, b.Tenant, idem)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return v, err
	}
	now, recent := s.Now().Unix(), 0
	if err = tx.QueryRow(`SELECT count(*) FROM client_requests WHERE tenant_id=? AND device_id=? AND `+endedRequest+` AND created_at>?`, b.Tenant, b.Device, now-closedWindow).Scan(&recent); err != nil {
		return CheckoutResult{}, err
	}
	if recent >= closedMax {
		return CheckoutResult{}, coded(ErrConflict, "too_many_requests", "操作过于频繁，请过几分钟再试")
	}
	if _, err = tx.Exec(`INSERT INTO client_requests(tenant_id,idem,device_id,created_at) VALUES(?,?,?,?)`, b.Tenant, idem, b.Device, now); err != nil {
		return CheckoutResult{}, err
	}
	return CheckoutResult{Ended: true}, tx.Commit()
}

// ---------- the parts of a checkout ----------

// identify makes sure that the computer still belongs to the user and that its
// login is still the one of this request.
func (b Buyer) identify(q queryRower) error {
	if b.web() {
		return nil
	}
	var same bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices WHERE id=? AND tenant_id=? AND status='active' AND token_hash=?)`, b.Device, b.Tenant, b.TokenHash).Scan(&same); err != nil {
		return err
	}
	if !same || b.TokenHash == "" {
		return coded(ErrForbidden, "device_ended", "这台电脑的登录已失效，请重新登录")
	}
	return nil
}

// mayPay holds for new requests only.
func (b Buyer) mayPay(q queryRower, buys bool, now int64) error {
	var status string
	var admin, insider bool
	var temporary, version, open int64
	if err := q.QueryRow(`SELECT status,is_admin,insider,temp_password_until,key_version,COALESCE((SELECT value FROM shop_settings WHERE key='client_shop'),0) FROM tenants WHERE id=?`, b.Tenant).
		Scan(&status, &admin, &insider, &temporary, &version, &open); err != nil {
		return err
	}
	if status != "active" {
		return coded(ErrForbidden, "account_suspended", "该账号已被暂停，请联系管理员")
	}
	if admin {
		return coded(ErrForbidden, "admin_cannot_buy", "管理员账号不能下单，请使用普通用户")
	}
	if b.web() {
		return nil
	}
	if temporary != 0 {
		return coded(ErrForbidden, "password_change_required", "请先在网页登录并修改临时密码")
	}
	if !clientShopOpen(open, insider) {
		return coded(ErrForbidden, "client_shop_off", "客户端商店暂未开放，请在网站购买")
	}
	if buys && (b.ConfirmedUntil <= now || b.KeyVersion != version) {
		return coded(ErrForbidden, "confirm_required", "请输入登录密码")
	}
	return nil
}

// The values of the setting client_shop.
const (
	ClientShopOff      = 0
	ClientShopInsiders = 1
	ClientShopOn       = 2
)

func clientShopOpen(setting int64, insider bool) bool {
	return setting == ClientShopOn || setting == ClientShopInsiders && insider
}

// requestTx finds what came of a request, as that is now.
func (s *Store) requestTx(tx *sql.Tx, tenant, idem string) (v CheckoutResult, what string, err error) {
	var order, no string
	err = tx.QueryRow(`SELECT what,order_id,topup_no FROM client_requests WHERE tenant_id=? AND idem=?`, tenant, idem).Scan(&what, &order, &no)
	if errors.Is(err, sql.ErrNoRows) {
		return v, "", ErrNotFound
	}
	if err != nil {
		return v, "", err
	}
	switch {
	case order != "":
		if v.Team, err = s.teamOfSeat(tx, order); err != nil || v.Team != nil {
			v.seat = order
			return v, what, err
		}
		o, err := orderTx(tx, order)
		v.Order = &o
		return v, what, err
	case no != "":
		t, err := topupTx(tx, no)
		v.Topup = &t
		return v, what, err
	}
	v.Ended = true
	return v, what, nil
}

func topupTx(tx *sql.Tx, no string) (Topup, error) {
	return scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
}

// stillWanted refuses a purchase if the user has got the product since they
// decided to buy it, here, on another computer or on the website.
func (c Checkout) stillWanted(tx *sql.Tx, tenant string) error {
	after := int64(-1)
	if c.Checked != nil {
		after = c.Checked.after
	}
	if seen := c.Buy.Seen; seen != nil {
		after = 0
		if seen.After != "" {
			if err := tx.QueryRow(`SELECT seq FROM shop_orders WHERE id=? AND tenant_id=?`, seen.After, tenant).Scan(&after); errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: 请刷新后重新选择商品", ErrInvalid)
			} else if err != nil {
				return err
			}
		}
	}
	if after < 0 {
		return nil // an older website
	}
	var bought bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders o WHERE o.tenant_id=? AND o.product_id=? AND o.seq>? AND o.status NOT IN ('cancelled','refunded') AND NOT `+fromGiftSQL("o")+`)`, tenant, c.Buy.ProductID, after).Scan(&bought); err != nil {
		return err
	}
	if bought {
		return errAlreadyBought
	}
	return nil
}

func (s *Store) orderFromBalanceTx(tx *sql.Tx, b Buyer, c Checkout, now int64) (v CheckoutResult, delivered bool, err error) {
	// Somebody who pays from the balance after all does not want the product a
	// second time when an open payment comes through. That then stays in the balance.
	open, err := openPaymentsTx(tx, b.Tenant, *c.Buy, now)
	if err != nil {
		return v, false, err
	}
	for _, no := range open {
		if err = c.couponIsFree(tx, no); err != nil {
			return v, false, err
		}
		if err = endPaymentTx(tx, no, "已用余额购买"); err != nil {
			return v, false, err
		}
	}
	if err = freeCouponTx(tx, b.Tenant, c, now); err != nil {
		return v, false, err
	}
	in := *c.Buy
	in.Idem = c.Idem
	if in.Team != nil {
		place, err := s.takeSeatTx(tx, b.Tenant, in)
		if err != nil {
			return v, false, err
		}
		v.seat = place.id
		v.Team, err = s.teamOfSeat(tx, place.id)
		return v, false, err
	}
	o, delivered, err := s.placeOrderTx(tx, b.Tenant, in)
	v.Order = &o
	return v, delivered, err
}

func (s *Store) openPaymentTx(tx *sql.Tx, b Buyer, provider string, c Checkout, now int64) (v CheckoutResult, err error) {
	set, err := shopSettings(tx)
	if err != nil {
		return v, err
	}
	if set.Paused {
		return v, conflict("shop_paused", "商店维护中，请稍后再试")
	}
	tenant := b.Tenant
	var buy *TopupPurchase
	if c.Buy == nil && !b.web() {
		if c.wantsCode(set) {
			// Each number is asked about for a day, whether or not it got a code.
			var made int
			if err = tx.QueryRow(`SELECT count(*) FROM topups WHERE tenant_id=? AND created_at>? AND idem LIKE 'code:%'`, tenant, now-86400).Scan(&made); err != nil {
				return v, err
			}
			c.NoCode = made >= maxDailyCodes && c.Made == ""
		}
		if v, err = clientTopupTx(tx, b, provider, c, set, now); err != nil || v.Topup != nil {
			return v, err
		}
		if c.wantsCode(set) {
			t, err := s.createTopupTx(tx, set, tenant, provider, c.Amount, "", nil, TopupExpired, v.Instead)
			return CheckoutResult{Topup: &t, Reserved: true, Instead: v.Instead}, err
		}
	}
	if c.Buy != nil {
		buy = &TopupPurchase{ProductID: c.Buy.ProductID, ParentID: c.Buy.ParentID, Price: c.Buy.Price, Coupon: c.Buy.Coupon}
		// The balance and the price are the same for the trial and the payment.
		if buy.terms, err = s.tryPurchaseTx(tx, tenant, c.Amount, *c.Buy); err != nil {
			return v, err
		}
		buy.Name = buy.terms.name
		if c.Buy.Team != nil {
			buy.Team = cmp.Or(plainTeam(c.Buy.Team.Code), TeamNew)
		}
		kept, err := s.oneOpenPaymentTx(tx, tenant, provider, c, buy, now)
		if err != nil || kept != nil {
			return CheckoutResult{Topup: kept}, err
		}
		if err = freeCouponTx(tx, tenant, c, now); err != nil {
			return v, err
		}
	}
	t, err := s.createTopupTx(tx, set, tenant, provider, c.Amount, c.Idem, buy, TopupPending, "")
	return CheckoutResult{Topup: &t}, err
}

func (c Checkout) wantsCode(set ShopSettings) bool {
	return c.Way == WayCode && set.ClientCodes && !c.NoCode
}

// clientTopupTx finds a payment that already serves the purpose. A client does
// not list what is unpaid: whoever closed its window and asks for the same again
// goes on with that. If it cannot be shown any more, it may still have been paid,
// so the provider is asked before there is another one.
func clientTopupTx(tx *sql.Tx, b Buyer, provider string, c Checkout, set ShopSettings, now int64) (v CheckoutResult, err error) {
	// A reopened window may not know the number we just checked. Keep it
	// in the lookup even if a notice has moved it out of pending meanwhile.
	if c.Instead == "" && c.Checked != nil {
		c.Instead = c.Checked.No
	}
	usable := func(t Topup) bool {
		switch {
		case t.Status != TopupPending:
			return false
		case t.ByCode:
			return c.Way == WayCode && set.ClientCodes && c.Fresh != nil && c.Fresh(t.No)
		}
		return !c.wantsCode(set) && t.created > now-topupTTL+topupReuse
	}
	const plain = ` AND u.tenant_id=? AND u.provider=? AND u.amount=? AND NOT EXISTS(SELECT 1 FROM topup_purchases p WHERE p.topup_no=u.no)`
	rows, err := tx.Query(`SELECT `+topupColumns+` FROM topups u WHERE (u.no=? AND u.status<>'refunding' AND u.status<>'refunded' OR u.status='pending' AND u.created_at>?)`+plain+` ORDER BY u.no=? DESC,u.created_at DESC,u.no DESC`,
		c.Instead, now-topupTTL, b.Tenant, provider, c.Amount, c.Instead)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	var open []Topup
	for rows.Next() {
		t, err := scanTopup(rows)
		if err != nil {
			return v, err
		}
		if t.Status == TopupPaid {
			return CheckoutResult{Topup: &t}, nil
		}
		// It comes first, also if there is a code on another computer.
		if t.No == c.Instead && (c.Checked == nil || c.Checked.No != t.No) {
			return v, &OpenPaymentError{No: t.No, ByCode: t.ByCode}
		}
		if usable(t) {
			return CheckoutResult{Topup: &t}, nil
		}
		open = append(open, t)
	}
	if err = rows.Err(); err != nil {
		return v, err
	}
	// The administrator may have turned codes off during generation.
	// In that case leave the reservation expired and use a separate page.
	if c.Made != "" && c.wantsCode(set) {
		for _, old := range open {
			if old.No == c.Instead {
				if err = endPaymentTx(tx, old.No, ""); err != nil {
					return v, err
				}
			}
		}
		if err = checkOpenTopupsTx(tx, b.Tenant, now, ""); err != nil {
			return v, err
		}
		// Nobody was quicker on another computer. Its money has counted from the
		// moment the number was reserved.
		if _, err = tx.Exec(`UPDATE topups SET status='pending' WHERE no=? AND tenant_id=? AND amount=? AND status='expired'`, c.Made, b.Tenant, c.Amount); err != nil {
			return v, err
		}
		t, err := topupTx(tx, c.Made)
		t.ByCode = true // noted with the request, at the end of this
		return CheckoutResult{Topup: &t}, err
	}
	if len(open) == 0 {
		return v, nil
	}
	if t := open[0]; c.Checked == nil || c.Checked.No != t.No {
		return v, &OpenPaymentError{No: t.No, ByCode: t.ByCode}
	}
	if c.wantsCode(set) {
		return CheckoutResult{Instead: open[0].No}, nil
	}
	// Still credited if somebody pays it, but it no longer counts as open.
	return v, endPaymentTx(tx, open[0].No, "")
}

// oneOpenPaymentTx sees to it that a product, or an order to renew, has one open
// payment only: two could buy it twice. It returns the one there is if that is
// just what was asked for.
func (s *Store) oneOpenPaymentTx(tx *sql.Tx, tenant, provider string, c Checkout, buy *TopupPurchase, now int64) (*Topup, error) {
	open, err := openPaymentsTx(tx, tenant, *c.Buy, now)
	if err != nil {
		return nil, err
	}
	var kept *Topup
	checked := false // the newest is the one the provider was asked about
	for _, no := range open {
		reason := "已换成新的付款单"
		if kept == nil && !checked {
			t, err := topupTx(tx, no)
			if err != nil {
				return nil, err
			}
			// An older server could leave a payment open after the user got the
			// product in another way. It cannot order any more.
			done, err := purchaseDoneTx(tx, t)
			if err != nil {
				return nil, err
			}
			same, err := samePaymentTx(tx, t, provider, c.Amount, buy, now)
			if err != nil {
				return nil, err
			}
			switch {
			case done:
				reason = "付款期间已购买过这件商品"
			case same:
				kept = &t
				continue
			case !c.asked(no):
				return nil, c.askAbout(tx, no)
			default:
				checked = true
			}
		}
		// Those that an older server left open besides are not worth a question,
		// unless they have the coupon.
		if err = c.couponIsFree(tx, no); err != nil {
			return nil, err
		}
		if err = endPaymentTx(tx, no, reason); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// asked reports whether the provider has just said that nobody has paid this one.
func (c Checkout) asked(no string) bool {
	return c.Checked != nil && (c.Checked.No == no || c.Buy.Coupon != "" && slices.Contains(c.Asked, no))
}

func (c Checkout) askAbout(tx *sql.Tx, no string) error {
	e := &OpenPaymentError{No: no}
	if c.Checked != nil {
		e.after = c.Checked.after
	} else if err := tx.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM shop_orders`).Scan(&e.after); err != nil {
		return err
	}
	return e
}

// couponIsFree refuses to end a payment that has the coupon of this purchase before
// the provider was asked about it. Once it is paid, the coupon belongs to it.
func (c Checkout) couponIsFree(tx *sql.Tx, no string) error {
	if c.Buy.Coupon == "" || c.asked(no) {
		return nil
	}
	var has bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM price_quotes WHERE ref=? AND coupon_id=?)`, no, c.Buy.Coupon).Scan(&has); err != nil || !has {
		return err
	}
	return c.askAbout(tx, no)
}

// freeCouponTx ends the other payments that would use the same coupon once their
// money arrives. A coupon is not hidden while somebody has a payment page open, or
// it would be gone for as long as that page is good, also if nobody pays there.
func freeCouponTx(tx *sql.Tx, tenant string, c Checkout, now int64) error {
	if c.Buy.Coupon == "" {
		return nil
	}
	rows, err := tx.Query(`SELECT u.no,u.status='paid' FROM topup_purchases p JOIN price_quotes q ON q.ref=p.topup_no JOIN topups u ON u.no=p.topup_no
 WHERE p.status='waiting' AND q.coupon_id=? AND u.tenant_id=? AND (u.status='paid' OR u.status IN ('pending','expired') AND (p.parent_id<>'' OR u.created_at>=?))
 ORDER BY u.created_at DESC,u.no DESC`, c.Buy.Coupon, tenant, now-topupTTL-purchaseGrace)
	if err != nil {
		return err
	}
	defer rows.Close()
	var open []string
	for rows.Next() {
		var no string
		var paid bool
		if err = rows.Scan(&no, &paid); err != nil {
			return err
		}
		if paid {
			return conflict("purchase_waiting", "上一笔付款已到账，正在下单，请稍候")
		}
		open = append(open, no)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, no := range open {
		if !c.asked(no) {
			return c.askAbout(tx, no)
		}
		if err = endPaymentTx(tx, no, "优惠券已用在别的订单"); err != nil {
			return err
		}
	}
	return nil
}

// openPaymentsTx lists unpaid payments that would still buy this once their
// money arrives. A renewal has no time limit of its own.
func openPaymentsTx(tx *sql.Tx, tenant string, in OrderRequest, now int64) ([]string, error) {
	rows, err := tx.Query(`SELECT u.no FROM topups u JOIN topup_purchases p ON p.topup_no=u.no
 WHERE u.tenant_id=? AND u.status IN ('pending','expired') AND p.status='waiting' AND p.parent_id=? AND (p.parent_id<>'' OR (p.product_id=? AND u.created_at>=?)) ORDER BY u.created_at DESC,u.no DESC`,
		tenant, in.ParentID, in.ProductID, now-topupTTL-purchaseGrace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var no string
		if err = rows.Scan(&no); err != nil {
			return nil, err
		}
		out = append(out, no)
	}
	return out, rows.Err()
}

// samePaymentTx reports whether an open payment serves the same purpose at the
// same terms and leaves enough time to pay.
func samePaymentTx(tx *sql.Tx, t Topup, provider string, amount int64, buy *TopupPurchase, now int64) (same bool, err error) {
	if t.Provider != provider || t.Amount != amount || t.Status != TopupPending || t.created <= now-topupTTL+topupReuse || !t.Purchase.same(buy) {
		return false, nil
	}
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM topup_purchases WHERE topup_no=? AND name=? AND effect=? AND plan=? AND days=?)`, t.No, buy.Name, buy.terms.effect, buy.terms.plan, buy.terms.days).Scan(&same)
	if m := buy.terms.team; same && err == nil && m != nil {
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_payments WHERE topup_no=? AND need=? AND hours=? AND floor=?)`, t.No, m.need, m.hours, m.floor).Scan(&same)
	}
	return same, err
}

// endPaymentTx makes an unpaid payment a mere top-up: whoever still pays it
// finds the money in the balance. As expired it no longer counts as open, and
// no server shows its payment page.
func endPaymentTx(tx *sql.Tx, no, reason string) error {
	if err := requireOne(tx.Exec(`UPDATE topups SET status='expired' WHERE no=? AND status IN ('pending','expired')`, no)); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE topup_purchases SET status='failed',reason=? WHERE topup_no=? AND status='waiting'`, reason, no)
	return err
}
