package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Product effects. The console only fills in their parameters.
const (
	EffectExclusive = "exclusive"       // hand over a card in stock
	EffectRenew     = "exclusive_renew" // hand over a new card when an earlier order ends
	EffectManual    = "manual"          // an administrator completes it

	OrderQueued    = "queued"
	OrderActive    = "active"
	OrderAftersale = "aftersale"
	OrderEnded     = "ended"
	OrderCancelled = "cancelled"
	OrderRefunded  = "refunded"
)

type Product struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Price       int64  `json:"price"`
	Effect      string `json:"effect"`
	Plan        string `json:"plan,omitempty"`
	Days        int64  `json:"days,omitempty"`
	RebateBP    int64  `json:"rebateBp"`
	MaxPerUser  int64  `json:"maxPerUser"`
	AllowQueue  bool   `json:"allowQueue"`
	Listed      bool   `json:"listed"`
	Sort        int64  `json:"sort"`
	Version     int64  `json:"version"`
	// Stock and Waiting describe exclusive cards of this plan right now.
	Stock   int64 `json:"stock"`
	Waiting int64 `json:"waiting"`
	// Special marks a price that only this user's group has.
	Special bool `json:"special,omitempty"`
	// ListPrice is what this user would pay without their level, if they pay less
	// for it. PriceName is the name of the level. Somebody with a price of their
	// group never learns the normal price: ListName does not call it that, and if
	// the group pays more, there is only the price itself.
	ListPrice int64  `json:"listPrice,omitempty"`
	ListName  string `json:"listName,omitempty"`
	PriceName string `json:"priceName,omitempty"`
	// Coupons that lower the price for this user, the best one first. OwnName is
	// what Price is called beside them.
	Coupons []CouponFit `json:"coupons,omitempty"`
	OwnName string      `json:"ownName,omitempty"`
	// Gift: this user can buy a code for it now. Only there while they may buy codes.
	Gift bool `json:"gift,omitempty"`
	// Team is there if this user can start a team for it now, and pays less in one.
	Team *TeamDeal `json:"team,omitempty"`
	// Bought counts the orders of this user in the last 30 days, for a client.
	Bought   int64  `json:"bought,omitempty"`
	BoughtAt string `json:"boughtAt,omitempty"` // the last of them
}

func (p *Product) validate() error {
	p.Name, p.Description = strings.TrimSpace(p.Name), strings.TrimSpace(p.Description)
	if p.Name == "" || len([]rune(p.Name)) > 60 || len([]rune(p.Description)) > 2000 {
		return fmt.Errorf("%w: 商品名称须为 1-60 个字符，说明最多 2000 个字符", ErrInvalid)
	}
	if p.Price < 1 || p.Price > 10_000_000 || p.RebateBP < -1 || p.RebateBP > 5000 || p.MaxPerUser < 0 || p.MaxPerUser > 1000 {
		return fmt.Errorf("%w: 请检查价格、返利比例和限购数量", ErrInvalid)
	}
	switch p.Effect {
	case EffectExclusive, EffectRenew:
		if p.Days == 0 {
			p.Days = DefaultServiceDays
		}
		if p.Plan != "plus" && p.Plan != "pro" || p.Days != DefaultServiceDays {
			return fmt.Errorf("%w: 请选择 Plus 或 Pro，服务期固定为 %d 天", ErrInvalid, DefaultServiceDays)
		}
	case EffectManual:
		p.Plan, p.Days = "", 0
	default:
		return fmt.Errorf("%w: 不支持的商品效果", ErrInvalid)
	}
	return nil
}

// stockSQL matches cards (alias x) that the shop can deliver now. It sells full
// terms, so a card with fewer days is left to the administrator. A buyer who signs
// in on their own computer can have any of them. Others need one that the server
// is signed in to. signsIn is the condition for that. Parameters: now, now.
func stockSQL(signsIn string) string {
	return `x.tenant_id IS NULL AND x.fault='' AND x.needs_relogin=0 AND x.service_days>=` + fmt.Sprint(DefaultServiceDays) + ` AND x.ends_at>? AND (` + signsIn + ` OR x.generation>0 AND x.enc_tokens IS NOT NULL AND x.at_expires_at>?)`
}

// buyerSignsIn answers that for one user, or without one, for any user.
func buyerSignsIn(q queryRower, tenant string) (yes bool, err error) {
	if tenant == "" {
		err = q.QueryRow(`SELECT ` + clientLoginModeSQL + `='on'`).Scan(&yes)
	} else {
		err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants t WHERE t.id=? AND `+clientLoginSQL+`)`, tenant).Scan(&yes)
	}
	return yes, err
}

const productColumns = `p.id,p.name,p.description,p.price,p.effect,p.plan,p.days,p.rebate_bp,p.max_per_user,p.allow_queue,p.listed,p.sort,p.version`

func scanProduct(row interface{ Scan(...any) error }, extra ...any) (Product, error) {
	var p Product
	err := row.Scan(append([]any{&p.ID, &p.Name, &p.Description, &p.Price, &p.Effect, &p.Plan, &p.Days, &p.RebateBP, &p.MaxPerUser, &p.AllowQueue, &p.Listed, &p.Sort, &p.Version}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		err = fmt.Errorf("%w: 商品不存在或已下架", ErrNotFound)
	}
	return p, err
}

// Products lists what users can buy, or everything for the administrator.
func (s *Store) Products(all bool) ([]Product, error) { return s.products(s.db, all, "") }

func (s *Store) products(q reader, all bool, tenant string) ([]Product, error) {
	now := s.Now().Unix()
	signsIn, err := buyerSignsIn(q, tenant)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(`SELECT `+productColumns+`,
 CASE WHEN p.effect='exclusive' THEN (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=p.plan AND `+stockSQL("?")+`) ELSE 0 END,
 CASE WHEN p.effect='exclusive' THEN (SELECT count(*) FROM shop_orders o WHERE o.plan=p.plan AND `+orderWaitsSQL("o", "?")+`) ELSE 0 END
 FROM shop_products p WHERE p.deleted_at=0 AND (? OR p.listed=1) ORDER BY p.sort,p.created_at,p.id`, now, signsIn, now, now, all)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Product{}
	for rows.Next() {
		var stock, waiting int64
		p, err := scanProduct(rows, &stock, &waiting)
		if err != nil {
			return nil, err
		}
		p.Stock, p.Waiting = stock, waiting
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProductsFor lists what a user can buy at the prices that user pays. Nothing
// about other prices or the shop's margins is included.
func (s *Store) ProductsFor(tenant string) ([]Product, error) {
	list, _, _, err := s.productsFor(s.db, tenant)
	return list, err
}

// productsFor also has the coupons of the user, nil while they are not open.
func (s *Store) productsFor(q reader, tenant string) ([]Product, *LevelView, []CouponView, error) {
	list, err := s.products(q, false, tenant)
	if err != nil {
		return nil, nil, nil, err
	}
	v, err := s.pricingTx(q, tenant)
	if err != nil {
		return nil, nil, nil, err
	}
	level, err := levelView(q, tenant, v, list)
	if err != nil {
		return nil, nil, nil, err
	}
	open, err := featureOpen(q, couponsKey, tenant)
	if err != nil {
		return nil, nil, nil, err
	}
	var coupons []coupon
	var views []CouponView
	now := s.Now().Unix()
	if open {
		if coupons, err = couponsOf(q, tenant); err != nil {
			return nil, nil, nil, err
		}
		views = couponViews(coupons, list, now)
	}
	for i := range list {
		p := &list[i]
		fits, err := v.couponFits(*p, coupons, now)
		if err != nil {
			return nil, nil, nil, err
		}
		quote, err := v.quote(*p, offer{})
		if err != nil {
			return nil, nil, nil, err
		}
		bare := v.bare(*p)
		p.Price, p.Special = quote.Pay, quote.Kind == KindGroup
		if quote.Kind == KindLevel {
			p.PriceName = quote.KindName
			if _, grouped := v.groupPrices[p.ID]; !grouped {
				p.ListPrice, p.ListName = quote.Base, "普通价"
			} else if !bare {
				p.ListPrice, p.ListName = quote.Base, "原价"
			}
		}
		if len(fits) > 0 {
			p.Coupons, p.OwnName = fits, v.ownName(p.ID, quote)
		}
		p.RebateBP, p.Sort = 0, 0
	}
	return list, level, views, nil
}

// SaveProduct creates a product, or replaces the version the caller has read.
// keepOld lets the users registered today keep the old price when it rises.
func (s *Store) SaveProduct(p Product, keepOld bool, actor string) (string, error) {
	if err := p.validate(); err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	action := "shop.product_update"
	if p.ID == "" {
		action, p.ID = "shop.product_add", NewID("prd")
		_, err = tx.Exec(`INSERT INTO shop_products(id,name,description,price,effect,plan,days,rebate_bp,max_per_user,allow_queue,listed,sort,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, p.Name, p.Description, p.Price, p.Effect, p.Plan, p.Days, p.RebateBP, p.MaxPerUser, p.AllowQueue, p.Listed, p.Sort, now, now)
	} else {
		var old int64
		if err = tx.QueryRow(`SELECT price FROM shop_products WHERE id=? AND version=? AND deleted_at=0`, p.ID, p.Version).Scan(&old); err == nil && keepOld && p.Price > old {
			err = s.keepOldPriceTx(tx, p, old, actor, now)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		var res sql.Result
		res, err = tx.Exec(`UPDATE shop_products SET name=?,description=?,price=?,effect=?,plan=?,days=?,rebate_bp=?,max_per_user=?,allow_queue=?,listed=?,sort=?,version=version+1,updated_at=?
 WHERE id=? AND version=? AND deleted_at=0`, p.Name, p.Description, p.Price, p.Effect, p.Plan, p.Days, p.RebateBP, p.MaxPerUser, p.AllowQueue, p.Listed, p.Sort, now, p.ID, p.Version)
		if err == nil {
			if n, _ := res.RowsAffected(); n != 1 {
				return "", staleProductTx(tx, p.ID)
			}
		}
	}
	if err != nil {
		return "", err
	}
	if err = s.recordAuditTx(tx, "", actor, action, "product", p.ID, fmt.Sprintf("%s · %d 分 · 上架 %t", p.Name, p.Price, p.Listed), now); err != nil {
		return "", err
	}
	return p.ID, tx.Commit()
}

