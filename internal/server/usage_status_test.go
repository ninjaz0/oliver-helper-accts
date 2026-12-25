package server

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
)

func TestUsageStatusOfAComputer(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ago := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	row := func(state string, reported time.Duration) usagestore.DeviceStatusRow {
		return usagestore.DeviceStatusRow{CollectionState: state, StatusReportedAt: ago(reported)}
	}
	lost := row(usage.StateActive, time.Minute)
	lost.DroppedOutbox, lost.UnknownFormat = 3, 1
	for _, c := range []struct {
		name    string
		row     usagestore.DeviceStatusRow
		hosting time.Duration
		partial int64
		want    string
	}{
		{"counts", row(usage.StateActive, time.Minute), time.Hour, 0, usageOK},
		{"switched off, was fine", row(usage.StatePartial, 9*time.Hour), 0, 0, usageIdle},
		{"gave the account back", row(usage.StatePartial, time.Minute), 0, ago(2 * time.Hour), usageIdle},
		{"off with a loss from before", lost, 0, 0, usageIdle},
		{"has just started, idle for hours before", row(usage.StatePartial, time.Minute), time.Minute, ago(5 * time.Hour), usageOK},
		{"awake again, last report from yesterday", row(usage.StatePartial, 20*time.Hour), time.Minute, 0, usageOK},
		{"incomplete for a moment", row(usage.StatePartial, time.Minute), 5 * time.Hour, ago(2 * time.Minute), usageOK},
		{"catches up after an outage", row(usage.StatePartial, time.Minute), 5 * time.Hour, ago(19 * time.Minute), usageOK},
		{"incomplete for long", row(usage.StatePartial, time.Minute), 5 * time.Hour, ago(20 * time.Minute), usageMissed},
		{"incomplete for long, connected again just now", row(usage.StatePartial, time.Minute), 19 * time.Minute, ago(time.Hour), usageOK},
		{"collector failed", row(usage.StateDegraded, time.Minute), 5 * time.Hour, ago(20 * time.Minute), usageMissed},
		{"hosts without a word", row(usage.StatePartial, 40*time.Minute), 5 * time.Hour, 0, usageMissed},
		{"never said anything", usagestore.DeviceStatusRow{}, time.Hour, 0, usageMissed},
		{"something was thrown away once, fine since", lost, time.Hour, 0, usageOK},
		{"turned off by an administrator", row(usage.StatePausedByServer, time.Hour), time.Hour, 0, usagePaused},
	} {
		if got := usageStatus(c.row, c.hosting, c.partial, now); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestComputersThatNeverReported(t *testing.T) {
	devices := []store.DeviceSnapshot{{ID: "known", TenantID: "a"}, {ID: "silent", TenantID: "a"}, {ID: "new", TenantID: "a"}, {ID: "off", TenantID: "a"}, {ID: "other", TenantID: "b"}}
	hosting := func(id string) time.Duration {
		return map[string]time.Duration{"known": time.Hour, "silent": usageSettles, "new": usageSettles - time.Second, "other": time.Hour}[id]
	}
	known := []usagestore.DeviceStatusRow{{DeviceID: "known", TenantID: "a"}}
	for tenant, want := range map[string]string{"": "silent/a other/b ", "a": "silent/a ", "b": "other/b "} {
		var got string
		for _, r := range silentComputers(known, devices, tenant, hosting) {
			got += r.DeviceID + "/" + r.TenantID + " "
		}
		if got != want {
			t.Errorf("%q: %s", tenant, got)
		}
	}
}

// The same through the list of the console, with the reports of an old client.
func TestUsageDevicesSaysWhatIsMissed(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	now := time.Now()
	clock := func() time.Time { return now }
	e.store.SetClock(clock)
	e.us.SetNow(clock)
	report := func(state string) {
		t.Helper()
		if code, _, _ := agentDo(t, e, e.client, "POST", "/agent/v1/usage/status", []byte(`{"state":"`+state+`","collector_version":"0.7.0"}`), nil); code != 200 {
			t.Fatal(code)
		}
	}
	status := func(want string) {
		t.Helper()
		rows := rowsOf(t, e.call(t, "/api/usage/devices", nil, 200), "devices")
		if len(rows) != 1 || rows[0]["status"] != want {
			t.Fatalf("want %s: %v", want, rows)
		}
	}
	report("partial")
	status(usageIdle)
	send, end := make(chan hub.ServerMessage, 4), make(chan hub.CloseDirective, 4)
	id := e.hub.Register(e.device.ID, send, end, func() {})
	if !e.hub.Activate(e.device.ID, id, hub.ServerMessage{GrantID: "g"}) {
		t.Fatal("not active")
	}
	if e.hub.HostingFor(e.device.ID) <= 0 || e.hub.HostingFor("other") != 0 {
		t.Fatal("hosting time")
	}
	status(usageOK) // hosting has just begun
	report("active")
	status(usageOK)
	if since, err := e.store.UsageIncompleteSince(); err != nil || len(since) != 0 {
		t.Fatal(since, err)
	}
	report("partial")
	if since, err := e.store.UsageIncompleteSince(); err != nil || since[e.device.ID] != now.Unix() {
		t.Fatal(since, err)
	}
	e.hub.Unregister(e.device.ID, id)
	status(usageIdle)
}
