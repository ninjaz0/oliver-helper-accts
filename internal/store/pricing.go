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

// priceFor is the only place that decides what a user pays.
func priceFor(q queryRower, tenant, product string, base int64) (price int64, groupID, groupName string, err error) {
	err = q.QueryRow(`SELECT gp.price,g.id,g.name FROM tenants t JOIN price_groups g ON g.id=t.price_group JOIN group_prices gp ON gp.group_id=g.id
 WHERE t.id=? AND gp.product_id=?`, tenant, product).Scan(&price, &groupID, &groupName)
	if errors.Is(err, sql.ErrNoRows) {
		return base, "", "", nil
	}
	return price, groupID, groupName, err
}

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
	if err = s.recordAuditTx(tx, "", actor, "price_group.delete", "price_group", id, fmt.Sprintf("%s · %d 人恢复普通价", name, n), now); err != nil {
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
			res, err := tx.Exec(`UPDATE tenants SET price_group=?1 WHERE is_admin=0 AND price_group='' AND created_at>=?2 AND (?3=0 OR created_at<?3)`, group, m.RegisteredFrom, m.RegisteredTo)
			if err != nil {
				return 0, err
			}
			return res.RowsAffected()
		}
		return eachMember(tx, m.IDs, `UPDATE tenants SET price_group=?1 WHERE id=?2 AND is_admin=0 AND price_group<>?1`, group)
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
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE price_group='' AND is_admin=0)`).Scan(&loose); err != nil {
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
		res, err := tx.Exec(`UPDATE tenants SET price_group=? WHERE price_group='' AND is_admin=0`, id)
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
 FROM tenants t LEFT JOIN tenants i ON i.id=t.invited_by LEFT JOIN wallets w ON w.tenant_id=t.id WHERE t.is_admin=0 ORDER BY t.created_at DESC,t.id`)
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
