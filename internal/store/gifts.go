package store

import (
	"crypto/rand"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

//go:embed gifts.sql
var giftsSchema string

// A gift code stands for one product that has been paid for. Whoever redeems it
// gets an order that says 0, and from then on that is an order like any other.
// The money stays with the code: it goes back to the buyer, and its rebate goes to
// whoever has invited the buyer.

const (
	giftsKey        = "gift_codes" // in shop_settings, as levelsKey
	giftsVersionKey = "gift_codes_version"

	giftLength   = 16 // of 31 characters, so about 79 bits
	giftExport   = 600
	giftRetry    = 600 // for so long an answer to a registration can be asked for again
	maxGiftBatch = 200

	giftSecret = "gift" // what the vault seals them for
)

// The states of a code.
const (
	GiftOpen     = "open"
	GiftDisabled = "disabled"
	GiftRedeemed = "redeemed"
	GiftReturned = "returned"
	GiftRefunded = "refunded" // only shown: redeemed, and its order was paid back
)

var (
	ErrGiftUnknown  = coded(ErrInvalid, "gift_invalid", "礼品码不对，请检查后重新输入")
	errGiftRedeemed = conflict("gift_redeemed", "这个礼品码已经被兑换")
	errGiftMine     = conflict("gift_mine", "你已经领取过这个礼品码")
	errGiftReturned = conflict("gift_returned", "这个礼品码已经退回，请联系送你的人")
	errGiftDisabled = conflict("gift_disabled", "这个礼品码已经停用，请联系送你的人")
	errGiftPaused   = conflict("gift_paused", "这个礼品码暂时不能用，请联系送你的人")
	// errGiftGuess reads like errGiftRedeemed but counts as a guess, at the password
	// of whoever has just registered with this code.
	errGiftGuess = conflict("gift_redeemed", "这个礼品码已经被兑换")
	errNoGift    = fmt.Errorf("%w: 礼品码不存在", ErrNotFound)
)

func newGiftCode() (string, error) {
	b := make([]byte, giftLength)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(inviteAlphabet))))
		if err != nil {
			return "", err
		}
		b[i] = inviteAlphabet[n.Int64()]
	}
	return string(b), nil
}

// plainGift is a code as it is compared, or "" for what cannot be one.
func plainGift(raw string) string {
	code := couponCode(raw)
	if len(code) != giftLength || strings.Trim(code, inviteAlphabet) != "" {
		return ""
	}
	return code
}

func shownGift(code string) string {
	return code[:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:]
}

// IsGiftCode reports whether this could be a gift code, by its form.
func IsGiftCode(raw string) bool { return plainGift(raw) != "" }

type giftCode struct {
	card                        GiftCard
	review, report              string
	seq                         int64
	id, tail                    string
	sealed                      []byte
	batch, note                 string
	buyer, from                 string // from is the name of the buyer
	batchOff, buyerOff          bool
	exported                    int64
	product, name, plan         string
	days, rebateBP              int64
	cash, bonus                 int64
	refundedCash, refundedBonus int64
	status, order, idem         string
	created, closed             int64
	delivered, settled          int64
	owner, user, orderStatus    string // who has redeemed it, by ID and name
}

const giftColumns = `g.seq,g.id,g.tail,g.enc_code,COALESCE(g.batch_id,''),COALESCE(b.note,''),COALESCE(g.buyer_id,''),COALESCE(t.name,''),
COALESCE(b.disabled,0),COALESCE(t.status<>'active',0),g.exported_at,g.product_id,g.name,g.plan,g.days,g.rebate_bp,g.cash,g.bonus,g.refunded_cash,g.refunded_bonus,
g.status,COALESCE(g.order_id,''),g.idem,g.created_at,g.closed_at,g.delivered_at,g.settled_at,COALESCE(o.tenant_id,''),COALESCE(u.name,''),COALESCE(o.status,''),
 g.card_cover,g.card_to,g.card_from,g.card_text,COALESCE(r.state,''),COALESCE(r.id,'')
 FROM gift_codes g LEFT JOIN gift_card_reports r ON r.gift_id=g.id LEFT JOIN gift_batches b ON b.id=g.batch_id LEFT JOIN tenants t ON t.id=g.buyer_id LEFT JOIN shop_orders o ON o.id=g.order_id LEFT JOIN tenants u ON u.id=o.tenant_id `

func scanGift(row interface{ Scan(...any) error }) (g giftCode, err error) {
	err = row.Scan(&g.seq, &g.id, &g.tail, &g.sealed, &g.batch, &g.note, &g.buyer, &g.from,
		&g.batchOff, &g.buyerOff, &g.exported, &g.product, &g.name, &g.plan, &g.days, &g.rebateBP, &g.cash, &g.bonus, &g.refundedCash, &g.refundedBonus,
		&g.status, &g.order, &g.idem, &g.created, &g.closed, &g.delivered, &g.settled, &g.owner, &g.user, &g.orderStatus, &g.card.Cover, &g.card.To, &g.card.From, &g.card.Text, &g.review, &g.report)
	return g, err
}

