package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// The shop of the desktop client. A computer stays signed in for months, so its
// login alone shows prices and tops up the balance, and no more: to buy, the
// user confirms the password. See docs/shop/client.md.
//
// None of these may answer with 401. Clients take that as the end of their login.

func (s *Server) registerClientShopRoutes(mux *http.ServeMux, current func(http.HandlerFunc) http.HandlerFunc) {
	device := func(h func(http.ResponseWriter, *http.Request, store.Device)) http.HandlerFunc {
		return current(func(w http.ResponseWriter, r *http.Request) {
			if dev, ok := s.requireDevice(w, r); ok {
				h(w, r, dev)
			}
		})
	}
	// What only tells what came of a payment stays open to suspended users, or
	// their client would never learn it.
	open := func(h func(http.ResponseWriter, *http.Request, store.Device)) http.HandlerFunc {
		return device(func(w http.ResponseWriter, r *http.Request, dev store.Device) {
			if err := s.store.MayShop(deviceBuyer(dev)); err != nil {
				writeStoreErr(w, err)
				return
			}
			h(w, r, dev)
		})
	}
	mux.HandleFunc("POST /agent/v1/register", current(s.handleClientRegister))
	// A client that nobody has signed in to asks whether it can offer that.
	mux.HandleFunc("GET /agent/v1/register", current(func(w http.ResponseWriter, _ *http.Request) {
		set, err := s.store.ShopSettings()
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"open": set.ClientShop == store.ClientShopOn})
	}))
	mux.HandleFunc("GET /agent/v1/shop", open(s.handleClientShop))
	mux.HandleFunc("POST /agent/v1/shop/confirm", open(s.handleClientConfirm))
	mux.HandleFunc("POST /agent/v1/shop/orders", open(s.handleClientOrder))
	mux.HandleFunc("POST /agent/v1/shop/topups", open(s.handleClientTopup))
	mux.HandleFunc("POST /agent/v1/shop/requests/{idem}/close", device(s.handleClientClose))
	mux.HandleFunc("GET /agent/v1/shop/topups/{no}", device(s.handleClientPayment))
	mux.HandleFunc("POST /agent/v1/shop/topups/{no}/check", device(s.handleClientPaymentCheck))
}

func deviceBuyer(dev store.Device) store.Buyer {
	return store.Buyer{Tenant: dev.TenantID, Device: dev.ID, TokenHash: dev.TokenHash}
}

// ---------- the password was confirmed ----------

const proofFor = 10 * time.Minute

// proofs are only kept here. A restart costs the user another look at the
// password field. What ends one early is checked where the money is taken: the
// login of the computer and the key version of the user.
type proofs struct {
	mu   sync.Mutex
	kept map[string]proof
}

type proof struct {
	device, token string // hash of the login it was given to
	version       int64
	until         time.Time
}

func (p *proofs) issue(device, tokenHash string, version int64, now time.Time) string {
	raw := store.NewSecret()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kept == nil {
		p.kept = map[string]proof{}
	}
	for k, v := range p.kept {
		if !v.until.After(now) {
			delete(p.kept, k)
		}
	}
	p.kept[store.HashSHA256(raw)] = proof{device, tokenHash, version, now.Add(proofFor)}
	return raw
}

// buyer adds what a proof is worth, if it belongs to this login.
func (p *proofs) buyer(dev store.Device, raw string) store.Buyer {
	b := deviceBuyer(dev)
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.kept[store.HashSHA256(raw)]; ok && v.device == dev.ID && v.token == dev.TokenHash {
		b.KeyVersion, b.ConfirmedUntil = v.version, v.until.Unix()
	}
	return b
}

const (
	confirmTries = 5
	confirmDaily = 20
)

