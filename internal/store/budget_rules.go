package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

// An active grant can have only one accounting pool. Check on rule writes and
// on every edit that changes membership, including renewals.
func validateBudgetPools(tx *sql.Tx, now int64) error {
	var p, q, account string
	err := tx.QueryRow(`SELECT p.name,q.name,a.label FROM budget_rules b
      JOIN tenant_pools tp ON tp.pool_id=b.target_id AND tp.tenant_id=b.tenant_id
      JOIN pool_accounts x ON x.pool_id=tp.pool_id JOIN pool_accounts y ON y.account_id=x.account_id AND y.pool_id<>x.pool_id
      JOIN tenant_pools tq ON tq.pool_id=y.pool_id AND tq.tenant_id=b.tenant_id
      JOIN pools p ON p.id=x.pool_id JOIN pools q ON q.id=y.pool_id JOIN accounts a ON a.id=x.account_id
      WHERE b.scope='pool' AND b.state<>'off' AND (tp.expires_at=0 OR tp.expires_at>?) AND (tq.expires_at=0 OR tq.expires_at>?) LIMIT 1`, now, now).Scan(&p, &q, &account)
	if err == nil {
		return fmt.Errorf("%w: 账号 %s 同时在 %s 和 %s 中，无法唯一归属个人额度", ErrConflict, account, p, q)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var conflict bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id
      WHERE t.access_mode='pool_managed' AND b.scope='pool' AND b.state='enforce' GROUP BY b.tenant_id HAVING count(*)>1)`).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return fmt.Errorf("%w: 托管模式一次只能指定一个执行额度的号池", ErrConflict)
	}
	// A live grant has a single immutable attribution, including direct
	// grants (empty pool). A membership edit must not move it into a
	// metered pool while its events still land in the original scope.
	err = tx.QueryRow(`SELECT p.name,a.label FROM budget_rules b
		JOIN tenant_pools tp ON tp.pool_id=b.target_id AND tp.tenant_id=b.tenant_id
		JOIN pool_accounts pa ON pa.pool_id=b.target_id
		JOIN grants g ON g.account_id=pa.account_id AND g.tenant_id=b.tenant_id
		JOIN budget_coverage h ON h.grant_id=g.id AND h.to_ms=0 AND h.pool_id<>b.target_id
		JOIN pools p ON p.id=b.target_id JOIN accounts a ON a.id=g.account_id
		WHERE b.scope='pool' AND b.state<>'off' AND (tp.expires_at=0 OR tp.expires_at>?)
		AND g.kind='share' AND g.rental=0 AND g.status='active' AND (g.ends_at=0 OR g.ends_at>?) LIMIT 1`, now, now).Scan(&p, &account)
	if err == nil {
		return fmt.Errorf("%w: 请先结束账号 %s 的原授权，再将其计入号池 %s", ErrConflict, account, p)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

func (s *Store) ChangeBudget(in BudgetInput, actor string) (result BudgetChange, err error) {
	if err = in.validate(); err != nil {
		return result, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	now := s.Now()
	existing, err := readBudgets(tx, now.Unix(), "WHERE b.tenant_id=? AND b.scope=? AND b.target_id=?", in.TenantID, in.Scope, in.TargetID)
	if err != nil {
		return result, err
	}
	var b Budget
	if len(existing) > 0 {
		b = existing[0]
	}
	if b.Deleted {
		return result, errDeletedReference
	}
	if b.Version != in.Version {
		return result, conflict("budget_version", "额度已被修改，请刷新后重试")
	}
	if b.Extra != in.Extra && in.Reason == "" {
		return result, fmt.Errorf("%w: 请填写临时补额原因", ErrInvalid)
	}
	if in.State != "off" || b.ID == "" {
		var valid bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants t WHERE t.id=?1 AND t.user_kind='pool' AND
            ((?2='account' AND EXISTS(SELECT 1 FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?3 AND dispatch_mode='share'))
            OR (?2='pool' AND EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=?1 AND pool_id=?3 AND (expires_at=0 OR expires_at>?4)))))`,
			in.TenantID, in.Scope, in.TargetID, now.Unix()).Scan(&valid); err != nil {
			return result, err
		}
		if !valid {
			return result, fmt.Errorf("%w: 请选择号池用户的有效共享账号或已分配的有效号池", ErrInvalid)
		}
	}
	cal, _, err := publishedBudget(tx)
	if err != nil {
		return result, err
	}
	radar, err := readRadar(tx)
	if err != nil {
		return result, err
	}
	var resumePolicy *BudgetPolicy
	if in.ReviewRemaining {
		if b.Mode != "plan" || b.State != "enforce" || b.Frozen || !b.Unknown || b.ResetAt <= now.Unix() {
			return result, fmt.Errorf("%w: 仅本周仍待核对的执行中套餐可重新核准，请刷新规则", ErrConflict)
		}
		if in.Mode != "tokens" || in.Period != "week" || in.State != "enforce" || in.Extra != 0 || in.Reason == "" {
			return result, fmt.Errorf("%w: 请填写本周剩余 Token 和复核原因，不能同时补额", ErrInvalid)
		}
		// The administrator reviews the unpriced portion explicitly. Keep
		// both the historical ledger and any already scheduled next policy.
		resumePolicy = b.Next
		if resumePolicy == nil {
			original := b.BudgetPolicy
			resumePolicy = &original
		}
		b = Budget{ID: b.ID}
		result.Message = "保存后从当前时刻按核准的剩余 Token 计量，历史用量保留，下周按原计划执行。"
	} else if b.Frozen && in.State == "enforce" && (b.ResetAt == 0 || b.ResetAt > now.Unix()) {
		if in.Reason == "" {
			return result, fmt.Errorf("%w: 原用量无法核实，请明确填写剩余额度和重新核准原因", ErrConflict)
		}
		b = Budget{ID: b.ID}
		result.Message = "重新核准后，以当前填写的额度作为本期剩余额度。"
	}
	fresh := b.StartMs == 0 || (in.State == "enforce" && !b.Enforced)
	if b.ID == "" {
		b.ID = NewID("bgt")
	}
	if fresh {
		b.StartMs = now.UnixMilli()
		b.ResetAt = nextReset(now, in.Period)
		b.Used, b.CheckedAt, b.Unknown, b.Frozen = 0, 0, false, false
		b.UncertainReason = ""
		b.Enforced = in.State == "enforce"
		b.Calibration = nil
		if in.Mode == "plan" {
			b.Calibration, _ = budget.Select(in.Plan, cal, radar, now.Unix())
		}
		if in.State == "enforce" && result.Message == "" {
			result.Message = "首次执行从保存时开始计量，之前的用量不追扣。"
		}
	} else if in.State != "off" && (b.Mode != in.Mode || b.Period != in.Period || b.Plan != in.Plan) {
		if b.ResetAt == 0 {
			return result, fmt.Errorf("%w: 一次性总包没有下个周期，可调整上限或补额", ErrConflict)
		}
		if in.Mode == "plan" && in.State == "enforce" && (b.Next == nil || *b.Next != in.BudgetPolicy || b.State != "enforce") {
			if selected, _ := budget.Select(in.Plan, cal, radar, now.Unix()); selected == nil {
				return result, conflict("missing_baseline", "预约执行的套餐没有可用基准，请先刷新基准")
			}
		}
		next := in.BudgetPolicy
		b.Next = &next
		in.BudgetPolicy = b.BudgetPolicy
		result.Message = "计量方式、档位或周期变更将在下个周期生效。"
	} else {
		if in.State == "off" {
			in.BudgetPolicy = b.BudgetPolicy
		}
		b.Next = nil
	}
	if fresh {
		b.Next = resumePolicy
		// The editor expresses an adjustment in the existing rule's units.
		// Re-approval or first enforcement can select a different meter.
		if len(existing) > 0 && in.Extra > 0 {
			old := existing[0]
			wasRadar := old.Source == budget.SourceRadar
			isRadar := b.Calibration != nil && b.Calibration.Radar != nil
			if old.Mode != in.Mode || wasRadar != isRadar || old.Mode == "plan" && old.Calibration == nil {
				return result, fmt.Errorf("%w: 计量单位已变化，请将本期补额填为 0，保存后按新单位补额", ErrConflict)
			}
		}
	}
	if in.Mode == "plan" && in.State == "enforce" && b.Calibration == nil {
		return result, fmt.Errorf("%w: 当前档位的本地测算和 CodexRadar 基准均不可用，请刷新基准或使用固定 Token", ErrConflict)
	}
	if in.Mode == "plan" && in.State == "observe" && b.Calibration == nil && in.Extra > 0 {
		return result, fmt.Errorf("%w: 套餐周基准待核对，暂时不能补额", ErrConflict)
	}
	b.BudgetInput = in
	b.Version++
	if err = b.setLimit(); err != nil {
		return result, err
	}
	if in.ExpectedCalibration != "" && in.ExpectedCalibration != b.CalibrationVersion {
		return result, conflict("budget_calibration", "周额度基准已更新，请重新预览")
	}
	if err = writeBudget(tx, b); err != nil {
		return result, err
	}
	if err = tx.QueryRow("SELECT exhaustion_seq FROM budget_rules WHERE id=?", b.ID).Scan(&b.ExhaustionSeq); err != nil {
		return result, err
	}
	if err = validateBudgetPools(tx, now.Unix()); err != nil {
		return result, err
	}
	if err = tx.QueryRow(`SELECT count(DISTINCT device_id),count(*) FILTER(WHERE status='standby')
       FROM grants g WHERE g.tenant_id=?1 AND g.kind='share' AND g.rental=0 AND g.status IN ('active','standby') AND
       ((?2='account' AND g.account_id=?3) OR (?2='pool' AND EXISTS(SELECT 1 FROM pool_accounts WHERE pool_id=?3 AND account_id=g.account_id)))`,
		b.TenantID, b.Scope, b.TargetID).Scan(&result.AffectedDevices, &result.Standby); err != nil {
		return result, err
	}
	if in.State != "off" {
		if err = coverExistingBudgetGrants(tx, b, now.UnixMilli()); err != nil {
			return result, err
		}
	}
	if fresh {
		b.CheckedAt = now.Unix()
	} // projected result only, persisted after reconciliation
	b.summarize(now.Unix())
	result.Budget = b
	if b.Status == "exhausted" && b.State == "enforce" {
		result.Message += " 保存后将暂停该范围的共享授权。"
	}
	if in.Preview {
		return result, nil
	}
	if err = s.recordAuditTx(tx, b.TenantID, actor, "设置个人额度", "budget", b.ID, budgetJSON(in), now.Unix()); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

