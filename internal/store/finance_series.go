package store

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// A recurring item has one revision stream. Rules are ordered by first
// period. A nil single cancels its original period, even after a date move.
type financeRule struct {
	From     string `json:"from,omitempty"`
	Day      string `json:"day"` // DD or MM-DD for rules, full booking date for singles
	Name     string `json:"name"`
	Category string `json:"category"`
	Note     string `json:"note,omitempty"`
	Amount   int64  `json:"amount"`
}

func periodLayout(repeat string) string {
	if repeat == "year" {
		return "2006"
	}
	return "2006-01"
}

func validPeriod(repeat, period string) bool {
	d, err := time.Parse(periodLayout(repeat), period)
	return err == nil && d.Year() >= 1970 && d.Year() <= 2200
}

func validPattern(repeat, day string) bool {
	prefix := "2000-01-"
	if repeat == "year" {
		prefix = "2000-"
	}
	_, err := time.Parse(time.DateOnly, prefix+day)
	return err == nil
}

// Only a validated edit command can change the stored rules. A report row
// never has to carry the other periods back to the server.
func (r *FinanceRecord) editEntry(old FinanceRecord, today string) error {
	invalid := fmt.Errorf("%w: 请检查收支日期、金额和修改范围", ErrInvalid)
	if old.ID != "" && old.Repeat != r.Repeat {
		return fmt.Errorf("%w: 重复周期不能更改", ErrInvalid)
	}
	if r.Repeat != "" && r.Repeat != "month" && r.Repeat != "year" {
		return invalid
	}
	if !r.Deleted && r.Scope != "stop" {
		if r.Amount == nil || *r.Amount == 0 || r.Name == "" || r.Category == "" {
			return invalid
		}
		if r.Scope == "future" || r.Scope == "series" {
			if !validPattern(r.Repeat, r.Day) {
				return invalid
			}
		} else {
			if _, err := finDate(r.Day); err != nil {
				return invalid
			}
			if r.Day > today {
				return fmt.Errorf("%w: 收支日期不能晚于今天", ErrInvalid)
			}
		}
	}
	if r.Repeat == "" || old.ID == "" {
		if r.Scope != "" || r.Period != "" {
			return invalid
		}
		if r.Repeat == "" {
			return nil
		}
		n := len(periodLayout(r.Repeat))
		r.Period, r.Day = r.Day[:n], r.Day[n+1:]
		old = FinanceRecord{ID: r.ID, Kind: r.Kind, Repeat: r.Repeat, Period: r.Period}
		r.Scope = "series"
	}
	if !validPeriod(r.Repeat, r.Period) || r.Period < old.Period || old.Until != "" && r.Period >= old.Until {
		return invalid
	}
	if r.Scope == "stop" || r.Scope == "future" && r.Deleted {
		if r.Scope == "stop" && (r.Deleted || old.Until != "") {
			return invalid
		}
		old.Until = r.Period
		*r = old
		return nil
	}
	if r.Deleted && r.Scope == "series" {
		return nil
	}
	if r.Period > today[:len(r.Period)] {
		return invalid
	}
	rule := financeRule{Day: r.Day, Name: r.Name, Category: r.Category, Note: r.Note}
	if !r.Deleted {
		rule.Amount = *r.Amount
	}
	switch r.Scope {
	case "single":
		if old.Singles == nil {
			old.Singles = make(map[string]*financeRule)
		}
		if r.Deleted {
			old.Singles[r.Period] = nil
		} else {
			old.Singles[r.Period] = &rule
		}
	case "series", "future":
		// Use the new rule on the selected period, even if it had a
		// one-off adjustment. Cancellations and other overrides survive.
		if old.Singles[r.Period] != nil {
			delete(old.Singles, r.Period)
		}
		rule.From = r.Period
		if r.Scope == "series" {
			rule.From = old.Period
		}
		i, _ := slices.BinarySearchFunc(old.Rules, rule.From, func(a financeRule, p string) int { return strings.Compare(a.From, p) })
		old.Rules = append(old.Rules[:i], rule)
	default:
		return invalid
	}
	*r = old
	return nil
}

func (r FinanceRecord) eachEntry(start, end time.Time, emit func(FinanceEntry, time.Time)) {
	post := func(entry FinanceRecord, at time.Time) {
		if !at.Before(start) && !at.After(end) {
			emit(FinanceEntry{entry, at.Format(time.DateOnly)}, at)
		}
	}
	if r.Repeat == "" {
		d, _ := finDate(r.Day)
		post(r, d)
		return
	}
	layout := periodLayout(r.Repeat)
	active := func(p string) bool { return p >= r.Period && (r.Until == "" || p < r.Until) }
	resolve := func(p string, rule financeRule, at time.Time) {
		post(FinanceRecord{ID: r.ID, Kind: r.Kind, Version: r.Version, Repeat: r.Repeat, Period: p, Until: r.Until,
			Day: rule.Day, Amount: &rule.Amount, Name: rule.Name, Category: rule.Category, Note: rule.Note}, at)
	}
	// A single may move into the requested window from a different period.
	for p, one := range r.Singles {
		if one != nil && active(p) {
			d, _ := finDate(one.Day)
			// Keep the underlying day selector when editing a moved single.
			index, exact := slices.BinarySearchFunc(r.Rules, p, func(a financeRule, p string) int { return strings.Compare(a.From, p) })
			if !exact {
				index--
			}
			single := *one
			single.Day = r.Rules[index].Day
			resolve(p, single, d)
		}
	}
	step := 1
	if r.Repeat == "year" {
		step = 12
	}
	first := max(r.Period, start.Format(layout))
	d, _ := time.ParseInLocation(layout, first, beijingFinance)
	i := 0
	for ; !d.After(end); d = d.AddDate(0, step, 0) {
		p := d.Format(layout)
		if !active(p) {
			break
		}
		if _, ok := r.Singles[p]; ok {
			continue
		}
		for i+1 < len(r.Rules) && r.Rules[i+1].From <= p {
			i++
		}
		rule := r.Rules[i]
		day := p + "-" + rule.Day
		at, err := time.ParseInLocation(time.DateOnly, day, beijingFinance)
		if err != nil { // valid rule, shorter month
			m, _ := time.ParseInLocation("2006-01", day[:7], beijingFinance)
			at = m.AddDate(0, 1, -1)
		}
		resolve(p, rule, at)
	}
}
