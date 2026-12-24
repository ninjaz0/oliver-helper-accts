package agent_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegisterAfterRestart(t *testing.T) {
	g := newShopGateway(t)
	in := json.RawMessage(`{"username":"newbie","password":"a decent secret","invite":"` + g.invite + `"}`)
	g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		next.ServeHTTP(httptest.NewRecorder(), r)
		cut(w)
	}, func() {
		if _, err := g.core.Call(g.ctx, "register", in); err == nil {
			t.Fatal("no reply was delivered")
		}
	})
	g.noSecrets("a decent secret", g.invite)
	g.restart()
	_, err := g.core.Call(g.ctx, "register", in)
	g.ok(err)
	s := g.core.Snapshot()
	devices, err := g.db.ListTenantActiveDevices(s.Config.TenantID)
	g.ok(err)
	if !s.Enrolled || len(devices) != 1 || devices[0] != s.Config.DeviceID {
		t.Fatal("registration did not resume on the same computer")
	}
}
