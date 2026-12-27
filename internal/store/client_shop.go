package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// MayShop is a quick look before a request is worked on. Checkout decides.
func (s *Store) MayShop(b Buyer) error { return b.mayPay(s.db, false, s.Now().Unix()) }

// OffersShop reports whether a client should show the shop at all. Users of a pool
// cannot buy an account before that service has ended.
func (s *Store) OffersShop(b Buyer) (bool, error) {
	if s.MayShop(b) != nil {
		return false, nil
	}
	var pool bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=?1 AND (expires_at=0 OR expires_at>?2))
 OR EXISTS(SELECT 1 FROM grants g JOIN accounts a ON a.id=g.account_id WHERE a.exclusive_id IS NULL AND g.tenant_id=?1 AND g.status IN ('active','standby','returning'))`, b.Tenant, s.Now().Unix()).Scan(&pool)
	return !pool, err
}

// ConfirmPassword checks the password of a user and returns the key version it
// belongs to, for Buyer.
func (s *Store) ConfirmPassword(tenant, password string) (version int64, err error) {
	var stored string
	if err = s.db.QueryRow(`SELECT password_hash,key_version FROM tenants WHERE id=?`, tenant).Scan(&stored, &version); err != nil {
		return 0, err
	}
	ok, err := verifyLimited(password, stored)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, coded(ErrForbidden, "wrong_password", "登录密码不正确")
	}
	return version, nil
}

// RenewableCards maps the cards of a user to the orders that can be renewed.
func (s *Store) RenewableCards(tenant string) (map[string]string, error) {
	now := s.Now().Unix()
	rows, err := s.db.Query(`SELECT o.card_id,o.id FROM shop_orders o WHERE o.tenant_id=?1 AND o.status='active' AND o.card_id<>'' AND o.ends_at>?2
 AND NOT EXISTS(SELECT 1 FROM shop_orders r WHERE r.parent_id=o.id AND r.status='queued')
 AND EXISTS(SELECT 1 FROM shop_products p WHERE p.effect='exclusive_renew' AND p.plan=o.plan AND p.listed=1 AND p.deleted_at=0)`, tenant, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var card, order string
		if err = rows.Scan(&card, &order); err != nil {
			return nil, err
		}
		out[card] = order
	}
	return out, rows.Err()
}

// Shop is what somebody decides by, all from the same moment: what is missing
// for an order depends on the balance, the prices and the orders.
type Shop struct {
	Products  []Product
	Settings  ShopSettings
	Wallet    Wallet
	LastOrder string // see SeenShop
	// Level is nil while levels are not open to this user.
	Level *LevelView
	// Coupons is nil while they are not open to this user.
	Coupons []CouponView
	// Invite is nil while there is nothing to say about rewards for inviting.
	Invite *InviteNews
	// Gifts: this user may buy gift codes. GiftCodes: they have bought some.
	// Redeem: there is something to redeem.
	Gifts, GiftCodes, Redeem bool
	// Teams are those of this user that wait. HasTeams: they have been in one.
	Teams    []TeamView
	HasTeams bool
}

// ClientShop adds what the page of a client shows besides.
type ClientShop struct {
	Shop
	Orders   []Order // that run, wait or are being looked at
	Payments []Topup
}

func (s *Store) Shop(tenant string) (v Shop, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	if v, err = s.shopTx(tx, tenant); err != nil {
		return v, err
	}
	// Clients do not know about what follows.
	if v.Invite, err = inviteNews(tx, tenant, s.Now().Unix()); err != nil {
		return v, err
	}
	if v.Gifts, err = featureOpen(tx, giftsKey, tenant); err != nil {
		return v, err
	}
	for i := range v.Products {
		if p := &v.Products[i]; v.Gifts {
			if p.Gift, err = giftThere(tx, *p, s.Now().Unix()); err != nil {
				return v, err
			}
		}
	}
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM gift_codes WHERE buyer_id=?)`, tenant).Scan(&v.GiftCodes); err != nil {
		return v, err
	}
	v.Redeem, err = giftsToRedeem(tx, tenant)
	v.Redeem = v.Redeem || v.Coupons != nil
	if err != nil {
		return v, err
	}
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_seats WHERE tenant_id=?)`, tenant).Scan(&v.HasTeams); err != nil {
		return v, err
	}
	if v.HasTeams {
		if v.Teams, err = s.teamsTx(tx, tenant, `AND b.status='waiting' AND EXISTS(SELECT 1 FROM team_seats s WHERE s.team_id=b.id AND s.tenant_id=?1 AND s.status='waiting') ORDER BY b.ends_at`); err != nil {
			return v, err
		}
	}
	if open, err := featureOpen(tx, teamsKey, tenant); err != nil || !open {
		return v, err
	}
	return v, s.addTeamsTx(tx, tenant, v.Products)
}

func (s *Store) shopTx(tx *sql.Tx, tenant string) (v Shop, err error) {
	if v.Products, v.Level, v.Coupons, err = s.productsFor(tx, tenant); err != nil {
		return v, err
	}
	if v.Settings, err = shopSettings(tx); err != nil {
		return v, err
	}
	if v.Wallet, err = walletTx(tx, tenant); err != nil {
		return v, err
	}
	err = tx.QueryRow(`SELECT COALESCE((SELECT id FROM shop_orders WHERE tenant_id=? ORDER BY seq DESC LIMIT 1),'')`, tenant).Scan(&v.LastOrder)
	return v, err
}

func (s *Store) ClientShop(tenant string) (v ClientShop, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	if v.Shop, err = s.shopTx(tx, tenant); err != nil {
		return v, err
	}
	for i := range v.Products {
		p, last := &v.Products[i], int64(0)
		p.Coupons, p.OwnName = nil, "" // clients do not know about them yet
		if err = tx.QueryRow(`SELECT count(*),COALESCE(MAX(o.paid_at),0) FROM shop_orders o WHERE o.tenant_id=? AND o.product_id=? AND o.paid_at>? AND o.status NOT IN ('cancelled','refunded') AND NOT `+fromGiftSQL("o"),
			tenant, p.ID, s.Now().Unix()-30*86400).Scan(&p.Bought, &last); err != nil {
			return v, err
		}
		p.BoughtAt = FormatTime(last)
	}
	if v.Orders, err = s.clientOrders(tx, tenant); err != nil {
		return v, err
	}
	v.Payments, err = s.clientPayments(tx, tenant)
	return v, err
}

// clientPayments lists the payments that were made on a computer and are unpaid
// or were paid within a day. There are only so many of them: see the limit on
// top-ups in the server.
func (s *Store) clientPayments(q reader, tenant string) ([]Topup, error) {
	now := s.Now().Unix()
	rows, err := q.Query(`SELECT `+topupColumns+` FROM topups u
 WHERE u.tenant_id=?1 AND (u.status='pending' AND u.created_at>?2 OR u.paid_at>?3)
 AND u.no IN (SELECT topup_no FROM client_requests WHERE tenant_id=?1 AND device_id<>'')
 ORDER BY (u.status='pending') DESC,u.paid_at DESC,u.created_at DESC,u.no DESC`, tenant, now-topupTTL, now-86400)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Topup{}
	for rows.Next() {
		t, err := scanTopup(rows)
		if err != nil {
			return nil, err
		}
		t.TenantID, t.Problem = "", ""
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---------- signing up in the client ----------

// NewComputer is how a computer describes itself.
type NewComputer struct {
	Name, OS, Arch, Hostname string
	App                      AppInfo
}

// ComputerLogin is a computer that has just been signed in.
type ComputerLogin struct {
	Device     Device
	TenantName string
	Token      string
	KeyVersion int64
}

const (
	registered    = "register" // client_requests.what
	registerRetry = 10 * 60
)

// RegisterComputer creates a user and signs in the computer, both or neither.
func (s *Store) RegisterComputer(in RegisterInput, idem string, c NewComputer) (v ComputerLogin, err error) {
	if !hexID(idem) {
		return v, fmt.Errorf("%w: 请求编号无效", ErrInvalid)
	}
	set, err := s.ShopSettings()
	if err != nil {
		return v, err
	}
	if set.ClientShop != ClientShopOn {
		return v, coded(ErrForbidden, "client_shop_off", "请先在网站注册，再回到客户端登录")
	}
	v.KeyVersion = 1
	err = s.register(in, func(tx *sql.Tx, tenant string) (err error) {
		if v.Device, v.TenantName, v.Token, err = s.bindDeviceTx(tx, tenant, c.Name, c.OS, c.Arch, c.Hostname, c.App); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO client_requests(tenant_id,idem,device_id,what,created_at) VALUES(?,?,?,?,?)`, tenant, idem, v.Device.ID, registered, s.Now().Unix())
		return err
	})
	return v, err
}