// Starts during downtime must be aligned to Beijing calendar boundaries, not
// to the first heartbeat or first post-restart task.
func rollBudget(b *Budget, now time.Time, cal *budget.Calibration, radar budget.Radar) error {
	if b.ResetAt == 0 || b.ResetAt > now.Unix() {
		return nil
	}
	start := time.Unix(b.ResetAt, 0)
	if b.Next != nil {
		b.BudgetPolicy = *b.Next
		b.Next = nil
	}
	for {
		b.ResetAt = nextReset(start, b.Period)
		if b.ResetAt == 0 || b.ResetAt > now.Unix() {
			break
		}
		start = time.Unix(b.ResetAt, 0)
	}
	b.StartMs = start.UnixMilli()
	b.Generation, b.Revision = "", 0
	b.Used, b.Extra, b.CheckedAt, b.Frozen, b.Unknown = 0, 0, 0, false, false
	b.UncertainReason = ""
	b.Version++
	b.Calibration = nil
	if b.Mode == "plan" {
		b.Calibration, _ = budget.Select(b.Plan, cal, radar, now.Unix())
	}
	return b.setLimit()
}

func (s *Store) BudgetWindows() ([]Budget, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.Now()
	list, err := readBudgets(tx, now.Unix(), "WHERE b.state<>'off'")
	if err != nil || len(list) == 0 {
		return list, err
	}
	cal, _, err := publishedBudget(tx)
	if err != nil {
		return nil, err
	}
	radar, err := readRadar(tx)
	if err != nil {
		return nil, err
	}
	books := map[int]*budget.PriceBook{}
	for i := range list {
		b := &list[i]
		prev := b.Version
		if err = rollBudget(b, now, cal, radar); err != nil {
			return nil, err
		}
		if b.Mode == "plan" && b.Calibration == nil && !b.Frozen {
			if selected, _ := budget.Select(b.Plan, cal, radar, now.Unix()); selected != nil {
				b.Calibration = selected
				b.Version++
				b.CheckedAt = 0
				if err = b.setLimit(); err != nil {
					return nil, err
				}
			}
		}
		if c := b.Calibration; c != nil && c.Radar != nil {
			if _, loaded := books[c.PriceVersion]; !loaded {
				books[c.PriceVersion], err = priceBook(tx, c.PriceVersion)
				if err != nil {
					return nil, err
				}
			}
			c.Prices = books[c.PriceVersion]
		}
		if prev != b.Version {
			if err = writeBudget(tx, *b); err != nil {
				return nil, err
			}
		}
	}
	return list, tx.Commit()
}

