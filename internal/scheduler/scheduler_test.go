package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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

func makeJWT(exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{"exp": exp, "email": "ops@example.com"})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestModeARefreshBroadcastAndModeBLeasePreRotation(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  makeJWT(now.Add(6 * time.Hour).Unix()),
			"refresh_token": "rt-gen-" + string(rune('0'+n)),
			"id_token":      makeJWT(now.Add(6 * time.Hour).Unix()),
			"expires_in":    21600,
		})
	}))
	defer srv.Close()

	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "sched.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetClock(func() time.Time { return now })

	oa := oauth.NewClient()
	oa.AuthBaseURL = srv.URL
	oa.ChatGPTBaseURL = srv.URL
	oa.Now = func() time.Time { return now }

	h := hub.New()
	coord := New(st, oa, h, Config{
		RefreshLead:         60 * time.Minute,
		LeaseOfflineTimeout: 2 * time.Hour,
	})

	tenID, _, _ := st.CreateTenant(store.TenantInput{Name: "T1", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
	code, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")
	dev, _, _ := st.RegisterDevice(code, "Dev1", "darwin", "arm64", "mbp", store.AppInfo{}, "fp-dev1")

	accID, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "A1", Email: "ops@example.com", ChatGPTAccountID: "cg-1", PlanType: "plus",
		ATExpiresAt: now.Add(20 * time.Minute).Unix(), // within 60m refresh lead
		Bundle:      vault.TokenBundle{AccessToken: "at-init", RefreshToken: "rt-init", IDToken: "id-init", ChatGPTAccountID: "cg-1"},
		Actor:       "platform",
	})

	// Connect device to hub
	devCh := make(chan hub.ServerMessage, 8)
	h.Register(dev.ID, devCh, func() {})

	// Issue Mode A share -> device must receive placeholder RT (NEVER real RT).
	gA, _, pushed, err := coord.IssueGrant(context.Background(), accID, dev.ID, store.GrantShare, "", 120, "platform")
	if err != nil || !pushed {
		t.Fatalf("IssueGrant share failed: pushed=%v err=%v", pushed, err)
	}
	msg1 := <-devCh
	if msg1.Type != "token_push" || msg1.RefreshToken != vault.PlaceholderRefreshToken || msg1.AccessToken != "at-init" {
		t.Fatalf("Mode A push leaked RT or wrong payload: %+v", msg1)
	}

	// Scheduler tick detects AT expires in 20m < 60m lead -> refreshes & broadcasts new AT with placeholder RT!
	coord.RunTick(context.Background())
	msg2 := <-devCh
	if msg2.Type != "token_push" || msg2.Generation != 2 || msg2.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("expected Mode A broadcast gen=2 with placeholder RT, got %+v", msg2)
	}

	// Release Mode A -> account returns to IDLE.
	if _, _, err := st.ReleaseGrant(gA.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}

	// Issue Mode B lease -> server MUST pre-rotate RT once and deliver REAL RT to dev!
	_, accLeased, pushed, err := coord.IssueGrant(context.Background(), accID, dev.ID, store.GrantLease, "", 120, "platform")
	if err != nil || !pushed {
		t.Fatalf("IssueGrant lease failed: pushed=%v err=%v", pushed, err)
	}
	msg3 := <-devCh
	if msg3.Type != "token_push" || msg3.Mode != store.GrantLease || msg3.RefreshToken == vault.PlaceholderRefreshToken || msg3.RefreshToken == "" {
		t.Fatalf("expected Mode B push with real rotated RT, got %+v", msg3)
	}
	if accLeased.RefreshOwner != store.DeviceOwner(dev.ID) || accLeased.Generation != 3 {
		t.Fatalf("unexpected leased account state: %+v", accLeased)
	}

	// Advance clock past AT expiry: scheduler tick MUST NOT refresh a leased account!
	beforeCalls := refreshCalls.Load()
	now = now.Add(10 * time.Hour)
	coord.RunTick(context.Background())
	if refreshCalls.Load() != beforeCalls {
		t.Fatalf("scheduler refreshed a leased account! calls before=%d after=%d", beforeCalls, refreshCalls.Load())
	}
}
