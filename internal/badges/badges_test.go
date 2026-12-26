package badges

import (
	"testing"
	"time"
)

func TestLifetime(t *testing.T) {
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, Beijing)
	var days []Day
	for i := range 100 {
		days = append(days, Day{Date: start.AddDate(0, 0, i).Format(time.DateOnly), Tokens: 10_000_000})
	}
	days[1].Morning = true
	days[2].Night = true
	r := Usage(days)
	want := map[string]int{"sprout": 0, "balloons": 2, "flight": 6, "dawn": 1, "moon": 2, "camp": 5, "pine": 99, "summit": 9, "planet": 99}
	if r.Days != 100 || r.Streak != 100 || r.Tokens != 1_000_000_000 || len(r.Awards) != len(want) {
		t.Fatal(r)
	}
	for _, a := range r.Awards {
		if i, ok := want[a.ID]; !ok || a.Date != days[i].Date {
			t.Fatal(a)
		}
	}
	days[3].Tokens = 0
	r = Usage(days[:7])
	if r.Streak != 3 || r.Days != 6 {
		t.Fatal(r)
	}
	for _, a := range r.Awards {
		if a.ID == "flight" {
			t.Fatal("bridged a gap")
		}
	}
	days[3].Tokens = 1
	if r = Usage(days[:7]); r.Streak != 7 {
		t.Fatal(r)
	}
}