type Order struct {
	Seq           int64  `json:"-"`
	ID            string `json:"id"`
	TenantID      string `json:"tenantId,omitempty"`
	TenantName    string `json:"tenantName,omitempty"`
	ProductID     string `json:"productId"`
	Name          string `json:"name"`
	Effect        string `json:"effect"`
	Plan          string `json:"plan,omitempty"`
	Days          int64  `json:"days,omitempty"`
	Cash          int64  `json:"cash"`
	Bonus         int64  `json:"bonus"`
	RefundedCash  int64  `json:"refundedCash"`
	RefundedBonus int64  `json:"refundedBonus"`
	Status        string `json:"status"`
	ParentID      string `json:"parentId,omitempty"`
	CardID        string `json:"cardId,omitempty"`
	CardEmail     string `json:"cardEmail,omitempty"`
	Reissue       bool   `json:"reissue,omitempty"`
	GroupName     string `json:"groupName,omitempty"`
	PaidAt        string `json:"paidAt"`
	StartedAt     string `json:"startedAt,omitempty"`
	EndsAt        string `json:"endsAt,omitempty"`
	PausedAt      string `json:"pausedAt,omitempty"`
	ClosedAt      string `json:"closedAt,omitempty"`
	// Ahead is how many orders are served before this one while it waits.
	Ahead int64 `json:"ahead"`
	// Pending marks a paid renewal whose turn comes when the earlier order
	// ends, at RenewsAt. That is empty while the clock of that order stands.
	Pending  bool   `json:"pending,omitempty"`
	RenewsAt string `json:"renewsAt,omitempty"`
	// RenewalID is the renewal that waits for this order to end.
	RenewalID string `json:"renewalId,omitempty"`
	// AutoReissues counts the cards that were replaced without an administrator.
	AutoReissues int64 `json:"autoReissues,omitempty"`
	// Help is what the user reported and nobody has answered yet.
	Help      string `json:"help,omitempty"`
	HelpNo    int64  `json:"helpNo,omitempty"`
	HelpReply string `json:"helpReply,omitempty"`
	// CouponOff is what a coupon took off the price. CouponTaken says that the
	// administrator has taken that coupon back, so cancelling does not return it.
	CouponOff   int64 `json:"couponOff,omitempty"`
	CouponTaken bool  `json:"couponTaken,omitempty"`
	// Gift: it came from a gift code, so it says 0 and its user cannot cancel it.
	Gift bool `json:"gift,omitempty"`
	// Excluded says that the account was closed after its user chose to go on
	// with a bad address, so that the order is not replaced or refunded.
	Excluded bool `json:"excluded,omitempty"`

	rebateBP, paid, started, ends, paused, closed int64
	lastCard                                      string // the one before the last replacement
}

const orderColumns = `o.seq,o.id,o.tenant_id,o.product_id,o.name,o.effect,o.plan,o.days,o.rebate_bp,o.cash,o.bonus,o.refunded_cash,o.refunded_bonus,
o.status,o.parent_id,o.card_id,o.reissue,o.group_name,o.paid_at,o.started_at,o.ends_at,o.paused_at,o.closed_at,o.help,o.help_no,o.help_reply,o.last_card_id,
(SELECT count(*) FROM shop_auto_reissues ar WHERE ar.order_id=o.id),
EXISTS(SELECT 1 FROM ip_exclusions ie WHERE ie.order_id=o.id AND ie.card_id=o.card_id AND ie.lifted_at=0),
COALESCE((SELECT pq.coupon_off FROM price_quotes pq WHERE pq.ref=o.id),0),
EXISTS(SELECT 1 FROM coupon_uses cu JOIN coupons cp ON cp.id=cu.coupon_id WHERE cu.order_id=o.id AND cp.taken_at<>0),
EXISTS(SELECT 1 FROM gift_codes gc WHERE gc.order_id=o.id)`

