package server

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// PaymentChannel is what the shop needs from a payment provider.
type PaymentChannel interface {
	Form(no, title string, amount int64) (action string, fields map[string]string)
	Code(ctx context.Context, no, title string, amount int64, ip string) (string, error)
	Verify(url.Values) (zpay.Payment, error)
	Query(ctx context.Context, no string) (zpay.Payment, error)
	Refund(ctx context.Context, no string, amount int64) error
}

// Users never see what the shop sells in a payment title, only that it is a
// top-up of their balance here.
const topupTitle = "账户余额充值"

func (s *Server) registerShopRoutes(mux *http.ServeMux) {
	user := func(h func(http.ResponseWriter, *http.Request, authCtx)) http.HandlerFunc {
		return s.requireAuth(false, func(w http.ResponseWriter, r *http.Request, a authCtx) {
			if a.tenantID == "" {
				writeErr(w, http.StatusForbidden, "请使用普通用户账号访问商店")
				return
			}
			h(w, r, a)
		})
	}
	mux.HandleFunc("GET /api/shop", user(s.handleShop))
	s.registerGiftRoutes(mux, user)
	s.registerTeamRoutes(mux, user)
	s.registerFinanceRoutes(mux)
	mux.HandleFunc("POST /api/shop/level/seen", user(s.handleLevelSeen))
	mux.HandleFunc("POST /api/shop/quote", user(s.handleQuote))
	mux.HandleFunc("POST /api/shop/coupons/seen", user(s.handleCouponsSeen))
	mux.HandleFunc("POST /api/shop/redeem/look", user(s.handleRedeemLook))
	mux.HandleFunc("POST /api/shop/redeem", user(s.handleRedeem))
	mux.HandleFunc("GET /api/shop/orders", user(s.handleOrders))
	mux.HandleFunc("POST /api/shop/orders", user(s.handleOrderPlace))
	mux.HandleFunc("POST /api/shop/orders/{id}/cancel", user(s.handleOrderCancel))
	mux.HandleFunc("POST /api/shop/orders/{id}/help", user(s.handleOrderHelp))
	mux.HandleFunc("GET /api/wallet", user(s.handleWallet))
	mux.HandleFunc("POST /api/wallet/topups", user(s.handleTopupCreate))
	mux.HandleFunc("GET /api/wallet/topups/{no}", user(s.handleTopup))
	mux.HandleFunc("POST /api/wallet/topups/{no}/check", user(s.handleTopupCheck))
	mux.HandleFunc("GET /api/invite", user(s.handleInvite))
	mux.HandleFunc("POST /api/invite/seen", user(s.handleInviteSeen))
	mux.HandleFunc("GET /pay/{no}", s.handlePayPage)
	mux.HandleFunc("GET /pay/result", s.handlePayResult)
	mux.HandleFunc("GET /api/payments/zpay/notify", s.handleZPayNotice)
	mux.HandleFunc("POST /api/payments/zpay/notify", s.handleZPayNotice)

	mux.HandleFunc("GET /api/admin/shop", s.requireAuth(true, s.handleShopAdmin))
	mux.HandleFunc("PUT /api/admin/shop/settings", s.requireFresh(s.handleShopSettings))
	mux.HandleFunc("POST /api/admin/shop/products", s.requireFresh(s.handleProductSave))
	mux.HandleFunc("DELETE /api/admin/shop/products/{id}", s.requireFresh(s.handleProductDelete))
	mux.HandleFunc("GET /api/admin/shop/orders", s.requireAuth(true, s.handleAdminOrders))
	mux.HandleFunc("GET /api/admin/shop/orders/{id}", s.requireAuth(true, s.handleAdminOrder))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/answer", s.requireAuth(true, s.handleOrderAction))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/complete", s.requireAuth(true, s.handleOrderAction))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/reissue", s.requireAuth(true, s.handleOrderAction))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/cover", s.requireAuth(true, s.handleOrderAction))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/cancel", s.requireFresh(s.handleOrderAction))
	mux.HandleFunc("POST /api/admin/shop/orders/{id}/refund", s.requireFresh(s.handleOrderAction))
	mux.HandleFunc("GET /api/admin/shop/wallets/{id}", s.requireAuth(true, s.handleAdminWallet))
	mux.HandleFunc("POST /api/admin/shop/wallets/{id}/adjust", s.requireFresh(s.handleWalletAdjust))
	mux.HandleFunc("GET /api/admin/shop/entries", s.requireAuth(true, s.handleAdminEntries))
	mux.HandleFunc("GET /api/admin/shop/topups", s.requireAuth(true, s.handleAdminTopups))
	mux.HandleFunc("POST /api/admin/shop/topups/{no}/refund", s.requireFresh(s.handleTopupRefund))
	mux.HandleFunc("POST /api/admin/shop/topups/{no}/refund-result", s.requireFresh(s.handleTopupRefundResult))
	mux.HandleFunc("GET /api/admin/shop/invites", s.requireAuth(true, s.handleInvites))
	mux.HandleFunc("POST /api/admin/shop/invites", s.requireAuth(true, s.handleInviteSave))
	mux.HandleFunc("PUT /api/admin/shop/invites/{code}", s.requireAuth(true, s.handleInviteSave))
	mux.HandleFunc("GET /api/admin/shop/goal", s.requireAuth(true, s.handleInviteGoals))
	mux.HandleFunc("PUT /api/admin/shop/goal", s.requireFresh(s.handleInviteGoalSave))
	mux.HandleFunc("POST /api/admin/shop/goal/try", s.requireAuth(true, s.handleInviteGoalTry))
	mux.HandleFunc("GET /api/admin/shop/groups", s.requireAuth(true, s.handleGroups))
	mux.HandleFunc("POST /api/admin/shop/groups", s.requireFresh(s.handleGroupSave))
	mux.HandleFunc("DELETE /api/admin/shop/groups/{id}", s.requireFresh(s.handleGroupDelete))
	mux.HandleFunc("POST /api/admin/shop/groups/{id}/members", s.requireFresh(s.handleGroupMembers))
	mux.HandleFunc("POST /api/admin/shop/groups/{id}/members/remove", s.requireFresh(s.handleGroupMembers))
	mux.HandleFunc("GET /api/admin/shop/levels", s.requireAuth(true, s.handleLevels))
	mux.HandleFunc("PUT /api/admin/shop/levels", s.requireFresh(s.handleLevelsSave))
	mux.HandleFunc("PUT /api/admin/shop/levels/open", s.requireFresh(s.handleLevelsOpen))
	mux.HandleFunc("PUT /api/admin/shop/levels/products/{id}", s.requireFresh(s.handleLevelPrices))
	mux.HandleFunc("PUT /api/admin/shop/levels/users/{id}", s.requireFresh(s.handleUserLevel))
	mux.HandleFunc("GET /api/admin/shop/coupons", s.requireAuth(true, s.handleCoupons))
	mux.HandleFunc("PUT /api/admin/shop/coupons/open", s.requireFresh(s.handleCouponsOpen))
	mux.HandleFunc("POST /api/admin/shop/coupons/limits", s.requireAuth(true, s.handleCouponLimits))
	mux.HandleFunc("POST /api/admin/shop/coupons/give", s.requireFresh(s.handleCouponsGive))
	mux.HandleFunc("POST /api/admin/shop/coupons/take", s.requireFresh(s.handleCouponTake))
	mux.HandleFunc("POST /api/admin/shop/coupons/kinds", s.requireFresh(s.handleCouponKindSave))
	mux.HandleFunc("GET /api/admin/shop/coupons/kinds/{id}", s.requireAuth(true, s.handleCouponKind))
	mux.HandleFunc("PUT /api/admin/shop/coupons/kinds/{id}", s.requireFresh(s.handleCouponKindSave))
	mux.HandleFunc("POST /api/admin/shop/coupons/kinds/{id}/stop", s.requireFresh(s.handleCouponKindStop))
}

