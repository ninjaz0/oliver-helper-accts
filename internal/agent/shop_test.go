package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestShopConfirmDuringLoginChange(t *testing.T) {
	c := &Core{stateDir: t.TempDir(), identityGen: 1}
	u := shopUser{server: "https://shop.test", key: "first", gen: 1}
	u.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/agent/v1/shop/confirm" {
			t.Fatalf("request after login changed: %s", r.URL.Path)
		}
		c.mu.Lock()
		c.identityGen++
		c.mu.Unlock()
		c.keepProof("second", proofLasts, 2)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"proof":"first","seconds":600}`))}, nil
	})}
	_, err := c.shopBuy(t.Context(), u, json.RawMessage(`{"buy":{"productId":"p","price":100,"seen":{}},"password":"example"}`))
	if proof, _ := c.shopProof(); err == nil || proof != "second" {
		t.Fatal("late confirmation changed the new login")
	}
}

func TestShopBuyLeavesTimeForIPC(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		c := &Core{stateDir: dir}
		u := shopUser{server: "https://shop.test", key: "first"}
		u.hc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		start := time.Now()
		out, err := c.shopRequest(t.Context(), u, "shop_buy", json.RawMessage(`{"amount":100}`))
		if err != nil || !out.(*ShopReply).Checking || time.Since(start) >= 35*time.Second {
			t.Fatalf("reply after %v: %+v %v", time.Since(start), out, err)
		}
		notes, err := c.shopNotes()
		if err != nil || notes[u.key].Ask == nil {
			t.Fatal("lost request")
		}
	})
}

func TestReadOnlyRegistrationDoesNotContactServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("read-only client checked registration")
		io.WriteString(w, `{"open":true}`)
	}))
	defer srv.Close()
	c, _ := newTestCore(t)
	startCore(t, c)
	c.mu.Lock()
	c.cfg.ServerURL, c.unconfirmedServer = srv.URL, false
	c.mu.Unlock()
	c.lifeMu.Lock()
	c.upgradeRequired = true
	c.lifeMu.Unlock()
	if _, err := c.Call(t.Context(), "can_register", nil); err == nil || err.Error() != oldServer {
		t.Fatal("expected read-only refusal", err)
	}
}
