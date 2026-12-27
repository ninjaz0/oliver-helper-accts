package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

type FinanceTotals struct {
	Income      int64 `json:"income"`
	OtherIncome int64 `json:"otherIncome"`
	Bonus       int64 `json:"bonus"`
	Account     int64 `json:"account"`
	Pool        int64 `json:"pool"`
	Loss        int64 `json:"loss"`
	Recovered   int64 `json:"recovered"`
	Other       int64 `json:"other"`
	Fees        int64 `json:"fees"`
	Cost        int64 `json:"cost"`
	Profit      int64 `json:"profit"`
	Sold        int64 `json:"sold"`
}

func (t *FinanceTotals) add(v FinanceTotals) {
	t.Income += v.Income + v.OtherIncome
	t.OtherIncome += v.OtherIncome
	t.Bonus += v.Bonus
	t.Account += v.Account
	t.Pool += v.Pool
	t.Loss += v.Loss - v.Recovered
	t.Recovered += v.Recovered
	t.Other += v.Other
	t.Fees += v.Fees
	t.Sold += v.Sold
	t.Cost = t.Account + t.Pool + t.Loss + t.Other + t.Fees
	t.Profit = t.Income - t.Cost
}

type FinanceProduct struct {
	FinanceTotals
	Name    string `json:"name"`
	Missing int    `json:"missing"`
	nameAt  int64
}
type FinanceCard struct {
	ID         string          `json:"id"`
	Pool       bool            `json:"pool"`
	Deleted    bool            `json:"deleted"`
	Order      string          `json:"order,omitempty"`
	Direct     bool            `json:"direct,omitempty"`
	Stock      bool            `json:"stock,omitempty"`
	Missing    bool            `json:"missing,omitempty"`
	Cost       FinanceRecord   `json:"cost"`
	Sales      []FinanceRecord `json:"sales,omitempty"`
	Match      *FinanceIssue   `json:"match,omitempty"`
	NoCharge   bool            `json:"noCharge,omitempty"`
	Sale       *FinanceRecord  `json:"sale,omitempty"`
	Lost       string          `json:"lost,omitempty"`
	Reissue    string          `json:"reissue,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Link       *FinanceRecord  `json:"link,omitempty"`
	Recoveries []FinanceRecord `json:"recoveries,omitempty"`
	Recovered  int64           `json:"recovered"`
	Gross      int64           `json:"gross"`
}
type FinanceEntry struct {
	FinanceRecord
	Date string `json:"date"`
}
type FinancePeriod struct {
	From    string                    `json:"from"`
	To      string                    `json:"to"`
	Total   FinanceTotals             `json:"total"`
	Days    map[string]*FinanceTotals `json:"days"`
	Missing int                       `json:"missing"`
}
type FinanceReport struct {
	FinancePeriod
	Previous   FinancePeriod              `json:"previous"`
	Products   map[string]*FinanceProduct `json:"products"`
	Inventory  int64                      `json:"inventory"`
	Unpriced   int                        `json:"unpriced"`
	Losses     []FinanceCard              `json:"losses"`
	Issues     []FinanceIssue             `json:"issues"`
	Entries    []FinanceEntry             `json:"entries"`
	Categories []string                   `json:"categories"`
	Rates      []FinanceRecord            `json:"rates"`
	cards      []FinanceCard
	moved      map[string]string
}

func (p FinancePeriod) includes(day string) bool { return day >= p.From && day <= p.To }
func (p *FinancePeriod) post(day string, v FinanceTotals) {
	p.Total.add(v)
	if p.Days[day] == nil {
		p.Days[day] = &FinanceTotals{}
	}
	p.Days[day].add(v)
}

func (s *Store) Finance(ctx context.Context, from, to, prev, prevTo string) (*FinanceReport, error) {
	a, err := finDate(from)
	if err != nil {
		return nil, err
	}
	z, err := finDate(to)
	if err != nil {
		return nil, err
	}
	if z.Before(a) || z.After(s.Now()) || z.Sub(a) > 3660*24*time.Hour {
		return nil, fmt.Errorf("%w: 日期范围应在今天以前或含今天，最多十年", ErrInvalid)
	}
	if prev == "" {
		prev = a.AddDate(0, 0, -1).Add(-z.Sub(a)).Format(time.DateOnly)
	}
	start, err := finDate(prev)
	if err != nil || !start.Before(a) || a.Sub(start) > 3661*24*time.Hour {
		return nil, fmt.Errorf("%w: 对比日期无效", ErrInvalid)
	}
	b, err := s.readFinance(ctx)
	if err != nil {
		return nil, err
	}
	if prevTo == "" {
		prevTo = a.AddDate(0, 0, -1).Format(time.DateOnly)
	}
	if _, err := finDate(prevTo); err != nil || prevTo < prev || prevTo >= from {
		return nil, fmt.Errorf("%w: 对比截止日期无效", ErrInvalid)
	}
	b.reportMu.Lock()
	defer b.reportMu.Unlock()
	if r := b.lastReport; r != nil && r.From == from && r.To == to && r.Previous.From == prev && r.Previous.To == prevTo {
		return r, nil
	}
	b.lastReport = b.report(start, a, z, prevTo)
	return b.lastReport, nil
}

func (b *financeBook) report(start, a, z time.Time, prevTo string) *FinanceReport {
	period := func(x, y time.Time) FinancePeriod {
		return FinancePeriod{From: x.Format(time.DateOnly), To: y.Format(time.DateOnly), Days: map[string]*FinanceTotals{}}
	}
	r := &FinanceReport{FinancePeriod: period(a, z), Previous: period(start, a.AddDate(0, 0, -1)), Products: map[string]*FinanceProduct{}, Categories: []string{"服务器", "域名", "代理", "推广", "人工", "其他"}}
	r.moved = b.moved
	r.Previous.To = prevTo
	first, end := start.Unix(), z.AddDate(0, 0, 1).Unix()
	post := func(at int64, sale finSale, v FinanceTotals) *FinanceProduct {
		if at < first || at >= end {
			return nil
		}
		d := finDay(at)
		if at < a.Unix() {
			if d <= prevTo {
				r.Previous.post(d, v)
			}
			return nil
		}
		r.post(d, v)
		if sale.product == "" {
			return nil
		}
		p := r.Products[sale.product]
		if p == nil {
			p = &FinanceProduct{}
			r.Products[sale.product] = p
		}
		if sale.at > p.nameAt || sale.at == p.nameAt && sale.name > p.Name {
			p.nameAt, p.Name = sale.at, sale.name
		}
		p.add(v)
		return p
	}
	for _, o := range b.orders {
		if !o.gift && o.cash+o.bonus > 0 {
			post(o.at, o, FinanceTotals{Income: o.cash, Bonus: o.bonus, Sold: 1})
		}
	}
	refunded := map[string]int64{}
	for _, m := range b.refunds {
		o, ok := b.orders[m.ref]
		if !ok || o.gift || o.cash+o.bonus == 0 {
			continue
		}
		refunded[m.ref] += m.cash + m.bonus
		v := FinanceTotals{Income: -m.cash, Bonus: -m.bonus}
		if refunded[m.ref] == o.cash+o.bonus {
			v.Sold = -1
		}
		post(m.at, o, v)
	}
	categories := map[string]bool{}
	for _, key := range r.Categories {
		categories[key] = true
	}
	for _, key := range b.categories {
		if !categories[key] {
			categories[key] = true
			r.Categories = append(r.Categories, key)
		}
	}
	slices.Sort(r.Categories[6:])
	// Match legacy skip rows by occurrence month/year, even when the
	// anchor date has since moved.
	skipped := map[string]bool{}
	for _, e := range b.records {
		if e.Kind == "skip" {
			key := cmp.Or(e.Series, e.Ref)
			skipped[key+":"+e.Day[:7]] = true
			skipped[key+":"+e.Day[:4]] = true
		}
	}
	recoveries := map[string][]FinanceRecord{}
	for _, e := range b.records {
		switch e.Kind {
		case "rate":
			r.Rates = append(r.Rates, e)
		case "recovery":
			recoveries[e.Account] = append(recoveries[e.Account], e)
		case "income", "expense":
			for _, d := range occurrences(e, start, z) {
				if skipped[cmp.Or(e.Series, e.ID)+":"+periodKey(e.Repeat, d.Format(time.DateOnly))] {
					continue
				}
				v := FinanceTotals{}
				if e.Kind == "income" {
					v.OtherIncome = *e.Amount
				} else {
					v.Other = *e.Amount
				}
				post(d.Unix(), finSale{}, v)
				if !d.Before(a) {
					r.Entries = append(r.Entries, FinanceEntry{e, d.Format(time.DateOnly)})
				}
			}
		}
	}
	slices.SortFunc(r.Rates, func(x, y FinanceRecord) int { return strings.Compare(x.Day, y.Day) })
	for _, p := range b.credits {
		if p.at < first || p.at >= end {
			continue
		}
		day := finDay(p.at)
		i := sortRate(r.Rates, day)
		if i >= 0 {
			basisPoints := *r.Rates[i].Amount
			post(p.at, finSale{}, FinanceTotals{Fees: (p.cash*basisPoints + 5000) / 10000})
		}
	}
	for _, issue := range b.issues {
		if r.includes(issue.Day) {
			r.Issues = append(r.Issues, issue)
		}
	}
	for id, c := range b.cards {
		if c.created >= end {
			continue
		}
		f := FinanceCard{ID: id, Pool: c.pool, Order: c.order, Deleted: c.deleted > 0, Cost: b.records["cost:"+id]}
		amount := int64(0)
		missing := f.Cost.Amount == nil
		if !missing {
			amount = *f.Cost.Amount
		}
		sale := b.orders[c.order]
		direct := finSale{product: "direct", name: "直接分配"}
		for i, d := range c.deliveries {
			if d.order != "" || d.at >= end {
				continue
			}
			if i == 0 {
				sale = direct
			}
			e := b.records["sale:"+d.ref]
			e.Ref, e.Day = d.ref, finDay(d.at)
			f.Direct = true
			f.Sale = &e
			f.Sales = append(f.Sales, e)
			if e.Amount != nil {
				post(d.at, direct, FinanceTotals{Income: *e.Amount, Sold: 1})
			}
		}
		var affected, prior bool
		var product *FinanceProduct
		cost := func(at int64, target finSale, v FinanceTotals) {
			if at <= 0 || at >= end {
				return
			}
			if at >= a.Unix() {
				affected = true
			} else if at >= first && finDay(at) <= prevTo {
				prior = true
			}
			if p := post(at, target, v); p != nil {
				product = p
			}
		}
		switch {
		case c.pool:
			cost(c.created, sale, FinanceTotals{Pool: amount})
		case c.delivered > 0 && c.delivered < end && (c.lost == 0 || c.delivered <= c.lost && c.lossRef != ""):
			cost(c.delivered, sale, FinanceTotals{Account: amount})
		case c.lost == 0 || c.lost >= end:
			f.Stock = true
			r.Inventory += amount
			if missing {
				r.Unpriced++
			}
		}
		hasLoss := c.lost > 0 && c.lost < end
		lossSale := b.orders[c.lossOrder]
		if hasLoss {
			f.Lost, f.Reason, f.Reissue, f.Order = finDay(c.lost), c.reason, c.reissue, c.lossOrder
			e := b.records["loss:"+id]
			if c.lossRef != "" {
				e = b.records["match:"+c.lossRef]
				if e.ID == "" || e.Deleted {
					e = FinanceRecord{Kind: "match", Account: id, Ref: c.lossRef, Name: c.reason, Version: e.Version}
				}
				if issue, ok := b.matches[c.lossRef]; ok {
					f.Match = &issue
				}
				if c.delivered > 0 && c.delivered <= c.lost {
					cost(c.lost, sale, FinanceTotals{Account: -amount})
				}
			}
			f.Link = &e
			cost(c.lost, lossSale, FinanceTotals{Loss: amount})
			if r.includes(f.Lost) {
				f.Gross = amount
			}
		}
		// Receipts stay on their arrival dates even if a later delivery,
		// correction or withdrawal changes the classification of a loss.
		for _, rec := range recoveries[id] {
			d, _ := finDate(rec.Day)
			if d.Unix() >= end {
				continue
			}
			f.Recoveries = append(f.Recoveries, rec)
			switch {
			case hasLoss && rec.Day >= f.Lost:
				post(d.Unix(), lossSale, FinanceTotals{Recovered: *rec.Amount})
				if r.includes(rec.Day) {
					f.Recovered += *rec.Amount
				}
			case c.pool:
				post(d.Unix(), finSale{}, FinanceTotals{Pool: -*rec.Amount})
			default:
				target := sale
				if c.delivered == 0 || finDay(c.delivered) > rec.Day {
					target = finSale{}
				}
				post(d.Unix(), target, FinanceTotals{Account: -*rec.Amount})
			}
		}
		if hasLoss && (r.includes(f.Lost) || f.Recovered != 0) {
			r.Losses = append(r.Losses, f)
		}
		if missing && affected {
			f.Missing = true
			r.Missing++
			if product != nil {
				product.Missing++
			}
		}
		if missing && prior {
			r.Previous.Missing++
		}
		r.cards = append(r.cards, f)
	}
	for _, loss := range b.freeLosses {
		if r.includes(loss.Lost) {
			if loss.Link != nil {
				if issue, ok := b.matches[loss.Link.Ref]; ok {
					loss.Match = &issue
				}
			}
			r.Losses = append(r.Losses, loss)
		}
	}
	slices.SortFunc(r.cards, func(x, y FinanceCard) int { return strings.Compare(x.ID, y.ID) })
	slices.SortFunc(r.Losses, func(x, y FinanceCard) int {
		return cmp.Or(strings.Compare(y.Lost, x.Lost), strings.Compare(x.ID, y.ID))
	})
	slices.SortFunc(r.Entries, func(x, y FinanceEntry) int {
		return cmp.Or(strings.Compare(y.Date, x.Date), strings.Compare(x.ID, y.ID))
	})
	return r
}
func periodKey(repeat, day string) string {
	switch repeat {
	case "month":
		return day[:7]
	case "year":
		return day[:4]
	}
	return day
}

func sortRate(rates []FinanceRecord, day string) int {
	i, ok := slices.BinarySearchFunc(rates, day, func(e FinanceRecord, d string) int { return strings.Compare(e.Day, d) })
	if !ok {
		i--
	}
	return i
}

// Anchor to the original day, not the clamped date of the previous month.
func occurrences(e FinanceRecord, start, end time.Time) []time.Time {
	d, _ := finDate(e.Day)
	if e.Repeat == "" {
		if d.Before(start) || d.After(end) || e.Until != "" && e.Day >= e.Until {
			return nil
		}
		return []time.Time{d}
	}
	step := 1
	if e.Repeat == "year" {
		step = 12
	}
	var days []time.Time
	for m := d.AddDate(0, 0, 1-d.Day()); !m.After(end); m = m.AddDate(0, step, 0) {
		day := m.AddDate(0, 0, min(max(d.Day(), e.Anchor), m.AddDate(0, 1, -1).Day())-1)
		if day.After(end) || e.Until != "" && day.Format(time.DateOnly) >= e.Until {
			break
		}
		if !day.Before(start) {
			days = append(days, day)
		}
	}
	return days
}

func (r *FinanceReport) Accounts(filter, id string, offset int) ([]FinanceCard, int) {
	if orig := r.moved[id]; orig != "" {
		id = orig
	}
	var page []FinanceCard
	total := 0
	for _, c := range r.cards {
		if id != "" && c.ID != id || filter == "missing" && !c.Missing || filter == "blank" && c.Cost.Amount != nil || filter == "stock" && !c.Stock || filter == "direct" && !c.Direct {
			continue
		}
		if total >= offset && len(page) < 50 {
			page = append(page, c)
		}
		total++
	}
	return page, total
}
