package usagestore

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestChurnHabit(t *testing.T) {
	s := newStore(t)
	now := baseNow.Unix() + 3599
	s.SetNow(fixedClock(time.Unix(now, 0)))
	check := func(id string) ChurnUsage {
		v, err := s.ChurnUsage(t.Context(), id, now-56*86400, now)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if !check("none").Empty {
		t.Fatal("empty history")
	}
	insert := func(id string, days, quality int) {
		_, err := s.db.Exec(`INSERT INTO usage_hourly(tenant_id,hour_utc,account_id,device_id,model,quality,event_count) VALUES(?,?,'a',?,'m',?,1)`, id, baseNow.Unix()-int64(days*86400), id, quality)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		id              string
		step, gap, want int
	}{
		{"daily", 1, 7, 7}, {"early", 1, 6, 0}, {"three", 3, 9, 9}, {"short", 3, 8, 0}, {"weekly", 7, 14, 0}, {"old", 1, 29, 0},
	} {
		for d := 0; d < 28; d += c.step {
			insert(c.id, c.gap+d, 1)
		}
		if v := check(c.id); v.Device != "" || v.Empty {
			t.Fatal(v)
		}
		if err := s.UpsertDeviceStatus(c.id, c.id, usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 100}, true); err != nil {
			t.Fatal(err)
		}
		if v := check(c.id); v.Threshold != c.want || v.Empty {
			t.Fatal(c.id, v)
		}
	}
	now += int64(collectorTimeout.Seconds())
	if v := check("daily"); v.Device != "" || v.Empty {
		t.Fatal("stale device", v)
	}
	now -= int64(collectorTimeout.Seconds())
	if err := s.UpsertDeviceStatus("daily", "daily", usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 100, DroppedOutbox: 1}, true); err != nil {
		t.Fatal(err)
	}
	if v := check("daily"); v.Device != "" || v.Empty {
		t.Fatal("lost events", v)
	}
	if err := s.UpsertDeviceStatus("daily", "daily", usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 100}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestTenantErasure("none"); err != nil {
		t.Fatal(err)
	}
	if v := check("none"); v.Empty {
		t.Fatal("erased history", v)
	}
	insert("daily", 2, 2)
	if v := check("daily"); v.Device != "" || v.Empty {
		t.Fatal(v)
	}
	// A recent event on a second computer cancels the reminder.
	_, err := s.db.Exec(`INSERT INTO usage_hourly(tenant_id,hour_utc,account_id,device_id,model,quality,event_count) VALUES('three',?,'b','other','m',1,1)`, baseNow.Unix()-86400)
	if err != nil {
		t.Fatal(err)
	}
	if v := check("three"); v.Device != "" || v.Empty {
		t.Fatal(v)
	}
}
