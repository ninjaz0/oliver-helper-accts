package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

//go:embed finance.sql
var financeSchema string

var beijingFinance = time.FixedZone("UTC+8", 8*3600)

func finDay(at int64) string { return time.Unix(at, 0).In(beijingFinance).Format(time.DateOnly) }
func finDate(day string) (time.Time, error) {
	d, err := time.ParseInLocation(time.DateOnly, day, beijingFinance)
	if err != nil || d.Year() < 1970 || d.Year() > 2200 {
		return d, fmt.Errorf("%w: 日期无效", ErrInvalid)
	}
	return d, nil
}

// An absent amount is different from a deliberately free purchase.
type FinanceRecord struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Account  string `json:"account,omitempty"`
	Ref      string `json:"ref,omitempty"`
	Amount   *int64 `json:"amount"`
	Day      string `json:"day,omitempty"`
	Name     string `json:"name,omitempty"`
	Category string `json:"category,omitempty"`
	Note     string `json:"note,omitempty"`
	Repeat   string `json:"repeat,omitempty"`
	Until    string `json:"until,omitempty"` // first excluded day
	Version  int64  `json:"version"`
	Deleted  bool   `json:"deleted,omitempty"`
}

func financeItem(tx *sql.Tx, id string) (FinanceRecord, error) {
	var r FinanceRecord
	var data []byte
	err := tx.QueryRow("SELECT payload FROM finance_records WHERE current=1 AND id=?", id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(data, &r)
	return r, err
}
func (s *Store) SaveFinance(ctx context.Context, items []FinanceRecord, actor string) error {
	if len(items) == 0 || len(items) > 200 {
		return fmt.Errorf("%w: 每次请选择 1 到 200 条", ErrInvalid)
	}
	var book *financeBook
	for _, r := range items {
		if r.Kind == "recovery" || r.Kind == "loss" || r.Kind == "match" || r.Kind == "cost" || r.Kind == "sale" {
			var err error
			book, err = s.readFinance(ctx)
			if err != nil {
				return err
			}
			break
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if book != nil {
		var seq, log int64
		if err = tx.QueryRow("SELECT COALESCE((SELECT max(seq) FROM finance_records),0),COALESCE((SELECT max(rowid) FROM audit_logs),0)").Scan(&seq, &log); err != nil {
			return err
		}
		if seq != book.stamp.records || log != book.stamp.audit {
			return fmt.Errorf("%w: 记录已变化，请刷新", ErrConflict)
		}
	}
	seen := map[string]bool{}
	today := finDay(s.Now().Unix())
	for _, r := range items {
		if r.Kind == "match" {
			if seen["matched:"+r.Account] {
				return fmt.Errorf("%w: 一个账号只能匹配一次", ErrInvalid)
			}
			seen["matched:"+r.Account] = true
		}
		if r.Kind == "sale" {
			if err := book.directSale(&r); err != nil {
				return err
			}
		}
		if book != nil {
			if err := book.checkRecord(r, today); err != nil {
				return err
			}
		}
		if (r.Kind == "expense" || r.Kind == "income") && r.Day > today {
			return fmt.Errorf("%w: 收支日期不能晚于今天", ErrInvalid)
		}
		r.Name = strings.TrimSpace(r.Name)
		r.Category = strings.TrimSpace(r.Category)
		if err := r.validate(tx); err != nil {
			return err
		}
		if seen[r.ID] {
			return fmt.Errorf("%w: 请勿重复填写", ErrInvalid)
		}
		seen[r.ID] = true
		old, err := financeItem(tx, r.ID)
		if err != nil {
			return err
		}
		changedTarget := old.ID != "" && (old.Kind != r.Kind || old.Account != r.Account || old.Ref != r.Ref)
		if old.Version != r.Version || changedTarget || old.Deleted || r.Deleted && old.ID == "" {
			return fmt.Errorf("%w: 记录已变化，请刷新后重试", ErrConflict)
		}
		if r.Deleted {
			r = old
			r.Deleted = true
		}
		r.Version++
		data, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE finance_records SET current=0 WHERE current=1 AND id=?", r.ID); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO finance_records(id,version,kind,account_id,payload,current) VALUES(?,?,?,?,?,1)", r.ID, r.Version, r.Kind, r.Account, data); err != nil {
			return err
		}
		action := "修改财务记录"
		if r.Deleted {
			action = "删除财务记录"
		} else if old.ID == "" {
			action = "新增财务记录"
		}
		// Existing platform audit identifies the revision. Keep its financial
		// contents out of generic logs and diagnostic exports.
		if err = s.recordAuditTx(tx, "", actor, action, "finance", r.ID, fmt.Sprintf("第 %d 版", r.Version), s.Now().Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *FinanceRecord) validate(tx *sql.Tx) error {
	invalid := fmt.Errorf("%w: 请检查财务记录的账号、日期和金额", ErrInvalid)
	for _, s := range []string{r.ID, r.Account, r.Ref, r.Day, r.Until, r.Name, r.Category, r.Note} {
		if len([]rune(s)) > 200 || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return invalid
		}
	}
	if r.Amount != nil && (*r.Amount < 0 || *r.Amount > 10000000000) {
		return invalid
	}
	if r.Day != "" {
		if _, err := finDate(r.Day); err != nil {
			return err
		}
	}
	if r.Until != "" {
		if _, err := finDate(r.Until); err != nil || r.Until < r.Day {
			return invalid
		}
	}
	if r.Kind != "expense" && r.Kind != "income" && (r.Repeat != "" || r.Until != "") {
		return invalid
	}
	if r.Kind != "sale" && r.Kind != "skip" && r.Kind != "match" && r.Ref != "" {
		return invalid
	}
	if r.Account != "" && r.Kind != "cost" && r.Kind != "sale" && r.Kind != "recovery" && r.Kind != "loss" && r.Kind != "match" {
		return invalid
	}
	if r.Account != "" {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts WHERE id=?1) OR EXISTS(SELECT 1 FROM accounts WHERE id=?1) OR EXISTS(SELECT 1 FROM account_deletions WHERE account_id=?1)`, r.Account).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return invalid
		}
	}
	switch r.Kind {
	case "cost":
		if r.Account == "" || r.Deleted || r.Version == 0 && r.Amount == nil {
			return invalid
		}
		r.ID = "cost:" + r.Account
	case "sale":
		// Linked to a direct allocation by directSale before validation.
	case "rate":
		if r.Amount == nil || *r.Amount > 10000 || r.Day == "" || r.Deleted {
			return invalid
		}
		r.ID = "rate:" + r.Day
	case "skip":
		source, err := financeItem(tx, r.Ref)
		if err != nil {
			return err
		}
		if source.Repeat == "" || source.Deleted || r.Day == "" || r.Deleted {
			return invalid
		}
		day, _ := finDate(r.Day)
		if len(occurrences(source, day, day)) != 1 {
			return invalid
		}
		r.ID = "skip:" + r.Ref + ":" + r.Day
	case "expense", "income":
		if r.Amount == nil || *r.Amount == 0 || r.Day == "" || r.Name == "" || r.Category == "" || r.Account != "" {
			return invalid
		}
		if r.Repeat != "" && r.Repeat != "month" && r.Repeat != "year" {
			return invalid
		}
	case "loss":
		if r.Account == "" || r.Day == "" || r.Name == "" {
			return invalid
		}
		r.ID = "loss:" + r.Account
	case "match":
		if r.Ref == "" || r.Account == "" || r.Name == "" {
			return invalid
		}
		r.ID = "match:" + r.Ref
	case "recovery":
		if r.Account == "" || r.Amount == nil || *r.Amount == 0 || r.Day == "" {
			return invalid
		}
	default:
		return invalid
	}
	if r.Kind == "expense" || r.Kind == "income" || r.Kind == "recovery" {
		if r.ID == "" {
			r.ID = NewID("fin")
		}
		raw, prefix := strings.CutPrefix(r.ID, "fin_")
		if _, err := hex.DecodeString(raw); !prefix || err != nil || len(raw) != 24 && len(raw) != 32 {
			return invalid
		}
	}
	if (r.Kind == "cost" || r.Kind == "recovery") && !r.Deleted {
		cost, err := financeItem(tx, "cost:"+r.Account)
		if err != nil {
			return err
		}
		if r.Kind == "cost" {
			cost = *r
		}
		var paid int64
		if err = tx.QueryRow(`SELECT COALESCE(SUM(json_extract(payload,'$.amount')),0) FROM finance_records WHERE current=1 AND kind='recovery' AND account_id=? AND id<>? AND NOT COALESCE(json_extract(payload,'$.deleted'),0)`, r.Account, r.ID).Scan(&paid); err != nil {
			return err
		}
		if r.Kind == "recovery" {
			paid += *r.Amount
		}
		if paid > 0 && (cost.Amount == nil || paid > *cost.Amount) {
			return fmt.Errorf("%w: 上家赔回不能超过已填成本", ErrInvalid)
		}
	}
	return nil
}

// The only sale editable by hand is an actual direct allocation.
func (b *financeBook) directSale(r *FinanceRecord) error {
	c := b.cards[r.Account]
	if c == nil || c.pool || c.assignment == "" || c.order != "" || r.Ref != "" && r.Ref != c.assignment || r.Version == 0 && r.Amount == nil || r.Deleted {
		return fmt.Errorf("%w: 仅可填写直接分配的售价", ErrInvalid)
	}
	r.Ref = c.assignment
	r.ID = "sale:" + c.assignment
	return nil
}

func (b *financeBook) checkRecord(r FinanceRecord, today string) error {
	invalid := fmt.Errorf("%w: 请核对账号归属和损失日期", ErrInvalid)
	c := b.cards[r.Account]
	switch r.Kind {
	case "cost":
		if c == nil {
			return invalid
		}
	case "recovery":
		if c == nil || c.lost == 0 || r.Day < finDay(c.lost) || r.Day > today {
			return invalid
		}
	case "loss":
		if c == nil || c.pool || c.delivered > 0 || c.lossRef != "" || r.Day < finDay(c.created) || r.Day > today || r.Deleted || c.deleted > 0 && r.Day > finDay(c.deleted) || c.fault == "blocked" && c.faultAt > 0 && r.Day > finDay(c.faultAt) {
			return invalid
		}
		for _, v := range b.records {
			if v.Kind == "recovery" && v.Account == c.id && v.Day < r.Day {
				return invalid
			}
		}
	case "match":
		if c == nil || c.pool || r.Deleted || c.lossRef != "" && c.lossRef != r.Ref {
			return invalid
		}
		if c.lossRef == r.Ref && r.Ref != "" {
			return nil
		}
		for _, issue := range b.issues {
			if issue.Ref != r.Ref || b.orders[issue.Order].card == c.id || c.created > issue.at || c.delivered > issue.at {
				continue
			}
			if c.order != issue.Order && (c.order != "" || c.assignment != "") {
				return invalid
			}
			if c.lost > 0 {
				// A deleted card without an assignment audit can look like a
				// stock loss. Allow correction unless it conflicts with a receipt.
				for _, payment := range b.records {
					if payment.Kind == "recovery" && payment.Account == c.id && payment.Day < issue.Day {
						return invalid
					}
				}
			}
			return nil
		}
		return invalid
	}
	return nil
}
