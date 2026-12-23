package scheduler

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Only a clear word from OpenAI blames the account. A login that stopped
// working leaves the question to the administrator.
func TestBlockedAccountIsToldFromALostLogin(t *testing.T) {
	blockedBody := `{"error":{"code":"account_deactivated","message":"x"}}`
	for _, mode := range []string{store.ClientLoginOn, store.ClientLoginOff} {
		for name, tc := range map[string]struct {
			usage, refresh http.HandlerFunc
			note           string
		}{
			"usage says blocked":   {jsonStatus(403, blockedBody), nil, store.NoteBlocked},
			"401 says blocked":     {jsonStatus(401, blockedBody), nil, store.NoteBlocked},
			"renewal says blocked": {jsonStatus(401, `{}`), jsonStatus(400, blockedBody), store.NoteBlocked},
			"login lost":           {jsonStatus(401, `{}`), jsonStatus(400, `{"error":"invalid_grant"}`), "授权已失效，请重新授权"},
			"outage":               {jsonStatus(503, `{}`), nil, "额度暂时读取失败，请稍后重试"},
		} {
			t.Run(mode+" "+name, func(t *testing.T) {
				f, _, _, card := planWorld(t, mode)
				f.set(tc.usage, nil, tc.refresh)
				a, err := f.coord.CheckExclusive(t.Context(), card)
				if err != nil || a.QuotaError != tc.note {
					t.Fatal(a.Status, a.Fault, a.QuotaError, err)
				}
				if got := a.Fault == "blocked"; got != (mode == store.ClientLoginOn && tc.note == store.NoteBlocked) {
					t.Fatal(a.Status, a.Fault)
				}
			})
		}
	}
}

func TestExpiryRevokesTheServersLogin(t *testing.T) {
	f, _, _, card := planWorld(t, store.ClientLoginOff)
	pending := func() string {
		t.Helper()
		var n int
		for _, id := range []string{card} {
			ids, err := f.st.EndedServerLogins()
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range ids {
				if x == id {
					n++
				}
			}
		}
		a, err := f.st.Exclusive(card)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(n, a.Status, a.ServerLogin)
	}
	f.advance(28*24*time.Hour - time.Second)
	f.coord.runExpiryPass(t.Context())
	if got := pending(); got != "0assignedexpired" {
		t.Fatal(got)
	}
	f.advance(time.Second)
	if got := pending(); got != "1expiredexpired" {
		t.Fatal(got)
	}
	f.coord.runExpiryPass(t.Context())
	if got := pending(); got != "0expiredbroken" {
		t.Fatal(got)
	}
	var token string
	did, err := f.st.ProcessLoginRevocation(t.Context(), func(_ context.Context, rt string) error { token = rt; return nil })
	if !did || err != nil || token != "rt" {
		t.Fatal(did, err, token)
	}
}