func giftsWhere(q reader, where string, args ...any) (out []giftCode, err error) {
	err = eachRow(q, `SELECT `+giftColumns+where, func(rows *sql.Rows) error {
		g, err := scanGift(rows)
		out = append(out, g)
		return err
	}, args...)
	return out, err
}

func giftByCodeTx(q queryRower, raw string) (giftCode, error) {
	code := plainGift(raw)
	if code == "" {
		return giftCode{}, ErrGiftUnknown
	}
	g, err := scanGift(q.QueryRow(`SELECT `+giftColumns+`WHERE g.code_hash=?`, HashSHA256(code)))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrGiftUnknown
	}
	return g, err
}

// giftOfOrder is the code that an order came from, or nil.
func giftOfOrder(q queryRower, order string) (*giftCode, error) {
	g, err := scanGift(q.QueryRow(`SELECT `+giftColumns+`WHERE g.order_id=?`, order))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &g, err
}

// usable says why somebody cannot redeem a code.
func (g giftCode) usable() error {
	switch {
	case g.status == GiftRedeemed:
		return errGiftRedeemed
	case g.status == GiftReturned:
		return errGiftReturned
	case g.status == GiftDisabled || g.batchOff:
		return errGiftDisabled
	case g.buyerOff:
		return errGiftPaused
	}
	return nil
}

// GiftsKnown reports whether there was ever a code. Before that every code is
// wrong, and trying one is no guess.
func (s *Store) GiftsKnown() (yes bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM gift_codes)`).Scan(&yes)
	return yes, err
}

// giftsToRedeem reports whether pages should offer to redeem codes. Codes that were
// sold stay good after the switch was turned off.
func giftsToRedeem(q queryRower, tenant string) (yes bool, err error) {
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM gift_codes WHERE status='open')`).Scan(&yes); err != nil || yes {
		return yes, err
	}
	return featureOpen(q, giftsKey, tenant)
}

// GiftsToRedeem answers that for somebody who has no account yet.
func (s *Store) GiftsToRedeem() (bool, error) { return giftsToRedeem(s.db, "") }

// GiftOffer is what a code stands for, for whoever has it.
type GiftOffer struct {
	Card *GiftCard `json:"card,omitempty"`
	Name string    `json:"name"`
	Plan string    `json:"plan"`
	Days int64     `json:"days"`
	// Waits: there is no account in stock, so the order would have to wait.
	Waits bool `json:"waits,omitempty"`
}

// LookGift tells what a code stands for and changes nothing. tenant is empty for
// somebody who is about to register.
func (s *Store) LookGift(tenant, raw string) (v GiftOffer, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	g, err := giftByCodeTx(tx, raw)
	if err != nil {
		return v, err
	}
	if tenant != "" && g.owner == tenant {
		return v, errGiftMine
	}
	if err = g.usable(); err != nil {
		return v, err
	}
	free, err := cardFreeTx(tx, g.plan, tenant, s.Now().Unix())
	v = GiftOffer{Name: g.name, Plan: g.plan, Days: g.days, Waits: !free}
	if tenant == "" && g.card.Cover != "" {
		v.Card = &g.card
	}
	return v, err
}

// GiftCover is all that is known before a gift is unwrapped.
type GiftCover struct {
	Cover  string `json:"cover"` // empty without a card
	Status string `json:"status"`
}

// The states of a GiftCover.
const (
	CoverOpen  = "open"
	CoverWaits = "waits"
	CoverTaken = "taken"
	CoverGone  = "gone"
)

func (s *Store) CoverOfGift(raw string) (v GiftCover, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	g, err := giftByCodeTx(tx, raw)
	if err != nil {
		return v, err
	}
	if g.status == GiftRedeemed {
		return GiftCover{Status: CoverTaken}, nil
	}
	if g.usable() != nil {
		return GiftCover{Status: CoverGone}, nil
	}
	free, err := cardFreeTx(tx, g.plan, "", s.Now().Unix())
	v.Cover = g.card.Cover
	v.Status = CoverOpen
	if !free {
		v.Status = CoverWaits
	}
	return v, err
}

// ---------- buying ----------

// Gift is a code for whoever has bought it.
type Gift struct {
	Card       *GiftCard `json:"card,omitempty"`
	CardLocked bool      `json:"cardLocked,omitempty"`
	ID         string    `json:"id"`
	Code       string    `json:"code,omitempty"` // as long as nobody has redeemed it
	Tail       string    `json:"tail"`
	Name       string    `json:"name"`
	Plan       string    `json:"plan"`
	Days       int64     `json:"days"`
	// Price is what was paid, Refunded what came back.
	Price    int64  `json:"price"`
	Refunded int64  `json:"refunded,omitempty"`
	Status   string `json:"status"`
	At       string `json:"at"`
	ClosedAt string `json:"closedAt,omitempty"`
}

