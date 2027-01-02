package usagestore

import (
	"encoding/json"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestUsageGapSnapshot(t *testing.T) {
	s := newStore(t)
	var st usage.UsageStatusRequest
	if err := json.Unmarshal([]byte(`{"state":"partial","gaps":{"previous_account":3,"unconfirmed_time":2,"clock":1,"unconfirmed_homes":1,"pending_upload":4,"format":5}}`), &st); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.UpsertDeviceStatus("tenant", "dev", st, false); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRow("SELECT previous_account+unconfirmed_time+clock+unconfirmed_homes+pending_upload+format FROM usage_device_gaps WHERE device_id='dev' AND tenant_id='tenant'").Scan(&n); err != nil || n != 16 {
		t.Fatal(n, err)
	}
	if _, err := s.db.Exec("DELETE FROM usage_device_status WHERE device_id='dev'"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM usage_device_gaps").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestGapFieldsAreRestricted(t *testing.T) {
	for _, raw := range []string{`{"state":"partial","gaps":{"reason":"untrusted"}}`, `{"state":"partial","gaps":{"clock":-1}}`} {
		var st usage.UsageStatusRequest
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			t.Fatal(err)
		}
		if st.Validate() == nil {
			t.Fatal("accepted", raw)
		}
	}
}

func TestDayRetentionAndErase(t *testing.T) {
	s := newStore(t)
	start := baseNow.UnixMilli()
	for _, device := range []string{"a", "b"} {
		for _, age := range []int64{0, 34, 35, -1} {
			d := usage.UsageDay{StartMs: start - age*usage.DayMs, Matched: 2, MatchedTokens: 24, PreviousAccount: 1, PreviousTokens: 13}
			st := usage.UsageStatusRequest{State: usage.StateActive, Days: []usage.UsageDay{d}}
			if err := s.UpsertDeviceStatus("tenant", device, st, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	days, err := s.PlatformGapDays()
	if err != nil || len(days) != 2 || days[0].Matched != 4 || days[1].PreviousTokens != 26 {
		t.Fatal(days, err)
	}
	if _, err := s.db.Exec("INSERT INTO tenant_erasure_tombstones(tenant_id, erased_before_ms, status, updated_at) VALUES(?,?,?,?)", "tenant", start, "done", start/1000); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDeviceStatus("tenant", "a", usage.UsageStatusRequest{State: usage.StateActive, Days: days}, false); err != nil {
		t.Fatal(err)
	}
	if days, err := s.PlatformGapDays(); err != nil || len(days) > 0 {
		t.Fatal(days, err)
	}
}