func scanOrder(row interface{ Scan(...any) error }, extra ...any) (Order, error) {
	var o Order
	err := row.Scan(append([]any{&o.Seq, &o.ID, &o.TenantID, &o.ProductID, &o.Name, &o.Effect, &o.Plan, &o.Days, &o.rebateBP, &o.Cash, &o.Bonus, &o.RefundedCash, &o.RefundedBonus,
		&o.Status, &o.ParentID, &o.CardID, &o.Reissue, &o.GroupName, &o.paid, &o.started, &o.ends, &o.paused, &o.closed, &o.Help, &o.HelpNo, &o.HelpReply, &o.lastCard, &o.AutoReissues, &o.Excluded, &o.CouponOff, &o.CouponTaken, &o.Gift}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return o, fmt.Errorf("%w: 订单不存在", ErrNotFound)
	}
	o.PaidAt, o.StartedAt, o.EndsAt, o.PausedAt, o.ClosedAt = FormatTime(o.paid), FormatTime(o.started), FormatTime(o.ends), FormatTime(o.paused), FormatTime(o.closed)
	return o, err
}

func orderTx(q queryRower, id string) (Order, error) {
	return scanOrder(q.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.id=?`, id))
}

// Orders pages backwards. An empty tenant lists everybody.
func (s *Store) Orders(tenant, status string, before int64, limit int) ([]Order, int64, error) {
	return s.orders(s.db, tenant, status, before, limit)
}

func (s *Store) orders(q reader, tenant, status string, before int64, limit int) ([]Order, int64, error) {
	rows, err := q.Query(`SELECT `+orderColumns+`,t.name,CASE WHEN COALESCE(x.hide_info,(SELECT json_extract(d.impact_json,'$.hideInfo') FROM account_deletions d WHERE d.account_id=o.card_id),0) THEN `+aliasSQL("o.card_id")+` ELSE '' END,COALESCE(x.email,a.email,(SELECT json_extract(d.impact_json,'$.email') FROM account_deletions d WHERE d.account_id=o.card_id),''),
 CASE WHEN `+orderWaitsSQL("o", "?5")+` THEN (SELECT count(*) FROM shop_orders q WHERE q.plan=o.plan
  AND `+orderWaitsSQL("q", "?5")+` AND (`+orderTurnSQL("q")+`)<(`+orderTurnSQL("o")+`)) ELSE 0 END,
 `+renewalPendingSQL("o", "?5")+`,COALESCE((SELECT p.ends_at FROM shop_orders p WHERE p.id=o.parent_id AND p.status='active'),0),
 COALESCE((SELECT r.id FROM shop_orders r WHERE r.parent_id=o.id AND r.status='queued'),'')
 FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id LEFT JOIN exclusive_accounts x ON x.id=o.card_id LEFT JOIN accounts a ON a.id=o.card_id
 WHERE (?1='' OR o.tenant_id=?1) AND (?2='' OR o.status=?2) AND (?3=0 OR o.seq<?3) ORDER BY o.seq DESC LIMIT ?4`, tenant, status, before, limit, s.Now().Unix())
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Order{}
	var next int64
	for rows.Next() {
		var name, email string
		var ahead, renews int64
		var pending bool
		var renewal string
		var alias string
		o, err := scanOrder(rows, &name, &alias, &email, &ahead, &pending, &renews, &renewal)
		if err != nil {
			return nil, 0, err
		}
		o.TenantName, o.CardEmail, o.Ahead, o.Pending, o.RenewalID = name, email, ahead, pending, renewal
		if pending {
			o.RenewsAt = FormatTime(renews)
		}
		if tenant != "" {
			if alias != "" {
				o.CardEmail = alias
			}
			o.TenantID, o.TenantName, o.GroupName, o.AutoReissues = "", "", "", 0
		}
		out, next = append(out, o), o.Seq
	}
	if len(out) < limit {
		next = 0
	}
	return out, next, rows.Err()
}

type OrderEvent struct {
	Status string `json:"status"`
	Actor  string `json:"actor"`
	Note   string `json:"note,omitempty"`
	At     string `json:"at"`
}

func (s *Store) OrderEvents(id string) ([]OrderEvent, error) {
	rows, err := s.db.Query(`SELECT status,actor,note,at FROM shop_order_events WHERE order_id=? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OrderEvent{}
	for rows.Next() {
		var e OrderEvent
		var at int64
		if err = rows.Scan(&e.Status, &e.Actor, &e.Note, &at); err != nil {
			return nil, err
		}
		e.At = FormatTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

func orderEventTx(tx *sql.Tx, id, status, actor, note string, now int64) error {
	_, err := tx.Exec(`INSERT INTO shop_order_events(order_id,status,actor,note,at) VALUES(?,?,?,?,?)`, id, status, actor, note, now)
	return err
}

// OrderRequest names the price the user saw, so a change is never charged silently.
type OrderRequest struct {
	ProductID string `json:"productId"`
	ParentID  string `json:"parentId"`
	Price     int64  `json:"price"`
	Idem      string `json:"idem"`
	// Coupon is the one to use. Price is what remains to be paid then.
	Coupon string `json:"coupon,omitempty"`
	// Seen is what the shop looked like when the user decided.
	Seen *SeenShop `json:"seen,omitempty"`
	// Team is there for a place in a team, see takeSeatTx.
	Team *TeamClaim `json:"-"`

	// A renewal whose money has arrived keeps the terms that were agreed when
	// its buyer went to pay, and counts from the moment it was paid.
	terms *purchaseTerms
	paid  int64
	// Any other product has to be what its payment was made for, at the price
	// that was agreed then as long as the normal price is the same.
	paidFor *purchaseTerms
	// When the payment was opened, 0 without one. The time of its coupon has
	// stood still since.
	agreed int64
	// The code that is redeemed. Its terms are in terms, and it costs nothing here.
	gift *giftCode
}

// PlaceOrder charges the wallet, records the order and delivers it in one
// transaction. Without a card in stock the paid order waits in the queue.
func (s *Store) PlaceOrder(tenant string, in OrderRequest) (Order, error) {
	v, err := s.Checkout(Buyer{Tenant: tenant}, "", Checkout{Idem: in.Idem, Buy: &in})
	if err != nil {
		return Order{}, err
	}
	return *v.Order, nil
}

func (s *Store) commitOrder(tx *sql.Tx, tenant string, delivered bool) error {
	if delivered {
		return s.commitExclusive(tx, tenant, "", true)
	}
	return s.commitTx(tx)
}

// placeOrderTx does the work of PlaceOrder. The caller holds exclusiveMu and
// commits with commitOrder.
func (s *Store) placeOrderTx(tx *sql.Tx, tenant string, in OrderRequest) (Order, bool, error) {
	now, actor := s.Now().Unix(), "tenant:"+tenant
	prior, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.tenant_id=? AND o.idem=?`, tenant, in.Idem))
	if err == nil {
		if prior.ProductID != in.ProductID || prior.ParentID != in.ParentID {
			return Order{}, false, conflict("order_reused", "请求编号已用于其他订单，请刷新页面")
		}
		return prior, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Order{}, false, err
	}
	if in.Coupon != "" {
		if _, err = s.catchUpCouponsTx(tx, in.Coupon, now); err != nil {
			return Order{}, false, err
		}
	}
	set, err := shopSettings(tx)
	if err != nil {
		return Order{}, false, err
	}
	if set.Paused && (in.terms == nil || in.gift != nil) {
		return Order{}, false, conflict("shop_paused", "商店维护中，请稍后再试")
	}
	var kind string
	var admin bool
	err = tx.QueryRow(`SELECT user_kind,is_admin FROM tenants WHERE id=? AND status='active'`, tenant).Scan(&kind, &admin)
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, false, fmt.Errorf("%w: 账号已停用", ErrForbidden)
	}
	if err != nil {
		return Order{}, false, err
	}
	if admin {
		return Order{}, false, fmt.Errorf("%w: 管理员账号不能下单，请使用普通用户", ErrForbidden)
	}
	var p Product
	var groupID, groupName string
	var quote *Quote // nil for a renewal whose payment an older server has opened
	if v := in.terms; v != nil {
		p = Product{ID: in.ProductID, Name: v.name, Price: in.Price, Effect: v.effect, Plan: v.plan, Days: v.days, RebateBP: v.rebateBP}
		groupID, groupName, quote = v.groupID, v.groupName, v.quote
		// Another payment may have used up the limit since checkout. The
		// product may be deleted by now, this was paid before.
		if err = tx.QueryRow(`SELECT max_per_user FROM shop_products WHERE id=?`, p.ID).Scan(&p.MaxPerUser); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, false, fmt.Errorf("%w: 商品不存在", ErrNotFound)
			}
			return Order{}, false, err
		}
	} else {
		if p, err = scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1 AND p.deleted_at=0`, in.ProductID)); err != nil {
			return Order{}, false, err
		}
		if v := in.paidFor; v != nil && v.quote != nil && v.quote.List == p.Price {
			quote = v.quote
		} else {
			now, err := s.priceTx(tx, tenant, p, in.Coupon, in.agreed != 0)
			if err != nil {
				return Order{}, false, err
			}
			quote = &now
		}
		p.Price = quote.Pay
		groupID, groupName = quote.group()
	}
	if p.Price != in.Price {
		return Order{}, false, conflict("price_changed", "商品价格已更新，请确认后重新下单")
	}
	if in.terms == nil {
		if in.Seen != nil && in.Seen.Version != p.Version {
			return Order{}, false, errProductChanged
		}
		if v := in.paidFor; v != nil && (v.name != p.Name || v.effect != p.Effect || v.plan != p.Plan || v.days != p.Days) {
			return Order{}, false, errProductChanged
		}
	}
	if in.gift == nil { // the limit is for whoever pays
		if err = limitTx(tx, tenant, p); err != nil {
			return Order{}, false, err
		}
	}
	if (in.ParentID != "") != (p.Effect == EffectRenew) {
		return Order{}, false, fmt.Errorf("%w: 请选择要续费的订单", ErrInvalid)
	}
	switch p.Effect {
	case EffectExclusive:
		if err = s.becomeExclusiveTx(tx, tenant, kind, actor, now); err != nil {
			if in.gift != nil && errors.Is(err, ErrConflict) {
				err = conflict("kind_conflict", "你正在使用号池服务，请等号池到期并归还授权后再兑换")
			}
			return Order{}, false, err
		}
		if !p.AllowQueue && in.gift == nil {
			free, err := cardFreeTx(tx, p.Plan, tenant, now)
			if err != nil {
				return Order{}, false, err
			}
			if !free {
				return Order{}, false, errSoldOut
			}
		}
	case EffectRenew:
		if err = renewableTx(tx, in.ParentID, tenant, p.Plan, in.paid, now); err != nil {
			return Order{}, false, err
		}
		if kind != UserKindExclusive {
			return Order{}, false, conflict("kind_conflict", "用户类型已变更，不能续费")
		}
	}
	w, err := walletTx(tx, tenant)
	if err != nil {
		return Order{}, false, err
	}
	bonus := min(w.Bonus, p.Price)
	o := Order{ID: NewID("ord"), TenantID: tenant, ProductID: p.ID, Name: p.Name, Effect: p.Effect, Plan: p.Plan, Days: p.Days, Cash: p.Price - bonus, Bonus: bonus, Status: OrderQueued, ParentID: in.ParentID}
	o.rebateBP = p.RebateBP
	if o.rebateBP < 0 {
		o.rebateBP = set.RebateBP
	}
	if w.Cash < o.Cash {
		return Order{}, false, conflict("insufficient_balance", fmt.Sprintf("余额不足，还差 %s 元", Yuan(o.Cash-w.Cash)))
	}
	if _, err = tx.Exec(`INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,group_id,group_name,cash,bonus,status,parent_id,paid_at,idem)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'queued',?,?,?)`, o.ID, tenant, p.ID, p.Name, p.Effect, p.Plan, p.Days, o.rebateBP, groupID, groupName, o.Cash, o.Bonus, in.ParentID, cmp.Or(in.paid, now), in.Idem); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: shop_orders.parent_id") {
			err = errRenewalExists
		}
		return Order{}, false, err
	}
	if quote != nil {
		if err = saveQuoteTx(tx, o.ID, *quote); err != nil {
			return Order{}, false, err
		}
		if quote.CouponID != "" {
			if err = useCouponTx(tx, o.ID, quote.CouponID, cmp.Or(in.agreed, now)); err != nil {
				return Order{}, false, err
			}
		}
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "order", ref: o.ID, note: p.Name, actor: actor, cash: -o.Cash, bonus: -o.Bonus}, now); err != nil {
		return Order{}, false, err
	}
	note := "已付款"
	if in.gift != nil {
		note = "用礼品码兑换"
		if err = s.takeGiftTx(tx, in.gift, o, actor, now); err != nil {
			return Order{}, false, err
		}
	}
	if err = orderEventTx(tx, o.ID, OrderQueued, actor, note, now); err != nil {
		return Order{}, false, err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "shop.order", "order", o.ID, fmt.Sprintf("%s · 充值余额 %s 元 · 返利余额 %s 元", p.Name, Yuan(o.Cash), Yuan(o.Bonus)), now); err != nil {
		return Order{}, false, err
	}
	if o, err = orderTx(tx, o.ID); err != nil {
		return Order{}, false, err
	}
	delivered := false
	if o.takesCard() {
		head, card, err := nextDeliveryTx(tx, p.Plan, now)
		if err != nil {
			return Order{}, false, err
		}
		if head.ID == o.ID {
			if err = s.deliverOrderTx(tx, o, card, now); err != nil {
				return Order{}, false, err
			}
			delivered = true
		}
	}
	if o, err = orderTx(tx, o.ID); err != nil {
		return Order{}, false, err
	}
	return o, delivered, nil
}

