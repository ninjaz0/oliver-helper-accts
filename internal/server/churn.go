package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const visitDay = 86400

type visit struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Version   string  `json:"version"`
	Plan      string  `json:"plan,omitempty"`
	Start     int64   `json:"start,omitempty"`
	End       int64   `json:"end,omitempty"`
	Seen      int64   `json:"seen,omitempty"`
	Last      int64   `json:"last,omitempty"`
	Days      int     `json:"days,omitempty"`
	Frequency float64 `json:"frequency,omitempty"`
	Errors    int     `json:"errors,omitempty"`
	Renewals  int     `json:"renewals,omitempty"`
	Contacted int64   `json:"contacted,omitempty"`
	Until     int64   `json:"until,omitempty"`
	due       int64
}

type visitList struct {
	Items   []visit `json:"items"`
	Total   int     `json:"total"`
	Expired int     `json:"expired"`
	Renewed int     `json:"renewed"`
	Offset  int     `json:"offset"`
	Now     int64   `json:"now"`
}

type visitCache struct {
	actions       sync.Mutex // serialize changes with publication of the affected row
	mu            sync.RWMutex
	changes       uint64
	ready, failed bool
	list          visitList
	contacts      []visit
}

func (s *Server) visitFor(ctx context.Context, f store.ChurnFacts, now int64) (visit, error) {
	v := visit{ID: f.ID, Name: f.Name}
	if f.Until > now {
		v.Kind, v.Version, v.Contacted, v.Until = "contacted", f.Mark, f.Contacted, f.Until
		return v, nil
	}
	if f.Blocked || f.Order == "" || now-f.Start < 3*visitDay {
		return visit{}, nil
	}
	v.Plan, v.Start, v.End, v.Seen, v.Renewals = f.Plan, f.Start, f.End, f.Seen, f.Renewals
	if f.End <= now {
		if now-f.End < 2*visitDay || now-f.End > 30*visitDay {
			return visit{}, nil
		}
		v.Kind, v.due = "expired", f.End+2*visitDay
	} else {
		if !s.usageEnabled() || s.usageStore == nil || s.usageFailed || f.HasDevice && f.Seen < now-2*visitDay {
			return visit{}, nil
		}
		u, err := s.usageStore.ChurnUsage(ctx, f.ID, f.Since, now)
		if err != nil {
			return visit{}, err
		}
		switch {
		case f.First && !f.SignedIn && u.Empty:
			v.Kind, v.Errors, v.due = "first", f.Errors, f.Start+3*visitDay
		case u.Device != "":
			ok, err := s.store.ChurnDevice(ctx, f.ID, u.Device, now-2*visitDay)
			if err != nil || !ok {
				return visit{}, err
			}
			v.Kind, v.Last, v.Days, v.Frequency, v.due = "idle", u.Last, u.Days, float64(u.MedianTwice)/2, u.Last+int64(u.Threshold)*visitDay
		default:
			return visit{}, nil
		}
	}
	v.Version = f.Order + "/" + v.Kind + "/" + strconv.FormatInt(v.due, 10)
	return v, nil
}

// Keep the most urgent group first, then alternate between the two others.
func orderVisits(items []visit) []visit {
	var first, idle, expired []visit
	slices.SortFunc(items, func(a, b visit) int {
		if a.Kind != b.Kind {
			return cmp.Compare(a.Kind, b.Kind)
		}
		if a.Kind == "first" && (a.Errors > 0) != (b.Errors > 0) {
			return cmp.Compare(b.Errors, a.Errors)
		}
		return cmp.Or(cmp.Compare(b.due, a.due), cmp.Compare(a.ID, b.ID))
	})
	for _, v := range items {
		switch v.Kind {
		case "first":
			first = append(first, v)
		case "idle":
			idle = append(idle, v)
		case "expired":
			expired = append(expired, v)
		}
	}
	for i := 0; i < max(len(idle), len(expired)); i++ {
		if i < len(idle) {
			first = append(first, idle[i])
		}
		if i < len(expired) {
			first = append(first, expired[i])
		}
	}
	return first
}

var visitZone = time.FixedZone("CST", 8*3600)

