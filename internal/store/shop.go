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
	EffectRenew     = "exclusive_renew" // extend the card of an earlier order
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
		if p.Plan != "plus" && p.Plan != "pro" || p.Days < 1 || p.Days > 3650 {
			return fmt.Errorf("%w: 请选择 Plus 或 Pro，天数须为 1-3650", ErrInvalid)
		}
	case EffectManual:
		p.Plan, p.Days = "", 0
	default:
		return fmt.Errorf("%w: 不支持的商品效果", ErrInvalid)
	}
	return nil
}

// stockSQL matches cards (alias x) that can be delivered now. A buyer who signs
// in on their own computer can have any of them. Others need one that the server
// is signed in to. signsIn is the condition for that. Parameters: now, now.
func stockSQL(signsIn string) string {
	return `x.tenant_id IS NULL AND x.fault='' AND x.needs_relogin=0 AND x.ends_at>? AND (` + signsIn + ` OR x.generation>0 AND x.enc_tokens IS NOT NULL AND x.at_expires_at>?)`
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
func (s *Store) Products(all bool) ([]Product, error) { return s.products(all, "") }

func (s *Store) products(all bool, tenant string) ([]Product, error) {
	now := s.Now().Unix()
	signsIn, err := buyerSignsIn(s.db, tenant)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT `+productColumns+`,
 CASE WHEN p.effect='exclusive' THEN (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=p.plan AND `+stockSQL("?")+`) ELSE 0 END,
 CASE WHEN p.effect='exclusive' THEN (SELECT count(*) FROM shop_orders o WHERE o.plan=p.plan AND o.effect='exclusive' AND (o.status='queued' OR o.status='aftersale' AND o.reissue=1)) ELSE 0 END
 FROM shop_products p WHERE ? OR p.listed=1 ORDER BY p.sort,p.created_at,p.id`, now, signsIn, now, all)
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
	list, err := s.products(false, tenant)
	if err != nil {
		return nil, err
	}
	for i := range list {
		p := &list[i]
		var group string
		if p.Price, group, _, err = priceFor(s.db, tenant, p.ID, p.Price); err != nil {
			return nil, err
		}
		p.Special = group != ""
		p.RebateBP, p.Version, p.Sort = 0, 0, 0
	}
	return list, nil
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
		if err = tx.QueryRow(`SELECT price FROM shop_products WHERE id=? AND version=?`, p.ID, p.Version).Scan(&old); err == nil && keepOld && p.Price > old {
			err = s.keepOldPriceTx(tx, p, old, actor, now)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		var res sql.Result
		res, err = tx.Exec(`UPDATE shop_products SET name=?,description=?,price=?,effect=?,plan=?,days=?,rebate_bp=?,max_per_user=?,allow_queue=?,listed=?,sort=?,version=version+1,updated_at=?
 WHERE id=? AND version=?`, p.Name, p.Description, p.Price, p.Effect, p.Plan, p.Days, p.RebateBP, p.MaxPerUser, p.AllowQueue, p.Listed, p.Sort, now, p.ID, p.Version)
		if err == nil {
			if n, _ := res.RowsAffected(); n != 1 {
				return "", conflict("product_changed", "商品已被修改，请刷新后重试")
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
	// Help is what the user reported and nobody has answered yet.
	Help      string `json:"help,omitempty"`
	HelpNo    int64  `json:"helpNo,omitempty"`
	HelpReply string `json:"helpReply,omitempty"`

	rebateBP, paid, started, ends, paused int64
}

const orderColumns = `o.seq,o.id,o.tenant_id,o.product_id,o.name,o.effect,o.plan,o.days,o.rebate_bp,o.cash,o.bonus,o.refunded_cash,o.refunded_bonus,
o.status,o.parent_id,o.card_id,o.reissue,o.group_name,o.paid_at,o.started_at,o.ends_at,o.paused_at,o.closed_at,o.help,o.help_no,o.help_reply`

func scanOrder(row interface{ Scan(...any) error }, extra ...any) (Order, error) {
	var o Order
	var closed int64
	err := row.Scan(append([]any{&o.Seq, &o.ID, &o.TenantID, &o.ProductID, &o.Name, &o.Effect, &o.Plan, &o.Days, &o.rebateBP, &o.Cash, &o.Bonus, &o.RefundedCash, &o.RefundedBonus,
		&o.Status, &o.ParentID, &o.CardID, &o.Reissue, &o.GroupName, &o.paid, &o.started, &o.ends, &o.paused, &closed, &o.Help, &o.HelpNo, &o.HelpReply}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return o, fmt.Errorf("%w: 订单不存在", ErrNotFound)
	}
	o.PaidAt, o.StartedAt, o.EndsAt, o.PausedAt, o.ClosedAt = FormatTime(o.paid), FormatTime(o.started), FormatTime(o.ends), FormatTime(o.paused), FormatTime(closed)
	return o, err
}

func orderTx(q queryRower, id string) (Order, error) {
	return scanOrder(q.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.id=?`, id))
}