var errSoldOut = conflict("sold_out", "暂时无货，请稍后再来")

// cardFreeTx reports whether there are more cards than orders that wait for them.
// tenant is empty for somebody who is not known yet.
func cardFreeTx(tx queryRower, plan, tenant string, now int64) (free bool, err error) {
	signsIn, err := buyerSignsIn(tx, tenant)
	if err != nil {
		return false, err
	}
	err = tx.QueryRow(`SELECT (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=? AND `+stockSQL("?")+`)>
 (SELECT count(*) FROM shop_orders o WHERE o.plan=? AND `+orderWaitsSQL("o", "?")+`)`, plan, now, signsIn, now, plan, now).Scan(&free)
	return free, err
}

// fromGiftSQL is true for an order (alias) that came from a gift code. Somebody else
// has paid for it.
func fromGiftSQL(o string) string {
	return `EXISTS(SELECT 1 FROM gift_codes gc WHERE gc.order_id=` + o + `.id)`
}

// limitTx refuses a product that this user has paid for often enough, for themselves
// or for somebody else.
func limitTx(tx *sql.Tx, tenant string, p Product) error {
	if p.MaxPerUser == 0 {
		return nil
	}
	var n int64
	if err := tx.QueryRow(`SELECT (SELECT count(*) FROM shop_orders o WHERE o.tenant_id=?1 AND o.product_id=?2 AND o.status NOT IN ('cancelled','refunded') AND NOT `+fromGiftSQL("o")+`)
 +(SELECT count(*) FROM gift_codes g LEFT JOIN shop_orders o ON o.id=g.order_id WHERE g.buyer_id=?1 AND g.product_id=?2 AND g.status<>'returned' AND COALESCE(o.status,'') NOT IN ('cancelled','refunded'))
 +(SELECT count(*) FROM team_seats WHERE tenant_id=?1 AND product_id=?2 AND status='waiting')`, tenant, p.ID).Scan(&n); err != nil {
		return err
	}
	if n >= p.MaxPerUser {
		return conflict("limit_reached", fmt.Sprintf("该商品每人限购 %d 件", p.MaxPerUser))
	}
	return nil
}

