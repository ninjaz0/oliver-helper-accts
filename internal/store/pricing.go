package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// PriceGroup gives its members fixed prices. A product without a group price
// costs what it costs everybody. A user is in one group at most.
type PriceGroup struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Members int64            `json:"members"`
	Version int64            `json:"version"`
	Prices  map[string]int64 `json:"prices"` // product ID to fen
	// Missing names renewals that still cost the normal price although the
	// group has its own price for a card of the same plan.
	Missing []string `json:"missing,omitempty"`
}

// What a price comes from.
const (
	KindGroup = "group"
	KindLevel = "level"
	KindTeam  = "team"
)

// Quote is what one user pays for one product, and why.
type Quote struct {
	List int64 `json:"list"` // the normal price
	Base int64 `json:"base"` // the price of this user without a level
	Own  int64 `json:"own"`  // the price of this user
	Pay  int64 `json:"pay"`  // what is charged
	// Where Pay comes from: "", KindGroup, KindLevel or KindTeam.
	Kind       string `json:"kind,omitempty"`
	KindID     string `json:"kindId,omitempty"`
	KindName   string `json:"kindName,omitempty"`
	CouponID   string `json:"couponId,omitempty"`
	CouponName string `json:"couponName,omitempty"`
	CouponOff  int64  `json:"couponOff,omitempty"`
}

// offer is what a purchase claims besides the user's own price.
type offer struct {
	gift   bool
	coupon *couponOffer
	team   *teamOffer
}

// couponOffer is a coupon that this user may use for this product, see couponOfferTx.
type couponOffer struct {
	id, name string
	amount   int64
}

// teamOffer is the price of a team, with the floor from when it was started: everybody
// in it pays the same, whatever the administrator changes meanwhile.
type teamOffer struct {
	id, name     string
	price, floor int64
}

// pricing is what the prices of one user depend on.
type pricing struct {
	group, groupName string
	groupPrices      map[string]int64

	// No offer goes below these: prices of levels and coupons.
	floors map[string]int64

	// Levels and their prices only count while levels are open to this user.
	// Until then everybody pays exactly what they paid before.
	open        bool
	levels      []Level
	levelPrices map[string]memberPrices
	spent       int64
	rank, told  int
}

// pricingTx reads it, once per request and in the transaction of the caller.
func (s *Store) pricingTx(q reader, tenant string) (v pricing, err error) {
	rows, err := q.Query(`SELECT g.id,g.name,gp.product_id,gp.price FROM tenants t JOIN price_groups g ON g.id=t.price_group JOIN group_prices gp ON gp.group_id=g.id WHERE t.id=?`, tenant)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	v.groupPrices = map[string]int64{}
	for rows.Next() {
		var product string
		var price int64
		if err = rows.Scan(&v.group, &v.groupName, &product, &price); err != nil {
			return v, err
		}
		v.groupPrices[product] = price
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return v, err
	}
	if v.floors, err = floorsOf(q); err != nil {
		return v, err
	}
	if v.open, err = featureOpen(q, levelsKey, tenant); err != nil || !v.open {
		return v, err
	}
	if v.levels, _, err = levelsOf(q); err != nil {
		return v, err
	}
	if v.levelPrices, err = levelPricesOf(q); err != nil {
		return v, err
	}
	if v.spent, err = spentTx(q, tenant); err != nil {
		return v, err
	}
	var atLeast int
	err = q.QueryRow(`SELECT at_least,told FROM member_users WHERE tenant_id=?`, tenant).Scan(&atLeast, &v.told)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	v.rank = rankOf(v.levels, v.spent, atLeast)
	return v, nil
}

// quote is the only place that decides what a user pays. p has the normal
// price. Of prices that are the same the first counts: the normal one, that of
// the group, that of the level.
func (v pricing) quote(p Product, o offer) (Quote, error) {
	if o.coupon != nil && o.gift || o.team != nil && (o.coupon != nil || o.gift || p.Effect != EffectExclusive) {
		return Quote{}, conflict("offer_conflict", "这几种优惠不能一起使用")
	}
	q := Quote{List: p.Price, Own: p.Price}
	// While levels are closed the price of the group counts even if it is higher.
	if price, set := v.groupPrices[p.ID]; set && (!v.open || price < q.Own) {
		q.Own, q.Kind, q.KindID, q.KindName = price, KindGroup, v.group, v.groupName
	}
	q.Base = q.Own
	if v.open && v.rank > 0 {
		if price := v.levelPrices[p.ID].upTo(v.rank); price > 0 {
			if price = max(price, v.floors[p.ID]); price < q.Own {
				q.Own, q.Kind, q.KindID, q.KindName = price, KindLevel, fmt.Sprint(v.rank), v.levels[v.rank-1].Name
			}
		}
	}
	q.Pay = q.Own
	if t := o.team; t != nil { // the caller compares it with Own
		q.Pay, q.Kind, q.KindID, q.KindName = max(t.price, t.floor), KindTeam, t.id, t.name
	}
	if c := o.coupon; c != nil {
		// The price of a group may be below the floor already. Then it stays there.
		low := min(max(v.floors[p.ID], 1), q.Own)
		if q.Pay = max(q.Own-c.amount, low); q.Pay == q.Own {
			return Quote{}, errCouponNoUse
		}
		q.CouponID, q.CouponName, q.CouponOff = c.id, c.name, q.Own-q.Pay
	}
	return q, nil
}

