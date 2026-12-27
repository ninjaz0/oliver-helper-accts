package server

import (
	"net/http"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// ---------- for the user ----------

func (s *Server) handleQuote(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ProductID string `json:"productId"`
		Coupon    string `json:"coupon"`
	}
	if !decodeStrictJSON(w, r, &in, "请重新选择商品") {
		return
	}
	v, err := s.store.QuoteCoupon(a.tenantID, in.ProductID, in.Coupon)
	reply(w, v, err)
}

func (s *Server) handleCouponsSeen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SeenCoupons(a.tenantID, in.IDs))
}

// redeemed is what a code stands for. Kind says how to show it: there will be codes
// for other things than coupons.
type redeemed struct {
	Kind   string            `json:"kind"`
	Coupon *store.CouponView `json:"coupon,omitempty"`
}

const redeemCoupon = "coupon"

func (s *Server) handleRedeemLook(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Code string `json:"code"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入兑换码") {
		return
	}
	s.redeem(w, r, a, func() (store.CouponView, error) { return s.store.LookCoupon(a.tenantID, in.Code) })
}

func (s *Server) handleRedeem(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Code string `json:"code"`
		Idem string `json:"idem"`
	}
	if !decodeStrictJSON(w, r, &in, "请输入兑换码") {
		return
	}
	s.redeem(w, r, a, func() (store.CouponView, error) { return s.store.ClaimCoupon(a.tenantID, in.Code, in.Idem) })
}

// redeem limits how often somebody may guess, together with invitations: from one
// place, and by one user from anywhere. Only a wrong code counts.
func (s *Server) redeem(w http.ResponseWriter, r *http.Request, a authCtx, try func() (store.CouponView, error)) {
	keys := []string{"invite:" + s.loginSource(r), "redeem:" + a.tenantID}
	if open, err := s.store.CodesOpen(a.tenantID); err != nil {
		writeStoreErr(w, err)
		return
	} else if !open {
		keys = nil // no code is right, and sign-ups from here must not suffer
	}
	for i, key := range keys {
		wait, err := s.store.Hit(key, inviteGuesses, time.Hour)
		if err == nil && wait == 0 {
			continue
		}
		for _, before := range keys[:i] {
			_ = s.store.Unhit(before)
		}
		if err != nil {
			writeStoreErr(w, err)
		} else {
			tooMany(w, wait)
		}
		return
	}
	v, err := try()
	if !store.IsCodeError(err) {
		for _, key := range keys {
			_ = s.store.Unhit(key)
		}
	}
	reply(w, redeemed{redeemCoupon, &v}, err)
}

// ---------- for the administrator ----------

func (s *Server) handleCoupons(w http.ResponseWriter, _ *http.Request, _ authCtx) {
	v, err := s.store.Coupons()
	reply(w, v, err)
}

func (s *Server) handleCouponKind(w http.ResponseWriter, r *http.Request, _ authCtx) {
	list, err := s.store.CouponsOfKind(r.PathValue("id"))
	reply(w, map[string]any{"coupons": list}, err)
}

func (s *Server) handleCouponsOpen(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		Open    *int64 `json:"open"`
		Version *int64 `json:"version"` // of CouponAdmin, as in the others
	}
	if !decodeStrictJSON(w, r, &in, "请选择对谁开放") || !complete(w, in.Open != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.OpenCoupons(*in.Open, *in.Version, a.actor()))
}

// couponScope says what a coupon is good for. Every product has to be said, a list
// that is missing or empty never means that.
type couponScope struct {
	All      *bool    `json:"all"`
	Products []string `json:"products"`
}

func (c couponScope) complete() bool {
	return c.All != nil && *c.All == (len(c.Products) == 0) && !slices.Contains(c.Products, "")
}

func (s *Server) handleCouponKindSave(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		couponScope
		Way     *string `json:"way"`  // only for a new one
		Code    *string `json:"code"` // only for a new one with a password
		Name    *string `json:"name"`
		Amount  *int64  `json:"amount"`
		Min     *int64  `json:"min"` // 0 for none
		Days    *int64  `json:"days"`
		Total   *int64  `json:"total"`
		PerUser *int64  `json:"perUser"`
		After   *int64  `json:"after"`
		Again   *int64  `json:"again"`
		Every   *int64  `json:"every"`
		Version *int64  `json:"version"`
	}
	id := r.PathValue("id")
	if !decodeStrictJSON(w, r, &in, "请检查活动") ||
		!complete(w, in.couponScope.complete() && in.Name != nil && in.Amount != nil && in.Min != nil && in.Days != nil && in.Version != nil && (in.Way != nil) == (id == "")) {
		return
	}
	v := store.CouponInput{Name: *in.Name, Amount: *in.Amount, Min: *in.Min, Days: *in.Days, Products: in.Products}
	if in.Way != nil {
		v.Way = *in.Way
		if !complete(w, (in.Code != nil) == (v.Way == store.CouponByCode)) {
			return
		}
	} else if !complete(w, in.Code == nil) {
		return
	}
	if in.Code != nil {
		v.Code = *in.Code
	}
	// What is missing is 0, and the store refuses 0 where the way needs a number.
	for to, from := range map[*int64]*int64{&v.Total: in.Total, &v.PerUser: in.PerUser, &v.After: in.After, &v.Again: in.Again, &v.Every: in.Every} {
		if from != nil {
			*to = *from
		}
	}
	var err error
	if id == "" {
		err = s.store.AddCoupons(v, *in.Version, a.actor())
	} else {
		err = s.store.ChangeCoupons(id, v, *in.Version, a.actor())
	}
	reply(w, map[string]bool{"ok": true}, err)
}

func (s *Server) handleCouponKindStop(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		// Take takes back what has not been used.
		Take    *bool  `json:"take"`
		Version *int64 `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") || !complete(w, in.Take != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.StopCoupons(r.PathValue("id"), *in.Take, *in.Version, a.actor()))
}

