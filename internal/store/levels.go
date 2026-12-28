package store

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
)

//go:embed levels.sql
var levelsSchema string

const topRank = 3

// The values of the setting of a feature that is opened step by step.
const (
	FeatureOff      = 0
	FeatureInsiders = 1
	FeatureOn       = 2

	levelsKey = "levels" // in shop_settings
)

// featureOpen reports whether a feature is there for this user.
func featureOpen(q queryRower, key, tenant string) (open bool, err error) {
	err = q.QueryRow(`SELECT COALESCE((SELECT value FROM shop_settings WHERE key=?1),0)=2
 OR COALESCE((SELECT value FROM shop_settings WHERE key=?1),0)=1 AND EXISTS(SELECT 1 FROM tenants WHERE id=?2 AND insider=1)`, key, tenant).Scan(&open)
	return open, err
}

// Level is reached for good by what somebody has paid. Only a refund takes it away.
type Level struct {
	Rank  int    `json:"rank"`
	Name  string `json:"name"`
	Spent int64  `json:"spent"`
}

// memberPrices are the prices of one product by rank, 0 where none is set.
type memberPrices [topRank]int64

// upTo is the best price for somebody of this rank, or 0.
func (p memberPrices) upTo(rank int) (best int64) {
	for _, price := range p[:rank] {
		if price > 0 && (best == 0 || price < best) {
			best = price
		}
	}
	return best
}

// spentSQL sums up what orders have taken from the money a user paid in, less
// what came back, as rebates and invitations count it. An order counts once it
// is delivered. Until then it can be cancelled for its full price. An order from a
// gift code counts for whoever has bought the code.
const spentSQL = `SELECT tenant_id,sum(paid) AS spent FROM (SELECT tenant_id,cash-refunded_cash AS paid FROM shop_orders WHERE status NOT IN ('queued','cancelled')
 UNION ALL SELECT g.buyer_id,g.cash-g.refunded_cash FROM gift_codes g JOIN shop_orders o ON o.id=g.order_id WHERE g.buyer_id IS NOT NULL AND o.status NOT IN ('queued','cancelled')) WHERE true`

func spentTx(q queryRower, tenant string) (spent int64, err error) {
	err = q.QueryRow(`SELECT COALESCE((SELECT spent FROM (`+spentSQL+` AND tenant_id=?)),0)`, tenant).Scan(&spent)
	return spent, err
}

func levelsOf(q reader) (levels []Level, version int64, err error) {
	rows, err := q.Query(`SELECT rank,name,spent,version FROM member_levels ORDER BY rank`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var l Level
		if err = rows.Scan(&l.Rank, &l.Name, &l.Spent, &version); err != nil {
			return nil, 0, err
		}
		levels = append(levels, l)
	}
	if err = rows.Err(); err == nil && len(levels) != topRank {
		err = errors.New("会员等级数据不完整")
	}
	return levels, version, err
}

// rankOf is the level for what was paid, or the one the administrator gave.
func rankOf(levels []Level, spent int64, atLeast int) int {
	rank := atLeast
	for _, l := range levels {
		if spent >= l.Spent {
			rank = max(rank, l.Rank)
		}
	}
	return rank
}

func levelPricesOf(q reader) (map[string]memberPrices, error) {
	rows, err := q.Query(`SELECT product_id,rank,price FROM level_prices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]memberPrices{}
	for rows.Next() {
		var id string
		var rank int
		var price int64
		if err = rows.Scan(&id, &rank, &price); err != nil {
			return nil, err
		}
		p := out[id]
		p[rank-1] = price
		out[id] = p
	}
	return out, rows.Err()
}

func floorsOf(q reader) (map[string]int64, error) {
	rows, err := q.Query(`SELECT product_id,price FROM product_floors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var price int64
		if err = rows.Scan(&id, &price); err != nil {
			return nil, err
		}
		out[id] = price
	}
	return out, rows.Err()
}

// ---------- for the user ----------

// LevelView is what a user sees of the levels. It is only there while they are
// open to this user, and either reached or worth reaching.
type LevelView struct {
	Rank int        `json:"rank"`
	Name string     `json:"name,omitempty"`
	Next *LevelNext `json:"next,omitempty"`
	// Up is there until the user has seen that a level was reached.
	Up       *LevelUp       `json:"up,omitempty"`
	Levels   []Level        `json:"levels"`
	Products []LevelProduct `json:"products"`
}

// LevelNext is the next level at which something gets cheaper for this user.
type LevelNext struct {
	Name string `json:"name"`
	Need int64  `json:"need"`
}

// LevelUp names one product that costs less than at the level seen before.
type LevelUp struct {
	ProductID string `json:"productId"`
	Now       int64  `json:"now"`
	Was       int64  `json:"was"`
}

