package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestOnlySignedInDevicesOfActiveUsersMayReport(t *testing.T) {
	f := newUsageFixture(t, 0)
	ctx := t.Context()
	var other string
	if err := f.st.db.QueryRow(`INSERT INTO tenants(id, name, key_hash, created_at) VALUES('t_other', '另一用户', 'k', 1) RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	may := func(dev, tenant string, want bool) {
		t.Helper()
		if got, err := f.st.DeviceMayReport(ctx, dev, tenant); err != nil || got != want {
			t.Fatalf("DeviceMayReport(%s, %s) = %v, %v; want %v", dev, tenant, got, err, want)
		}
	}
	active := func(want ...string) {
		t.Helper()
		got, err := f.st.ActiveDevices(ctx, []string{f.dev1, f.dev2, "dev_unknown", ""})
		if err != nil || len(got) != len(want) {
			t.Fatalf("ActiveDevices = %v, %v; want %v", got, err, want)
		}
		for _, id := range want {
			if !got[id] {
				t.Fatalf("ActiveDevices = %v, want %v", got, want)
			}
		}
	}
	may(f.dev1, f.tenant, true)
	may(f.dev1, other, false)
	may("dev_unknown", f.tenant, false)
	active(f.dev1, f.dev2)

	if err := f.st.LogoutDevice(f.dev1); err != nil {
		t.Fatal(err)
	}
	may(f.dev1, f.tenant, false)
	active(f.dev2)
	list, err := f.st.EgressTenantDevices(ctx, f.tenant)
	if err != nil || len(list) != 1 || list[0].ID != f.dev2 || !list[0].Active || list[0].TenantID != f.tenant || list[0].Name == "" {
		t.Fatalf("signed-in devices: %+v, %v", list, err)
	}
	all, err := f.st.EgressDevices(ctx, []string{f.dev1, f.dev2, "dev_unknown"})
	if err != nil || len(all) != 2 {
		t.Fatalf("devices by id: %+v, %v", all, err)
	}

	if _, err := f.st.db.Exec(`UPDATE tenants SET status='suspended' WHERE id=?`, f.tenant); err != nil {
		t.Fatal(err)
	}
	may(f.dev2, f.tenant, false)
	active()

	gone, err := f.st.MissingTenants(ctx, []string{f.tenant, "t_gone", other})
	if err != nil || !slices.Equal(gone, []string{"t_gone"}) {
		t.Fatalf("missing users: %v, %v", gone, err)
	}
}

// The lookups must give up instead of queueing behind other work.
func TestEligibilityLookupsRespectTheDeadline(t *testing.T) {
	f := newUsageFixture(t, 0)
	tx, err := f.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if ok, err := f.st.DeviceMayReport(ctx, f.dev1, f.tenant); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DeviceMayReport while busy: %v, %v", ok, err)
	}
	if got, err := f.st.ActiveDevices(ctx, []string{f.dev1}); len(got) != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ActiveDevices while busy: %v, %v", got, err)
	}
	if got, err := f.st.MissingTenants(ctx, []string{f.tenant}); got != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("MissingTenants while busy: %v, %v", got, err)
	}
}
