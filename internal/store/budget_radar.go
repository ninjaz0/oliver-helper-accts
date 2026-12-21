package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

// Keep price versions immutable. A published feed update may change the next
// period but never changes the cost of a pending upload in this one.
func readRadar(q BudgetQuery) (budget.Radar, error) {
	var r budget.Radar
	var raw string
	err := q.QueryRow("SELECT snapshot FROM budget_radar WHERE singleton=1").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal([]byte(raw), &r)
	return r, err
}
func (s *Store) BudgetRadar() (budget.Radar, error) { return readRadar(s.db) }

func priceBook(q BudgetQuery, version int) (*budget.PriceBook, error) {
	var data string
	err := q.QueryRow("SELECT book FROM budget_prices WHERE version=?", version).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var b budget.PriceBook
	if err = json.Unmarshal([]byte(data), &b); err != nil {
		return nil, err
	}
	if b.Version != version || len(b.Models) == 0 {
		return nil, ErrBudgetData
	}
	return &b, nil
}

func (s *Store) BudgetPrices(version int) (*budget.PriceBook, error) { return priceBook(s.db, version) }

func (s *Store) SaveBudgetRadar(next budget.Radar, book *budget.PriceBook) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	last, err := readRadar(tx)
	if err != nil {
		return err
	}
	if next.AsOf < last.AsOf {
		return fmt.Errorf("%w: 不能用旧数据覆盖较新的周额度", ErrConflict)
	}
	if book != nil {
		if book.Version <= 0 || len(book.Models) == 0 {
			return ErrInvalid
		}
		data := budgetJSON(book)
		if _, err = tx.Exec("INSERT OR IGNORE INTO budget_prices(version,book) VALUES(?,?)", book.Version, data); err != nil {
			return err
		}
		var stored string
		if err = tx.QueryRow("SELECT book FROM budget_prices WHERE version=?", book.Version).Scan(&stored); err != nil {
			return err
		}
		if data != stored {
			return fmt.Errorf("%w: 同一版本的价表内容发生变化", ErrConflict)
		}
	}
	if last.Quotes == nil {
		last.Quotes = map[string]budget.Quote{}
	}
	accepted := 0
	now := s.Now().Unix()
	for plan, q := range next.Quotes {
		if budget.PlanFactor(plan) == 0 || q.Plan != plan || q.MicroUSD <= 0 || q.MicroUSD > 1_000_000_000_000 || q.Samples < 3 ||
			q.ExpiresAt <= now || q.UpdatedAt > now+120 || q.UpdatedAt < last.Quotes[plan].UpdatedAt || q.PriceVersion < last.Quotes[plan].PriceVersion {
			continue
		}
		var priced bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM budget_prices WHERE version=?)", q.PriceVersion).Scan(&priced); err != nil {
			return err
		}
		if !priced {
			continue
		}
		last.Quotes[plan] = q
		accepted++
	}
	if accepted == 0 {
		return fmt.Errorf("%w: 缺少匹配的有效周额度与价表", ErrBudgetData)
	}
	last.AsOf = next.AsOf
	if _, err = tx.Exec("INSERT OR REPLACE INTO budget_radar(singleton,snapshot) VALUES(1,?)", budgetJSON(last)); err != nil {
		return err
	}
	return tx.Commit()
}