// LevelProduct has what this user would pay at each level.
type LevelProduct struct {
	ID     string  `json:"id"`
	Prices []int64 `json:"prices"`
}

// levelView gets the listed products at their normal prices.
func levelView(q reader, tenant string, v pricing, products []Product) (*LevelView, error) {
	if !v.open {
		return nil, nil
	}
	prices := map[string][topRank + 1]int64{}
	for _, p := range products {
		var at [topRank + 1]int64
		for rank := range at {
			w := v
			w.rank = rank
			o, err := w.quote(p, offer{})
			if err != nil {
				return nil, err
			}
			at[rank] = o.Pay
		}
		prices[p.ID] = at
	}
	cheaper := func(rank, than int) bool {
		return slices.ContainsFunc(products, func(p Product) bool { return prices[p.ID][rank] < prices[p.ID][than] })
	}
	out := &LevelView{Rank: v.rank, Levels: v.levels, Products: []LevelProduct{}}
	if v.rank > 0 {
		out.Name = v.levels[v.rank-1].Name
	}
	for rank := v.rank + 1; rank <= topRank; rank++ {
		if cheaper(rank, v.rank) {
			out.Next = &LevelNext{v.levels[rank-1].Name, v.levels[rank-1].Spent - v.spent}
			break
		}
	}
	if out.Rank == 0 && out.Next == nil {
		return nil, nil
	}
	for _, p := range products {
		if at := prices[p.ID]; at[topRank] < at[0] && !v.bare(p) {
			out.Products = append(out.Products, LevelProduct{p.ID, at[1:]})
		}
	}
	if v.told >= v.rank || !cheaper(v.rank, v.told) {
		return out, nil
	}
	// Best the renewal of something the user has, then what is sold anew.
	held := map[string]bool{}
	for _, plan := range []string{"plus", "pro"} {
		var yes bool
		if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE tenant_id=? AND plan=? AND status='active')`, tenant, plan).Scan(&yes); err != nil {
			return nil, err
		}
		held[plan] = yes
	}
	order := func(p Product) int {
		switch {
		case p.Effect == EffectRenew && held[p.Plan]:
			return 0
		case p.Effect == EffectExclusive:
			return 1
		}
		return 2
	}
	best := -1
	for i, p := range products {
		if at := prices[p.ID]; at[v.rank] < at[v.told] && !v.bare(p) && (best < 0 || order(p) < order(products[best])) {
			best = i
		}
	}
	if best < 0 {
		return out, nil
	}
	at := prices[products[best].ID]
	out.Up = &LevelUp{products[best].ID, at[v.rank], at[v.told]}
	return out, nil
}

// SeenLevel remembers that the user knows about a level they have reached.
func (s *Store) SeenLevel(tenant string, rank int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	v, err := s.pricingTx(tx, tenant)
	if err != nil {
		return err
	}
	if rank = min(rank, v.rank); !v.open || rank <= v.told {
		return nil
	}
	if _, err = tx.Exec(`INSERT INTO member_users(tenant_id,told) VALUES(?,?) ON CONFLICT(tenant_id) DO UPDATE SET told=excluded.told`, tenant, rank); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- for the administrator ----------

// LevelAdmin is everything about the levels.
type LevelAdmin struct {
	Open     int64          `json:"open"`
	Version  int64          `json:"version"`
	Levels   []Level        `json:"levels"`
	Products []LevelPricing `json:"products"`
	Users    []LevelUser    `json:"users"`
	// Cheaper counts who pays less for something once levels are open to
	// insiders or to everybody, compared with levels being closed.
	Cheaper LevelReach `json:"cheaper"`
}

type LevelReach struct {
	Insiders int `json:"insiders"`
	All      int `json:"all"`
}

// LevelPricing are the prices of one product. Price is the normal one.
type LevelPricing struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Version int64        `json:"version"`
	Price   int64        `json:"price"`
	Prices  memberPrices `json:"prices"`
	Floor   int64        `json:"floor"`
}

type LevelUser struct {
	ID      string `json:"id"`
	Spent   int64  `json:"spent"`
	AtLeast int    `json:"atLeast"`
	Rank    int    `json:"rank"`
}

func (s *Store) Levels() (v LevelAdmin, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	if v.Levels, v.Version, err = levelsOf(tx); err != nil {
		return v, err
	}
	if err = tx.QueryRow(`SELECT COALESCE((SELECT value FROM shop_settings WHERE key=?),0)`, levelsKey).Scan(&v.Open); err != nil {
		return v, err
	}
	products, err := s.products(tx, true, "")
	if err != nil {
		return v, err
	}
	prices, err := levelPricesOf(tx)
	if err != nil {
		return v, err
	}
	floors, err := floorsOf(tx)
	if err != nil {
		return v, err
	}
	v.Products = []LevelPricing{}
	for _, p := range products {
		v.Products = append(v.Products, LevelPricing{p.ID, p.Name, p.Version, p.Price, prices[p.ID], floors[p.ID]})
	}
	if v.Users, err = levelUsers(tx, v.Levels); err != nil {
		return v, err
	}
	v.Cheaper, err = levelReach(tx, v.Levels, v.Users, products, prices, floors)
	return v, err
}

// levelReach asks quote for everybody who can buy, with levels open and closed.
func levelReach(q reader, levels []Level, users []LevelUser, products []Product, prices map[string]memberPrices, floors map[string]int64) (out LevelReach, err error) {
	groups := map[string]map[string]int64{}
	if err = eachRow(q, `SELECT group_id,product_id,price FROM group_prices`, func(rows *sql.Rows) error {
		var group, product string
		var price int64
		if err := rows.Scan(&group, &product, &price); err != nil {
			return err
		}
		if groups[group] == nil {
			groups[group] = map[string]int64{}
		}
		groups[group][product] = price
		return nil
	}); err != nil {
		return out, err
	}
	ranks := map[string]int{}
	for _, u := range users {
		ranks[u.ID] = u.Rank
	}
	err = eachRow(q, `SELECT id,price_group,insider FROM tenants WHERE is_admin=0 AND status='active'`, func(rows *sql.Rows) error {
		var id, group string
		var insider bool
		if err := rows.Scan(&id, &group, &insider); err != nil {
			return err
		}
		closed := pricing{groupPrices: groups[group]}
		open := pricing{open: true, groupPrices: groups[group], levels: levels, levelPrices: prices, floors: floors, rank: ranks[id]}
		for _, p := range products {
			if !p.Listed {
				continue
			}
			before, err := closed.quote(p, offer{})
			if err != nil {
				return err
			}
			after, err := open.quote(p, offer{})
			if err != nil {
				return err
			}
			if after.Pay < before.Pay {
				out.All++
				if insider {
					out.Insiders++
				}
				break
			}
		}
		return nil
	})
	return out, err
}

func eachRow(q reader, query string, scan func(*sql.Rows) error, args ...any) error {
	rows, err := q.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err = scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func levelUsers(q reader, levels []Level) ([]LevelUser, error) {
	rows, err := q.Query(`SELECT t.id,COALESCE(s.spent,0),COALESCE(m.at_least,0) FROM tenants t LEFT JOIN (` + spentSQL + ` GROUP BY tenant_id) s ON s.tenant_id=t.id
 LEFT JOIN member_users m ON m.tenant_id=t.id WHERE t.is_admin=0 AND t.id` + customerTenant + ` ORDER BY t.created_at,t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LevelUser{}
	for rows.Next() {
		var u LevelUser
		if err = rows.Scan(&u.ID, &u.Spent, &u.AtLeast); err != nil {
			return nil, err
		}
		u.Rank = rankOf(levels, u.Spent, u.AtLeast)
		out = append(out, u)
	}
	return out, rows.Err()
}