func (g giftCode) shownStatus() string {
	switch {
	case g.status == GiftRedeemed && (g.orderStatus == OrderCancelled || g.orderStatus == OrderRefunded):
		return GiftRefunded
	case g.status == GiftOpen && g.batchOff:
		return GiftDisabled
	}
	return g.status
}

func (s *Store) gift(g giftCode) Gift {
	v := Gift{ID: g.id, Tail: g.tail, Name: g.name, Plan: g.plan, Days: g.days, Price: g.cash + g.bonus, Refunded: g.refundedCash + g.refundedBonus,
		Status: g.shownStatus(), At: FormatTime(g.created), ClosedAt: FormatTime(g.closed)}
	if g.status == GiftOpen {
		if g.card.Cover != "" && !g.buyerOff {
			v.Card = &g.card
			v.CardLocked = g.review == "pending" || g.review == "hidden"
		}
		// If it cannot be read, its buyer can still have the money back.
		if code, err := s.vault.OpenSecret(giftSecret, g.id, g.sealed); err == nil && len(code) == giftLength {
			v.Code = shownGift(code)
		}
	}
	return v
}

// Gifts are the codes that a user has bought, the last one first.
func (s *Store) Gifts(tenant string) ([]Gift, error) {
	list, err := giftsWhere(s.db, `WHERE g.buyer_id=? ORDER BY g.seq DESC`, tenant)
	out := []Gift{}
	for _, g := range list {
		out = append(out, s.gift(g))
	}
	return out, err
}

// giftThere reports whether a product can be bought for somebody else now. Who that
// is, nobody knows yet, so it may differ from what the buyer could get.
func giftThere(q queryRower, p Product, now int64) (bool, error) {
	if p.Effect != EffectExclusive || p.AllowQueue {
		return p.Effect == EffectExclusive, nil
	}
	return cardFreeTx(q, p.Plan, "", now)
}

type GiftRequest struct {
	Card      *GiftCard
	ProductID string
	Price     int64
	Idem      string
	Seen      *SeenShop
}