// priceTx is what this user pays for a product at its normal price, with a coupon
// if there is one. agreed says that a payment was opened with that coupon.
func (s *Store) priceTx(q reader, tenant string, p Product, coupon string, agreed bool) (Quote, error) {
	v, err := s.pricingTx(q, tenant)
	if err != nil {
		return Quote{}, err
	}
	quote, err := v.quote(p, offer{})
	if err != nil || coupon == "" {
		return quote, err
	}
	c, err := s.couponOfferTx(q, tenant, coupon, p.ID, quote.Own, agreed)
	if err != nil {
		return Quote{}, err
	}
	return v.quote(p, offer{coupon: c})
}

// bare reports whether the price of a level has to stand alone: this user's group
// pays more than the normal price, so what it is compared with would give that away.
func (v pricing) bare(p Product) bool {
	price, set := v.groupPrices[p.ID]
	return set && price > p.Price
}

// ownName is what the price of this user is called where a coupon is taken off it.
// Whoever has a price of a group never learns that something is the normal price.
func (v pricing) ownName(product string, q Quote) string {
	_, grouped := v.groupPrices[product]
	switch {
	case q.Kind == KindLevel:
		return q.KindName + "价"
	case q.Kind == KindGroup:
		return "老用户价"
	case grouped:
		return "原价"
	}
	return "普通价"
}

// group is what an order says about it, for older servers too.
func (q Quote) group() (id, name string) {
	if q.Kind == KindGroup {
		return q.KindID, q.KindName
	}
	return "", ""
}