// Registered reports whether a registration with this number went through a
// moment ago, so that its lost answer can be given again.
func (s *Store) Registered(username, idem string) (yes bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM client_requests r JOIN tenants t ON t.id=r.tenant_id WHERE t.username=? AND r.idem=? AND r.what=? AND r.created_at>?)`,
		normalizeUsername(username), idem, registered, s.Now().Unix()-registerRetry).Scan(&yes)
	return yes, err
}

// ResumeRegistration answers a repeated registration. The same computer gets a
// new login, and the one that nobody received ends with it.
func (s *Store) ResumeRegistration(in RegisterInput, idem string) (v ComputerLogin, err error) {
	tenant, name, status, version, _, err := s.LookupTenantByCredentials(in.Username, in.Password)
	if errors.Is(err, ErrNotFound) {
		return v, coded(ErrForbidden, "wrong_password", "登录密码不正确")
	}
	if err != nil {
		return v, err
	}
	if status != "active" {
		return v, fmt.Errorf("%w: 该账号已被暂停，请联系管理员", ErrForbidden)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var device string
	err = tx.QueryRow(`SELECT r.device_id FROM client_requests r JOIN tenants t ON t.id=r.tenant_id JOIN devices d ON d.id=r.device_id
 WHERE r.tenant_id=? AND r.idem=? AND r.what=? AND r.created_at>? AND t.key_version=? AND t.status='active' AND d.status='active'`, tenant, idem, registered, now-registerRetry, version).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return v, coded(ErrConflict, "username_taken", "登录账号已被占用")
	}
	if err != nil {
		return v, err
	}
	v.Token, v.TenantName, v.KeyVersion = "accts_d_"+NewSecret(), name, version
	hash := HashSHA256(v.Token)
	if err = requireOne(tx.Exec(`UPDATE devices SET token_hash=? WHERE id=?`, hash, device)); err != nil {
		return v, err
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "重新领取注册登录", "device", device, "", now); err != nil {
		return v, err
	}
	if err = tx.QueryRow(`SELECT name FROM devices WHERE id=?`, device).Scan(&v.Device.Name); err != nil {
		return v, err
	}
	v.Device.ID, v.Device.TenantID, v.Device.TokenHash = device, tenant, hash
	return v, tx.Commit()
}

// clientOrders lists the orders that matter to a client: what runs, what waits
// and what is being looked after.
func (s *Store) clientOrders(q reader, tenant string) ([]Order, error) {
	out := []Order{}
	for _, status := range []string{OrderActive, OrderQueued, OrderAftersale} {
		list, _, err := s.orders(q, tenant, status, 0, 100)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	slices.SortFunc(out, func(a, b Order) int { return int(b.Seq - a.Seq) })
	return out, nil
}
