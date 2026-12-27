package server

import (
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerGiftRoutes(mux *http.ServeMux, user func(func(http.ResponseWriter, *http.Request, authCtx)) http.HandlerFunc) {
	mux.HandleFunc("GET /gift", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/gift/", http.StatusFound) })
	mux.HandleFunc("GET /gift/{$}", s.handleGiftPage)
	// For somebody who has a code and no account yet.
	mux.HandleFunc("GET /api/gift", s.handleGiftsOpen)
	mux.HandleFunc("POST /api/gift/look", s.handleGiftLook)
	mux.HandleFunc("POST /api/gift/cover", s.handleGiftCover)

	mux.HandleFunc("GET /api/shop/gifts", user(s.handleGifts))
	mux.HandleFunc("POST /api/shop/gifts", user(s.handleGiftBuy))
	mux.HandleFunc("POST /api/shop/gifts/{id}/return", user(s.handleGiftReturn))
	mux.HandleFunc("POST /api/shop/gifts/{id}/card", user(s.handleEditGiftCard))

	mux.HandleFunc("POST /api/gift/report", s.handleReportGiftCard)
	mux.HandleFunc("POST /api/admin/shop/gifts/sold/{id}/card", s.requireFresh(s.handleReviewGiftCard))
	mux.HandleFunc("GET /api/admin/shop/gifts", s.requireAuth(true, s.handleGiftAdmin))
	mux.HandleFunc("PUT /api/admin/shop/gifts/open", s.requireFresh(s.handleGiftsOpenSave))
	mux.HandleFunc("GET /api/admin/shop/gifts/sold", s.requireAuth(true, s.handleGiftsSold))
	mux.HandleFunc("POST /api/admin/shop/gifts/sold/{id}/return", s.requireFresh(s.handleGiftReturnFor))
	mux.HandleFunc("POST /api/admin/shop/gifts/batches", s.requireFresh(s.handleGiftsMake))
	mux.HandleFunc("GET /api/admin/shop/gifts/batches/{id}", s.requireAuth(true, s.handleGiftBatch))
	mux.HandleFunc("POST /api/admin/shop/gifts/batches/{id}/export", s.requireFresh(s.handleGiftsExport))
	mux.HandleFunc("PUT /api/admin/shop/gifts/batches/{id}/disabled", s.requireFresh(s.handleGiftDisable(s.store.DisableGifts)))
	mux.HandleFunc("PUT /api/admin/shop/gifts/codes/{id}/disabled", s.requireFresh(s.handleGiftDisable(s.store.DisableGift)))
}

// giftPage is all that chat programs see of a gift link: they do not get what is
// behind its #. So it says the same for every gift. Its script reads the code.
var giftPage = template.Must(template.New("gift").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex">
<title>你收到一份礼物</title><meta name="description" content="打开就能领取"><meta property="og:type" content="website"><meta property="og:site_name" content="Oliver ACCTS">
<meta property="og:title" content="你收到一份礼物"><meta property="og:description" content="打开就能领取">{{with .}}<meta property="og:url" content="{{.}}/gift/"><meta property="og:image" content="{{.}}/gift.png"><meta property="og:image:width" content="1200"><meta property="og:image:height" content="630"><meta name="twitter:card" content="summary_large_image">{{end}}
<link rel="icon" href="/favicon.svg"><link rel="stylesheet" href="/styles.css"><link rel="stylesheet" href="/gift-card.css"><script type="module" src="/gift.js"></script></head>
<body class="parcel"><main><h1 class="is-late">你收到一份礼物</h1><noscript><p>请换一个浏览器打开这个链接。</p></noscript></main></body></html>`))

func (s *Server) handleGiftPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex")
	_ = giftPage.Execute(w, strings.TrimSuffix(s.publicURL, "/"))
}

// guess runs try under the limits for wrong codes. Only a wrong code counts, and
// only if there is any code that could be right: sign-ups from the same place share
// the limit and must not suffer before. A right one takes up nothing at any moment, so
// many people behind one address can open a link at once.
func (s *Server) guess(w http.ResponseWriter, keys []string, there bool, tenant string, try func() (any, error)) {
	if !there {
		keys = nil
	}
	v, wait, err := s.guessed(keys, try)
	if wait == 0 {
		reply(w, v, err)
		return
	}
	if known, err := s.store.GiftsKnown(); err == nil && known {
		_ = s.store.Alert("gift_guessing", tenant, "有人反复输错礼品码或口令，已暂停一小时内的尝试")
	}
	tooMany(w, wait)
}

// guessed tries one code after the other: whoever sends many at once gets no more
// answers than the limit allows. Sign-ups count on their own. If they have used up
// the limit meanwhile, a wrong code is not told apart from one that was not tried.
func (s *Server) guessed(keys []string, try func() (any, error)) (v any, wait int64, err error) {
	if len(keys) > 0 {
		s.guessing.Lock()
		defer s.guessing.Unlock()
	}
	for _, key := range keys {
		if wait, err = s.store.Held(key, inviteGuesses, time.Hour); err != nil || wait > 0 {
			return nil, wait, err
		}
	}
	v, err = try()
	if !store.IsCodeError(err) && !store.IsInviteError(err) {
		return v, 0, err
	}
	for _, key := range keys {
		late, failed := s.store.Hit(key, inviteGuesses, time.Hour)
		if failed != nil {
			return nil, 0, failed
		}
		wait = max(wait, late)
	}
	return v, wait, err
}

// ---------- without an account ----------

func (s *Server) handleGiftsOpen(w http.ResponseWriter, _ *http.Request) {
	open, err := s.store.GiftsToRedeem()
	reply(w, map[string]bool{"open": open}, err)
}

func (s *Server) giftGuess(w http.ResponseWriter, r *http.Request, try func(code string) (any, error)) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入礼品码") {
		return
	}
	known, err := s.store.GiftsKnown()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.guess(w, []string{"invite:" + s.loginSource(r)}, known, "", func() (any, error) { return try(in.Code) })
}

func (s *Server) handleGiftLook(w http.ResponseWriter, r *http.Request) {
	s.giftGuess(w, r, func(code string) (any, error) { return s.store.LookGift("", code) })
}

func (s *Server) handleGiftCover(w http.ResponseWriter, r *http.Request) {
	s.giftGuess(w, r, func(code string) (any, error) { return s.store.CoverOfGift(code) })
}

// ---------- for the user ----------

func (s *Server) handleGifts(w http.ResponseWriter, _ *http.Request, a authCtx) {
	list, err := s.store.Gifts(a.tenantID)
	reply(w, map[string]any{"gifts": list}, err)
}

func (s *Server) handleGiftBuy(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ProductID string          `json:"productId"`
		Price     int64           `json:"price"`
		Idem      string          `json:"idem"`
		Seen      *store.SeenShop `json:"seen"`
		Card      *store.GiftCard `json:"card"`
	}
	if !decodeStrictJSON(w, r, &in, "请重新选择商品") {
		return
	}
	if !s.admit(w, "下单过于频繁，请稍后再试", usageQuota{"order:" + a.tenantID, 10, time.Minute}) {
		return
	}
	v, err := s.store.BuyGift(store.Buyer{Tenant: a.tenantID}, store.GiftRequest{ProductID: in.ProductID, Price: in.Price, Idem: in.Idem, Seen: in.Seen, Card: in.Card})
	reply(w, v, err)
}

func (s *Server) handleGiftReturn(w http.ResponseWriter, r *http.Request, a authCtx) {
	reply(w, map[string]bool{"ok": true}, s.store.ReturnGift(r.PathValue("id"), a.tenantID, a.actor()))
}

// ---------- for the administrator ----------

func (s *Server) handleGiftAdmin(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.GiftAdmin()
	reply(w, v, err)
}

func (s *Server) handleGiftsOpenSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Open    *int64 `json:"open"`
		Version *int64 `json:"version"` // of GiftAdmin, as in the others
	}
	if !decodeStrictJSON(w, r, &in, "请选择对谁开放") || !complete(w, in.Open != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.OpenGifts(*in.Open, *in.Version, a.actor()))
}

func (s *Server) handleGiftsSold(w http.ResponseWriter, r *http.Request, _ authCtx) {
	before, limit := pageArgs(r)
	list, err := s.store.SoldGifts(before, limit)
	reply(w, map[string]any{"gifts": list}, err)
}

func (s *Server) handleGiftReturnFor(w http.ResponseWriter, r *http.Request, a authCtx) {
	reply(w, map[string]bool{"ok": true}, s.store.ReturnGift(r.PathValue("id"), "", a.actor()))
}

func (s *Server) handleGiftsMake(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ProductID *string `json:"productId"`
		Count     *int64  `json:"count"`
		Note      *string `json:"note"`
		Idem      string  `json:"idem"`
		Version   *int64  `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查礼品码") || !complete(w, in.ProductID != nil && in.Count != nil && in.Note != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.MakeGifts(store.GiftBatchInput{ProductID: *in.ProductID, Count: *in.Count, Note: *in.Note, Idem: in.Idem}, *in.Version, a.actor()))
}

func (s *Server) handleGiftBatch(w http.ResponseWriter, r *http.Request, _ authCtx) {
	list, err := s.store.GiftsOfBatch(r.PathValue("id"))
	reply(w, map[string]any{"gifts": list}, err)
}

func (s *Server) handleGiftsExport(w http.ResponseWriter, r *http.Request, a authCtx) {
	note, codes, err := s.store.ExportGifts(r.PathValue("id"), a.actor())
	reply(w, map[string]any{"note": note, "codes": codes}, err)
}

func (s *Server) handleGiftDisable(save func(id string, off bool, version int64, actor string) error) func(http.ResponseWriter, *http.Request, authCtx) {
	return func(w http.ResponseWriter, r *http.Request, a authCtx) {
		var in struct {
			Disabled *bool  `json:"disabled"`
			Version  *int64 `json:"version"`
		}
		if !decodeStrictJSON(w, r, &in, "请刷新页面") || !complete(w, in.Disabled != nil && in.Version != nil) {
			return
		}
		reply(w, map[string]bool{"ok": true}, save(r.PathValue("id"), *in.Disabled, *in.Version, a.actor()))
	}
}

// ---------- the window for every kind of code ----------

// lookCode finds out what a code stands for: a gift, or a coupon.
func (s *Server) lookCode(tenant, code string) (redeemed, error) {
	gift, err := s.store.LookGift(tenant, code)
	if err == nil {
		return redeemed{Kind: redeemGift, Gift: &gift}, nil
	}
	if !store.IsInviteError(err) {
		return redeemed{}, err
	}
	coupon, err := s.store.LookCoupon(tenant, code)
	return redeemed{Kind: redeemCoupon, Coupon: &coupon}, err
}

func (s *Server) takeCode(tenant, code, idem string) (redeemed, error) {
	order, err := s.store.RedeemGift(tenant, code)
	if err == nil {
		s.wakeShop()
		order.TenantID, order.GroupName = "", ""
		return redeemed{Kind: redeemGift, Order: &order}, nil
	}
	if !store.IsInviteError(err) {
		return redeemed{}, err
	}
	coupon, err := s.store.ClaimCoupon(tenant, code, idem)
	return redeemed{Kind: redeemCoupon, Coupon: &coupon}, err
}

func (s *Server) handleEditGiftCard(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Card *store.GiftCard `json:"card"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查贺卡") || !complete(w, in.Card != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.EditGiftCard(a.tenantID, r.PathValue("id"), *in.Card))
}

func (s *Server) handleReportGiftCard(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string         `json:"code"`
		Card store.GiftCard `json:"card"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查贺卡") {
		return
	}
	known, err := s.store.GiftsKnown()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	s.guess(w, []string{"invite:" + s.loginSource(r)}, known, "", func() (any, error) {
		return map[string]bool{"ok": true}, s.store.ReportGiftCard(in.Code, in.Card)
	})
}

func (s *Server) handleReviewGiftCard(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Report string `json:"report"`
		Action string `json:"action"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查投诉") {
		return
	}
	v, err := s.store.ReviewGiftCard(r.PathValue("id"), in.Report, in.Action, a.actor())
	if in.Action == "view" {
		reply(w, v, err)
		return
	}
	reply(w, map[string]bool{"ok": true}, err)
}