// OpenLevels says for whom the levels are there, see FeatureOff. version is the
// one the caller has read: an old page must not undo what somebody else decided.
func (s *Store) OpenLevels(open, version int64, actor string) error {
	if open < FeatureOff || open > FeatureOn {
		return fmt.Errorf("%w: 请选择对谁开放", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = newLevelsTx(tx, version); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO shop_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, levelsKey, open); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "levels.open", "shop", "", []string{"不开放", "只给内测用户", "所有人"}[open], s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// newLevelsTx counts the version up if it is still the one the caller has read.
func newLevelsTx(tx *sql.Tx, version int64) error {
	res, err := tx.Exec(`UPDATE member_levels SET version=version+1 WHERE version=?`, version)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != topRank {
		return conflict("levels_changed", "会员设置已被修改，请刷新后重试")
	}
	return nil
}

// SaveLevels changes names and what has to be paid. With keep, nobody loses a
// level because one has moved further away.
func (s *Store) SaveLevels(levels []Level, version int64, keep bool, actor string) error {
	levels = slices.Clone(levels)
	if len(levels) != topRank {
		return fmt.Errorf("%w: 请填写三个等级", ErrInvalid)
	}
	detail := ""
	for i := range levels {
		l := &levels[i]
		l.Name = strings.TrimSpace(l.Name)
		switch {
		case l.Rank != i+1:
			return fmt.Errorf("%w: 请填写三个等级", ErrInvalid)
		case l.Name == "" || len([]rune(l.Name)) > 8:
			return fmt.Errorf("%w: 等级名称须为 1-8 个字符", ErrInvalid)
		case l.Spent < 1 || l.Spent > 100_000_000:
			return fmt.Errorf("%w: 请检查累计消费", ErrInvalid)
		case i > 0 && l.Spent <= levels[i-1].Spent:
			return fmt.Errorf("%w: %s的累计消费须高于%s", ErrInvalid, l.Name, levels[i-1].Name)
		case slices.ContainsFunc(levels[:i], func(o Level) bool { return o.Name == l.Name }):
			return fmt.Errorf("%w: 等级名称不能重复", ErrInvalid)
		}
		detail += fmt.Sprintf(" · %s %s 元", l.Name, Yuan(l.Spent))
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, _, err := levelsOf(tx)
	if err != nil {
		return err
	}
	if err = newLevelsTx(tx, version); err != nil {
		return err
	}
	for _, l := range levels {
		if _, err = tx.Exec(`UPDATE member_levels SET name=?,spent=? WHERE rank=?`, l.Name, l.Spent, l.Rank); err != nil {
			return err
		}
	}
	if keep {
		users, err := levelUsers(tx, before)
		if err != nil {
			return err
		}
		kept := 0
		for _, u := range users {
			if rankOf(levels, u.Spent, u.AtLeast) >= u.Rank {
				continue
			}
			if err = giveLevelTx(tx, u.ID, u.Rank); err != nil {
				return err
			}
			kept++
		}
		if kept > 0 {
			detail += fmt.Sprintf(" · %d 人保留原来的等级", kept)
		}
	}
	if err = s.recordAuditTx(tx, "", actor, "levels.update", "shop", "", strings.TrimPrefix(detail, " · "), s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func giveLevelTx(tx *sql.Tx, tenant string, rank int) error {
	_, err := tx.Exec(`INSERT INTO member_users(tenant_id,at_least) VALUES(?,?) ON CONFLICT(tenant_id) DO UPDATE SET at_least=excluded.at_least`, tenant, rank)
	return err
}

// SaveLevelPrices sets what the levels pay for one product, 0 for nothing of
// its own, and how low any offer may go. in has the versions the caller has read.
func (s *Store) SaveLevelPrices(in LevelPricing, version int64, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.version=? AND p.deleted_at=0`, in.ID, in.Version))
	if errors.Is(err, ErrNotFound) {
		return staleProductTx(tx, in.ID)
	}
	if err != nil {
		return err
	}
	levels, _, err := levelsOf(tx)
	if err != nil {
		return err
	}
	if in.Floor < 0 || in.Floor > p.Price {
		return fmt.Errorf("%w: 最低成交价不能高于普通价 ¥%s", ErrInvalid, Yuan(p.Price))
	}
	last, lastPrice, detail := "普通", p.Price, p.Name
	for i, price := range in.Prices {
		name := levels[i].Name
		switch {
		case price == 0:
			continue
		case price < 0:
			return fmt.Errorf("%w: 请检查会员价", ErrInvalid)
		case price > lastPrice:
			return fmt.Errorf("%w: %s价不能高于%s价 ¥%s", ErrInvalid, name, last, Yuan(lastPrice))
		case price < in.Floor:
			return fmt.Errorf("%w: %s价低于最低成交价 ¥%s", ErrInvalid, name, Yuan(in.Floor))
		}
		last, lastPrice = name, price
		detail += fmt.Sprintf(" · %s %s 元", name, Yuan(price))
	}
	if err = newLevelsTx(tx, version); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM level_prices WHERE product_id=?`, p.ID); err != nil {
		return err
	}
	for i, price := range in.Prices {
		if price > 0 {
			if _, err = tx.Exec(`INSERT INTO level_prices(rank,product_id,price) VALUES(?,?,?)`, i+1, p.ID, price); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec(`DELETE FROM product_floors WHERE product_id=?`, p.ID); err != nil {
		return err
	}
	if in.Floor > 0 {
		detail += fmt.Sprintf(" · 最低 %s 元", Yuan(in.Floor))
		if _, err = tx.Exec(`INSERT INTO product_floors(product_id,price) VALUES(?,?)`, p.ID, in.Floor); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, "", actor, "levels.prices", "product", p.ID, detail, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// SetUserLevel gives a user a level at least, 0 for what was paid alone.
func (s *Store) SetUserLevel(tenant string, atLeast int, version int64, actor string) error {
	if atLeast < 0 || atLeast > topRank {
		return fmt.Errorf("%w: 请选择等级", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	levels, _, err := levelsOf(tx)
	if err != nil {
		return err
	}
	var known bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=? AND is_admin=0)`, tenant).Scan(&known); err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("%w: 用户不存在", ErrNotFound)
	}
	if err = newLevelsTx(tx, version); err != nil {
		return err
	}
	if err = giveLevelTx(tx, tenant, atLeast); err != nil {
		return err
	}
	name := "按累计消费"
	if atLeast > 0 {
		name = "至少" + levels[atLeast-1].Name
	}
	if err = s.recordAuditTx(tx, tenant, actor, "levels.user", "tenant", tenant, name, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}
