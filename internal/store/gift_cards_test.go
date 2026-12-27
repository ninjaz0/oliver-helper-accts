package store

import (
	"strings"
	"testing"
)

func TestGiftCardGreetingExamples(t *testing.T) {
	for _, text := range []string{"hahahahahahahaha", "6666666666666666", "Dear Mr.Wang", "Thanks.See you", "Best days ever made", "🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f", "👨‍👩‍👧‍👧", "你好！"} {
		if _, err := (GiftCard{Text: text}).normalized(); err != nil {
			t.Errorf("rejected %q: %v", text, err)
		}
	}
	for _, text := range []string{"AAAA-BBBB-CCCC-DDDD", "6666-6666-6666-6666", "K7QM3XRD9FWTHB2V", "看看example.org吧", "例子。中国", "a\U000e0067", "x" + strings.Repeat("\u0e34", 30), "x" + strings.Repeat("\u0e33", 30), "a" + strings.Repeat("\u0300", 5)} {
		if _, err := (GiftCard{Text: text}).normalized(); err == nil {
			t.Errorf("allowed %q", text)
		}
	}
	for _, text := range []string{"\u200d", "\u2800", "\u3164", "\ufe0f", "\u0300"} {
		if _, err := (GiftCard{From: text}).normalized(); err == nil {
			t.Errorf("invisible signature %q", text)
		}
	}
}

func TestGiftCardInputs(t *testing.T) {
	if _, err := (GiftCard{Text: "Happy New Year My Dear"}).normalized(); err != nil {
		t.Fatal(err)
	}
	for _, cover := range []string{"moon", "birthday", "newyear", "thanks", "climb", "simple"} {
		c, err := (GiftCard{Cover: cover, Text: strings.Repeat("👩‍💻", 60), From: strings.Repeat("李", 12), To: " <b>猫</b> "}).normalized()
		if err != nil || c.To != "<b>猫</b>" {
			t.Fatal(c, err)
		}
	}
	for _, c := range []GiftCard{{Cover: "other"}, {To: strings.Repeat("兔", 13)}, {From: "abc\u202e"}, {Text: strings.Repeat("啊", 61)}, {Text: "a\nb\nc\nd"}, {Text: "example.com"}, {From: "https://a"}, {To: "www.a"}, {Text: "K7QM-3XRD-9FWT-HB2V"}, {Text: "a\u200b"}, {Text: "x" + strings.Repeat("\u0300", 2048)}} {
		if _, err := c.normalized(); err == nil {
			t.Errorf("allowed %q", c)
		}
	}
}

func TestGiftCardReviewAndRedemption(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	a, b := f.quickUser("alice"), f.quickUser("bob")
	f.fund(a, 5000, 0)
	p := f.plus(1000)
	req := f.giftRequest(p, p.Price)
	req.Card = &GiftCard{Cover: "birthday", To: "小满", Text: "私人祝福"}
	g, err := f.st.BuyGift(Buyer{Tenant: a}, req)
	exclusiveOK(t, err)
	update := GiftCard{Cover: "moon", Text: "私人祝福二"}
	if f.st.EditGiftCard(b, g.ID, update) == nil {
		t.Fatal("wrong buyer")
	}
	exclusiveOK(t, f.st.EditGiftCard(a, g.ID, update))
	again, err := f.st.BuyGift(Buyer{Tenant: a}, req)
	exclusiveOK(t, err)
	if again.Code != g.Code || again.Card == nil || *again.Card != update {
		t.Fatal("a retry overwrote the edit")
	}
	if f.st.ReportGiftCard(g.Code, *req.Card) == nil {
		t.Fatal("stale report")
	}
	review := func(report, action string) (GiftCard, error) {
		return f.st.ReviewGiftCard(g.ID, report, action, "platform")
	}
	if _, err := review("", "view"); err == nil {
		t.Fatal("no complaint")
	}
	for range 2 {
		exclusiveOK(t, f.st.ReportGiftCard(g.Code, update))
	}
	id := f.giftState(g.ID).report
	if v, err := review(id, "view"); err != nil || v != update {
		t.Fatal(v, err)
	}
	if f.st.EditGiftCard(a, g.ID, update) == nil {
		t.Fatal("changed during review")
	}
	_, err = review(id, "keep")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.EditGiftCard(a, g.ID, *req.Card))
	exclusiveOK(t, f.st.ReportGiftCard(g.Code, *req.Card))
	if _, err := review(id, "hide"); err == nil {
		t.Fatal("stale decision")
	}
	id = f.giftState(g.ID).report
	_, err = review(id, "hide")
	exclusiveOK(t, err)
	if f.st.EditGiftCard(a, g.ID, update) == nil {
		t.Fatal("edited hidden card")
	}
	if v, err := f.st.LookGift("", g.Code); err != nil || v.Card == nil || *v.Card != (GiftCard{Cover: "moon"}) {
		t.Fatal(v, err)
	}
	var views, leaks int
	exclusiveOK(t, f.st.db.QueryRow("SELECT count(*) FILTER (WHERE action='gift.card.view'),count(*) FILTER (WHERE detail LIKE '%私人%') FROM audit_logs").Scan(&views, &leaks))
	if views != 1 || leaks != 0 {
		t.Fatal(views, leaks)
	}
	f.redeem(b, g.Code)
	f.wallet(a, 4000, 0)
	f.giftBooks()
}

