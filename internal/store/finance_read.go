package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// All financial inputs are append-only or have a corresponding audit, ledger
// or deletion entry. Capture the tips together, check again after reading.
// Ordinary quota updates and session heartbeats need not invalidate the cache.
type financeStamp struct{ audit, ledger, orders, gifts, deleted, records, auto int64 }

func (s *Store) financeStamp(ctx context.Context) (v financeStamp, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT max(rowid) FROM audit_logs),0),
 COALESCE((SELECT max(id) FROM wallet_entries),0),
 COALESCE((SELECT max(seq) FROM shop_orders),0),
 COALESCE((SELECT max(seq) FROM gift_codes),0),
 COALESCE((SELECT max(rowid) FROM account_deletions),0),
 COALESCE((SELECT max(seq) FROM finance_records),0),
 COALESCE((SELECT max(rowid) FROM shop_auto_reissues),0)`).Scan(&v.audit, &v.ledger, &v.orders, &v.gifts, &v.deleted, &v.records, &v.auto)
	return
}

type financeCache struct {
	sync.Mutex
	stamp financeStamp
	book  *financeBook
}
type financeBook struct {
	reportMu   sync.Mutex
	lastReport *FinanceReport
	stamp      financeStamp
	orders     map[string]finSale
	cards      map[string]*finCard
	moved      map[string]string
	records    map[string]FinanceRecord
	categories []string
	audit      []finAudit
	auto       map[finMoment][]string
	refunds    []finPayment
	credits    []finPayment
	issues     []FinanceIssue
	matches    map[string]FinanceIssue
	freeLosses []FinanceCard
}
type finSale struct {
	product, name   string
	at, cash, bonus int64
	gift            bool
	card, last      string
	started         int64
}
type finPayment struct {
	ref             string
	at, cash, bonus int64
}
type finMoment struct {
	order string
	at    int64
}

// Preserve the classification at delivery, even if the recipient changes role.
const selfUseDetail = "管理员自用，"

type finAudit struct {
	selfUse                   bool
	id, action, actor, target string
	at                        int64
}
type finDelivery struct {
	selfUse    bool
	ref, order string
	at         int64
}
type finCard struct {
	deliveries                                            []finDelivery
	blocked                                               int64
	id, order, lossOrder, fault, reason, lossRef, reissue string
	pool                                                  bool
	created, delivered, deleted, lost, faultAt            int64
}
type FinanceChoice struct {
	ID       string `json:"id"`
	Assigned string `json:"assigned,omitempty"`
	Deleted  bool   `json:"deleted,omitempty"`
}

type FinanceIssue struct {
	Ref     string          `json:"ref"`
	Order   string          `json:"order"`
	Day     string          `json:"day"`
	Choices []FinanceChoice `json:"choices"`
	Version int64           `json:"version"`
}

func (s *Store) readFinance(ctx context.Context) (*financeBook, error) {
	c := &s.finance
	c.Lock()
	defer c.Unlock()
	stamp, err := s.financeStamp(ctx)
	if err != nil {
		return nil, err
	}
	if c.book != nil && stamp == c.stamp {
		return c.book, nil
	}
	for range 3 {
		b, err := s.loadFinance(ctx, stamp)
		if err != nil {
			return nil, err
		}
		after, err := s.financeStamp(ctx)
		if err != nil {
			return nil, err
		}
		if stamp == after {
			b.stamp = stamp
			b.reconcile()
			c.book, c.stamp = b, stamp
			return b, nil
		}
		stamp = after
	}
	return nil, fmt.Errorf("%w: 账目刚有变动，请刷新", ErrConflict)
}

// Bound work even for a sparse filter. Each SQL statement owns the single
// connection for at most one page; never hold a transaction while aggregating.
func (s *Store) financeRows(ctx context.Context, table, columns, filter string, end int64, scan func(*sql.Rows) error) error {
	if end < 0 {
		if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(max(rowid),0) FROM "+table).Scan(&end); err != nil {
			return err
		}
	}
	const size = 256
	q := "SELECT " + columns + " FROM " + table + " WHERE rowid>? AND rowid<=? " + filter + " ORDER BY rowid"
	for start := int64(0); start < end; start += size {
		rows, err := s.db.QueryContext(ctx, q, start, min(start+size, end))
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = scan(rows); err != nil {
				rows.Close()
				return err
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) loadFinance(ctx context.Context, z financeStamp) (*financeBook, error) {
	b := &financeBook{orders: map[string]finSale{}, cards: map[string]*finCard{}, moved: map[string]string{}, records: map[string]FinanceRecord{}, auto: map[finMoment][]string{}}
	var err error
	read := func(t, cols, filter string, tip int64, fn func(*sql.Rows) error) {
		if err == nil {
			err = s.financeRows(ctx, t, cols, filter, tip, fn)
		}
	}
	read("finance_records", "payload", "AND current=1", z.records, func(row *sql.Rows) error {
		var raw []byte
		var r FinanceRecord
		if err := row.Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Kind == "expense" || r.Kind == "income" {
			if r.Repeat != "" && (len(r.Rules) == 0 || r.Rules[0].From != r.Period || !validPeriod(r.Repeat, r.Period)) {
				return fmt.Errorf("收支系列缺少起始期")
			}
			if r.Category != "" {
				b.categories = append(b.categories, r.Category)
			}
			for _, v := range r.Rules {
				b.categories = append(b.categories, v.Category)
			}
			for _, v := range r.Singles {
				if v != nil {
					b.categories = append(b.categories, v.Category)
				}
			}
		}
		if !r.Deleted || r.Kind == "match" {
			b.records[r.ID] = r
		}
		return nil
	})
	read("exclusive_accounts", "id,created_at,fault,fault_at,service_started_at", "", -1, func(row *sql.Rows) error {
		c := &finCard{}
		if err := row.Scan(&c.id, &c.created, &c.fault, &c.faultAt, &c.delivered); err != nil {
			return err
		}
		b.cards[c.id] = c
		return nil
	})
	read("account_deletions", `account_id,deleted_at,json_extract(impact_json,'$.kind'),COALESCE(json_extract(impact_json,'$.movedTo.accountId'),''),COALESCE(unixepoch(json_extract(impact_json,'$.serviceStartedAt')),0),
 CASE WHEN reason IN ('封号','登录失效','套餐失效') THEN reason ELSE '' END`, "", z.deleted, func(row *sql.Rows) error {
		var id, kind, moved, reason string
		var at, started int64
		if err := row.Scan(&id, &at, &kind, &moved, &started, &reason); err != nil {
			return err
		}
		if moved != "" {
			b.moved[moved] = id
		}
		b.cards[id] = &finCard{id: id, pool: kind != UserKindExclusive, deleted: at, delivered: started, reason: reason}
		return nil
	})
	read("accounts", "id,created_at", "AND exclusive_id IS NULL", -1, func(row *sql.Rows) error {
		var id string
		var at int64
		if err := row.Scan(&id, &at); err != nil {
			return err
		}
		if b.moved[id] != "" {
			delete(b.cards, id)
			return nil
		}
		if c := b.cards[id]; c != nil {
			if c.pool {
				c.created = at
			}
		} else {
			b.cards[id] = &finCard{id: id, pool: true, created: at}
		}
		return nil
	})
	read("shop_orders", "id,product_id,name,paid_at,cash,bonus,card_id,last_card_id,started_at", "", z.orders, func(row *sql.Rows) error {
		var id string
		var v finSale
		if err := row.Scan(&id, &v.product, &v.name, &v.at, &v.cash, &v.bonus, &v.card, &v.last, &v.started); err != nil {
			return err
		}
		b.orders[id] = v
		return nil
	})
	read("gift_codes", "id,product_id,name,created_at,cash,bonus,COALESCE(order_id,'')", "", z.gifts, func(row *sql.Rows) error {
		var id, order string
		var v finSale
		if err := row.Scan(&id, &v.product, &v.name, &v.at, &v.cash, &v.bonus, &order); err != nil {
			return err
		}
		if v.cash+v.bonus > 0 {
			b.orders[id] = v
		}
		if order != "" {
			o := b.orders[order]
			o.gift = true
			b.orders[order] = o
		}
		return nil
	})
	read("wallet_entries", "kind,ref,at,cash,bonus", `AND (kind='order_refund' OR (kind='topup' AND EXISTS(SELECT 1 FROM topups WHERE no=wallet_entries.ref AND provider='zpay')))`, z.ledger, func(row *sql.Rows) error {
		var p finPayment
		var kind string
		if err := row.Scan(&kind, &p.ref, &p.at, &p.cash, &p.bonus); err != nil {
			return err
		}
		if kind == "topup" {
			b.credits = append(b.credits, p)
		} else {
			b.refunds = append(b.refunds, p)
		}
		return nil
	})
	read("shop_auto_reissues", "order_id,at,card_id", "", z.auto, func(row *sql.Rows) error {
		var k finMoment
		var id string
		if err := row.Scan(&k.order, &k.at, &id); err != nil {
			return err
		}
		b.auto[k] = append(b.auto[k], id)
		return nil
	})
	read("audit_logs", "id,action,actor,target_id,at,instr(detail,'"+selfUseDetail+"')=1", `AND (action IN ('exclusive.add','exclusive.assign','shop.reissue') OR (action='exclusive.fault' AND detail='`+NoteBlocked+`'))`, z.audit, func(row *sql.Rows) error {
		var a finAudit
		if err := row.Scan(&a.id, &a.action, &a.actor, &a.target, &a.at, &a.selfUse); err != nil {
			return err
		}
		b.audit = append(b.audit, a)
		return nil
	})
	return b, err
}

// Follow assignments in audit order. One purchase can have many deliveries,
// but only the first delivery (or an earlier stock loss) consumes its cost.
func (b *financeBook) reconcile() {
	b.matches = make(map[string]FinanceIssue)
	b.issues = nil
	b.freeLosses = nil
	for id := range b.moved {
		delete(b.cards, id)
	}
	last := map[string]string{}
	for _, a := range b.audit {
		c := b.cards[a.target]
		switch a.action {
		case "shop.reissue":
			last[a.target] = a.id
		case "exclusive.add":
			if c != nil {
				c.created = a.at
			}
		case "exclusive.fault":
			// Only explicit blocked-account audits were loaded. The live fault
			// can be cleared when the account returns to inventory.
			if c != nil && len(c.deliveries) == 0 && c.blocked == 0 {
				c.blocked = a.at
			}
		case "exclusive.assign":
			if c == nil {
				continue
			}
			order, shop := strings.CutPrefix(a.actor, "shop:")
			if !shop {
				order = ""
			}
			if len(c.deliveries) == 0 {
				c.order, c.delivered = order, a.at
			}
			c.deliveries = append(c.deliveries, finDelivery{ref: a.id, order: order, at: a.at, selfUse: !shop && a.selfUse})
		}
	}
	for id, o := range b.orders {
		if c := b.cards[o.card]; c != nil && len(c.deliveries) == 0 && o.started != 0 {
			c.order = id
			if c.delivered == 0 {
				c.delivered = o.started
			}
		}
	}
	for id, c := range b.cards {
		if c.pool {
			continue
		}
		if c.delivered == 0 && c.deleted != 0 {
			c.lost = c.deleted
			if c.reason == "" {
				c.reason = "库存删除"
			}
		}
		if c.fault == "blocked" && c.faultAt > 0 && (c.delivered == 0 || c.faultAt < c.delivered) && c.blocked == 0 {
			c.blocked = c.faultAt
		}
		if c.blocked > 0 && (c.delivered == 0 || c.blocked <= c.delivered) && (c.lost == 0 || c.blocked < c.lost) {
			c.lost, c.reason = c.blocked, "封号"
		}
		if r := b.records["loss:"+id]; r.ID != "" {
			d, _ := finDate(r.Day)
			if c.lost == 0 || d.Unix() <= c.lost {
				c.lost, c.reason = d.Unix(), r.Name
			}
		}
	}

	type replacement struct {
		ref, order, card, method string
		at                       int64
		choices                  []string
	}
	history := map[string][]string{}
	beforeReissue := map[string]string{}
	lastCard := map[string]string{}
	current := map[string]string{}
	seenAuto := map[finMoment]bool{}
	var events []replacement
	for _, a := range b.audit {
		switch a.action {
		case "exclusive.assign":
			order, shop := strings.CutPrefix(a.actor, "shop:")
			if !shop {
				continue
			}
			if prev := current[order]; prev != "" && prev != a.target {
				events = append(events, replacement{ref: "assign:" + a.id, order: order, at: a.at, choices: history[order]})
			}
			current[order] = a.target
			history[order] = append(history[order], a.target)
		case "shop.reissue":
			order := a.target
			id := current[order]
			beforeReissue[a.id] = id
			delete(current, order)
			k := finMoment{order, a.at}
			auto := b.auto[k]
			if a.actor == autoReissueActor {
				seenAuto[k] = true
				if !slices.Contains(auto, id) {
					id = ""
				}
			}
			method := "手动补发"
			if a.actor == "system" || a.actor == autoReissueActor {
				method = "自动补发"
			}
			choices := append(slices.Clone(history[order]), auto...)
			// last_card_id describes only the latest replacement of this order.
			if old := b.orders[order].last; last[order] == a.id && old != "" {
				lastCard[a.id] = old
				choices = append(choices, old)
				if old != id {
					id = ""
				}
			}
			events = append(events, replacement{a.id, order, id, method, a.at, choices})
		}
	}
	// A missing audit and the following assignment describe just one gap.
	orphan := map[[2]string]bool{}
	for k, ids := range b.auto {
		if seenAuto[k] {
			continue
		}
		for _, id := range ids {
			orphan[[2]string{k.order, id}] = true
			events = append(events, replacement{"auto:" + k.order + ":" + id, k.order, "", "自动补发", k.at, []string{id}})
		}
	}
	slices.SortStableFunc(events, func(x, y replacement) int { return cmp.Compare(x.at, y.at) })
	pending := make([]string, 0)
	for _, e := range events {
		if strings.HasPrefix(e.ref, "assign:") && orphan[[2]string{e.order, e.choices[len(e.choices)-1]}] {
			continue
		}
		m := b.records["match:"+e.ref]
		id := e.card
		if id == "" || b.cards[id] == nil || m.Confirmed || m.ID != "" && id != m.Account {
			// last_card_id can change after another replacement. Keep the
			// previously confirmed delivery available for editing and undo.
			if m.Account != "" {
				e.choices = append(slices.Clone(e.choices), m.Account)
			}
			issue := FinanceIssue{Ref: e.ref, Order: e.order, Day: finDay(e.at), Version: m.Version}
			seen := map[string]bool{}
			for _, candidate := range e.choices {
				c := b.cards[candidate]
				verified := candidate == m.Account || candidate == lastCard[e.ref]
				if seen[candidate] || c == nil || c.pool || c.created > e.at || candidate != m.Account && candidate == b.orders[e.order].card || !verified && c.delivered > e.at {
					continue
				}
				seen[candidate] = true
				choice := FinanceChoice{ID: candidate, Deleted: c.deleted != 0}
				// Without an assignment audit, automatic replacement evidence or
				// last_card_id may still identify a card. Never borrow another order's delivery.
				for _, d := range c.deliveries {
					if d.at <= e.at && d.order == e.order {
						choice.Assigned = finDay(d.at)
					}
				}
				if !verified && choice.Assigned == "" && len(c.deliveries) > 0 && c.delivered <= e.at {
					continue
				}
				if !verified && choice.Assigned == "" && c.order != "" && c.order != e.order && c.delivered <= e.at {
					continue
				}
				issue.Choices = append(issue.Choices, choice)
			}
			b.matches[e.ref] = issue
			if m.ID == "" || m.Deleted {
				pending = append(pending, e.ref)
				continue
			}
			id = m.Account
		}
		c := b.cards[id]
		if c == nil || c.pool {
			continue
		}
		reason := e.method
		if m.ID != "" && !m.Deleted {
			reason = m.Name
		} else if c.deleted > 0 && c.deleted <= e.at && c.reason != "" {
			reason = c.reason + " · " + reason
		} else if c.faultAt > 0 && c.faultAt <= e.at {
			switch c.fault {
			case "blocked":
				reason = "封号 · " + reason
			case "password", "code", "missing":
				reason = "登录失效 · " + reason
			case "plan":
				reason = "套餐失效 · " + reason
			}
		}
		if c.lost != 0 && c.lost <= e.at && (c.lossRef != "" || c.blocked > 0 || c.delivered > 0 || b.records["loss:"+id].ID != "") {
			row := FinanceCard{ID: id, Order: e.order, Lost: finDay(e.at), Reissue: e.method, Reason: reason, NoCharge: true}
			if m.ID != "" && !m.Deleted {
				row.Link = &m
			}
			b.freeLosses = append(b.freeLosses, row)
			continue
		}
		c.lossOrder, c.lost, c.lossRef, c.reason, c.reissue = e.order, e.at, e.ref, reason, e.method
	}
	// Exclude a delivery already consumed on this order. A new assignment of
	// the same account (here or on another order) is still eligible.
	for ref, issue := range b.matches {
		issue.Choices = slices.DeleteFunc(issue.Choices, func(v FinanceChoice) bool {
			c := b.cards[v.ID]
			if c.lossRef == "" || c.lossRef == ref || c.lossOrder != issue.Order {
				return false
			}
			return lastCard[ref] != v.ID && beforeReissue[ref] != v.ID && b.records["match:"+ref].Account != v.ID
		})
		b.matches[ref] = issue
	}
	for _, ref := range pending {
		b.issues = append(b.issues, b.matches[ref])
	}
}