func (s *Server) wakeShop() {
	select {
	case s.shopWake <- struct{}{}:
	default:
	}
}

// reply finishes a handler that only has a result or an error.
func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func pageArgs(r *http.Request) (before int64, limit int) {
	before, _ = strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 50
	}
	return max(before, 0), limit
}

// --- Users ---

func (s *Server) handleShop(w http.ResponseWriter, r *http.Request, a authCtx) {
	v, err := s.store.Shop(a.tenantID)
	v.Wallet.Owed = 0
	out := map[string]any{"products": v.Products, "wallet": v.Wallet, "lastOrder": v.LastOrder, "paused": v.Settings.Paused,
		"canTopup": s.pay != nil, "topupMin": v.Settings.TopupMin, "topupMax": v.Settings.TopupMax}
	if v.Level != nil {
		out["level"] = v.Level
	}
	if v.Coupons != nil {
		out["coupons"] = v.Coupons
	}
	for name, on := range map[string]bool{"redeem": v.Redeem, "gifts": v.Gifts, "giftCodes": v.GiftCodes, "hasTeams": v.HasTeams} {
		if on {
			out[name] = true
		}
	}
	if v.Invite != nil {
		out["invite"] = v.Invite
	}
	if len(v.Teams) > 0 {
		out["teams"] = v.Teams
	}
	reply(w, out, err)
}