// Orders pages backwards. An empty tenant lists everybody.
func (s *Store) Orders(tenant, status string, before int64, limit int) ([]Order, int64, error) {
	rows, err := s.db.Query(`SELECT `+orderColumns+`,t.name,COALESCE(x.email,a.email,''),
 CASE WHEN o.effect='exclusive' AND (o.status='queued' OR o.status='aftersale' AND o.reissue=1) THEN (SELECT count(*) FROM shop_orders q WHERE q.effect='exclusive' AND q.plan=o.plan
  AND (q.status='queued' OR q.status='aftersale' AND q.reissue=1) AND (q.status='queued',q.paid_at,q.seq)<(o.status='queued',o.paid_at,o.seq)) ELSE 0 END
 FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id LEFT JOIN exclusive_accounts x ON x.id=o.card_id LEFT JOIN accounts a ON a.id=o.card_id
 WHERE (?1='' OR o.tenant_id=?1) AND (?2='' OR o.status=?2) AND (?3=0 OR o.seq<?3) ORDER BY o.seq DESC LIMIT ?4`, tenant, status, before, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Order{}
	var next int64
	for rows.Next() {
		var name, email string
		var ahead int64
		o, err := scanOrder(rows, &name, &email, &ahead)
		if err != nil {
			return nil, 0, err
		}
		o.TenantName, o.CardEmail, o.Ahead = name, email, ahead
		if tenant != "" {
			o.TenantID, o.TenantName, o.GroupName = "", "", ""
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
}

// PlaceOrder charges the wallet, records the order and delivers it in one
// transaction. Without a card in stock the paid order waits in the queue.
func (s *Store) PlaceOrder(tenant string, in OrderRequest) (Order, error) {
	if err := in.check(); err != nil {
		return Order{}, err
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return Order{}, err
	}
	defer s.rollbackTx(tx)
	o, delivered, err := s.placeOrderTx(tx, tenant, in)
	if err != nil {
		return Order{}, err
	}
	return o, s.commitOrder(tx, tenant, delivered)
}

func (in *OrderRequest) check() error {
	in.Idem = strings.TrimSpace(in.Idem)
	if in.ProductID == "" || in.Idem == "" || len(in.Idem) > 64 {
		return fmt.Errorf("%w: 请重新选择商品", ErrInvalid)
	}
	return nil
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
	set, err := shopSettings(tx)
	if err != nil {
		return Order{}, false, err
	}
	if set.Paused {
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
	p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1`, in.ProductID))
	if err != nil {
		return Order{}, false, err
	}
	var groupID, groupName string
	if p.Price, groupID, groupName, err = priceFor(tx, tenant, p.ID, p.Price); err != nil {
		return Order{}, false, err
	}
	if p.Price != in.Price {
		return Order{}, false, conflict("price_changed", "商品价格已更新，请确认后重新下单")
	}
	if p.MaxPerUser > 0 {
		var n int64
		if err = tx.QueryRow(`SELECT count(*) FROM shop_orders WHERE tenant_id=? AND product_id=? AND status NOT IN ('cancelled','refunded')`, tenant, p.ID).Scan(&n); err != nil {
			return Order{}, false, err
		}
		if n >= p.MaxPerUser {
			return Order{}, false, conflict("limit_reached", fmt.Sprintf("该商品每人限购 %d 件", p.MaxPerUser))
		}
	}
	if (in.ParentID != "") != (p.Effect == EffectRenew) {
		return Order{}, false, fmt.Errorf("%w: 请选择要续费的订单", ErrInvalid)
	}
	var parent Order
	switch p.Effect {
	case EffectExclusive:
		if err = s.becomeExclusiveTx(tx, tenant, kind, actor, now); err != nil {
			return Order{}, false, err
		}
		if !p.AllowQueue {
			signsIn, err := buyerSignsIn(tx, tenant)
			if err != nil {
				return Order{}, false, err
			}
			var free bool
			if err = tx.QueryRow(`SELECT (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=? AND `+stockSQL("?")+`)>
 (SELECT count(*) FROM shop_orders WHERE effect='exclusive' AND plan=? AND (status='queued' OR status='aftersale' AND reissue=1))`, p.Plan, now, signsIn, now, p.Plan).Scan(&free); err != nil {
				return Order{}, false, err
			}
			if !free {
				return Order{}, false, conflict("sold_out", "暂时无货，请稍后再来")
			}
		}
	case EffectRenew:
		parent, err = orderTx(tx, in.ParentID)
		if err != nil {
			return Order{}, false, err
		}
		if parent.TenantID != tenant {
			return Order{}, false, fmt.Errorf("%w: 订单不存在", ErrNotFound)
		}
		if parent.Effect != EffectExclusive || parent.Status != OrderActive || parent.ends <= now || parent.Plan != p.Plan {
			return Order{}, false, conflict("not_renewable", "该订单已到期、正在售后或套餐不同，不能续费")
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
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'queued',?,?,?)`, o.ID, tenant, p.ID, p.Name, p.Effect, p.Plan, p.Days, o.rebateBP, groupID, groupName, o.Cash, o.Bonus, in.ParentID, now, in.Idem); err != nil {
		return Order{}, false, err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "order", ref: o.ID, note: p.Name, actor: actor, cash: -o.Cash, bonus: -o.Bonus}, now); err != nil {
		return Order{}, false, err
	}
	if err = orderEventTx(tx, o.ID, OrderQueued, actor, "已付款", now); err != nil {
		return Order{}, false, err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "shop.order", "order", o.ID, fmt.Sprintf("%s · 充值余额 %s 元 · 返利余额 %s 元", p.Name, Yuan(o.Cash), Yuan(o.Bonus)), now); err != nil {
		return Order{}, false, err
	}
	if o, err = orderTx(tx, o.ID); err != nil {
		return Order{}, false, err
	}
	delivered := false
	switch p.Effect {
	case EffectExclusive:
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
	case EffectRenew:
		if err = s.renewOrderTx(tx, o, parent, now); err != nil {
			return Order{}, false, err
		}
		delivered = true
	}
	if o, err = orderTx(tx, o.ID); err != nil {
		return Order{}, false, err
	}
	return o, delivered, nil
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
const exclusiveOwnerSQL = `t.status='active' AND t.is_admin=0 AND t.username<>'' AND t.password_hash<>'' AND t.user_kind='exclusive'
 AND NOT EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=t.id AND (expires_at=0 OR expires_at>?))
 AND NOT EXISTS(SELECT 1 FROM grants g JOIN accounts a ON a.id=g.account_id WHERE a.exclusive_id IS NULL AND g.tenant_id=t.id AND g.status IN ('active','standby','returning'))`

// nextDeliveryTx pairs the first waiting order of a plan with the oldest card
// that its buyer can use. Replacements go first. Suspended users keep their
// place.
func nextDeliveryTx(tx *sql.Tx, plan string, now int64) (Order, string, error) {
	var card string
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+`,o.card FROM (
 SELECT o.*,(SELECT x.id FROM exclusive_accounts x WHERE x.plan_type=o.plan AND `+stockSQL(clientLoginSQL)+` ORDER BY x.created_at,x.rowid LIMIT 1) AS card
 FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id
 WHERE o.effect='exclusive' AND o.plan=? AND (o.status='queued' OR o.status='aftersale' AND o.reissue=1) AND `+exclusiveOwnerSQL+`) o
 WHERE o.card IS NOT NULL ORDER BY o.status='queued',o.paid_at,o.seq LIMIT 1`, now, now, plan, now), &card)
	if errors.Is(err, ErrNotFound) {
		return Order{}, "", nil
	}
	return o, card, err
}

// deliverOrderTx starts the service of a new order, or continues the time
// that was left when a card failed.
func (s *Store) deliverOrderTx(tx *sql.Tx, o Order, card string, now int64) error {
	ends, note := now+o.Days*86400, "账号已交付"
	started := now
	if o.Status == OrderAftersale {
		ends, started, note = now+max(o.ends-o.paused, 0), o.started, "已补发新账号，剩余时间不变"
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
		return nil
	}
	return s.completePurchaseTx(tx, o, now)
}

func (s *Store) renewOrderTx(tx *sql.Tx, o, parent Order, now int64) error {
	ends := parent.ends + o.Days*86400
	if err := requireOne(tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=? AND tenant_id=? AND ends_at=? AND fault=''`, ends, parent.CardID, o.TenantID, parent.ends)); err != nil {
		return conflict("not_renewable", "该账号正在处理中，暂时不能续费")
	}
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET ends_at=? WHERE id=? AND status='active'`, ends, parent.ID)); err != nil {
		return err
	}
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='ended',card_id=?,started_at=?,ends_at=?,closed_at=? WHERE id=? AND status='queued'`, parent.CardID, parent.ends, ends, now, o.ID)); err != nil {
		return err
	}
	if err := orderEventTx(tx, parent.ID, OrderActive, "system", fmt.Sprintf("已续费 %d 天", o.Days), now); err != nil {
		return err
	}
	if err := orderEventTx(tx, o.ID, OrderEnded, "system", "续费已生效", now); err != nil {
		return err
	}
	return s.completePurchaseTx(tx, o, now)
}

// completePurchaseTx runs once per order, when the buyer got what they paid
// for: it opens the buyer's own invite code and books the inviter's rebate.
func (s *Store) completePurchaseTx(tx *sql.Tx, o Order, now int64) error {
	if o.Cash == 0 {
		return nil
	}
	if err := ensureInviteTx(tx, o.TenantID, now); err != nil {
		return err
	}
	amount := o.Cash * o.rebateBP / 10000
	if amount == 0 {
		return nil
	}
	set, err := shopSettings(tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) SELECT ?,invited_by,?,?,'pending' FROM tenants WHERE id=? AND invited_by<>''`, o.ID, amount, now+set.RebateDays*86400, o.TenantID)
	return err
}