// saveQuoteTx keeps what was agreed, with the order or payment it belongs to.
func saveQuoteTx(tx *sql.Tx, ref string, q Quote) error {
	_, err := tx.Exec(`INSERT INTO price_quotes(ref,list,base,own,pay,kind,kind_id,kind_name,coupon_id,coupon_name,coupon_off) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		ref, q.List, q.Base, q.Own, q.Pay, q.Kind, q.KindID, q.KindName, q.CouponID, q.CouponName, q.CouponOff)
	return err
}

// quoteOf returns nil for what an older server has sold.
func quoteOf(r queryRower, ref string) (*Quote, error) {
	var q Quote
	err := r.QueryRow(`SELECT list,base,own,pay,kind,kind_id,kind_name,coupon_id,coupon_name,coupon_off FROM price_quotes WHERE ref=?`, ref).
		Scan(&q.List, &q.Base, &q.Own, &q.Pay, &q.Kind, &q.KindID, &q.KindName, &q.CouponID, &q.CouponName, &q.CouponOff)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &q, err
}

// OrderQuote is what the price of an order was made of, or nil.
func (s *Store) OrderQuote(id string) (*Quote, error) { return quoteOf(s.db, id) }

func (s *Store) PriceGroups() ([]PriceGroup, error) {
	products, err := s.Products(true)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT g.id,g.name,g.version,(SELECT count(*) FROM tenants t WHERE t.price_group=g.id),COALESCE(gp.product_id,''),COALESCE(gp.price,0)
 FROM price_groups g LEFT JOIN group_prices gp ON gp.group_id=g.id
 AND NOT EXISTS(SELECT 1 FROM shop_products p WHERE p.id=gp.product_id AND p.deleted_at>0) ORDER BY g.created_at,g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PriceGroup{}
	for rows.Next() {
		g := PriceGroup{Prices: map[string]int64{}}
		var product string
		var price int64
		if err = rows.Scan(&g.ID, &g.Name, &g.Version, &g.Members, &product, &price); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != g.ID {
			out = append(out, g)
		}
		if product != "" {
			out[len(out)-1].Prices[product] = price
		}
	}
	for i := range out {
		out[i].Missing = missingRenewals(products, out[i].Prices)
	}
	return out, rows.Err()
}

func missingRenewals(products []Product, prices map[string]int64) []string {
	var out []string
	for _, r := range products {
		if _, set := prices[r.ID]; r.Effect != EffectRenew || set {
			continue
		}
		if slices.ContainsFunc(products, func(p Product) bool {
			_, set := prices[p.ID]
			return set && p.Effect == EffectExclusive && p.Plan == r.Plan
		}) {
			out = append(out, r.Name)
		}
	}
	return out
}

func validGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 60 {
		return "", fmt.Errorf("%w: 价格组名称须为 1-60 个字符", ErrInvalid)
	}
	return name, nil
}

// SavePriceGroup creates a group, or replaces the version the caller has read.
func (s *Store) SavePriceGroup(g PriceGroup, actor string) (string, error) {
	name, err := validGroupName(g.Name)
	if err != nil {
		return "", err
	}
	for _, price := range g.Prices {
		if price < 1 || price > 10_000_000 {
			return "", fmt.Errorf("%w: 请检查组价", ErrInvalid)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now, action := s.Now().Unix(), "price_group.update"
	if g.ID == "" {
		g.ID, action = NewID("pgr"), "price_group.add"
		_, err = tx.Exec(`INSERT INTO price_groups(id,name,created_at) VALUES(?,?,?)`, g.ID, name, now)
	} else {
		var res sql.Result
		if res, err = tx.Exec(`UPDATE price_groups SET name=?,version=version+1 WHERE id=? AND version=?`, name, g.ID, g.Version); err == nil {
			if n, _ := res.RowsAffected(); n != 1 {
				return "", conflict("group_changed", "价格组已被修改，请刷新后重试")
			}
		}
	}
	if err != nil {
		return "", groupWriteErr(err)
	}
	if _, err = tx.Exec(`DELETE FROM group_prices WHERE group_id=?`, g.ID); err != nil {
		return "", err
	}
	detail := name
	for _, product := range sortedKeys(g.Prices) {
		res, err := tx.Exec(`INSERT INTO group_prices(group_id,product_id,price) SELECT ?,id,? FROM shop_products WHERE id=? AND deleted_at=0`, g.ID, g.Prices[product], product)
		if err != nil {
			return "", groupWriteErr(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errNoSuchPrice
		}
		detail += fmt.Sprintf(" · %s=%s", product, Yuan(g.Prices[product]))
	}
	if err = s.recordAuditTx(tx, "", actor, action, "price_group", g.ID, detail, now); err != nil {
		return "", err
	}
	return g.ID, tx.Commit()
}

func sortedKeys(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

var errNoSuchPrice = fmt.Errorf("%w: 商品或价格组不存在，请刷新后重试", ErrInvalid)

func groupWriteErr(err error) error {
	if isForeignKeyErr(err) {
		return errNoSuchPrice
	}
	if strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("%w: 价格组名称已存在", ErrConflict)
	}
	return err
}

// DeletePriceGroup returns its members to the normal prices.
func (s *Store) DeletePriceGroup(id, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var used bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM invite_codes WHERE price_group=? AND status='active' AND (expires_at=0 OR expires_at>?))`, id, now).Scan(&used); err != nil {
		return err
	}
	if used {
		return conflict("group_in_use", "还有生效中的邀请码绑定了此价格组，请先停用邀请码")
	}
	var name string
	err = tx.QueryRow(`DELETE FROM price_groups WHERE id=? RETURNING name`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 价格组不存在", ErrNotFound)
	}
	if err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE tenants SET price_group='' WHERE price_group=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if err = s.recordAuditTx(tx, "", actor, "price_group.delete", "price_group", id, fmt.Sprintf("%s · %d 人不再有组价", name, n), now); err != nil {
		return err
	}
	return tx.Commit()
}

// GroupMembers selects users by ID, or by registration time. A selection by
// time never moves anybody out of another group.
type GroupMembers struct {
	IDs            []string `json:"ids"`
	RegisteredFrom int64    `json:"registeredFrom"`
	RegisteredTo   int64    `json:"registeredTo"`
}

func (m GroupMembers) validate() error {
	byTime := m.RegisteredFrom != 0 || m.RegisteredTo != 0
	if byTime == (len(m.IDs) > 0) || len(m.IDs) > 5000 || m.RegisteredFrom < 0 || m.RegisteredTo < 0 || m.RegisteredTo != 0 && m.RegisteredTo <= m.RegisteredFrom {
		return fmt.Errorf("%w: 请勾选用户，或填写有效的注册时间范围", ErrInvalid)
	}
	return nil
}

// AddGroupMembers returns how many users changed their group.
func (s *Store) AddGroupMembers(group string, m GroupMembers, actor string) (int64, error) {
	if err := m.validate(); err != nil {
		return 0, err
	}
	return s.changeMembers(group, actor, func(tx *sql.Tx) (int64, error) {
		if len(m.IDs) == 0 {
			res, err := tx.Exec(`UPDATE tenants SET price_group=?1 WHERE is_admin=0 AND id`+customerTenant+` AND price_group='' AND created_at>=?2 AND (?3=0 OR created_at<?3)`, group, m.RegisteredFrom, m.RegisteredTo)
			if err != nil {
				return 0, err
			}
			return res.RowsAffected()
		}
		return eachMember(tx, m.IDs, `UPDATE tenants SET price_group=?1 WHERE id=?2 AND is_admin=0 AND id`+customerTenant+` AND price_group<>?1`, group)
	})
}