func (s *Server) handleClientConfirm(w http.ResponseWriter, r *http.Request, dev store.Device) {
	var in struct {
		Password string `json:"password"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入登录密码") {
		return
	}
	// Counted for this computer alone: whoever guesses here must not lock the
	// owner out of the website.
	short, daily := "shop-pass:"+dev.ID, "shop-pass-day:"+dev.ID
	for _, l := range []struct {
		key    string
		max    int64
		window time.Duration
	}{{short, confirmTries, 15 * time.Minute}, {daily, confirmDaily, 24 * time.Hour}} {
		wait, err := s.store.Hit(l.key, l.max, l.window)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if wait > 0 {
			if l.key == daily {
				_ = s.store.Unhit(short)
				_ = s.store.Alert("shop_guessing", dev.ID, "一台电脑一天内多次输错购买密码，已暂停这台电脑购买")
			}
			tooMany(w, wait)
			return
		}
	}
	version, err := s.store.ConfirmPassword(dev.TenantID, in.Password)
	if store.DenialCode(err) != "wrong_password" {
		_, _ = s.store.Unhit(short), s.store.Unhit(daily)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proof": s.proofs.issue(dev.ID, dev.TokenHash, version, s.store.Now()), "seconds": int(proofFor.Seconds())})
}

// ---------- looking and buying ----------

func (s *Server) handleClientShop(w http.ResponseWriter, r *http.Request, dev store.Device) {
	v, err := s.store.ClientShop(dev.TenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	list := make([]clientPayment, len(v.Payments))
	for i, p := range v.Payments {
		list[i] = s.clientPayment(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"products": v.Products, "balance": v.Wallet.Cash + v.Wallet.Bonus, "lastOrder": v.LastOrder, "paused": v.Settings.Paused,
		"canTopup": s.pay != nil, "topupMin": v.Settings.TopupMin, "topupMax": v.Settings.TopupMax,
		"codes":  s.pay != nil && v.Settings.ClientCodes,
		"orders": v.Orders, "payments": list, "serverTime": s.store.Now().UTC().Format(streamTime),
	})
}

// clientPayment is a payment with its page, as long as that is open. One with a
// code has no page. The code itself is only in the answer to who asked for it.
type clientPayment struct {
	store.Topup
	Path        string `json:"path,omitempty"` // on this server
	Code        string `json:"code,omitempty"`
	CodeSeconds int    `json:"codeSeconds,omitempty"` // from now on
}

func (s *Server) clientPayment(t store.Topup) clientPayment {
	t.TenantID, t.Problem = "", ""
	v := clientPayment{Topup: t}
	if t.Status == store.TopupPending && !t.ByCode && t.ExpiresAt > store.FormatTime(s.store.Now().Unix()) {
		v.Path = "/pay/" + t.No + "?k=" + s.payKey(t.No)
	}
	return v
}

func (s *Server) handleClientOrder(w http.ResponseWriter, r *http.Request, dev store.Device) {
	var in struct {
		store.OrderRequest
		Proof string `json:"proof"`
	}
	if !decodeStrictJSON(w, r, &in, "请重新选择商品") {
		return
	}
	if !s.admit(w, "下单过于频繁，请稍后再试", usageQuota{"order:" + dev.TenantID, 10, time.Minute}) {
		return
	}
	buy := in.OrderRequest
	v, err := s.checkout(r.Context(), s.proofs.buyer(dev, in.Proof), store.Checkout{Idem: in.Idem, Buy: &buy})
	s.answerCheckout(w, v, err)
}

func (s *Server) handleClientTopup(w http.ResponseWriter, r *http.Request, dev store.Device) {
	var in struct {
		Amount  int64  `json:"amount"`
		Idem    string `json:"idem"`
		Way     string `json:"way"`
		Instead string `json:"instead"`
	}
	if !decodeStrictJSON(w, r, &in, "请填写充值金额") {
		return
	}
	if s.pay == nil {
		writeCode(w, http.StatusConflict, "topup_unavailable", "暂未开通在线充值，请联系管理员")
		return
	}
	if in.Amount <= 0 {
		writeErr(w, http.StatusBadRequest, "请填写充值金额")
		return
	}
	if !s.admit(w, "充值过于频繁，请稍后再试", usageQuota{"topup:" + dev.TenantID, 10, 10 * time.Minute}) {
		return
	}
	c := store.Checkout{Idem: in.Idem, Amount: in.Amount, Way: in.Way, Instead: in.Instead}
	if c.Way == "" {
		v, err := s.checkout(r.Context(), deviceBuyer(dev), c)
		s.answerCheckout(w, v, err)
		return
	}
	// Whatever is under way is finished, even if the client has gone: it asks
	// again what came of it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), codeRequest)
	defer cancel()
	c.Fresh = func(no string) bool { return s.codes.left(no, s.store.Now()) >= codeWorth }
	v, err := s.checkout(ctx, deviceBuyer(dev), c)
	if err == nil && v.Reserved {
		if v.Instead != "" {
			c.Instead = v.Instead
		}
		v, err = s.withCode(ctx, deviceBuyer(dev), c, v.Topup, s.callerIP(r).String())
	}
	s.answerCheckout(w, v, err)
}

// ---------- codes ----------

const (
	codeFor     = 3 * time.Minute  // a code is shown
	codeWorth   = 30 * time.Second // must be left to show it again
	codeRequest = 20 * time.Second // for everything, clients wait 25 seconds
)

// codeAnswer is what the provider has of that to make one. The rest is for the
// questions about the payment before, also after it. Tests cannot wait that long.
var codeAnswer = 9 * time.Second

// payCodes are only kept here. After a restart the server makes a new one, once
// the provider has said that nobody paid the one before.
type payCodes struct {
	mu   sync.Mutex
	kept map[string]payCode // by the number of the payment
}

type payCode struct {
	text  string
	until time.Time
}

func (p *payCodes) keep(no, text string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kept == nil {
		p.kept = map[string]payCode{}
	}
	for k, v := range p.kept {
		if !v.until.After(now) {
			delete(p.kept, k)
		}
	}
	p.kept[no] = payCode{text, now.Add(codeFor)}
}

func (p *payCodes) get(no string) payCode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.kept[no]
}

func (p *payCodes) left(no string, now time.Time) time.Duration {
	v := p.get(no)
	if v.text == "" {
		return 0
	}
	return v.until.Sub(now)
}

// withCode asks for the code of a reserved payment. Without one the user pays in
// the browser, with another number: the provider may have made the first after all.
func (s *Server) withCode(ctx context.Context, b store.Buyer, c store.Checkout, t *store.Topup, ip string) (store.CheckoutResult, error) {
	asking, cancel := context.WithTimeout(ctx, codeAnswer)
	defer cancel()
	text, err := s.pay.Code(asking, t.No, topupTitle, t.Amount, ip)
	if err != nil {
		log.Printf("充值单 %s 没有拿到二维码，改用浏览器付款: %s", t.No, oauth.SanitizeError(err))
		// This also asks once more about the payment before: it may have been paid
		// meanwhile, and nobody should be sent to a page then.
		c.NoCode = true
		return s.checkout(ctx, b, c)
	}
	s.codes.keep(t.No, text, s.store.Now())
	c.Made = t.No
	return s.store.Checkout(b, zpay.Provider, c)
}

func (s *Server) answerCheckout(w http.ResponseWriter, v store.CheckoutResult, err error) {
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	out := map[string]any{}
	if v.Order != nil {
		o := *v.Order
		o.TenantID, o.GroupName = "", ""
		out["order"] = o
	}
	if v.Topup != nil {
		p := s.clientPayment(*v.Topup)
		if left := s.codes.left(p.No, s.store.Now()); p.ByCode && p.Status == store.TopupPending && left > 0 {
			p.Code, p.CodeSeconds = s.codes.get(p.No).text, int(left.Seconds())
		}
		out["payment"] = p
	}
	if v.Ended {
		out["ended"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleClientClose(w http.ResponseWriter, r *http.Request, dev store.Device) {
	v, err := s.store.CloseRequest(deviceBuyer(dev), r.PathValue("idem"))
	s.answerCheckout(w, v, err)
}

func (s *Server) handleClientPayment(w http.ResponseWriter, r *http.Request, dev store.Device) {
	t, err := s.store.Topup(r.PathValue("no"), dev.TenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.clientPayment(t))
}

func (s *Server) handleClientPaymentCheck(w http.ResponseWriter, r *http.Request, dev store.Device) {
	if !s.askAboutTopup(w, r, dev.TenantID) {
		return
	}
	s.handleClientPayment(w, r, dev)
}

// addRenewals names the orders that the client can renew.
func (s *Server) addRenewals(resp map[string]any, dev store.Device) error {
	if resp["shop"] != true {
		return nil
	}
	cards, err := s.store.RenewableCards(dev.TenantID)
	if err == nil && len(cards) > 0 {
		resp["renewOrders"] = cards
	}
	return err
}

// ---------- links ----------

// payKey opens the payment page of one payment without a session. All it lets
// somebody do is pay it.
func (s *Server) payKey(no string) string {
	m := hmac.New(sha256.New, []byte("accts-pay-link:"+s.adminKeyHash))
	m.Write([]byte(no))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// ---------- signing up ----------

func (s *Server) handleClientRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		store.RegisterInput
		Idem     string        `json:"idem"`
		Name     string        `json:"name"`
		OS       string        `json:"os"`
		Arch     string        `json:"arch"`
		Hostname string        `json:"hostname"`
		AppInfo  store.AppInfo `json:"appInfo"`
	}
	if !decodeStrict(w, r, &in, "请填写邀请码、登录账号和密码", 32768) {
		return
	}
	// First of all, or the last registration that a place is allowed today could
	// not be asked about.
	again, err := s.store.Registered(in.Username, in.Idem)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	var v store.ComputerLogin
	if again {
		wait, err := s.store.Hit("register:"+in.Idem, 5, 10*time.Minute)
		if err == nil && wait > 0 {
			tooMany(w, wait)
			return
		}
		if err == nil {
			v, err = s.store.ResumeRegistration(in.RegisterInput, in.Idem)
		}
		if err != nil {
			writeStoreErr(w, err)
			return
		}
	} else if !s.signup(w, r, in.Username, in.Name, func() (string, error) {
		v, err = s.store.RegisterComputer(in.RegisterInput, in.Idem, store.NewComputer{Name: in.Name, OS: in.OS, Arch: in.Arch, Hostname: in.Hostname, App: in.AppInfo})
		return v.Device.TenantID, err
	}) {
		return
	}
	s.answerComputerLogin(w, in.Username, v)
}