// DispatchShop delivers waiting orders while cards last. Each delivery is its
// own transaction, so one failure never blocks an earlier one.
func (s *Store) DispatchShop() error {
	var waiting bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE effect='exclusive' AND (status='queued' OR status='aftersale' AND reissue=1))`).Scan(&waiting); err != nil || !waiting {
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
	now := s.Now().Unix()
	if err = requireOne(tx.Exec(`UPDATE shop_orders SET status='cancelled',refunded_cash=cash,refunded_bonus=bonus,closed_at=? WHERE id=? AND status='queued'`, now, id)); err != nil {
		return err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: o.TenantID, kind: "order_refund", ref: id, note: "订单取消", actor: actor, cash: o.Cash, bonus: o.Bonus}, now); err != nil {
		return err
	}
	if err = orderEventTx(tx, id, OrderCancelled, actor, cmp.Or(strings.TrimSpace(note), "已取消并全额退回余额"), now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, o.TenantID, actor, "shop.cancel", "order", id, o.Name, now); err != nil {
		return err
	}
	return tx.Commit()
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

// stoppedAtTx is the only place that says since when the clock of a card stands
// still. It depends on what the server was told and when, not on the order of
// the last reports:
//   - proofs that some login worked: a sign-in, a renewal, a reading of the quota
//   - the ends of the computers' logins
//   - the word that the account is gone (fault_at)
//
// Its owner could use the card until the latest of the first two, but not after
// the last one or the end of the service. Without an end of a login nothing was
// missed before that word. Nothing that arrives after the service ended counts.
func stoppedAtTx(tx *sql.Tx, card string, ends, now int64) (int64, error) {
	var worked, lost, gone int64
	err := tx.QueryRow(`SELECT max(x.quota_updated_at,x.authorized_at,COALESCE(max(l.uploaded_at),0)),COALESCE(max(l.lost_at),0),x.fault_at
 FROM exclusive_accounts x LEFT JOIN exclusive_logins l ON l.card_id=x.id AND l.tenant_id=x.tenant_id WHERE x.id=?`, card).Scan(&worked, &lost, &gone)
	if gone == 0 {
		gone = now
	}
	if gone = min(gone, ends); lost == 0 {
		return gone, err
	}
	return min(max(worked, lost), gone), err
}

// reclockTx takes in what a computer reports about its login while the account
// waits in after-sales. Once the administrator has decided, nothing changes.
func reclockTx(tx *sql.Tx, card string, now int64) error {
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.card_id=? AND o.status='aftersale'
 AND EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=o.card_id AND x.fault<>'')`, card))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	at, err := stoppedAtTx(tx, card, o.ends, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE shop_orders SET paused_at=? WHERE id=?`, at, o.ID)
	return err
}

// pauseOrderTx stops the clock of the order behind a card that failed. After
// the service ended that is only possible for a sign-in that began before, and
// if the server had been told by then that a login had ended. It reports
// whether there was such an order.
func (s *Store) pauseOrderTx(tx *sql.Tx, card, note string, began, now int64) (bool, error) {
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o JOIN exclusive_accounts x ON x.id=o.card_id AND x.tenant_id=o.tenant_id
 WHERE o.card_id=? AND o.parent_id='' ORDER BY o.seq DESC LIMIT 1`, card))
	if errors.Is(err, ErrNotFound) || err == nil && o.Status != OrderActive && o.Status != OrderEnded {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	at, err := stoppedAtTx(tx, card, o.ends, now)
	if err != nil {
		return false, err
	}
	if o.ends > now && o.Status != OrderActive || o.ends <= now && (at >= o.ends || began == 0 || began >= o.ends) {
		return false, nil
	}
	if o.ends <= now {
		if err = s.endLoginsTx(tx, `card_id=?`, "服务已结束", true, now, card); err != nil {
			return false, err
		}
	}
	if _, err = tx.Exec(`UPDATE shop_orders SET status='aftersale',paused_at=?,closed_at=0 WHERE id=?`, at, o.ID); err != nil {
		return false, err
	}
	// The card must stay open to a new login until the order is settled.
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=?`, int64(stockEndsAt), card); err != nil {
		return false, err
	}
	return true, orderEventTx(tx, o.ID, OrderAftersale, "system", cmp.Or(note, "账号需要处理")+"，剩余时间已暂停", now)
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
	ends := now + max(o.ends-o.paused, 0)
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=?`, ends, card); err != nil {
		return err
	}
	// The time since then is given back now, and must not be another time.
	if _, err = tx.Exec(`UPDATE exclusive_logins SET lost_at=0 WHERE card_id=?`, card); err != nil {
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

// ReissueOrder queues an order for another card, ahead of new orders.
func (s *Store) ReissueOrder(id, note, actor string) error {
	return s.withOrder(id, func(tx *sql.Tx, o Order, now int64) error {
		return s.reissueTx(tx, o, note, actor, now)
	})
}

func (s *Store) reissueTx(tx *sql.Tx, o Order, note, actor string, now int64) error {
	if o.Effect != EffectExclusive || o.Status != OrderActive && o.Status != OrderAftersale || o.Status == OrderActive && o.ends <= now {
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
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='aftersale',paused_at=?,reissue=1,card_id='',help='' WHERE id=? AND status=?`, paused, o.ID, o.Status)); err != nil {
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
	if o.Effect != EffectExclusive {
		return s.commitTx(tx)
	}
	return s.commitExclusive(tx, o.TenantID, "", true)
}

type RefundPart struct {
	OrderID string `json:"orderId"`
	Cash    int64  `json:"cash"`
	Bonus   int64  `json:"bonus"`
}

type RefundQuote struct {
	Cash  int64        `json:"cash"`
	Bonus int64        `json:"bonus"`
	Parts []RefundPart `json:"parts"`
}

// refundQuoteTx splits the time that is left between the order and its
// renewals. The latest renewal covers the last days, so it is refunded first.
func refundQuoteTx(tx *sql.Tx, o Order, now int64) (RefundQuote, error) {
	q := RefundQuote{Parts: []RefundPart{}}
	if o.Effect != EffectExclusive || o.Status != OrderActive && o.Status != OrderAftersale {
		return q, conflict("not_refundable", "只有使用中或售后中的独享订单可以按剩余时间退款。排队中的订单请直接取消")
	}
	at := now
	if o.Status == OrderAftersale {
		at = o.paused
	}
	left := max(o.ends-at, 0)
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
	return q, nil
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
		q, err = s.refundTx(tx, o, note, actor, now)
		return err
	})
	return q, err
}

func (s *Store) refundTx(tx *sql.Tx, o Order, note, actor string, now int64) (RefundQuote, error) {
	q, err := refundQuoteTx(tx, o, now)
	if err != nil {
		return q, err
	}
	if o.CardID != "" {
		if err = detachCardTx(tx, o.CardID, now); err != nil {
			return q, err
		}
	}
	note = cmp.Or(strings.TrimSpace(note), "按剩余时间退款")
	for _, p := range q.Parts {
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
		if err = reviseRebateTx(tx, p.OrderID, actor, now); err != nil {
			return q, err
		}
		if err = orderEventTx(tx, p.OrderID, OrderRefunded, actor, fmt.Sprintf("%s：充值余额 %s 元，返利余额 %s 元", note, Yuan(p.Cash), Yuan(p.Bonus)), now); err != nil {
			return q, err
		}
	}
	return q, s.recordAuditTx(tx, o.TenantID, actor, "shop.refund", "order", o.ID, fmt.Sprintf("充值余额 %s 元，返利余额 %s 元 · %s", Yuan(q.Cash), Yuan(q.Bonus), note), now)
}

// reviseRebateTx lowers a rebate to what the order still paid after a refund.
// A rebate that was already spent is owed and offset against later ones.
func reviseRebateTx(tx *sql.Tx, order, actor string, now int64) error {
	var inviter, status string
	var had, keep int64
	err := tx.QueryRow(`SELECT r.tenant_id,r.status,r.amount,(o.cash-o.refunded_cash)*o.rebate_bp/10000 FROM rebates r JOIN shop_orders o ON o.id=r.order_id WHERE r.order_id=? AND r.status<>'void'`, order).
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

// ShopPass ends finished orders and pays due rebates. It is safe to repeat.
func (s *Store) ShopPass() error {
	if err := s.endOrders(); err != nil {
		return err
	}
	for {
		more, err := s.payRebate()
		if err != nil {
			return err
		}
		if !more {
			return nil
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
	w, err := walletTx(tx, tenant)
	if err != nil {
		return false, err
	}
	offset := min(w.Owed, amount)
	note := "好友下单返利"
	if offset > 0 {
		note = fmt.Sprintf("好友下单返利，已抵扣待扣回的 %s 元", Yuan(offset))
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "rebate", ref: order, note: note, actor: "system", bonus: amount - offset}, now); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE wallets SET owed=owed-? WHERE tenant_id=?`, offset, tenant); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE rebates SET status='paid' WHERE order_id=?`, order); err != nil {
		return false, err
	}
	return true, tx.Commit()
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
	Mismatches   []string         `json:"mismatches"`
}

func (s *Store) ShopOverview(dayStart int64) (ShopOverview, error) {
	v := ShopOverview{Waiting: map[string]int64{}, Stock: map[string]int64{}}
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
		var stock, waiting int64
		if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM exclusive_accounts x WHERE x.plan_type=? AND `+stockSQL("?")+`),
 (SELECT count(*) FROM shop_orders WHERE effect='exclusive' AND plan=? AND (status='queued' OR status='aftersale' AND reissue=1))`, plan, now, signsIn, now, plan).Scan(&stock, &waiting); err != nil {
			return v, err
		}
		v.Stock[plan], v.Waiting[plan] = stock, waiting
	}
	v.Mismatches, err = s.WalletMismatches()
	if v.Mismatches == nil {
		v.Mismatches = []string{} // the page reads its length
	}
	return v, err
}