func (s *Server) buildVisits(ctx context.Context) (visitList, []visit, error) {
	now := s.store.Now().In(visitZone)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, visitZone).Unix()
	list := visitList{Now: now.Unix()}
	var contacts []visit
	after := ""
	for {
		ids, err := s.store.ChurnIDs(ctx, after)
		if err != nil {
			return list, nil, err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			after = id
			f, err := s.store.ChurnFacts(ctx, id, list.Now)
			if err != nil {
				return list, nil, err
			}
			if f.Expiry >= month {
				list.Expired++
				if f.Renewed {
					list.Renewed++
				}
			}
			v, err := s.visitFor(ctx, f, list.Now)
			if err != nil {
				return list, nil, err
			}
			if v.Kind == "contacted" {
				contacts = append(contacts, v)
			} else if v.Kind != "" {
				list.Items = append(list.Items, v)
			}
		}
		// Yield the single SQLite connections between pages.
		select {
		case <-ctx.Done():
			return list, nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	list.Items = orderVisits(list.Items)
	slices.SortFunc(contacts, func(a, b visit) int { return cmp.Compare(b.Contacted, a.Contacted) })
	return list, contacts, nil
}

func (s *Server) refreshVisits(ctx context.Context) bool {
	c := &s.visits
	c.mu.RLock()
	changes := c.changes
	c.mu.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	list, contacts, err := s.buildVisits(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.ReportProblem("churn", "回访名单计算失败："+err.Error())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failed = true
		return false
	}
	// Never overwrite a mark made while the scan was running.
	if changes != c.changes {
		return false
	}
	c.ready, c.failed, c.list, c.contacts = true, false, list, contacts
	return true
}

func (s *Server) RunVisits(ctx context.Context) {
	defer s.errors.RecoverGo("churn")
	for ctx.Err() == nil {
		delay := time.Hour
		if !s.refreshVisits(ctx) {
			delay = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (s *Server) handleVisits(w http.ResponseWriter, r *http.Request, _ authCtx) {
	c := &s.visits
	q := r.URL.Query()
	off, _ := strconv.Atoi(q.Get("offset"))
	c.mu.RLock()
	ready, failed, list := c.ready, c.failed, c.list
	limit := 30
	switch q.Get("view") {
	case "contacted":
		list.Items = c.contacts
	case "all":
	default:
		limit = 3
		off = 0
	}
	list.Total = len(list.Items)
	if off < 0 || off >= list.Total {
		off = 0
	}
	list.Offset = off
	list.Items = append([]visit{}, list.Items[off:off+min(limit, list.Total-off)]...)
	c.mu.RUnlock()
	if failed {
		writeErr(w, 503, "回访名单加载失败")
		return
	}
	if !ready {
		writeJSON(w, 202, map[string]bool{"loading": true})
		return
	}
	list.Now = s.store.Now().Unix()
	writeJSON(w, 200, list)
}

func (s *Server) handleVisit(w http.ResponseWriter, r *http.Request, a authCtx) {
	var in struct{ Action, Version string }
	if !decodeJSON(w, r, &in, 2048) {
		return
	}
	if in.Action != "detail" && in.Action != "mark" && in.Action != "undo" && in.Action != "copy" {
		writeErr(w, 400, "不支持的操作")
		return
	}
	c := &s.visits
	if in.Action == "mark" || in.Action == "undo" {
		c.actions.Lock()
		defer c.actions.Unlock()
	}
	id := r.PathValue("id")
	ctx := r.Context()
	now := s.store.Now().Unix()
	f, err := s.store.ChurnFacts(ctx, id, now)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// The browser starts copying on the click. Audit that request even if
	// the following recheck discovers a stale row.
	if in.Action == "copy" && f.ID != "" {
		if err := s.store.RecordAudit("", a.actor(), "churn.copy", "tenant", f.ID, ""); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	v, err := s.visitFor(ctx, f, now)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if v.Kind == "" || in.Version != v.Version || (in.Action == "undo") != (v.Kind == "contacted") {
		c.mu.Lock()
		c.changes++
		stale := func(row visit) bool { return row.ID == id && row.Version == in.Version }
		c.list.Items = slices.DeleteFunc(c.list.Items, stale)
		c.contacts = slices.DeleteFunc(c.contacts, stale)
		c.mu.Unlock()
		writeErr(w, 409, "客户状态已变化，已更新名单")
		return
	}
	if in.Action == "detail" || in.Action == "copy" {
		writeJSON(w, 200, v)
		return
	}
	result, err := s.store.ChurnAction(ctx, f, a.actor(), in.Action)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, 409, "客户状态已变化，请刷新名单")
			return
		}
		writeStoreErr(w, err)
		return
	}
	// A disconnected browser cannot undo a committed change.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	fresh, err := s.store.ChurnFacts(ctx, id, now)
	if err == nil {
		v, err = s.visitFor(ctx, fresh, now)
	}
	c.mu.Lock()
	c.changes++
	match := func(row visit) bool { return row.ID == id }
	c.list.Items = slices.DeleteFunc(c.list.Items, match)
	c.contacts = slices.DeleteFunc(c.contacts, match)
	if err == nil {
		if v.Kind == "contacted" {
			c.contacts = append([]visit{v}, c.contacts...)
		} else if v.Kind != "" {
			c.list.Items = orderVisits(append(c.list.Items, v))
		}
	}
	c.mu.Unlock()
	writeJSON(w, 200, map[string]any{"mark": result.Mark, "until": result.Until})
}