func (s *Server) handleOrders(w http.ResponseWriter, r *http.Request, a authCtx) {
	before, limit := pageArgs(r)
	orders, next, err := s.store.Orders(a.tenantID, r.URL.Query().Get("status"), before, limit)
	reply(w, map[string]any{"orders": orders, "next": next}, err)
}

func (s *Server) handleOrderPlace(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in store.OrderRequest
	if !decodeStrictJSON(w, r, &in, "请重新选择商品") {
		return
	}
	if !s.admit(w, "下单过于频繁，请稍后再试", usageQuota{"order:" + a.tenantID, 10, time.Minute}) {
		return
	}
	// Only a coupon can make the provider be asked: an unpaid payment may have it.
	v, err := s.checkout(r.Context(), store.Buyer{Tenant: a.tenantID}, store.Checkout{Idem: in.Idem, Buy: &in})
	if err == nil && v.Order == nil {
		err = errPaymentArrived
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	o := *v.Order
	o.TenantID, o.GroupName = "", ""
	reply(w, o, nil)
}

func (s *Server) handleOrderCancel(w http.ResponseWriter, r *http.Request, a authCtx) {
	err := s.store.CancelOrder(r.PathValue("id"), a.tenantID, a.actor(), "")
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleOrderHelp(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Text string `json:"text"`
	}
	if !decodeStrictJSON(w, r, &in, "请填写遇到的问题") {
		return
	}
	if !s.admit(w, "提交过于频繁，请稍后再试", usageQuota{"help:" + a.tenantID, 10, time.Hour}) {
		return
	}
	err := s.store.RequestHelp(r.PathValue("id"), a.tenantID, in.Text)
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleWallet(w http.ResponseWriter, r *http.Request, a authCtx) {
	before, limit := pageArgs(r)
	wallet, err := s.store.Wallet(a.tenantID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	entries, err := s.store.WalletEntries(a.tenantID, before, limit)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	for i := range entries {
		entries[i].TenantID, entries[i].Actor = "", ""
	}
	topups, err := s.store.Topups(a.tenantID, false, 0, 10)
	reply(w, map[string]any{"wallet": wallet, "entries": entries, "topups": topups}, err)
}

func (s *Server) handleTopupCreate(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Amount int64  `json:"amount"`
		Idem   string `json:"idem"`
		// Buy orders a product as soon as the payment has arrived.
		Buy *struct {
			ProductID string          `json:"productId"`
			ParentID  string          `json:"parentId"`
			Price     int64           `json:"price"`
			Seen      *store.SeenShop `json:"seen"`
			Coupon    string          `json:"coupon"`
			// Team is there for a place in a team, with a code if it is not a new one.
			Team *struct {
				Code  string `json:"code"`
				Offer int64  `json:"offer"`
			} `json:"team"`
		} `json:"buy"`
	}
	if !decodeStrictJSON(w, r, &in, "请填写充值金额") {
		return
	}
	if s.pay == nil {
		writeCode(w, http.StatusConflict, "topup_unavailable", "暂未开通在线充值，请联系管理员")
		return
	}
	if !s.admit(w, "充值过于频繁，请稍后再试", usageQuota{"topup:" + a.tenantID, 10, 10 * time.Minute}) {
		return
	}
	c := store.Checkout{Idem: in.Idem, Amount: in.Amount}
	if b := in.Buy; b != nil {
		c.Buy = &store.OrderRequest{ProductID: b.ProductID, ParentID: b.ParentID, Price: b.Price, Seen: b.Seen, Coupon: b.Coupon}
		if b.Team != nil {
			c.Buy.Team = &store.TeamClaim{Code: b.Team.Code, Offer: b.Team.Offer}
		}
	}
	if in.Amount <= 0 {
		writeErr(w, http.StatusBadRequest, "请填写充值金额")
		return
	}
	v, err := s.checkout(r.Context(), store.Buyer{Tenant: a.tenantID}, c)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	v.Topup.TenantID = ""
	reply(w, map[string]any{"topup": v.Topup, "payUrl": "/pay/" + v.Topup.No}, nil)
}

// errPaymentArrived answers an order that is not made, because a payment which has
// the same coupon turned out to be paid.
var errPaymentArrived = &store.CodedError{Code: "payment_arrived", Err: fmt.Errorf("%w: 另一笔付款刚刚到账，请看过订单再选择", store.ErrConflict)}

var errPaymentUnclear = &store.CodedError{Code: "payment_unclear", Err: fmt.Errorf("%w: 上一笔付款暂时无法核对，请稍后再试", store.ErrConflict)}

// checkout pays or prepares a payment. Before a payment takes the place of an
// unpaid one, the provider says whether somebody has just paid that. Then it
// buys what it was made for, and is the answer: there is no new one.
func (s *Server) checkout(ctx context.Context, b store.Buyer, c store.Checkout) (store.CheckoutResult, error) {
	tries := 3 // another computer may open one meanwhile
	if c.Buy != nil && c.Buy.Coupon != "" {
		tries++ // and one can have the coupon
	}
	for range tries {
		v, err := s.store.Checkout(b, zpay.Provider, c)
		var open *store.OpenPaymentError
		if !errors.As(err, &open) {
			return s.checkedOut(v, err)
		}
		if s.pay == nil { // it was opened before payments were switched off
			return store.CheckoutResult{}, errPaymentUnclear
		}
		if c.Checked != nil {
			c.Asked = append(c.Asked, c.Checked.No)
		}
		switch p, err := s.pay.Query(ctx, open.No); {
		case err == nil && p.Paid:
			if _, err = s.creditFor(p, c.Note(b)); err != nil {
				return store.CheckoutResult{}, err
			}
			continue // the request has its answer now
		case err != nil && (open.ByCode || !errors.Is(err, zpay.ErrUnknown)):
			// A page that nobody opened is unknown to the provider. A code is not: it
			// answers "not paid", so anything else is no answer.
			return store.CheckoutResult{}, errPaymentUnclear
		}
		c.Checked = open
	}
	return store.CheckoutResult{}, errPaymentUnclear
}

func (s *Server) checkedOut(v store.CheckoutResult, err error) (store.CheckoutResult, error) {
	if err == nil && v.Team != nil && v.Team.Status == store.TeamDone {
		// The orders are there. Whoever was last sees the account right away.
		if err := s.store.DispatchShop(); err != nil {
			s.shopProblem("自动交付失败", err)
		}
	}
	if err == nil && (v.Order != nil || v.Team != nil) {
		s.wakeShop()
	}
	return v, err
}

func (s *Server) handleTopup(w http.ResponseWriter, r *http.Request, a authCtx) {
	t, err := s.store.Topup(r.PathValue("no"), a.tenantID)
	t.TenantID, t.Problem = "", ""
	reply(w, t, err)
}

// handleTopupCheck lets a user who has paid skip the wait for a notice.
func (s *Server) handleTopupCheck(w http.ResponseWriter, r *http.Request, a authCtx) {
	if s.askAboutTopup(w, r, a.tenantID) {
		s.handleTopup(w, r, a)
	}
}

func (s *Server) askAboutTopup(w http.ResponseWriter, r *http.Request, tenant string) bool {
	no := r.PathValue("no")
	ask, err := s.store.ClaimTopupCheck(no, tenant)
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if ask && s.pay != nil {
		if p, err := s.pay.Query(r.Context(), no); err == nil && p.Paid {
			if _, err := s.credit(p); err != nil {
				log.Printf("充值单 %s 入账失败: %s", no, oauth.SanitizeError(err))
			}
		}
	}
	return true
}

func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request, a authCtx) {
	v, err := s.store.Invite(a.tenantID)
	reply(w, v, err)
}

// --- Payment pages and notices ---

var payPage = template.Must(template.New("pay").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>前往支付宝 · Oliver ACCTS</title><link rel="icon" href="/favicon.svg"><link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/pay.css"></head>
<body class="pay"><main class="pay__card"><h1>{{if .Action}}正在打开支付宝{{else}}{{.Message}}{{end}}</h1>
{{if .Action}}<p>{{if .Buy}}购买「{{.Buy}}」，支付{{else}}充值金额{{end}} <strong>¥{{.Amount}}</strong></p>
<form id="pay-form" method="post" action="{{.Action}}">{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
<button class="btn btn--primary" type="submit">继续付款</button></form>
<p class="muted">没有自动跳转时，请点击「继续付款」。{{if .Buy}}付款后会自动下单，可以关闭此页面，回到原页面查看订单。{{else}}付款后可以关闭此页面，回到原页面查看余额。{{end}}</p>
<script src="/pay.js"></script>{{else}}<p><a href="/">返回首页</a></p>{{end}}</main></body></html>`))

func (s *Server) renderPay(w http.ResponseWriter, status int, v map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = payPage.Execute(w, v)
}

func (s *Server) handlePayPage(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) { s.renderPay(w, status, map[string]any{"Message": msg}) }
	tenant := ""
	// The link of a client opens this one payment, without a session.
	if k := r.URL.Query().Get("k"); k != "" {
		if !hmac.Equal([]byte(k), []byte(s.payKey(r.PathValue("no")))) {
			fail(http.StatusNotFound, "付款链接无效，请回到客户端重新发起")
			return
		}
	} else {
		c, err := r.Cookie(sessionCookieName)
		if err == nil {
			_, tenant, _, err = s.store.LookupSession(s.sessionHash(c.Value))
		}
		if err != nil || tenant == "" {
			fail(http.StatusUnauthorized, "请先登录，再重新打开付款页面")
			return
		}
	}
	t, err := s.store.Topup(r.PathValue("no"), tenant)
	switch {
	case err != nil || s.pay == nil:
		fail(http.StatusNotFound, "充值单不存在")
	case t.Status == store.TopupPaid:
		fail(http.StatusOK, "这笔充值已经到账")
	case t.ByCode:
		fail(http.StatusOK, "请在客户端扫码付款")
	case t.Status != store.TopupPending || t.ExpiresAt <= store.FormatTime(s.store.Now().Unix()):
		fail(http.StatusOK, "充值单已超时，请重新发起充值")
	default:
		action, fields := s.pay.Form(t.No, topupTitle, t.Amount)
		// Only this page may submit a form elsewhere. The gateway forwards to
		// the wallet's own hosts, which the browser checks as well.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action https:")
		buy := ""
		if t.Purchase != nil {
			buy = t.Purchase.Name
		}
		s.renderPay(w, http.StatusOK, map[string]any{"Action": action, "Fields": fields, "Amount": store.Yuan(t.Amount), "Buy": buy})
	}
}

// The browser returns from another site without its session cookie, so this
// page knows nothing and claims nothing.
func (s *Server) handlePayResult(w http.ResponseWriter, r *http.Request) {
	s.renderPay(w, http.StatusOK, map[string]any{"Message": "付款已提交，到账情况请回到原页面查看"})
}

func (s *Server) handleZPayNotice(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	answer := func(status int, text string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(text))
	}
	if s.pay == nil || r.ParseForm() != nil {
		answer(http.StatusNotFound, "fail")
		return
	}
	p, err := s.pay.Verify(r.Form)
	if err != nil {
		answer(http.StatusBadRequest, "fail")
		return
	}
	if !store.IsTopupNo(p.No) {
		// Not a number this site hands out.
		_ = s.store.Alert("payment_foreign", p.No, "收到不属于本站的支付通知，未入账")
		answer(http.StatusNotFound, "fail")
		return
	}
	if set, err := s.store.ShopSettings(); err != nil || set.Paused {
		answer(http.StatusServiceUnavailable, "fail") // asked about again after maintenance
		return
	}
	known, err := s.store.Topup(p.No, "")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = s.store.Alert("payment_unknown", p.No, "收到付款但找不到充值单，请核对")
		}
		answer(http.StatusNotFound, "fail")
		return
	}
	if known.ProviderNo != p.TradeNo || known.PaidAt == "" {
		// Ask back, so a leaked key alone cannot create money.
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		q, err := s.pay.Query(ctx, p.No)
		if err != nil || !q.Paid || q.TradeNo != p.TradeNo || q.Amount != p.Amount {
			answer(http.StatusServiceUnavailable, "fail")
			return
		}
		if _, err = s.credit(q); err != nil {
			answer(http.StatusConflict, "fail")
			return
		}
	}
	answer(http.StatusOK, "success")
}

func (s *Server) credit(p zpay.Payment) (bool, error) { return s.creditFor(p, nil) }

func (s *Server) creditFor(p zpay.Payment, r *store.RequestNote) (bool, error) {
	ok, err := s.store.CreditTopup(store.Payment{No: p.No, Provider: zpay.Provider, ProviderNo: p.TradeNo, Amount: p.Amount, For: r})
	var c *store.CodedError
	if errors.As(err, &c) && c.Code == "payment_mismatch" {
		_ = s.store.Alert("payment_mismatch", p.No, cleanErrMsg(err))
	}
	if ok {
		// The payment stands whatever becomes of the order.
		s.settlePurchases()
	}
	return ok, err
}

func (s *Server) settlePurchases() {
	if err := s.store.SettlePurchases(); err != nil {
		s.shopProblem("付款后自动下单失败", err)
	}
	if err := s.store.SettleTeamPayments(); err != nil {
		s.shopProblem("付款后自动参团失败", err)
	}
	s.wakeShop()
}

// --- Background work ---

// RunShop delivers waiting orders, settles rebates and asks the provider
// about payments whose notice has not arrived.
func (s *Server) RunShop(ctx context.Context) {
	defer s.errors.RecoverGo("shop")
	if err := s.store.RecheckAllTopups(); err != nil {
		s.shopProblem("无法安排充值核对", err)
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var passed, pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.shopWake:
		}
		if err := s.store.SettlePurchases(); err != nil {
			s.shopProblem("付款后自动下单失败", err)
		}
		if err := s.store.SettleTeamPayments(); err != nil {
			s.shopProblem("付款后自动参团失败", err)
		}
		if err := s.store.SettleTeams(); err != nil {
			s.shopProblem("拼团到期退款失败", err)
		}
		if err := s.store.DispatchShop(); err != nil {
			s.shopProblem("自动交付失败", err)
		}
		if time.Since(passed) >= 30*time.Second {
			passed = time.Now()
			if err := s.store.ShopPass(); err != nil {
				s.shopProblem("订单到期或返利处理失败", err)
			}
			if bad, err := s.store.WalletMismatches(); err == nil && len(bad) > 0 {
				_ = s.store.Alert("wallet_mismatch", bad[0], "钱包余额与流水不一致，共 "+strconv.Itoa(len(bad))+" 人")
			}
			s.checkTopups(ctx)
		}
		if time.Since(pruned) >= time.Hour {
			pruned = time.Now()
			if err := s.store.PruneAuth(); err != nil {
				s.shopProblem("清理登录记录失败", err)
			}
		}
	}
}

func (s *Server) shopProblem(msg string, err error) {
	s.errors.Record(context.Background(), "error", "shop", msg+": "+oauth.SanitizeError(err), nil)
}

func (s *Server) checkTopups(ctx context.Context) {
	if s.pay == nil {
		return
	}
	due, err := s.store.DueTopups(20)
	if err != nil {
		s.shopProblem("读取待核对充值失败", err)
		return
	}
	for _, t := range due {
		if ctx.Err() != nil {
			return
		}
		if err := s.checkTopup(ctx, t); err != nil {
			s.shopProblem("核对充值单失败", err)
		}
	}
}

func (s *Server) checkTopup(ctx context.Context, t store.Topup) error {
	p, err := s.pay.Query(ctx, t.No)
	switch {
	case errors.Is(err, zpay.ErrUnknown) && t.PaidAt == "":
		return s.store.TopupChecked(t, "") // the payment page was never used
	case errors.Is(err, zpay.ErrUnclear):
		return s.store.RetryTopupCheck(t)
	case err != nil:
		_ = s.store.Alert("payment_mismatch", t.No, "已入账的充值单在支付通道查不到")
		return s.store.TopupChecked(t, "已入账，但支付通道查不到这笔付款")
	case t.PaidAt == "" && p.Paid:
		if _, err = s.credit(p); err != nil {
			var c *store.CodedError
			if errors.As(err, &c) {
				return s.store.TopupChecked(t, cleanErrMsg(err))
			}
		}
		return err
	case t.PaidAt != "" && (!p.Paid || p.Amount != t.Amount || p.TradeNo != t.ProviderNo):
		_ = s.store.Alert("payment_mismatch", t.No, "次日对账与支付通道不一致")
		return s.store.TopupChecked(t, "次日对账与支付通道不一致")
	}
	return s.store.TopupChecked(t, "")
}

// --- Administrator ---

func (s *Server) handleShopAdmin(w http.ResponseWriter, r *http.Request, _ authCtx) {
	now := s.store.Now()
	zone := time.FixedZone("CST", 8*3600)
	local := now.In(zone)
	overview, err := s.store.ShopOverview(time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, zone).Unix())
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	products, err := s.store.Products(true)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	set, err := s.store.ShopSettings()
	reply(w, map[string]any{"overview": overview, "products": products, "settings": set, "canTopup": s.pay != nil}, err)
}

func (s *Server) handleShopSettings(w http.ResponseWriter, r *http.Request, a authCtx) {
	before, err := s.store.ShopSettings()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	in := before // a page from before an update does not send every field
	if !decodeStrictJSON(w, r, &in, "请检查商店设置") {
		return
	}
	err = s.store.SaveShopSettings(in, a.actor())
	if err == nil && before.Paused && !in.Paused {
		// Notices were turned away during maintenance.
		err = s.store.RecheckAllTopups()
	}
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleProductSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		store.Product
		KeepOldPrice bool `json:"keepOldPrice"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查商品信息") {
		return
	}
	id, err := s.store.SaveProduct(in.Product, in.KeepOldPrice, a.actor())
	reply(w, map[string]string{"id": id}, err)
}

func (s *Server) handleProductDelete(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Version int64 `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新后重试") {
		return
	}
	err := s.store.DeleteProduct(r.PathValue("id"), in.Version, a.actor())
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleAdminOrders(w http.ResponseWriter, r *http.Request, _ authCtx) {
	before, limit := pageArgs(r)
	orders, next, err := s.store.Orders(r.URL.Query().Get("tenant"), r.URL.Query().Get("status"), before, limit)
	reply(w, map[string]any{"orders": orders, "next": next}, err)
}

func (s *Server) handleAdminOrder(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := r.PathValue("id")
	events, err := s.store.OrderEvents(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	out := map[string]any{"events": events}
	if x, err := s.store.OrderExclusion(id); err != nil {
		writeStoreErr(w, err)
		return
	} else if x != nil {
		out["exclusion"] = x
	}
	if quote, err := s.store.OrderQuote(id); err != nil {
		writeStoreErr(w, err)
		return
	} else if quote != nil {
		out["price"] = quote
	}
	if gift, err := s.store.OrderGift(id); err != nil {
		writeStoreErr(w, err)
		return
	} else if gift != nil {
		out["gift"] = gift
	}
	if quote, err := s.store.RefundQuote(id); err == nil {
		out["refund"] = quote
	} else if errors.Is(err, store.ErrNotFound) {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleOrderAction(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Note   string `json:"note"`
		HelpNo int64  `json:"helpNo"` // answer only
		CardID string `json:"cardId"` // reissue only
		// Unused reissues only a card that nobody has signed in to by now.
		Unused bool `json:"unused"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查处理说明") {
		return
	}
	if len([]rune(in.Note)) > 200 {
		writeErr(w, http.StatusBadRequest, "处理说明最多 200 个字符")
		return
	}
	id, actor := r.PathValue("id"), a.actor()
	var v any = map[string]bool{"ok": true}
	var err error
	switch pathTail(r.URL.Path) {
	case "answer":
		err = s.store.AnswerHelp(id, in.HelpNo, in.Note, actor)
	case "complete":
		err = s.store.CompleteOrder(id, in.Note, actor)
	case "reissue":
		again := s.store.ReissueOrder
		if in.Unused {
			if again = s.store.ReissueUnused; s.signins.busy(in.CardID, true, s.store.Now()) {
				writeCodedErr(w, http.StatusConflict, "code_given", "验证码刚填好，请稍后再看", nil)
				return
			}
		}
		if err = again(id, in.CardID, in.Note, actor); err == nil {
			s.signins.end(func(_ string, f signinFlow) bool { return f.card == in.CardID })
		}
	case "cover":
		err = s.store.CoverOrder(id, actor)
	case "cancel":
		err = s.store.CancelOrder(id, "", actor, in.Note)
	case "refund":
		v, err = s.store.RefundOrder(id, in.Note, actor)
	}
	if err == nil {
		s.wakeShop()
	}
	reply(w, v, err)
}