// Yuan formats fen for people.
func Yuan(fen int64) string {
	sign := ""
	if fen < 0 {
		sign, fen = "-", -fen
	}
	return fmt.Sprintf("%s%d.%02d", sign, fen/100, fen%100)
}

// becomeExclusiveTx switches a user without pool service to exclusive cards.
func (s *Store) becomeExclusiveTx(tx *sql.Tx, tenant, kind, actor string, now int64) error {
	if kind == UserKindExclusive {
		return nil
	}
	err := s.applyUserKindTx(tx, tenant, TenantInput{UserKind: UserKindExclusive}, kind, nil, actor, now)
	if errors.Is(err, ErrConflict) {
		return conflict("kind_conflict", "你正在使用号池服务，不能同时购买独享账号。请等号池到期并归还授权后再购买")
	}
	return err
}

// exclusiveOwnerSQL is true for a user (alias t) who may receive a card. It
// takes one parameter: now.
const exclusiveOwnerSQL = `t.status='active' AND t.username<>'' AND t.password_hash<>'' AND t.user_kind='exclusive'
 AND NOT EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=t.id AND (expires_at=0 OR expires_at>?))
 AND NOT EXISTS(SELECT 1 FROM grants g JOIN accounts a ON a.id=g.account_id WHERE a.exclusive_id IS NULL AND g.tenant_id=t.id AND g.status IN ('active','standby','returning'))`

// nextDeliveryTx pairs the first waiting order of a plan with the oldest card
// that its buyer can use. Replacements go first, then renewals. Suspended users
// keep their place.
func nextDeliveryTx(tx *sql.Tx, plan string, now int64) (Order, string, error) {
	var card string
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+`,o.card FROM (
 SELECT o.*,(SELECT x.id FROM exclusive_accounts x WHERE x.plan_type=o.plan AND `+stockSQL(clientLoginSQL)+` ORDER BY x.created_at,x.rowid LIMIT 1) AS card
 FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id
 WHERE o.plan=? AND `+orderWaitsSQL("o", "?")+` AND `+exclusiveOwnerSQL+`) o
 WHERE o.card IS NOT NULL ORDER BY `+orderTurnSQL("o")+` LIMIT 1`, now, now, plan, now, now), &card)
	if errors.Is(err, ErrNotFound) {
		return Order{}, "", nil
	}
	return o, card, err
}

// deliverOrderTx starts the service of a new order, or continues the time
// that was left when a card failed.
func (s *Store) deliverOrderTx(tx *sql.Tx, o Order, card string, now int64) error {
	if o.Status == OrderQueued && o.Effect == EffectRenew {
		return s.deliverRenewalTx(tx, o, card, now)
	}
	ends, note := now+o.Days*86400, "账号已交付"
	started := now
	if o.Status == OrderAftersale {
		left := o.left(o.paused)
		if left < shortRest {
			next, waits, err := queuedRenewalTx(tx, o.ID)
			if err != nil {
				return err
			}
			if waits {
				if _, err = s.refundTx(tx, o, true, "剩余不足 1 天，已退款并换上续费的新账号", "system", now); err != nil {
					return err
				}
				return s.startRenewalTx(tx, next, o.lastCard, card, now, now)
			}
		}
		ends, started, note = o.endAfter(left, now), o.started, "已补发新账号，剩余时间不变"
	}
	if err := s.deliverCardTx(tx, card, o.TenantID, now, ends, "shop:"+o.ID); err != nil {
		return err
	}
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='active',card_id=?,started_at=?,ends_at=?,paused_at=0,reissue=0 WHERE id=? AND status=?`, card, started, ends, o.ID, o.Status)); err != nil {
		return err
	}
	if err := orderEventTx(tx, o.ID, OrderActive, "system", note, now); err != nil {
		return err
	}
	if o.Status == OrderAftersale {
		return followCardTx(tx, o.TenantID, o.lastCard, card, "已补发新账号", now)
	}
	return s.completePurchaseTx(tx, o, now)
}

// completePurchaseTx runs once per order, when the buyer got what they paid
// for: it opens the buyer's own invite code and books the inviter's rebate.
//
// For an order from a gift code that is whoever has bought the code.
func (s *Store) completePurchaseTx(tx *sql.Tx, o Order, now int64) error {
	payer, cash, kept := o.TenantID, o.Cash, o.Cash
	if g, err := giftOfOrder(tx, o.ID); err != nil {
		return err
	} else if g != nil {
		res, err := tx.Exec(`UPDATE gift_codes SET delivered_at=? WHERE id=? AND delivered_at=0`, now, g.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // already
		}
		// It may have been paid back before this was caught up on.
		payer, cash, kept = g.buyer, g.cash, g.cash-g.refundedCash
	}
	if cash == 0 {
		return nil
	}
	if err := ensureInviteTx(tx, payer, now); err != nil {
		return err
	}
	amount := kept * o.rebateBP / 10000
	if amount == 0 {
		return nil
	}
	set, err := shopSettings(tx)
	if err != nil {
		return err
	}
	// Reuse a premature rebate voided during upgrade. A rebate already paid
	// under the old rules must never be issued twice.
	_, err = tx.Exec(`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) SELECT ?,invited_by,?,?,'pending' FROM tenants WHERE id=? AND invited_by<>''
 ON CONFLICT(order_id) DO UPDATE SET tenant_id=excluded.tenant_id,amount=excluded.amount,due_at=excluded.due_at,status='pending'
 WHERE rebates.status='void'`, o.ID, amount, now+set.RebateDays*86400, payer)
	return err
}

// DispatchShop delivers waiting orders while cards last. Each delivery is its
// own transaction, so one failure never blocks an earlier one.
func (s *Store) DispatchShop() error {
	var waiting bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders o WHERE `+orderWaitsSQL("o", "?")+`)`, s.Now().Unix()).Scan(&waiting); err != nil || !waiting {
		return err
	}
	for _, plan := range []string{"plus", "pro"} {
		for {
			more, err := s.dispatchOne(plan)
			if err != nil {
				return err
			}
			if !more {
				break
			}
		}
	}
	return nil
}

func (s *Store) dispatchOne(plan string) (bool, error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	o, card, err := nextDeliveryTx(tx, plan, now)
	if err != nil || o.ID == "" {
		return false, err
	}
	if err = s.deliverOrderTx(tx, o, card, now); err != nil {
		return false, err
	}
	return true, s.commitExclusive(tx, o.TenantID, "", true)
}