// The reader releases usage.db before acquiring the authorization transaction.
// A stale reader cannot extend the freshness or resurrect pre-erasure totals.
func (s *Store) ApplyBudgetTotals(list []Budget, totals []budget.Total, generation string, at int64, onStop func([]BudgetCleanup)) error {
	if len(list) != len(totals) || generation == "" {
		return ErrInvalid
	}
	if len(list) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	var stale bool
	for i, b := range list {
		if b.Frozen {
			continue
		}
		t := totals[i]
		if t.Used < 0 {
			return ErrInvalid
		}
		if t.LedgerMismatch {
			// Preserve the last confirmed balance for review. Never accept
			// the restored database's lower total as newly available credit.
			res, e := tx.Exec(`UPDATE budget_rules SET frozen=1,checked_at=0,version=version+1
				WHERE id=? AND version=? AND start_ms=? AND generation=? AND revision=? AND frozen=0`,
				b.ID, b.Version, b.StartMs, b.Generation, b.Revision)
			if e != nil {
				return e
			}
			if n, _ := res.RowsAffected(); n == 0 {
				stale = true
				continue
			}
			if e = s.recordAuditTx(tx, b.TenantID, "system:budget", "用量库变更，暂停额度待复核", "budget", b.ID, "", at); e != nil {
				return e
			}
			continue
		}
		unknown := t.Unknown || b.Mode == "plan" && b.Calibration == nil
		if b.Mode == "plan" && b.Calibration == nil {
			t.Used, t.UnknownReason = 0, budget.ReasonMissingBaseline
		}
		reason := ""
		if unknown {
			reason = reconciliationReason(t.UnknownReason)
		} else if t.Estimated {
			reason = estimatedRate
		}
		res, e := tx.Exec(`UPDATE budget_rules SET spent=?,uncertain=?,uncertain_reason=?,checked_at=?,generation=?,revision=?
         WHERE id=? AND version=? AND start_ms=? AND frozen=0 AND (generation='' OR generation=?) AND
         (revision<? OR (revision=? AND checked_at<=?))`, t.Used, unknown, reason, at, generation, t.Revision, b.ID, b.Version, b.StartMs, generation, t.Revision, t.Revision, at)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			stale = true
		}
	}
	pending, err := s.stopBudgetsTx(tx, false)
	if err != nil {
		return err
	}
	if err = s.commitTx(tx); err != nil {
		return err
	}
	if len(pending) > 0 && onStop != nil {
		onStop(pending)
	}
	if stale {
		return fmt.Errorf("%w: 过期的核对结果已跳过，其他规则已更新", ErrConflict)
	}
	return nil
}

func (s *Store) FreezeBudgets(tenant string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE budget_rules SET frozen=1,spent=0,checked_at=0,revision=0,version=version+1 WHERE tenant_id=? AND frozen=0`, tenant); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM budget_coverage WHERE tenant_id=? AND to_ms<>0`, tenant); err != nil {
		return err
	}
	return tx.Commit()
}
