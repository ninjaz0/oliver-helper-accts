package usagestore

import "testing"

func TestQuotaForecastReadingBoundaries(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	reset := baseNow.Unix() + 230*60
	for i := int64(0); i <= 8; i++ {
		c.at(i * 10)
		left := float64(42 - i*3)
		c.read("ok", "user", left, reset+i)
		c.read("pool", "", left, reset)
		if i == 0 || i >= 5 {
			c.read("gap", "user", left, reset)
		}
		if i < 4 {
			c.read("owner", "old", left, reset)
			c.read("reset", "user", left, reset-301)
		} else {
			c.read("owner", "user", left, reset)
			c.read("reset", "user", left, reset)
		}
		if i < 8 && c.s.QuotaForecast("ok", "user").At != 0 {
			t.Fatal("used too little history")
		}
	}
	p := c.s.QuotaForecast("ok", "user")
	if p.EmptyAt != c.now+3600 || p.At != c.now || p.From != baseNow.Unix() || p.ResetAt != reset+8 {
		t.Fatalf("got %+v", p)
	}
	for _, id := range []string{"pool", "gap", "owner", "reset"} {
		if c.s.QuotaForecast(id, "user").At != 0 {
			t.Errorf("forecast for %s", id)
		}
	}
	if c.s.QuotaForecast("ok", "other").At != 0 {
		t.Fatal("wrong user")
	}
	if _, err := c.s.RequestTenantErasure("user"); err != nil {
		t.Fatal(err)
	}
	if c.s.QuotaForecast("ok", "user").At != 0 {
		t.Fatal("cached after erasure")
	}
	c.at(90).read("ok", "user", 15, reset)
	if c.s.QuotaForecast("ok", "user").At != 0 {
		t.Fatal("reused erased readings")
	}
}

func TestQuotaForecastCompressedHistory(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	start := baseNow.Unix()
	for i := int64(0); i <= 96; i++ {
		c.at(i * 30)
		// Flat intervals, then a change, every other observation.
		left := 100 - float64(i/2)
		if err := c.s.RecordQuotaReading(QuotaReading{AccountID: "a", TenantID: "u", At: c.now, Windows: []QuotaWindow{{week, left, start + week}}}); err != nil {
			t.Fatal(err)
		}
	}
	p := c.s.QuotaForecast("a", "u")
	if p.EmptyAt != c.now+52*3600 || p.Seconds != week {
		t.Fatalf("weekly %+v", p)
	}
	for i := int64(1); i <= 9; i++ {
		c.at(48*60 + i*10)
		if err := c.s.RecordQuotaReading(QuotaReading{AccountID: "a", TenantID: "u", At: c.now, Windows: []QuotaWindow{{fiveHours, float64(45 - 3*i), start + 48*3600 + fiveHours}, {week, 52, start + week}}}); err != nil {
			t.Fatal(err)
		}
	}
	p = c.s.QuotaForecast("a", "u")
	if p.EmptyAt != c.now+3600 || p.Seconds != fiveHours {
		t.Fatalf("earliest %+v", p)
	}
	c.at(48*60+100).read("a", "u", 18, start+48*3600+fiveHours)
	if c.s.QuotaForecast("a", "u").At != 0 {
		t.Fatal("no recent decrease")
	}
}

func TestQuotaForecastLimits(t *testing.T) {
	if weeklyLeft(86400-1, 5*86400, 50, 100, 100, false) != 0 || weeklyLeft(2*86400, 5*86400, 50, 100, 50, false) != 0 || weeklyLeft(5*86400, 2*86400, 40, 100, 65, false) != 0 {
		t.Fatal("short, flat or enough")
	}
	if weeklyLeft(2*86400, 5*86400, 50, 100, 75, false) != 2*86400 {
		t.Fatal("expected early warning")
	}
	recent := [9]float64{18, 21, 24, 27, 30, 33, 36, 39, 42}
	if fiveHourLeft(recent, 90*60) != 0 {
		t.Fatal("too close to reset")
	}
	recent[0] = 5
	if fiveHourLeft(recent, 150*60) != 0 {
		t.Fatal("unconfirmed spike")
	}
}

func TestQuotaForecastWeeklyBoundaries(t *testing.T) {
	c := &quotaClock{t: t, s: newStore(t)}
	start := baseNow.Unix()
	read := func(minute int64, id, owner string, left float64, reset, assigned int64) {
		t.Helper()
		c.at(minute)
		if err := c.s.RecordQuotaReading(QuotaReading{AccountID: id, TenantID: owner, At: c.now, StartedAt: assigned,
			Windows: []QuotaWindow{{week, left, reset}}}); err != nil {
			t.Fatal(err)
		}
	}
	reset := start + week
	// The two endpoints alone would predict exhaustion, unless the
	// intervening ownership, reset or recovery ends the usable series.
	read(0, "owner", "old", 100, reset, start)
	read(0, "reset", "u", 100, reset-301, start)
	read(0, "recovery", "u", 100, reset, start)
	read(600, "recovery", "u", 45, reset, start)
	for _, id := range []string{"owner", "reset", "recovery"} {
		read(1440, id, "u", 50, reset, start)
		if c.s.QuotaForecast(id, "u").At != 0 {
			t.Errorf("used earlier history for %s", id)
		}
	}
	// A new assignment to the same person starts its own flat segment.
	second := start + 1450*60
	read(1440, "again", "u", 100, reset, start)
	read(1450, "again", "u", 100, reset, second)
	read(2880, "again", "u", 50, reset, second)
	if c.s.QuotaForecast("again", "u").At != 0 {
		t.Fatal("used a previous assignment")
	}
	read(2890, "again", "u", 50, reset, second)
	if p := c.s.QuotaForecast("again", "u"); p.From != second || p.EmptyAt != c.now+86400 {
		t.Fatalf("same owner reassigned: %+v", p)
	}
}