func (s *Server) handleCouponsGive(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		couponScope
		Users   []string `json:"users"`
		Message *string  `json:"message"`
		Amount  *int64   `json:"amount"`
		Min     *int64   `json:"min"` // 0 for none
		Days    *int64   `json:"days"`
		Idem    string   `json:"idem"`
		Version *int64   `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查优惠券") ||
		!complete(w, in.couponScope.complete() && in.Message != nil && in.Amount != nil && in.Min != nil && in.Days != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.GiveCoupons(store.CouponGift{Users: in.Users, Message: *in.Message, Amount: *in.Amount, Min: *in.Min, Days: *in.Days, Products: in.Products}, in.Idem, *in.Version, a.actor()))
}

func (s *Server) handleCouponTake(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct {
		ID      *string `json:"id"`
		Version *int64  `json:"version"`
	}
	if !decodeStrictJSON(w, r, &in, "请刷新页面") || !complete(w, in.ID != nil && in.Version != nil) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.TakeCoupon(*in.ID, *in.Version, a.actor()))
}

// handleCouponLimits says whose coupon would take off less than it says. It changes
// nothing, so it needs no fresh sign-in.
func (s *Server) handleCouponLimits(w http.ResponseWriter, r *http.Request, _ authCtx) {
	var in struct {
		couponScope
		Users  []string `json:"users"` // none for everybody
		Amount *int64   `json:"amount"`
		Min    *int64   `json:"min"`
	}
	if !decodeStrictJSON(w, r, &in, "请检查优惠券") || !complete(w, in.couponScope.complete() && in.Amount != nil && in.Min != nil && *in.Amount > 0) {
		return
	}
	v, err := s.store.LimitedCoupons(*in.Amount, *in.Min, in.Products, in.Users)
	reply(w, v, err)
}