func (s *Store) RemoveGroupMembers(group string, ids []string, actor string) (int64, error) {
	return s.changeMembers(group, actor, func(tx *sql.Tx) (int64, error) {
		n, err := eachMember(tx, ids, `UPDATE tenants SET price_group='' WHERE id=?2 AND price_group=?1`, group)
		return -n, err
	})
}

func eachMember(tx *sql.Tx, ids []string, query, group string) (int64, error) {
	var total int64
	for _, id := range ids {
		res, err := tx.Exec(query, group, id)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

func (s *Store) changeMembers(group, actor string, change func(*sql.Tx) (int64, error)) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var name string
	err = tx.QueryRow(`SELECT name FROM price_groups WHERE id=?`, group).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: 价格组不存在", ErrNotFound)
	}
	if err != nil {
		return 0, err
	}
	n, err := change(tx)
	if err != nil {
		return 0, err
	}
	if err = s.recordAuditTx(tx, "", actor, "price_group.members", "price_group", group, fmt.Sprintf("%s · %+d 人", name, n), s.Now().Unix()); err != nil {
		return 0, err
	}
	return max(n, -n), tx.Commit()
}

// keepOldPriceTx lets everybody who is registered now go on paying old for a
// product whose price rises. Users without a group join a new one. Groups
// with members that had no own price for the product take the old one over,
// so that being in another group is never a disadvantage.
func (s *Store) keepOldPriceTx(tx *sql.Tx, p Product, old int64, actor string, now int64) error {
	if _, err := tx.Exec(`INSERT INTO group_prices(group_id,product_id,price) SELECT g.id,?,? FROM price_groups g
 WHERE EXISTS(SELECT 1 FROM tenants t WHERE t.price_group=g.id) ON CONFLICT DO NOTHING`, p.ID, old); err != nil {
		return err
	}
	var loose bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE price_group='' AND is_admin=0 AND id` + customerTenant + `)`).Scan(&loose); err != nil {
		return err
	}
	detail := fmt.Sprintf("%s 保留原价 %s 元", p.Name, Yuan(old))
	id := ""
	if loose {
		id = NewID("pgr")
		name := string([]rune(p.Name)[:min(len([]rune(p.Name)), 30)]) + " 原价 " + s.Now().Format("2006-01-02") + " " + id[len(id)-4:]
		if _, err := tx.Exec(`INSERT INTO price_groups(id,name,created_at) VALUES(?,?,?)`, id, name, now); err != nil {
			return groupWriteErr(err)
		}
		if _, err := tx.Exec(`INSERT INTO group_prices(group_id,product_id,price) VALUES(?,?,?)`, id, p.ID, old); err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE tenants SET price_group=? WHERE price_group='' AND is_admin=0 AND id`+customerTenant, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		detail += fmt.Sprintf(" · 新建价格组「%s」· %d 人", name, n)
	}
	return s.recordAuditTx(tx, "", actor, "price_group.keep_old", "product", p.ID, detail, now)
}

// ShopUser is one row of the administrator's member picker.
type ShopUser struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Group      string `json:"group"`
	CreatedAt  string `json:"createdAt"`
	InvitedBy  string `json:"invitedBy,omitempty"`
	InviteCode string `json:"inviteCode,omitempty"`
	Cash       int64  `json:"cash"`
	Bonus      int64  `json:"bonus"`
}

func (s *Store) GroupsOfUsers() ([]ShopUser, error) {
	rows, err := s.db.Query(`SELECT t.id,t.name,t.price_group,t.created_at,COALESCE(i.name,''),t.invite_code,COALESCE(w.cash,0),COALESCE(w.bonus,0)
 FROM tenants t LEFT JOIN tenants i ON i.id=t.invited_by LEFT JOIN wallets w ON w.tenant_id=t.id WHERE t.is_admin=0 AND t.id` + customerTenant + ` ORDER BY t.created_at DESC,t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShopUser{}
	for rows.Next() {
		var u ShopUser
		var at int64
		if err = rows.Scan(&u.ID, &u.Name, &u.Group, &at, &u.InvitedBy, &u.InviteCode, &u.Cash, &u.Bonus); err != nil {
			return nil, err
		}
		u.CreatedAt = FormatTime(at)
		out = append(out, u)
	}
	return out, rows.Err()
}
