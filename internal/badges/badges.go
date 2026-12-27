// Package badges evaluates a customer's formal usage without any account identifiers.
package badges

import "time"

var Beijing = time.FixedZone("Asia/Shanghai", 8*3600)

const (
	MorningStart = 5
	MorningEnd   = 8
	NightStart   = 23
	NightEnd     = 2
	Anniversary  = 28
)

type Day struct {
	Date           string
	Tokens         int64
	Morning, Night bool
}

type Progress struct {
	Tokens int64  `json:"tokens"`
	Days   int    `json:"days"`
	Streak int    `json:"streak"`
	Last   string `json:"last"`
}

type Award struct {
	ID   string `json:"id"`
	Date string `json:"date"`
}

type Result struct {
	Progress
	Awards []Award
}

// Usage expects one row per active Beijing day in ascending order. Re-evaluate
// the gaps on each pass: a late report can join two previously separate runs.
func Usage(days []Day) Result {
	var r Result
	seen := map[string]bool{}
	add := func(id string) {
		if !seen[id] {
			r.Awards = append(r.Awards, Award{id, r.Last})
			seen[id] = true
		}
	}
	for _, d := range days {
		day, err := time.Parse(time.DateOnly, d.Date)
		if err != nil || d.Tokens <= 0 || d.Date <= r.Last {
			continue
		}
		if day.AddDate(0, 0, -1).Format(time.DateOnly) != r.Last {
			r.Streak = 0
		}
		r.Streak++
		r.Last = d.Date
		r.Days++
		r.Tokens += d.Tokens
		add("sprout")
		if r.Streak == 3 {
			add("balloons")
		}
		if r.Streak == 7 {
			add("flight")
		}
		if d.Morning {
			add("dawn")
		}
		if d.Night {
			add("moon")
		}
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			add("camp")
		}
		if r.Tokens >= 100_000_000 {
			add("summit")
		}
		if r.Tokens >= 1_000_000_000 {
			add("planet")
		}
		if r.Days == 100 {
			add("pine")
		}
	}
	return r
}

func Night(t time.Time) bool {
	h := t.In(Beijing).Hour()
	return h >= NightStart || h < NightEnd
}
