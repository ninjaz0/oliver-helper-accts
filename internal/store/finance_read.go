package store

import (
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
type finAudit struct {
	id, action, actor, target string
	at                        int64
}
type finCard struct {
	id, order, assignment, fault, reason, lossRef, reissue string
	pool                                                   bool
	created, delivered, deleted, lost, faultAt             int64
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
	at      int64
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
			b.categories = append(b.categories, r.Category)
		}
		if !r.Deleted {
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
	read("audit_logs", "id,action,actor,target_id,at", `AND action IN ('exclusive.add','exclusive.assign','shop.reissue')`, z.audit, func(row *sql.Rows) error {
		var a finAudit
		if err := row.Scan(&a.id, &a.action, &a.actor, &a.target, &a.at); err != nil {
			return err
		}
		b.audit = append(b.audit, a)
		return nil
	})
	return b, err
}

// Only pair events within one order. Row order breaks ties between multiple
// replacements in the same second. An automatic replacement also names its
// previous card, except for a first failed login (actor "system").
func (b *financeBook) reconcile() {
	current := map[string]string{}
	history := map[string][]string{}
	seenAuto := map[finMoment]bool{}
	// A gap in either log needs an explicit choice. Never use the next
	// assignment as proof of why or when the previous one ended.
	type gap struct {
		ref, order, account string
		at                  int64
	}
	var gaps, orphaned []gap
	candidates := map[string][]string{}
	confirm := func(ref, order, id, reason string, at int64, extra []string) {
		reissue := reason
		m := b.records["match:"+ref]
		if m.ID != "" {
			id, reason = m.Account, m.Name
		}
		c := b.cards[id]
		if c == nil || c.pool || c.lost > 0 || c.order != "" && c.order != order || c.assignment != "" && c.order == "" || c.delivered > at || c.created > at {
			choices := append(slices.Clone(history[order]), extra...)
			if o := b.orders[order]; o.last != "" {
				choices = append(choices, o.last)
			}
			candidates[ref] = choices
			b.issues = append(b.issues, FinanceIssue{Ref: ref, Order: order, Day: finDay(at), at: at})
			return
		}
		if m.ID == "" {
			if c.deleted > 0 && c.deleted <= at && c.reason != "" {
				reason = c.reason + " · " + reason
			} else if c.faultAt > 0 && c.faultAt <= at {
				switch c.fault {
				case "blocked":
					reason = "封号 · " + reason
				case "password", "code", "missing":
					reason = "登录失效 · " + reason
				case "plan":
					reason = "套餐失效 · " + reason
				}
			}
		}
		c.order, c.lost, c.lossRef, c.reason, c.reissue = order, at, ref, reason, reissue
	}
	for _, a := range b.audit {
		switch a.action {
		case "exclusive.add":
			if c := b.cards[a.target]; c != nil {
				c.created = a.at
			}
		case "exclusive.assign":
			order, shop := strings.CutPrefix(a.actor, "shop:")
			if !shop {
				order = ""
			}
			if shop {
				if prev := current[order]; prev != "" && prev != a.target {
					gaps = append(gaps, gap{"assign:" + a.id, order, prev, a.at})
				}
				current[order] = a.target
				history[order] = append(history[order], a.target)
			}
			if c := b.cards[a.target]; c != nil && c.assignment == "" {
				c.assignment, c.order, c.delivered = a.id, order, a.at
			}
		case "shop.reissue":
			order := a.target
			id := current[order]
			delete(current, order)
			auto := b.auto[finMoment{order, a.at}]
			if a.actor == autoReissueActor {
				seenAuto[finMoment{order, a.at}] = true
				if !slices.Contains(auto, id) {
					id = ""
				}
			}
			reason := "手动补发"
			if a.actor == "system" || a.actor == autoReissueActor {
				reason = "自动补发"
			}
			confirm(a.id, order, id, reason, a.at, auto)
		}
	}
	for k, cards := range b.auto {
		if !seenAuto[k] {
			for _, id := range cards {
				orphaned = append(orphaned, gap{"auto:" + k.order + ":" + id, k.order, id, k.at})
			}
		}
	}
	// Prefer the actual automatic event's date to a later assignment.
	slices.SortFunc(orphaned, func(x, y gap) int { return strings.Compare(x.ref, y.ref) })
	pending := map[string]bool{}
	for _, g := range append(orphaned, gaps...) {
		if c := b.cards[g.account]; pending[g.account] || c != nil && c.lost > 0 {
			continue
		}
		pending[g.account] = true
		method := ""
		if strings.HasPrefix(g.ref, "auto:") {
			method = "自动补发"
		}
		confirm(g.ref, g.order, "", method, g.at, []string{g.account})
	}
	for id, o := range b.orders {
		if c := b.cards[o.card]; c != nil && c.assignment == "" && c.order == "" && o.started != 0 {
			c.order = id
			if c.delivered == 0 {
				c.delivered = o.started
			}
		}
	}
	for id := range b.moved {
		delete(b.cards, id)
	}
	for id, c := range b.cards {
		if c.pool || c.lost > 0 || c.delivered > 0 {
			continue
		}
		if c.deleted != 0 {
			c.lost = c.deleted
			if c.reason == "" {
				c.reason = "库存删除"
			}
		}
		if c.fault == "blocked" && c.faultAt > 0 && (c.lost == 0 || c.faultAt < c.lost) {
			c.lost, c.reason = c.faultAt, "封号"
		}
		if r := b.records["loss:"+id]; r.ID != "" {
			d, _ := finDate(r.Day)
			if c.lost == 0 || d.Unix() <= c.lost {
				c.lost, c.reason = d.Unix(), r.Name
			}
		}
	}

	// Wait until every assignment and loss is known before offering a card.
	// No account addresses or other identity data enter the finance response.
	for i := range b.issues {
		issue := &b.issues[i]
		seen := map[string]bool{}
		for _, id := range candidates[issue.Ref] {
			c := b.cards[id]
			if seen[id] || c == nil || c.pool || c.lossRef != "" || c.created > issue.at || c.delivered > issue.at || id == b.orders[issue.Order].card {
				continue
			}
			if c.order != issue.Order && (c.order != "" || c.assignment != "") {
				continue
			}
			// A missing reissue audit leaves the following assignment as a time
			// boundary only. It cannot be the old card, even within the same second.
			if c.assignment != "" && issue.Ref == "assign:"+c.assignment {
				continue
			}
			seen[id] = true
			choice := FinanceChoice{ID: id, Deleted: c.deleted != 0}
			if c.delivered > 0 {
				choice.Assigned = finDay(c.delivered)
			}
			issue.Choices = append(issue.Choices, choice)
		}
	}
}