// CancelOrder returns the full payment of an order that was not delivered.
func (s *Store) CancelOrder(id, tenant, actor, note string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := orderTx(tx, id)
	if err != nil {
		return err
	}
	if tenant != "" && o.TenantID != tenant {
		return fmt.Errorf("%w: 订单不存在", ErrNotFound)
	}
	if o.Status == OrderCancelled {
		return nil
	}
	if o.Status != OrderQueued {
		return conflict("not_cancellable", "订单已交付或已结束，不能取消")
	}
	if tenant != "" && o.Gift { // the money is not theirs
		return conflict("gift_order", "用礼品码兑换的订单不能自己取消，请联系管理员")
	}
	if err = s.cancelOrderTx(tx, o, cmp.Or(strings.TrimSpace(note), "已取消并全额退回余额"), actor, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) cancelOrderTx(tx *sql.Tx, o Order, note, actor string, now int64) error {
	if err := s.payBackTx(tx, o, note, actor, now); err != nil {
		return err
	}
	if err := s.cancelGiftTx(tx, o, "订单取消", actor, now); err != nil {
		return err
	}
	return returnCouponTx(tx, o.ID, actor == "tenant:"+o.TenantID, now)
}

// payBackTx is all there is to cancelling for a server that knows no coupons.
func (s *Store) payBackTx(tx *sql.Tx, o Order, note, actor string, now int64) error {
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='cancelled',refunded_cash=cash,refunded_bonus=bonus,closed_at=? WHERE id=? AND status='queued'`, now, o.ID)); err != nil {
		return err
	}
	if _, err := moveWalletTx(tx, walletMove{tenant: o.TenantID, kind: "order_refund", ref: o.ID, note: "订单取消", actor: actor, cash: o.Cash, bonus: o.Bonus}, now); err != nil {
		return err
	}
	if err := reviseRebateTx(tx, o.ID, actor, now); err != nil {
		return err
	}
	if err := orderEventTx(tx, o.ID, OrderCancelled, actor, note, now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, o.TenantID, actor, "shop.cancel", "order", o.ID, o.Name, now)
}

// CompleteOrder finishes a manual service.
func (s *Store) CompleteOrder(id, note, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := orderTx(tx, id)
	if err != nil {
		return err
	}
	if o.Effect != EffectManual || o.Status != OrderQueued {
		return conflict("not_manual", "只有待处理的人工服务可以标记完成")
	}
	now := s.Now().Unix()
	if err = requireOne(tx.Exec(`UPDATE shop_orders SET status='ended',started_at=?,closed_at=? WHERE id=? AND status='queued'`, now, now, id)); err != nil {
		return err
	}
	if err = orderEventTx(tx, id, OrderEnded, actor, cmp.Or(strings.TrimSpace(note), "已完成"), now); err != nil {
		return err
	}
	if err = s.completePurchaseTx(tx, o, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, o.TenantID, actor, "shop.complete", "order", id, o.Name, now); err != nil {
		return err
	}
	return tx.Commit()
}

// pauseOrderTx stops the clock of the order behind a card that failed, from now
// on. Whatever arrives about the account later does not change that. It returns
// the order that it stopped, if any.
func pauseOrderTx(tx *sql.Tx, card, note string, now int64) (id string, err error) {
	err = tx.QueryRow(`UPDATE shop_orders SET status='aftersale',paused_at=? WHERE card_id=? AND status='active' AND ends_at>? RETURNING id`, now, card, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// The card must stay open to a new login until the order is settled.
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=?`, int64(stockEndsAt), card); err != nil {
		return "", err
	}
	return id, orderEventTx(tx, id, OrderAftersale, "system", cmp.Or(note, "账号需要处理")+"，剩余时间已暂停", now)
}

// resumeOrdersTx starts the clock again for the paused orders of a user whose
// card can be used. Whatever makes a card usable delivers it in the same
// transaction, and all of that comes through here, see commitExclusive.
func (s *Store) resumeOrdersTx(tx *sql.Tx, tenant string, now int64) error {
	rows, err := tx.Query(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE tenant_id=? AND EXISTS(SELECT 1 FROM tenants t WHERE t.id=tenant_id AND t.status='active')
 AND EXISTS(SELECT 1 FROM shop_orders o WHERE o.card_id=exclusive_accounts.id AND o.status='aftersale' AND o.reissue=0)`, tenant)
	if err != nil {
		return err
	}
	defer rows.Close()
	var usable []string
	for rows.Next() {
		a, err := scanExclusive(rows, now)
		if err != nil {
			return err
		}
		if a.Fault == "" && (a.computers || a.serverReady() && a.ATExpiresAt > now) {
			usable = append(usable, a.ID)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, id := range usable {
		if err = s.resumeOrderTx(tx, id, now); err != nil {
			return err
		}
	}
	return nil
}

// resumeOrderTx gives the paused time back once the same card works again.
func (s *Store) resumeOrderTx(tx *sql.Tx, card string, now int64) error {
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.card_id=? AND o.status='aftersale' AND o.reissue=0`, card))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ends := o.endAfter(o.left(o.paused), now)
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=?`, ends, card); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE shop_orders SET status='active',ends_at=?,paused_at=0 WHERE id=?`, ends, o.ID); err != nil {
		return err
	}
	if err = s.defaultExclusiveAutoTx(tx, o.TenantID, now); err != nil {
		return err
	}
	return orderEventTx(tx, o.ID, OrderActive, "system", "账号已恢复，暂停的时间已补回", now)
}

// detachCardTx takes the card away from an order that no longer uses it. The
// card counts as expired, because its owner has seen the password.
func detachCardTx(tx *sql.Tx, card string, now int64) error {
	_, err := tx.Exec(`UPDATE exclusive_accounts SET ends_at=max(created_at+1,?) WHERE id=?`, now, card)
	return err
}

// ReissueOrder queues an order for another card, ahead of new orders. card is
// the one to be replaced. Sending a request again after a lost reply must not
// take away the card that came of it.
func (s *Store) ReissueOrder(id, card, note, actor string) error {
	return s.reissueOrder(id, card, note, actor, false)
}

// ReissueUnused does the same unless somebody has signed in to the card. Whoever
// asks for it saw a customer who could not.
func (s *Store) ReissueUnused(id, card, note, actor string) error {
	return s.reissueOrder(id, card, note, actor, true)
}

func (s *Store) reissueOrder(id, card, note, actor string, unused bool) error {
	if card == "" {
		return fmt.Errorf("%w: 请刷新页面后重试", ErrInvalid)
	}
	return s.withOrder(id, func(tx *sql.Tx, o Order, now int64) error {
		if o.lastCard == card && (o.Status == OrderActive || o.Status == OrderAftersale) {
			return nil
		}
		if o.CardID != card {
			return conflict("card_changed", "这个订单已换成别的账号，请刷新后重试")
		}
		if unused {
			var open bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=? AND `+unusedCard+`)`, card).Scan(&open); err != nil {
				return err
			}
			if !open {
				return conflict("signed_in", "这个客户已经登录成功，不用换账号")
			}
		}
		return s.reissueTx(tx, o, note, actor, now)
	})
}

func (s *Store) reissueTx(tx *sql.Tx, o Order, note, actor string, now int64) error {
	if !o.takesCard() || o.Status != OrderActive && o.Status != OrderAftersale || o.Status == OrderActive && o.ends <= now {
		return conflict("not_reissuable", "只有使用中或售后中的独享订单可以补发")
	}
	if o.Reissue {
		return nil
	}
	paused := o.paused
	if o.Status == OrderActive {
		paused = now
	}
	if err := detachCardTx(tx, o.CardID, now); err != nil {
		return err
	}
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='aftersale',paused_at=?,reissue=1,last_card_id=card_id,card_id='',help='' WHERE id=? AND status=?`, paused, o.ID, o.Status)); err != nil {
		return err
	}
	if err := orderEventTx(tx, o.ID, OrderAftersale, actor, cmp.Or(strings.TrimSpace(note), "等待补发新账号"), now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, o.TenantID, actor, "shop.reissue", "order", o.ID, o.Name, now)
}

