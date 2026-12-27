package scheduler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Many computers upload at once, and each wakes the server. It still asks about
// one batch per round, and gets to all of them.
func TestLoginChecksPerRound(t *testing.T) {
	var asked atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		fmt.Fprintf(w, `{"plan_type":"plus","email":%q,"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":1}}}`, r.Header.Get("Authorization")[len("Bearer "):])
	}))
	defer up.Close()
	v, err := vault.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "checks.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SetClientLogin(store.ClientLoginOn, "platform"))
	user, err := s.CreateTenant(store.TenantInput{Name: "alice", Username: "alice", Password: "password-123x", UserKind: "exclusive", MaxDevices: 2}, "platform")
	must(err)
	d, _, _, err := s.BindDevice(user, "Mac", "darwin", "arm64", "h", store.AppInfo{})
	must(err)
	must(s.SetDeviceFeatures(user, d.ID, true))
	const logins = 2*loginCheckBatch + 5
	for i := range logins {
		mail := fmt.Sprintf("m%d@example.test", i)
		card, err := s.CreateExclusive(store.ExclusiveInput{Email: mail, Password: "test-only-pass", TOTPSecret: "JBSWY3DPEHPK3PXP", Plan: "plus"}, "platform")
		must(err)
		must(s.AssignExclusive(card, user, "platform"))
		start, err := s.StartDeviceLogin(user, d.ID, card)
		must(err)
		must(s.SaveDeviceLogin(user, d.ID, card, start.Flow, store.DeviceLoginInput{Version: 1, Email: mail, AccountID: "ws", UserID: mail, PlanType: "plus", ATExpiresAt: now.Add(240 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: mail, RefreshToken: "rt-" + mail}}))
	}
	oa := oauth.NewClient()
	oa.ChatGPTBaseURL = up.URL
	c := New(s, oa, hub.New(), Config{})
	for round, want := range []int32{loginCheckBatch, 2 * loginCheckBatch, logins, logins} {
		for range 10 {
			c.CheckOwnLogins(t.Context())
			now = now.Add(time.Second)
		}
		if n := asked.Load(); n != want {
			t.Fatalf("round %d: asked %d times, want %d", round, n, want)
		}
		now = now.Add(c.cfg.RefreshInterval - 10*time.Second)
	}
}