func TestGiftCardEditAndReturn(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	a := f.quickUser("alice")
	f.fund(a, 5000, 0)
	p := f.plus(1000)
	for range 8 {
		g := f.buyGift(a, p)
		done := make(chan error, 1)
		go func() { done <- f.st.EditGiftCard(a, g.ID, GiftCard{Text: "生日快乐"}) }()
		exclusiveOK(t, f.st.ReturnGift(g.ID, a, "tenant:"+a))
		if err := <-done; err != nil && err != errCardChanged {
			t.Fatal(err)
		}
		if f.giftState(g.ID).card != (GiftCard{}) {
			t.Fatal("message outlived return")
		}
		if v, err := f.st.CoverOfGift(g.Code); err != nil || v.Status != CoverGone || v.Cover != "" {
			t.Fatal(v, err)
		}
		if v, err := f.st.LookGift("", g.Code); err == nil || v.Card != nil {
			t.Fatal("read after return")
		}
	}
	f.wallet(a, 5000, 0)
	f.giftBooks()
}

func TestGiftCardSuspensionAndEditRace(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	a, b := f.quickUser("alice"), f.quickUser("bob")
	f.fund(a, 5000, 0)
	g := f.buyGift(a, f.plus(1000))
	c := GiftCard{Cover: "climb", Text: "加油"}
	exclusiveOK(t, f.st.EditGiftCard(a, g.ID, c))
	f.setStatus(a, "suspended")
	if v, err := f.st.LookGift("", g.Code); err == nil || v.Card != nil {
		t.Fatal("read paused card")
	}
	if v, err := f.st.CoverOfGift(g.Code); err != nil || v.Cover != "" || v.Status != CoverGone {
		t.Fatal(v, err)
	}
	if f.st.EditGiftCard(a, g.ID, c) == nil {
		t.Fatal("edited while suspended")
	}
	f.setStatus(a, "active")
	done := make(chan error, 1)
	go func() { done <- f.st.EditGiftCard(a, g.ID, GiftCard{Cover: "moon"}) }()
	f.redeem(b, g.Code)
	if err := <-done; err != nil && err != errCardChanged {
		t.Fatal(err)
	}
	if f.st.EditGiftCard(a, g.ID, c) == nil {
		t.Fatal("edited after redemption")
	}
	if v, err := f.st.LookGift("", g.Code); err == nil || v.Card != nil {
		t.Fatal("read after redemption")
	}
	f.giftBooks()
}

func TestGiftCardReturnWhileReported(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	a := f.quickUser("alice")
	f.fund(a, 5000, 0)
	g := f.buyGift(a, f.plus(1000))
	c := GiftCard{Cover: "moon", Text: "晚安"}
	exclusiveOK(t, f.st.EditGiftCard(a, g.ID, c))
	exclusiveOK(t, f.st.ReportGiftCard(g.Code, c))
	report := f.giftState(g.ID).report
	exclusiveOK(t, f.st.ReturnGift(g.ID, a, "tenant:"+a))
	if v, err := f.st.ReviewGiftCard(g.ID, report, "view", "platform"); err == nil || v != (GiftCard{}) {
		t.Fatal("review after return")
	}
	if v, err := f.st.GiftAdmin(); err != nil || len(v.Reports) != 0 {
		t.Fatal("returned gift still in review")
	}
	f.wallet(a, 5000, 0)
	f.giftBooks()
}