// withOrder runs an administrator's change to a delivered order and lets the
// owner's computers follow it.
func (s *Store) withOrder(id string, change func(*sql.Tx, Order, int64) error) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	o, err := orderTx(tx, id)
	if err != nil {
		return err
	}
	if err = change(tx, o, s.Now().Unix()); err != nil {
		return err
	}
	if !o.takesCard() {
		return s.commitTx(tx)
	}
	return s.commitExclusive(tx, o.TenantID, "", true)
}

type RefundPart struct {
	OrderID string `json:"orderId"`
	Cash    int64  `json:"cash"`
	Bonus   int64  `json:"bonus"`
	// Cancelled marks a renewal that never started and is paid back in full.
	Cancelled bool `json:"cancelled,omitempty"`
}

type RefundQuote struct {
	Cash  int64        `json:"cash"`
	Bonus int64        `json:"bonus"`
	Parts []RefundPart `json:"parts"`
	// Gift is what goes to the buyer of the code instead, for an order from one.
	Gift *GiftBack `json:"gift,omitempty"`
}

// refundQuoteTx splits the time that is left between the order and the renewals
// that extended it, as they did up to 0.6.0. The latest one covers the last
// days, so it is refunded first. A renewal that waits is cancelled as well.
func refundQuoteTx(tx *sql.Tx, o Order, now int64) (RefundQuote, error) {
	q := RefundQuote{Parts: []RefundPart{}}
	if !o.takesCard() || o.Status != OrderActive && o.Status != OrderAftersale {
		return q, conflict("not_refundable", "只有使用中或售后中的独享订单可以按剩余时间退款。排队中的订单请直接取消")
	}
	at := now
	if o.Status == OrderAftersale {
		at = o.paused
	} else if o.ends <= now {
		return q, conflict("not_refundable", "服务已到期，不能退款") // closed soon
	}
	left := o.left(at)
	rows, err := tx.Query(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.parent_id=? AND o.status='ended' ORDER BY o.seq DESC`, o.ID)
	if err != nil {
		return q, err
	}
	var chain []Order
	defer rows.Close()
	for rows.Next() {
		r, err := scanOrder(rows)
		if err != nil {
			return q, err
		}
		chain = append(chain, r)
	}
	if err = rows.Err(); err != nil {
		return q, err
	}
	for _, c := range append(chain, o) {
		term := c.Days * 86400
		part := min(left, term)
		left -= part
		// Rounding favours the user by less than one fen per part.
		p := RefundPart{OrderID: c.ID, Cash: ceilShare(c.Cash, part, term) - c.RefundedCash, Bonus: ceilShare(c.Bonus, part, term) - c.RefundedBonus}
		p.Cash, p.Bonus = max(p.Cash, 0), max(p.Bonus, 0)
		q.Cash, q.Bonus = q.Cash+p.Cash, q.Bonus+p.Bonus
		q.Parts = append(q.Parts, p)
	}
	if g, err := giftOfOrder(tx, o.ID); err != nil {
		return q, err
	} else if g != nil {
		term := o.Days * 86400
		b := g.back(min(o.left(at), term), term)
		q.Gift = &b
	}
	next, waits, err := queuedRenewalTx(tx, o.ID)
	if waits {
		q.Cash, q.Bonus = q.Cash+next.Cash, q.Bonus+next.Bonus
		q.Parts = append(q.Parts, RefundPart{OrderID: next.ID, Cash: next.Cash, Bonus: next.Bonus, Cancelled: true})
	}
	return q, err
}

// ceilShare is amount*part/term rounded up. Amounts stay below 10^7 fen and
// terms below 10^9 seconds, so the product fits an int64.
func ceilShare(amount, part, term int64) int64 {
	if term <= 0 {
		return 0
	}
	return (amount*part + term - 1) / term
}

func (s *Store) RefundQuote(id string) (RefundQuote, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return RefundQuote{}, err
	}
	defer tx.Rollback()
	o, err := orderTx(tx, id)
	if err != nil {
		return RefundQuote{}, err
	}
	return refundQuoteTx(tx, o, s.Now().Unix())
}

// RefundOrder ends the service and pays the time that is left into the wallet.
func (s *Store) RefundOrder(id, note, actor string) (RefundQuote, error) {
	var q RefundQuote
	err := s.withOrder(id, func(tx *sql.Tx, o Order, now int64) (err error) {
		q, err = s.refundTx(tx, o, false, note, actor, now)
		return err
	})
	return q, err
}

// refundTx pays an order back. A renewal that waits for it goes the same way,
// unless goesOn says that it starts instead.
func (s *Store) refundTx(tx *sql.Tx, o Order, goesOn bool, note, actor string, now int64) (RefundQuote, error) {
	q, err := refundQuoteTx(tx, o, now)
	if err != nil {
		return q, err
	}
	if i := len(q.Parts) - 1; goesOn && q.Parts[i].Cancelled {
		q.Cash, q.Bonus, q.Parts = q.Cash-q.Parts[i].Cash, q.Bonus-q.Parts[i].Bonus, q.Parts[:i]
	}
	if o.CardID != "" {
		if err = detachCardTx(tx, o.CardID, now); err != nil {
			return q, err
		}
	}
	note = cmp.Or(strings.TrimSpace(note), "按剩余时间退款")
	for _, p := range q.Parts {
		if p.Cancelled {
			next, err := orderTx(tx, p.OrderID)
			if err == nil {
				err = s.cancelOrderTx(tx, next, "上一单已退款，续费已取消并全额退回", actor, now)
			}
			if err != nil {
				return q, err
			}
			continue
		}
		if p.OrderID != o.ID && p.Cash == 0 && p.Bonus == 0 {
			continue
		}
		if err = requireOne(tx.Exec(`UPDATE shop_orders SET refunded_cash=refunded_cash+?,refunded_bonus=refunded_bonus+?,status='refunded',reissue=0,help='',closed_at=? WHERE id=?`, p.Cash, p.Bonus, now, p.OrderID)); err != nil {
			return q, err
		}
		if p.Cash != 0 || p.Bonus != 0 {
			if _, err = moveWalletTx(tx, walletMove{tenant: o.TenantID, kind: "order_refund", ref: p.OrderID, note: note, actor: actor, cash: p.Cash, bonus: p.Bonus}, now); err != nil {
				return q, err
			}
		}
		if p.OrderID != o.ID || q.Gift == nil { // payGiftBackTx sees to that of a gift
			if err = reviseRebateTx(tx, p.OrderID, actor, now); err != nil {
				return q, err
			}
		}
		if err = orderEventTx(tx, p.OrderID, OrderRefunded, actor, fmt.Sprintf("%s：充值余额 %s 元，返利余额 %s 元", note, Yuan(p.Cash), Yuan(p.Bonus)), now); err != nil {
			return q, err
		}
	}
	if q.Gift != nil {
		g, err := giftOfOrder(tx, o.ID)
		if err == nil {
			err = s.payGiftBackTx(tx, g, *q.Gift, note, actor, now)
		}
		if err != nil {
			return q, err
		}
	}
	return q, s.recordAuditTx(tx, o.TenantID, actor, "shop.refund", "order", o.ID, fmt.Sprintf("充值余额 %s 元，返利余额 %s 元 · %s", Yuan(q.Cash), Yuan(q.Bonus), note), now)
}

// reviseRebateTx lowers a rebate to what the order still paid after a refund.
// A rebate that was already spent is owed and offset against later ones.
func reviseRebateTx(tx *sql.Tx, order, actor string, now int64) error {
	return lowerRebateTx(tx, order, `o.cash-o.refunded_cash`, actor, now)
}

// lowerRebateTx does it for an order (alias o) of which paid is what stays paid.
func lowerRebateTx(tx *sql.Tx, order, paid, actor string, now int64) error {
	var inviter, status string
	var had, keep int64
	err := tx.QueryRow(`SELECT r.tenant_id,r.status,r.amount,(`+paid+`)*o.rebate_bp/10000 FROM rebates r JOIN shop_orders o ON o.id=r.order_id WHERE r.order_id=? AND r.status<>'void'`, order).
		Scan(&inviter, &status, &had, &keep)
	if errors.Is(err, sql.ErrNoRows) || err == nil && keep >= had {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE rebates SET amount=?1,status=CASE WHEN ?1=0 THEN 'void' ELSE status END WHERE order_id=?2`, keep, order); err != nil {
		return err
	}
	if status != "paid" {
		return nil
	}
	w, err := walletTx(tx, inviter)
	if err != nil {
		return err
	}
	back := min(had-keep, w.Bonus)
	if back > 0 {
		if _, err = moveWalletTx(tx, walletMove{tenant: inviter, kind: "rebate_revoke", ref: order, note: "好友订单退款", actor: actor, bonus: -back}, now); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE wallets SET owed=owed+? WHERE tenant_id=?`, had-keep-back, inviter)
	return err
}

// ShopPass ends finished orders, pays due rebates and rewards and gives out coupons.
// It is safe to repeat.
func (s *Store) ShopPass() error {
	if err := errors.Join(s.catchUpGifts(), s.endOrders()); err != nil {
		return err
	}
	for {
		more, err := s.payRebate()
		if err != nil {
			return err
		}
		if !more {
			return errors.Join(s.catchUpCoupons(), s.issueCoupons(), s.payInvites(), s.forgetExported())
		}
	}
}

func (s *Store) endOrders() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if _, err = tx.Exec(`INSERT INTO shop_order_events(order_id,status,actor,note,at) SELECT id,'ended','system','服务已到期',? FROM shop_orders WHERE status='active' AND ends_at<=?`, now, now); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE shop_orders SET status='ended',closed_at=ends_at WHERE status='active' AND ends_at<=?`, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) payRebate() (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var order, tenant string
	var amount int64
	err = tx.QueryRow(`SELECT r.order_id,r.tenant_id,r.amount FROM rebates r JOIN tenants t ON t.id=r.tenant_id
 WHERE r.status='pending' AND r.due_at<=? AND t.status='active' ORDER BY r.due_at,r.order_id LIMIT 1`, now).Scan(&order, &tenant, &amount)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = giveRebateTx(tx, tenant, order, "好友下单返利", amount, now); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE rebates SET status='paid' WHERE order_id=?`, order); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// giveRebateTx pays into the balance from rebates. What is owed is settled first.
func giveRebateTx(tx *sql.Tx, tenant, ref, note string, amount, now int64) error {
	w, err := walletTx(tx, tenant)
	if err != nil {
		return err
	}
	offset := min(w.Owed, amount)
	if offset > 0 {
		note += fmt.Sprintf("，已抵扣待扣回的 %s 元", Yuan(offset))
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "rebate", ref: ref, note: note, actor: "system", bonus: amount - offset}, now); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE wallets SET owed=owed-? WHERE tenant_id=?`, offset, tenant)
	return err
}