func (s *Store) newGiftTx(tx *sql.Tx, g giftCode) error {
	code, err := newGiftCode()
	if err != nil {
		return err
	}
	sealed, err := s.vault.SealSecret(giftSecret, g.id, code)
	if err != nil {
		return err
	}
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	_, err = tx.Exec(`INSERT INTO gift_codes(id,code_hash,tail,enc_code,batch_id,buyer_id,product_id,name,plan,days,rebate_bp,cash,bonus,idem,created_at,card_cover,card_to,card_from,card_text) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.id, HashSHA256(code), code[giftLength-4:], sealed, null(g.batch), null(g.buyer), g.product, g.name, g.plan, g.days, g.rebateBP, g.cash, g.bonus, g.idem, g.created, g.card.Cover, g.card.To, g.card.From, g.card.Text)
	return err
}

// BuyGift charges the wallet and makes a code, at the price of the buyer. The buyer
// gets no service from it, so it does not matter whether they use a pool.
func (s *Store) BuyGift(b Buyer, in GiftRequest) (Gift, error) {
	if !webID(in.Idem) || in.Seen == nil {
		return Gift{}, fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return Gift{}, err
	}
	defer s.rollbackTx(tx)
	if err = b.identify(tx); err != nil {
		return Gift{}, err
	}
	bought := func() (giftCode, error) {
		return scanGift(tx.QueryRow(`SELECT `+giftColumns+`WHERE g.buyer_id=? AND g.idem=?`, b.Tenant, in.Idem))
	}
	if g, err := bought(); err == nil {
		if g.product != in.ProductID || g.cash+g.bonus != in.Price {
			return Gift{}, conflict("order_reused", "请求编号已用于其他商品，请刷新页面")
		}
		return s.gift(g), nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Gift{}, err
	}
	now, actor := s.Now().Unix(), "tenant:"+b.Tenant
	open, err := featureOpen(tx, giftsKey, b.Tenant)
	if err != nil {
		return Gift{}, err
	}
	if !open {
		return Gift{}, conflict("gifts_closed", "礼品码还没有开放")
	}
	if err = b.mayPay(tx, true, now); err != nil {
		return Gift{}, err
	}
	set, err := shopSettings(tx)
	if err != nil {
		return Gift{}, err
	}
	if set.Paused {
		return Gift{}, conflict("shop_paused", "商店维护中，请稍后再试")
	}
	// Money that has arrived for something else must not be spent on this.
	var busy bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM topups u JOIN topup_purchases p ON p.topup_no=u.no WHERE u.tenant_id=? AND u.status='paid' AND p.status='waiting')`, b.Tenant).Scan(&busy); err != nil {
		return Gift{}, err
	}
	if busy {
		return Gift{}, conflict("purchase_waiting", "上一笔付款已到账，正在下单，请稍候")
	}
	p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.listed=1 AND p.deleted_at=0`, in.ProductID))
	if err != nil {
		return Gift{}, err
	}
	if p.Effect != EffectExclusive {
		return Gift{}, fmt.Errorf("%w: 这件商品不能送人", ErrInvalid)
	}
	prices, err := s.pricingTx(tx, b.Tenant)
	if err != nil {
		return Gift{}, err
	}
	quote, err := prices.quote(p, offer{gift: true})
	if err != nil {
		return Gift{}, err
	}
	if quote.Pay != in.Price {
		return Gift{}, conflict("price_changed", "商品价格已更新，请确认后重新下单")
	}
	if in.Seen.Version != p.Version {
		return Gift{}, errProductChanged
	}
	if err = limitTx(tx, b.Tenant, p); err != nil {
		return Gift{}, err
	}
	if there, err := giftThere(tx, p, now); err != nil {
		return Gift{}, err
	} else if !there {
		return Gift{}, errSoldOut
	}
	w, err := walletTx(tx, b.Tenant)
	if err != nil {
		return Gift{}, err
	}
	g := giftCode{id: NewID("gft"), buyer: b.Tenant, product: p.ID, name: p.Name, plan: p.Plan, days: p.Days, rebateBP: p.RebateBP, bonus: min(w.Bonus, quote.Pay), idem: in.Idem, created: now}
	if in.Card != nil {
		if g.card, err = in.Card.normalized(); err != nil {
			return Gift{}, err
		}
	}
	if g.cash = quote.Pay - g.bonus; w.Cash < g.cash {
		return Gift{}, conflict("insufficient_balance", fmt.Sprintf("余额不足，还差 %s 元", Yuan(g.cash-w.Cash)))
	}
	if g.rebateBP < 0 {
		g.rebateBP = set.RebateBP
	}
	if err = s.newGiftTx(tx, g); err != nil {
		return Gift{}, err
	}
	if err = saveQuoteTx(tx, g.id, quote); err != nil {
		return Gift{}, err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: b.Tenant, kind: "order", ref: g.id, note: "送人 · " + g.name, actor: actor, cash: -g.cash, bonus: -g.bonus}, now); err != nil {
		return Gift{}, err
	}
	if g, err = bought(); err != nil {
		return Gift{}, err
	}
	if err = s.recordAuditTx(tx, b.Tenant, actor, "gift.buy", "gift", g.id, fmt.Sprintf("%s · 尾号 %s · 充值余额 %s 元 · 返利余额 %s 元", g.name, g.tail, Yuan(g.cash), Yuan(g.bonus)), now); err != nil {
		return Gift{}, err
	}
	return s.gift(g), s.commitTx(tx)
}

// ReturnGift pays a code back that nobody has redeemed. It is good for nothing
// afterwards. An empty tenant is the administrator.
func (s *Store) ReturnGift(id, tenant, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, err := scanGift(tx.QueryRow(`SELECT `+giftColumns+`WHERE g.id=? AND g.buyer_id IS NOT NULL AND (?='' OR g.buyer_id=?)`, id, tenant, tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return errNoGift
	}
	if err != nil {
		return err
	}
	switch g.status {
	case GiftReturned:
		return nil
	case GiftRedeemed:
		return conflict("gift_redeemed", "这个礼品码已经被兑换，不能退回")
	}
	now := s.Now().Unix()
	if err = requireOne(tx.Exec(`UPDATE gift_codes SET status='returned',refunded_cash=cash,refunded_bonus=bonus,closed_at=?1,settled_at=?1,enc_code=NULL,card_cover='',card_to='',card_from='',card_text=''
 WHERE id=?2 AND status='open'`, now, g.id)); err != nil {
		return err
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: g.buyer, kind: "order_refund", ref: g.id, note: "礼品码退回", actor: actor, cash: g.cash, bonus: g.bonus}, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, g.buyer, actor, "gift.return", "gift", g.id, fmt.Sprintf("%s · 尾号 %s · 退回 %s 元", g.name, g.tail, Yuan(g.cash+g.bonus)), now); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- redeeming ----------

// RedeemGift turns a code into an order. The same user can ask again and gets the
// same order.
func (s *Store) RedeemGift(tenant, raw string) (Order, error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return Order{}, err
	}
	defer s.rollbackTx(tx)
	g, err := giftByCodeTx(tx, raw)
	if err != nil {
		return Order{}, err
	}
	if g.owner != "" && g.owner == tenant {
		return orderTx(tx, g.order)
	}
	o, delivered, err := s.redeemGiftTx(tx, g, tenant)
	if err != nil {
		return Order{}, err
	}
	return o, s.commitOrder(tx, tenant, delivered)
}

// redeemGiftTx places the order that a code stands for. The caller holds
// exclusiveMu and commits with commitOrder.
func (s *Store) redeemGiftTx(tx *sql.Tx, g giftCode, tenant string) (Order, bool, error) {
	if err := g.usable(); err != nil {
		return Order{}, false, err
	}
	terms := purchaseTerms{name: g.name, effect: EffectExclusive, plan: g.plan, days: g.days, rebateBP: g.rebateBP}
	return s.placeOrderTx(tx, tenant, OrderRequest{ProductID: g.product, Idem: NewID("gift"), terms: &terms, gift: &g})
}

// takeGiftTx ties the code to its new order, before that is delivered.
func (s *Store) takeGiftTx(tx *sql.Tx, g *giftCode, o Order, actor string, now int64) error {
	res, err := tx.Exec(`UPDATE gift_codes SET status='redeemed',order_id=?,closed_at=?,enc_code=NULL WHERE id=? AND status='open'`, o.ID, now, g.id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errGiftRedeemed
	}
	return s.recordAuditTx(tx, o.TenantID, actor, "gift.redeem", "order", o.ID, fmt.Sprintf("%s · 礼品码尾号 %s", g.name, g.tail), now)
}

// giftInviterTx: whoever registers with the code of a user was invited by them, if
// they may invite at all. It is no reason to refuse the code if they may not.
func giftInviterTx(tx *sql.Tx, buyer string, now int64) (code, inviter string, err error) {
	if buyer == "" {
		return "", "", nil
	}
	err = tx.QueryRow(`SELECT code FROM invite_codes WHERE tenant_id=? AND status='active'`, buyer).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if code, inviter, _, err = useInviteTx(tx, code, now); errors.Is(err, errInvite) {
		return "", "", nil
	}
	return code, inviter, err
}

// ResumeGiftSignup answers a registration whose answer was lost: the code is taken,
// by the very user who is asking. Without such a user the ID is empty.
func (s *Store) ResumeGiftSignup(in RegisterInput) (id string, keyVersion int64, err error) {
	if normalizeUsername(in.Username) == "" || CheckNewPassword(in.Username, in.Password) != nil {
		return "", 0, nil // Register says what is wrong with them
	}
	var hash string
	err = s.db.QueryRow(`SELECT t.id,t.key_version,t.password_hash FROM gift_codes g JOIN shop_orders o ON o.id=g.order_id JOIN tenants t ON t.id=o.tenant_id
 WHERE g.code_hash=? AND t.username=? AND t.status='active' AND t.is_admin=0 AND t.temp_password_until=0 AND g.closed_at>? AND g.closed_at-t.created_at BETWEEN 0 AND 60`,
		HashSHA256(plainGift(in.Gift)), normalizeUsername(in.Username), s.Now().Unix()-giftRetry).Scan(&id, &keyVersion, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	ok, err := verifyLimited(in.Password, hash)
	if err != nil {
		return "", 0, err
	}
	if !ok {
		return "", 0, errGiftGuess
	}
	return id, keyVersion, nil
}

// ---------- what becomes of the money ----------

// GiftBack is what a refund of an order pays to whoever has bought its code.
type GiftBack struct {
	Buyer string `json:"buyer,omitempty"` // nobody for a code of the administrator
	Cash  int64  `json:"cash"`
	Bonus int64  `json:"bonus"`
}

// back is the share of the price for the time that is left, all of it for an order
// that was never delivered.
func (g *giftCode) back(left, term int64) GiftBack {
	return GiftBack{Buyer: g.from, Cash: max(ceilShare(g.cash, left, term)-g.refundedCash, 0), Bonus: max(ceilShare(g.bonus, left, term)-g.refundedBonus, 0)}
}

// payGiftBackTx settles a code whose order was cancelled or refunded, once.
func (s *Store) payGiftBackTx(tx *sql.Tx, g *giftCode, b GiftBack, note, actor string, now int64) error {
	if err := requireOne(tx.Exec(`UPDATE gift_codes SET refunded_cash=refunded_cash+?,refunded_bonus=refunded_bonus+?,settled_at=? WHERE id=? AND settled_at=0`, b.Cash, b.Bonus, now, g.id)); err != nil {
		return err
	}
	if b.Cash == 0 && b.Bonus == 0 {
		return nil
	}
	if _, err := moveWalletTx(tx, walletMove{tenant: g.buyer, kind: "order_refund", ref: g.id, note: "礼品码：" + note, actor: actor, cash: b.Cash, bonus: b.Bonus}, now); err != nil {
		return err
	}
	if err := lowerRebateTx(tx, g.order, `SELECT g.cash-g.refunded_cash FROM gift_codes g WHERE g.order_id=o.id`, actor, now); err != nil {
		return err
	}
	return s.recordAuditTx(tx, g.buyer, actor, "gift.refund", "gift", g.id, fmt.Sprintf("%s · 尾号 %s · 充值余额 %s 元，返利余额 %s 元", g.name, g.tail, Yuan(b.Cash), Yuan(b.Bonus)), now)
}

// cancelGiftTx pays the buyer back if the cancelled order came from a code.
func (s *Store) cancelGiftTx(tx *sql.Tx, o Order, note, actor string, now int64) error {
	g, err := giftOfOrder(tx, o.ID)
	if err != nil || g == nil || g.settled != 0 {
		return err
	}
	return s.payGiftBackTx(tx, g, g.back(1, 1), note, actor, now)
}

// catchUpGifts books what an older server has left out: it delivers, cancels and
// refunds orders from codes, but knows nothing about their buyers.
func (s *Store) catchUpGifts() error {
	for {
		more, err := s.catchUpGift()
		if err != nil || !more {
			return err
		}
	}
}

func (s *Store) catchUpGift() (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRow(`SELECT o.id FROM gift_codes g JOIN shop_orders o ON o.id=g.order_id
 WHERE g.delivered_at=0 AND o.started_at>0 OR g.settled_at=0 AND o.status IN ('cancelled','refunded') ORDER BY g.seq LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	o, err := orderTx(tx, id)
	if err != nil {
		return false, err
	}
	now := s.Now().Unix()
	if o.started > 0 {
		if err = s.completePurchaseTx(tx, o, o.started); err != nil {
			return false, err
		}
	}
	g, err := giftOfOrder(tx, id)
	if err != nil {
		return false, err
	}
	if g.settled == 0 && (o.Status == OrderCancelled || o.Status == OrderRefunded) {
		b := g.back(1, 1)
		if o.started > 0 {
			at := o.closed
			if o.paused > 0 {
				at = o.paused
			}
			b = g.back(min(o.left(at), o.Days*86400), o.Days*86400)
		}
		if err = s.payGiftBackTx(tx, g, b, "订单已取消或退款", "system", now); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ---------- the administrator ----------

type giftSettings struct{ open, version int64 }

func giftSettingsTx(q reader) (v giftSettings, err error) {
	err = eachRow(q, `SELECT key,value FROM shop_settings WHERE key IN (?,?)`, func(rows *sql.Rows) error {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		*map[string]*int64{giftsKey: &v.open, giftsVersionKey: &v.version}[key] = n
		return nil
	}, giftsKey, giftsVersionKey)
	return v, err
}

// changeGifts runs a change of the administrator if nobody else has made one since
// version was read.
func (s *Store) changeGifts(version int64, change func(tx *sql.Tx, now int64) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := giftSettingsTx(tx)
	if err != nil {
		return err
	}
	if set.version != version {
		return conflict("gifts_changed", "礼品码设置已被修改，请刷新后重试")
	}
	if err = setShopTx(tx, giftsVersionKey, version+1); err != nil {
		return err
	}
	if err = change(tx, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenGifts says who may buy codes, see FeatureOff. Codes that are there stay good.
func (s *Store) OpenGifts(open, version int64, actor string) error {
	if open < FeatureOff || open > FeatureOn {
		return fmt.Errorf("%w: 请选择对谁开放", ErrInvalid)
	}
	return s.changeGifts(version, func(tx *sql.Tx, now int64) error {
		if err := setShopTx(tx, giftsKey, open); err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "gifts.open", "shop", "", []string{"不开放", "只给内测用户", "所有人"}[open], now)
	})
}

type GiftBatch struct {
	ID       string `json:"id"`
	Note     string `json:"note"`
	Name     string `json:"name"`
	Count    int64  `json:"count"`
	Redeemed int64  `json:"redeemed"`
	Open     int64  `json:"open"` // that can still be redeemed, if the batch is not disabled
	Disabled bool   `json:"disabled,omitempty"`
	At       string `json:"at"`
	// Exported is empty as long as there are codes that nobody has read out.
	Exported string `json:"exported,omitempty"`
	// Readable is how many an export would have now, for some minutes also those that
	// were read out already.
	Readable int64 `json:"readable,omitempty"`
}

// SoldGift is a code for the administrator, who never sees all of it.
type SoldGift struct {
	Report   string `json:"report,omitempty"`
	Seq      int64  `json:"seq"`
	ID       string `json:"id"`
	Tail     string `json:"tail"`
	Name     string `json:"name"`
	Buyer    string `json:"buyer,omitempty"`
	User     string `json:"user,omitempty"` // who has redeemed it
	Price    int64  `json:"price"`
	Refunded int64  `json:"refunded,omitempty"`
	Status   string `json:"status"`
	At       string `json:"at"`
	ClosedAt string `json:"closedAt,omitempty"`
}

func soldGifts(list []giftCode) []SoldGift {
	out := []SoldGift{}
	for _, g := range list {
		var report string
		if g.review == "pending" && g.card.Cover != "" {
			report = g.report
		}
		out = append(out, SoldGift{Report: report, Seq: g.seq, ID: g.id, Tail: g.tail, Name: g.name, Buyer: g.from, User: g.user, Price: g.cash + g.bonus, Refunded: g.refundedCash + g.refundedBonus,
			Status: g.shownStatus(), At: FormatTime(g.created), ClosedAt: FormatTime(g.closed)})
	}
	return out
}

type GiftAdmin struct {
	Reports []SoldGift  `json:"reports,omitempty"`
	Open    int64       `json:"open"`
	Version int64       `json:"version"`
	Batches []GiftBatch `json:"batches"`
}

// readableSQL is true for a code (g) of a batch (b) that an export has in it. What it
// has not is never forgotten, see forgetExported. Parameter: now.
var readableSQL = fmt.Sprintf(`(b.disabled=0 AND g.status='open' AND g.enc_code IS NOT NULL AND (g.exported_at=0 OR g.exported_at+%d>?))`, giftExport)

func (s *Store) GiftAdmin() (v GiftAdmin, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	set, err := giftSettingsTx(tx)
	if err != nil {
		return v, err
	}
	v = GiftAdmin{Open: set.open, Version: set.version, Batches: []GiftBatch{}}
	// Include older complaints even when the gift is no longer on the first page.
	pending, err := giftsWhere(tx, `WHERE r.state='pending' AND g.card_cover<>'' AND g.status IN ('open','redeemed') ORDER BY r.rowid LIMIT 50`)
	if err != nil {
		return v, err
	}
	v.Reports = soldGifts(pending)
	now := s.Now().Unix()
	err = eachRow(tx, `SELECT b.id,b.note,b.disabled,CASE WHEN sum(g.status='open' AND g.exported_at=0)>0 THEN 0 ELSE max(g.exported_at) END,b.created_at,max(g.name),count(*),sum(g.status='redeemed'),sum(g.status='open'),sum(`+readableSQL+`)
 FROM gift_batches b JOIN gift_codes g ON g.batch_id=b.id GROUP BY b.id ORDER BY b.created_at DESC,b.rowid DESC`, func(rows *sql.Rows) error {
		var b GiftBatch
		var exported, at int64
		if err := rows.Scan(&b.ID, &b.Note, &b.Disabled, &exported, &at, &b.Name, &b.Count, &b.Redeemed, &b.Open, &b.Readable); err != nil {
			return err
		}
		b.At, b.Exported = FormatTime(at), FormatTime(exported)
		v.Batches = append(v.Batches, b)
		return nil
	}, now)
	return v, err
}

// SoldGifts pages backwards through what users have bought, before 0 from the last.
func (s *Store) SoldGifts(before int64, limit int) ([]SoldGift, error) {
	list, err := giftsWhere(s.db, `WHERE g.buyer_id IS NOT NULL AND (?1=0 OR g.seq<?1) ORDER BY g.seq DESC LIMIT ?2`, before, limit)
	return soldGifts(list), err
}

// GiftsOfBatch are the codes of one batch, without the codes.
func (s *Store) GiftsOfBatch(id string) ([]SoldGift, error) {
	list, err := giftsWhere(s.db, `WHERE g.batch_id=? ORDER BY g.seq`, id)
	if err == nil && len(list) == 0 {
		err = errNoGift
	}
	return soldGifts(list), err
}

type GiftBatchInput struct {
	ProductID string
	Count     int64
	Note      string
	Idem      string
}

// MakeGifts makes codes to sell somewhere else. They cost nobody anything here, so
// they earn no rebate and nothing comes back for them.
func (s *Store) MakeGifts(in GiftBatchInput, version int64, actor string) error {
	in.Note = strings.TrimSpace(in.Note)
	if in.Count < 1 || in.Count > maxGiftBatch || len([]rune(in.Note)) > 100 {
		return fmt.Errorf("%w: 一次可生成 1 至 %d 个，备注最多 100 个字符", ErrInvalid, maxGiftBatch)
	}
	if !webID(in.Idem) {
		return fmt.Errorf("%w: 缺少请求编号，请刷新页面", ErrInvalid)
	}
	// Asked again because the answer was lost. The page may be older by then.
	var product, note string
	var count int64
	err := s.db.QueryRow(`SELECT b.product_id,b.note,(SELECT count(*) FROM gift_codes g WHERE g.batch_id=b.id) FROM gift_batches b WHERE b.idem=?`, in.Idem).Scan(&product, &note, &count)
	if err == nil {
		if product != in.ProductID || note != in.Note || count != in.Count {
			return conflict("order_reused", "请求编号已用过，请刷新页面")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.changeGifts(version, func(tx *sql.Tx, now int64) error {
		set, err := giftSettingsTx(tx)
		if err != nil {
			return err
		}
		if set.open == FeatureOff {
			return conflict("gifts_closed", "礼品码还没有开放")
		}
		if shop, err := shopSettings(tx); err != nil {
			return err
		} else if shop.Paused {
			return conflict("shop_paused", "商店维护中，请稍后再试")
		}
		// It need not be for sale here.
		p, err := scanProduct(tx.QueryRow(`SELECT `+productColumns+` FROM shop_products p WHERE p.id=? AND p.deleted_at=0`, in.ProductID))
		if err != nil {
			return err
		}
		if p.Effect != EffectExclusive {
			return fmt.Errorf("%w: 这件商品不能送人", ErrInvalid)
		}
		id := NewID("gfb")
		if _, err = tx.Exec(`INSERT INTO gift_batches(id,product_id,note,idem,actor,created_at) VALUES(?,?,?,?,?,?)`, id, p.ID, in.Note, in.Idem, actor, now); err != nil {
			return err
		}
		for i := range in.Count {
			if err = s.newGiftTx(tx, giftCode{id: NewID("gft"), batch: id, product: p.ID, name: p.Name, plan: p.Plan, days: p.Days, idem: fmt.Sprint(id, ":", i), created: now}); err != nil {
				return err
			}
		}
		return s.recordAuditTx(tx, "", actor, "gifts.make", "gift", id, fmt.Sprintf("%s · %d 个 · %s", p.Name, in.Count, in.Note), now)
	})
}

// ExportGifts reads the codes of a batch out, each of them once. For some minutes it
// can be asked again, in case the file got lost on its way. Then nobody can read them
// any more. Codes that are disabled are not in it and can be read out later.
func (s *Store) ExportGifts(id, actor string) (note string, codes []string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	var off, exported bool
	err = tx.QueryRow(`SELECT b.note,b.disabled,EXISTS(SELECT 1 FROM gift_codes g WHERE g.batch_id=b.id AND g.exported_at>0) FROM gift_batches b WHERE b.id=?`, id).Scan(&note, &off, &exported)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, errNoGift
	}
	if err != nil {
		return "", nil, err
	}
	now := s.Now().Unix()
	list, err := giftsWhere(tx, `WHERE g.batch_id=? AND `+readableSQL+` ORDER BY g.seq`, id, now)
	switch {
	case err != nil:
		return "", nil, err
	case off:
		return "", nil, conflict("gift_disabled", "这批礼品码已经停用")
	case len(list) == 0 && exported:
		return "", nil, conflict("gift_exported", "这批礼品码已经导出过，不能再次导出")
	case len(list) == 0:
		return "", nil, conflict("gift_disabled", "这批礼品码都已停用，没有可以导出的")
	}
	for _, g := range list {
		code, err := s.vault.OpenSecret(giftSecret, g.id, g.sealed)
		if err != nil {
			return "", nil, err
		}
		if g.exported == 0 {
			if err = requireOne(tx.Exec(`UPDATE gift_codes SET exported_at=? WHERE id=? AND exported_at=0`, now, g.id)); err != nil {
				return "", nil, err
			}
		}
		codes = append(codes, shownGift(code))
	}
	if err = s.recordAuditTx(tx, "", actor, "gifts.export", "gift", id, fmt.Sprintf("%s · %d 个", note, len(codes)), now); err != nil {
		return "", nil, err
	}
	return note, codes, tx.Commit()
}

// forgetExported removes codes that were read out. Their hashes stay.
func (s *Store) forgetExported() error {
	var some bool
	where := `enc_code IS NOT NULL AND exported_at>0 AND exported_at<=?`
	until := s.Now().Unix() - giftExport
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM gift_codes WHERE `+where+`)`, until).Scan(&some); err != nil || !some {
		return err
	}
	_, err := s.db.Exec(`UPDATE gift_codes SET enc_code=NULL WHERE `+where, until)
	return err
}

// DisableGifts stops the codes of a batch that nobody has redeemed, or lets them be
// redeemed again.
func (s *Store) DisableGifts(id string, off bool, version int64, actor string) error {
	return s.changeGifts(version, func(tx *sql.Tx, now int64) error {
		var note string
		err := tx.QueryRow(`UPDATE gift_batches SET disabled=? WHERE id=? RETURNING note`, off, id).Scan(&note)
		if errors.Is(err, sql.ErrNoRows) {
			return errNoGift
		}
		if err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "gifts.disable", "gift", id, note+" · "+offText(off), now)
	})
}

// DisableGift does the same with one code of a batch. A code that somebody has paid
// for here can only be paid back.
func (s *Store) DisableGift(id string, off bool, version int64, actor string) error {
	return s.changeGifts(version, func(tx *sql.Tx, now int64) error {
		from, to := GiftOpen, GiftDisabled
		if !off {
			from, to = to, from
		}
		g, err := scanGift(tx.QueryRow(`SELECT `+giftColumns+`WHERE g.id=? AND g.batch_id IS NOT NULL`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return errNoGift
		}
		if err != nil {
			return err
		}
		if g.status != from {
			return conflict("gift_redeemed", "这个礼品码已经变化，请刷新后重试")
		}
		if err = requireOne(tx.Exec(`UPDATE gift_codes SET status=? WHERE id=? AND status=?`, to, id, from)); err != nil {
			return err
		}
		return s.recordAuditTx(tx, "", actor, "gifts.disable", "gift", id, g.note+" · 尾号 "+g.tail+" · "+offText(off), now)
	})
}

func offText(off bool) string {
	if off {
		return "停用"
	}
	return "启用"
}

// OrderGift is where an order came from, for the administrator.
type OrderGift struct {
	Tail  string `json:"tail"`
	Buyer string `json:"buyer,omitempty"`
	Note  string `json:"note,omitempty"`
	Cash  int64  `json:"cash"`
	Bonus int64  `json:"bonus"`
}

func (s *Store) OrderGift(order string) (*OrderGift, error) {
	g, err := giftOfOrder(s.db, order)
	if err != nil || g == nil {
		return nil, err
	}
	return &OrderGift{Tail: g.tail, Buyer: g.from, Note: g.note, Cash: g.cash, Bonus: g.bonus}, nil
}
