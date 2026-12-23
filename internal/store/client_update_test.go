package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func markInsider(t *testing.T, s *Store, tenant string, on bool) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := errors.Join(s.setInsiderTx(tx, tenant, &on, "admin", s.Now().Unix()), tx.Commit()); err != nil {
		t.Fatal(err)
	}
}

func TestClientUpdateDecisions(t *testing.T) {
	s := openTestStore(t)
	var tenants []string
	for _, n := range []string{"a", "b"} {
		id, err := s.CreateTenant(TenantInput{Name: n, Username: "user-" + n, Password: "password-123456", MaxDevices: 20}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		tenants = append(tenants, id)
	}
	target := func(tenant string) int {
		t.Helper()
		c, err := s.ClientUpdates()
		if err != nil {
			t.Fatal(err)
		}
		insider, err := s.IsInsider(tenant)
		if err != nil {
			t.Fatal(err)
		}
		build, _ := c.Target(insider)
		return build
	}
	refused := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	// A new server asks nobody for anything.
	if c, err := s.ClientUpdates(); err != nil || c.All != 0 || c.Test != 0 || target(tenants[0]) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	refused(s.HoldClientUpdate("x", "admin"))
	refused(s.PushClientTest(710, "0.7.1", "admin")) // no insiders
	markInsider(t, s, tenants[0], true)
	markInsider(t, s, tenants[0], true)
	refused(s.PromoteClient(710, "0.7.1", []string{"darwin"}, false, "admin")) // nobody has tried it
	if err := s.PushClientTest(710, "0.7.1", "admin"); err != nil {
		t.Fatal(err)
	}
	if target(tenants[0]) != 710 || target(tenants[1]) != 0 || target("") != 0 {
		t.Fatal("wrong computers")
	}
	refused(s.PromoteClient(710, "0.7.1", []string{"darwin"}, false, "admin"))

	device := func(tenant, name string) string {
		t.Helper()
		id := NewID("dev")
		if _, err := s.db.Exec(`INSERT INTO devices(id,tenant_id,name,os,token_hash,created_at,last_seen_at) VALUES(?,?,?,?,?,?,?)`, id, tenant, name, "darwin", id, s.Now().Unix(), s.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := device(tenants[0], "first")
	if err := s.SawClient(first, 700, "darwin-arm64"); err != nil {
		t.Fatal(err)
	}
	if held, err := s.ReportClientUpdate(first, "updated", 700, 710, "", nil); err != nil || held {
		t.Fatal(held, err)
	}
	if err := s.PromoteClient(710, "0.7.1", []string{"darwin"}, false, "admin"); err != nil {
		t.Fatal(err)
	}
	refused(s.PromoteClient(710, "0.7.1", []string{"darwin"}, false, "admin"))
	refused(s.PushClientTest(709, "0.7.0", "admin"))
	if target(tenants[1]) != 710 {
		t.Fatal("not for everybody")
	}
	// The next one goes wrong on many computers and is held back by itself.
	if err := s.PushClientTest(720, "0.7.2", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportClientUpdate(first, "updated", 710, 720, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PromoteClient(720, "0.7.2", []string{"darwin"}, false, "admin"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		d := device(tenants[1], fmt.Sprint(i))
		if held, err := s.ReportClientUpdate(d, "failed", 710, 720, "offline", nil); err != nil || held {
			t.Fatal("a failed download is no reason", err)
		}
		held, err := s.ReportClientUpdate(d, "undone", 710, 720, strings.Repeat("长", 500), nil)
		if err != nil || held != (i == 2) {
			t.Fatal(i, held, err)
		}
	}
	if c, _ := s.ClientUpdates(); c.All != 710 || c.Held != 720 || !strings.Contains(c.HeldWhy, "自动暂停") || target(tenants[0]) != 710 {
		t.Fatalf("%+v", c)
	}
	// Later results of the same release change nothing any more.
	if held, err := s.ReportClientUpdate(device(tenants[1], "late"), "undone", 710, 720, "", nil); err != nil || held {
		t.Fatal(held, err)
	}
	refused(func() error { _, err := s.ReportClientUpdate(first, "great", 1, 2, "", nil); return err }())

	rows, err := s.ClientOverview(s.Now().Add(-time.Hour))
	if err != nil || len(rows) != 5 {
		t.Fatal(len(rows), err)
	}
	for _, r := range rows {
		if r.DeviceID == first && (r.Build != 700 || r.TenantName != "a" || r.Result != "updated" || r.ResultBuild != 720) {
			t.Fatalf("%+v", r)
		}
	}
	var audits int
	if err := s.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action LIKE 'client_update.%' OR action='tenant.insider'`).Scan(&audits); err != nil || audits != 6 {
		t.Fatal(audits, err)
	}
}

// One bad computer among many does not stop a release.
// A test release and one for everybody are on their way at the same time. Only
// the one that goes wrong is held back.
func TestClientUpdateHoldsTheRightRelease(t *testing.T) {
	for _, bad := range []int{710, 720} {
		s := openTestStore(t)
		tenant, err := s.CreateTenant(TenantInput{Name: "a", Username: "user-a", Password: "password-123456", MaxDevices: 20}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		markInsider(t, s, tenant, true)
		device := func(name string) string {
			id := NewID("dev")
			if _, err := s.db.Exec(`INSERT INTO devices(id,tenant_id,name,os,token_hash,created_at,last_seen_at) VALUES(?,?,?,?,?,?,?)`, id, tenant, name, "darwin", id, s.Now().Unix(), s.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			return id
		}
		if err := s.PushClientTest(710, "0.7.1", "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReportClientUpdate(device("first"), "updated", 700, 710, "", nil); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(s.PromoteClient(710, "0.7.1", []string{"darwin"}, false, "admin"), s.PushClientTest(720, "0.7.2", "admin")); err != nil {
			t.Fatal(err)
		}
		held := false
		for i := range holdAfterUndone {
			if held, err = s.ReportClientUpdate(device(fmt.Sprint(i)), "undone", 700, bad, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		c, _ := s.ClientUpdates()
		all, test := 0, 720
		if bad == 720 {
			all, test = 710, 0
		}
		if !held || c.Held != bad || c.All != all || c.Test != test {
			t.Fatalf("%d: %v %+v", bad, held, c)
		}
	}
}

func TestClientUpdateGoesOnDespiteFewFailures(t *testing.T) {
	s := openTestStore(t)
	id, err := s.CreateTenant(TenantInput{Name: "a", Username: "user-a", Password: "password-123456", MaxDevices: 50}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	markInsider(t, s, id, true)
	if err := s.PushClientTest(710, "0.7.1", "x"); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if _, err := s.ReportClientUpdate(fmt.Sprint("good", i), "updated", 700, 710, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		if held, err := s.ReportClientUpdate(fmt.Sprint("bad", i), "undone", 700, 710, "", nil); err != nil || held {
			t.Fatal(i, held, err)
		}
	}
	if held, err := s.ReportClientUpdate("bad4", "undone", 700, 710, "", nil); err != nil || !held {
		t.Fatal("5 of 45", held, err)
	}
}
