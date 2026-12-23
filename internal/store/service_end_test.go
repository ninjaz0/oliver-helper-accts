package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestTheServersLoginEndsWithTheService(t *testing.T) {
	f, _, d, o, r := renewed(t)
	due := func(want ...string) {
		t.Helper()
		got, err := f.st.EndedServerLogins()
		exclusiveOK(t, err)
		if !slices.Equal(got, want) {
			t.Fatal(got, want)
		}
	}
	two := f.readyCard("two", "plus").ID
	f.now = time.Unix(o.ends, 0).Add(-lead)
	f.dispatch()
	f.now = time.Unix(o.ends-1, 0)
	due() // the old card goes on for a second
	if did, err := f.st.EndServerLogin(o.CardID); did || err != nil {
		t.Fatal(did, err)
	}
	f.now = f.now.Add(time.Second)
	due(o.CardID)
	did, err := f.st.EndServerLogin(o.CardID)
	if !did || err != nil {
		t.Fatal(did, err)
	}
	due()
	if did, err = f.st.EndServerLogin(o.CardID); did || err != nil {
		t.Fatal(did, err)
	}
	// OpenAI does not answer at first. That changes nothing here.
	var tokens []string
	fails := true
	revoke := func(_ context.Context, token string) error {
		tokens = append(tokens, token)
		if fails {
			return errors.New("down")
		}
		return nil
	}
	if did, err = f.st.ProcessLoginRevocation(t.Context(), revoke); !did || err != nil {
		t.Fatal(did, err)
	}
	if a := loadExclusiveTest(t, f.st, o.CardID); a.Status != "expired" || f.current(d) != two {
		t.Fatalf("%+v", a)
	}
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	fails = false
	f.now = f.now.Add(time.Hour)
	if did, err = f.st.ProcessLoginRevocation(t.Context(), revoke); !did || err != nil {
		t.Fatal(did, err)
	}
	if len(tokens) != 2 || tokens[0] == "" || tokens[0] != tokens[1] {
		t.Fatal(tokens)
	}
	if did, _ = f.st.ProcessLoginRevocation(t.Context(), revoke); did {
		t.Fatal("revoked again")
	}
	// Services that ended more than a day ago are left alone.
	f.now = time.Unix(f.order(r.ID).ends, 0).Add(day - time.Second)
	due(two)
	f.now = f.now.Add(time.Second)
	due()
}

func TestStockKeepsTheServersLogin(t *testing.T) {
	f := newShop(t)
	f.readyCard("stock", "plus")
	f.now = f.now.Add(400 * day)
	if got, err := f.st.EndedServerLogins(); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}