func pathTail(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

func (s *Server) handleAdminWallet(w http.ResponseWriter, r *http.Request, _ authCtx) {
	before, limit := pageArgs(r)
	id := r.PathValue("id")
	wallet, err := s.store.Wallet(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	entries, err := s.store.WalletEntries(id, before, limit)
	reply(w, map[string]any{"wallet": wallet, "entries": entries}, err)
}

const largeAdjust = 100_000

func (s *Server) handleWalletAdjust(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Cash   int64  `json:"cash"`
		Bonus  int64  `json:"bonus"`
		Reason string `json:"reason"`
		Idem   string `json:"idem"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查调整金额和原因") {
		return
	}
	id := r.PathValue("id")
	wallet, err := s.store.AdjustWallet(id, in.Cash, in.Bonus, in.Reason, in.Idem, a.actor())
	if err == nil && in.Cash+in.Bonus >= largeAdjust {
		_ = s.store.Alert("large_adjust", id, "手动加款 "+store.Yuan(in.Cash+in.Bonus)+" 元，操作人 "+a.actor())
	}
	reply(w, wallet, err)
}

func (s *Server) handleAdminEntries(w http.ResponseWriter, r *http.Request, _ authCtx) {
	before, limit := pageArgs(r)
	entries, err := s.store.WalletEntries("", before, limit)
	reply(w, map[string]any{"entries": entries}, err)
}

func (s *Server) handleAdminTopups(w http.ResponseWriter, r *http.Request, _ authCtx) {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	_, limit := pageArgs(r)
	list, err := s.store.Topups("", r.URL.Query().Get("attention") == "1", max(offset, 0), limit)
	reply(w, map[string]any{"topups": list}, err)
}

func (s *Server) handleTopupRefund(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Reason string `json:"reason"`
	}
	if !decodeStrictJSON(w, r, &in, "请填写退款原因") {
		return
	}
	if s.pay == nil {
		writeErr(w, http.StatusConflict, "支付通道未配置，不能原路退款")
		return
	}
	no, actor := r.PathValue("no"), a.actor()
	t, err := s.store.BeginTopupRefund(no, in.Reason, actor)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// Once asked, the answer has to be recorded even if the browser leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
	defer cancel()
	switch err = s.pay.Refund(ctx, no, t.Amount); {
	case err == nil:
		err = s.store.FinishTopupRefund(no, true, "支付通道已退款", actor)
		reply(w, map[string]string{"status": store.TopupRefunded}, err)
	case errors.Is(err, zpay.ErrRefused):
		if err = s.store.FinishTopupRefund(no, false, "支付通道拒绝退款", actor); err != nil {
			writeStoreErr(w, err)
			return
		}
		writeCode(w, http.StatusConflict, "refund_refused", "支付通道拒绝了退款，金额已退回用户余额")
	default:
		// Never repeat the request. A person compares with the provider first.
		_ = s.store.Alert("refund_unclear", no, "退款结果不明确，请到支付后台核对后确认")
		writeJSON(w, http.StatusOK, map[string]string{"status": store.TopupRefunding})
	}
}

func (s *Server) handleTopupRefundResult(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Refunded *bool `json:"refunded"`
	}
	if !decodeStrictJSON(w, r, &in, "请选择退款结果") {
		return
	}
	if in.Refunded == nil {
		writeErr(w, http.StatusBadRequest, "请选择退款结果")
		return
	}
	err := s.store.FinishTopupRefund(r.PathValue("no"), *in.Refunded, "管理员核对后确认", a.actor())
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleInvites(w http.ResponseWriter, r *http.Request, _ authCtx) {
	list, err := s.store.InviteCodes()
	reply(w, map[string]any{"invites": list}, err)
}

func (s *Server) handleInviteSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		store.InviteInput
		Enabled *bool `json:"enabled"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查邀请码设置") {
		return
	}
	if in.PriceGroup != "" && !s.fresh(w, a) {
		return
	}
	if code := r.PathValue("code"); code != "" {
		err := s.store.UpdateInvite(code, in.InviteInput, in.Enabled == nil || *in.Enabled, a.actor())
		reply(w, map[string]string{"code": code}, err)
		return
	}
	code, err := s.store.CreateInvite(in.InviteInput, a.actor())
	reply(w, map[string]string{"code": code}, err)
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request, _ authCtx) {
	list, err := s.store.PriceGroups()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	members, err := s.store.GroupsOfUsers()
	reply(w, map[string]any{"groups": list, "users": members}, err)
}

func (s *Server) handleGroupSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in store.PriceGroup
	if !decodeStrictJSON(w, r, &in, "请检查价格组") {
		return
	}
	id, err := s.store.SavePriceGroup(in, a.actor())
	reply(w, map[string]string{"id": id}, err)
}

func (s *Server) handleGroupDelete(w http.ResponseWriter, r *http.Request, a authCtx) {
	err := s.store.DeletePriceGroup(r.PathValue("id"), a.actor())
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleGroupMembers(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in store.GroupMembers
	if !decodeStrict(w, r, &in, "请选择用户", 256<<10) {
		return
	}
	var n int64
	var err error
	if pathTail(r.URL.Path) == "remove" {
		n, err = s.store.RemoveGroupMembers(r.PathValue("id"), in.IDs, a.actor())
	} else {
		n, err = s.store.AddGroupMembers(r.PathValue("id"), in, a.actor())
	}
	reply(w, map[string]int64{"changed": n}, err)
}
