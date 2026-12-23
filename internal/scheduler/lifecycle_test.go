package scheduler

import (
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestOnlyAHostingDeviceGetsAnAccount(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("target", "cg-target", store.GrantShare, "plus")
	tid := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: acc})
	id, q := f.device(tid)
	blocked := func() {
		t.Helper()
		f.coord.SyncTenantDevices(t.Context(), tid)
		pushed, err := f.coord.EnsureTenantDeviceAutoGrant(t.Context(), id)
		f.deliver()
		if err != nil || pushed || activeAccount(t, f.st, id) != "" || len(q) != 0 {
			t.Fatalf("dispatch without activation: %v %v", pushed, err)
		}
	}
	blocked()
	conn := f.h.Register(id, q, nil, nil)
	blocked()
	f.h.Unregister(id, conn)
	blocked()
	conn = f.h.Register(id, q, nil, nil)
	if err := f.coord.Allocate(t.Context(), id, conn, 0, ""); err != nil {
		t.Fatal(err)
	}
	if activeAccount(t, f.st, id) != acc || len(q) > 0 || f.h.IsOnline(id) {
		t.Fatal("allocate must only select")
	}
}

func TestManagedSwapNeedsSameLiveSession(t *testing.T) {
	for _, mode := range []string{"active", "offline", "stop", "restricted", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			f := newHealthFixture(t)
			a := f.account("a", "cg-a", store.GrantShare, "plus")
			b := f.account("b", "cg-b", store.GrantShare, "plus")
			tid := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessPoolManaged}, f.pool(a, b))
			id, q := f.device(tid)
			conn := f.h.Current(id).ID
			f.h.Activate(id, conn, hub.ServerMessage{Type: "activated", GrantID: "returned"})
			if err := f.st.SetTenantCurrentAccount(tid, "", b, "platform"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "offline":
				f.h.Unregister(id, conn)
			case "stop":
				if err := f.st.StopDispatch(id); err != nil {
					t.Fatal(err)
				}
			case "restricted":
				conn = f.h.Register(id, q, nil, nil)
			case "replaced":
				f.h.Register(id, make(chan hub.ServerMessage, 4), nil, nil)
			}
			f.coord.AfterSessionReturn(t.Context(), id, a, conn)
			got := activeAccount(t, f.st, id)
			if mode == "active" && got != b || mode != "active" && got != "" {
				t.Fatalf("unexpected target %s", got)
			}
		})
	}
}