// ShopOverview is the administrator's summary.
type ShopOverview struct {
	TodayTopups  int64            `json:"todayTopups"`
	TodayOrders  int64            `json:"todayOrders"`
	TodayRefunds int64            `json:"todayRefunds"`
	Waiting      map[string]int64 `json:"waiting"`
	Stock        map[string]int64 `json:"stock"`
	Manual       int64            `json:"manual"`
	Aftersale    int64            `json:"aftersale"`
	EndingSoon   int64            `json:"endingSoon"`
	Help         int64            `json:"help"`
	Balances     int64            `json:"balances"`
	TopupIssues  int64            `json:"topupIssues"`
	// Renewals counts the cards that renewals need within three days.
	Renewals map[string]int64 `json:"renewals"`
	// AutoReissued is what the switch replaced within 24 hours.
	AutoReissued int64    `json:"autoReissued"`
	Mismatches   []string `json:"mismatches"`
}

func (s *Store) ShopOverview(dayStart int64) (ShopOverview, error) {
	v := ShopOverview{Waiting: map[string]int64{}, Stock: map[string]int64{}, Renewals: map[string]int64{}}
	now := s.Now().Unix()
	err := s.db.QueryRow(`SELECT
 (SELECT COALESCE(sum(cash),0) FROM wallet_entries WHERE kind='topup' AND at>=?1),
 (SELECT COALESCE(-sum(cash),0) FROM wallet_entries WHERE kind='order' AND at>=?1),
 (SELECT COALESCE(sum(cash),0) FROM wallet_entries WHERE kind='order_refund' AND at>=?1),
 (SELECT count(*) FROM shop_orders WHERE status='queued' AND effect='manual'),
 (SELECT count(*) FROM shop_orders WHERE status='aftersale'),
 (SELECT count(*) FROM shop_orders WHERE status='active' AND ends_at<=?2),
 (SELECT count(*) FROM shop_orders WHERE help<>''),
 (SELECT COALESCE(sum(cash),0) FROM wallets),
 (SELECT count(*) FROM topups WHERE problem<>'' OR status='refunding')`, dayStart, now+7*86400).
		Scan(&v.TodayTopups, &v.TodayOrders, &v.TodayRefunds, &v.Manual, &v.Aftersale, &v.EndingSoon, &v.Help, &v.Balances, &v.TopupIssues)
	if err != nil {
		return v, err
	}
	signsIn, err := buyerSignsIn(s.db, "")
	if err != nil {
		return v, err
	}
	for _, plan := range []string{"plus", "pro"} {
		var stock, waiting, renewals int64
		if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=? AND `+stockSQL("?")+`),
 (SELECT count(*) FROM shop_orders o WHERE o.plan=? AND `+orderWaitsSQL("o", "?")+`),
 (SELECT count(*) FROM shop_orders o JOIN shop_orders p ON p.id=o.parent_id WHERE o.plan=? AND o.status='queued' AND o.effect='exclusive_renew' AND p.status='active' AND p.ends_at<=?)`,
			plan, now, signsIn, now, plan, now, plan, now+renewalOutlook).Scan(&stock, &waiting, &renewals); err != nil {
			return v, err
		}
		v.Stock[plan], v.Waiting[plan], v.Renewals[plan] = stock, waiting, renewals
	}
	if v.AutoReissued, _, err = autoReissuedTx(s.db, now); err != nil {
		return v, err
	}
	v.Mismatches, err = s.WalletMismatches()
	if v.Mismatches == nil {
		v.Mismatches = []string{} // the page reads its length
	}
	return v, err
}
