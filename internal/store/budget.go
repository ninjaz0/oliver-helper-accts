package store

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

//go:embed budget.sql
var budgetSchema string

type BudgetQuery interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

var (
	ErrAccountBudget = fmt.Errorf("%w: 该账号的个人额度已用尽", ErrForbidden)
	ErrPoolBudget    = fmt.Errorf("%w: 该号池的个人额度已用尽", ErrForbidden)
	ErrBudgetData    = fmt.Errorf("%w: 用量待核对，暂缓发放", ErrForbidden)
	ErrBudgetDevice  = fmt.Errorf("%w: 设备需更新客户端或恢复用量采集", ErrForbidden)
	beijing          = time.FixedZone("Asia/Shanghai", 8*3600)
)

const budgetFresh = 60
const budgetGrace = 300
const maxBudget = 1_000_000_000_000_000

type BudgetPolicy struct {
	Mode        string `json:"mode"`
	Period      string `json:"period"`
	Tokens      int64  `json:"tokens"`
	Plan        string `json:"plan"`
	BasisPoints int64  `json:"basisPoints"`
}

type BudgetInput struct {
	BudgetPolicy
	TenantID            string `json:"tenantId"`
	Scope               string `json:"scope"`
	TargetID            string `json:"targetId"`
	State               string `json:"state"`
	Version             int64  `json:"version"`
	Extra               int64  `json:"extra"`
	Reason              string `json:"reason,omitempty"`
	Preview             bool   `json:"preview,omitempty"`
	ExpectedCalibration string `json:"expectedCalibration,omitempty"`
	ReviewRemaining     bool   `json:"reviewRemaining,omitempty"`
}

// A rate estimate is informational. Only the uncertain flag requires review.
const estimatedRate = "estimated_rate"

func (b Budget) EstimatedRate() bool {
	return !b.Unknown && b.UncertainReason == estimatedRate
}

type Budget struct {
	ExhaustionSeq   int64  `json:"exhaustionSeq"`
	UncertainReason string `json:"-"`
	ReviewReason    string `json:"reviewReason,omitempty"`
	ExtraExpiresAt  int64  `json:"extraExpiresAt,omitempty"`

	WaitMessage         string `json:"waitMessage,omitempty"`
	NextCheckAt         int64  `json:"nextCheckAt,omitempty"`
	PendingCleanup      int    `json:"pendingCleanup,omitempty"`
	CleanupConflicts    int    `json:"cleanupConflicts,omitempty"`
	IncompatibleDevices int    `json:"incompatibleDevices,omitempty"`
	BudgetInput
	ID                 string              `json:"id"`
	Name               string              `json:"name"`
	Managed            bool                `json:"managed"`
	Deleted            bool                `json:"deleted,omitempty"`
	Next               *BudgetPolicy       `json:"next,omitempty"`
	Limit              int64               `json:"limit"`
	Used               int64               `json:"used"`
	Remaining          int64               `json:"remaining"`
	ResetAt            int64               `json:"resetAt"`
	CheckedAt          int64               `json:"checkedAt"`
	Status             string              `json:"status"`
	Warning            int                 `json:"warning"`
	Source             string              `json:"source,omitempty"`
	SourceAt           int64               `json:"sourceAt,omitempty"`
	CalibrationVersion string              `json:"calibrationVersion,omitempty"`
	StartMs            int64               `json:"startMs"`
	Calibration        *budget.Calibration `json:"-"`
	Generation         string              `json:"-"`
	Revision           int64               `json:"-"`
	Unknown            bool                `json:"-"`
	Frozen             bool                `json:"-"`
	Enforced           bool                `json:"-"`
}
type BudgetChange struct {
	Budget          Budget `json:"budget"`
	AffectedDevices int    `json:"affectedDevices"`
	Standby         int    `json:"standby"`
	Message         string `json:"message"`
}

func (b Budget) Window() budget.Window {
	w := budget.Window{TenantID: b.TenantID, Scope: b.Scope, TargetID: b.TargetID, FromMs: b.StartMs, ToMs: b.ResetAt * 1000, Calibration: b.Calibration}
	if b.CheckedAt > 0 && !b.Unknown && b.Calibration != nil && b.Calibration.Radar != nil {
		w.Previous = &budget.Total{Used: b.Used, Revision: b.Revision}
		w.Generation = b.Generation
	}
	return w
}

// A single conversion, on the allowance side only. Use integer arithmetic even
// for fractional percentages; the intermediate product can exceed int64.
func (b *Budget) setLimit() error {
	cap := b.Tokens
	b.CalibrationVersion = ""
	if b.Mode == "plan" {
		if b.Calibration == nil || !b.Calibration.Ready {
			b.Limit = 0
			return nil
		}
		b.CalibrationVersion = b.Calibration.Version
		n := big.NewInt(b.Calibration.Capacity)
		factor := budget.PlanFactor(b.Plan)
		if r := b.Calibration.Radar; r != nil {
			if r.Plan != b.Plan || r.MicroUSD != b.Calibration.Capacity {
				return ErrBudgetData
			}
			factor = 1
		}
		n.Mul(n, big.NewInt(factor*b.BasisPoints))
		n.Quo(n, big.NewInt(10000))
		if !n.IsInt64() || n.Sign() < 0 || n.Int64() > maxBudget {
			return fmt.Errorf("%w: 折算后的额度过大", ErrInvalid)
		}
		cap = n.Int64()
	}
	b.Limit = cap + b.Extra
	return nil
}

func reconciliationReason(reason string) string {
	switch reason {
	case budget.ReasonMissingBaseline, budget.ReasonMissingPrice, budget.ReasonMissingWeight,
		budget.ReasonIncompleteWindow, budget.ReasonErased, budget.ReasonOverflow:
		return reason
	}
	return "unknown"
}

func (b *Budget) summarize(now int64) {
	b.Source, b.SourceAt = "", 0
	if b.Mode == "plan" && b.Calibration != nil {
		b.Source = budget.SourceLocal
		if r := b.Calibration.Radar; r != nil {
			b.Source, b.SourceAt = budget.SourceRadar, r.UpdatedAt
		}
	}
	b.Remaining = max(0, b.Limit-b.Used)
	b.ExtraExpiresAt = 0
	if b.Extra > 0 {
		b.ExtraExpiresAt = b.ResetAt
	}
	b.ReviewReason = ""
	b.NextCheckAt = 0
	b.Warning = 0
	b.Status = "ok"
	switch {
	case b.State == "off":
		b.Status = "off"
	case b.Frozen:
		b.Status = "frozen"
		b.ReviewReason = "ledger_mismatch"
	case b.Mode == "plan" && b.Calibration == nil:
		b.Status, b.ReviewReason = "pending", "missing_baseline"
	case b.Unknown:
		b.ReviewReason = reconciliationReason(b.UncertainReason)
		b.Status = "pending"
	case b.ResetAt > 0 && b.ResetAt <= now:
		b.Status, b.ReviewReason = "stale", "period_ended"
	case b.Used >= b.Limit:
		b.Status = "exhausted"
		b.Warning = 100
	case b.CheckedAt == 0:
		b.Status, b.ReviewReason = "stale", "not_checked"
	case b.CheckedAt > now || now-b.CheckedAt >= budgetFresh:
		b.Status, b.ReviewReason = "stale", "stale_usage"
	case b.Used*100 >= b.Limit*95:
		b.Warning = 95
	case b.Used*100 >= b.Limit*80:
		b.Warning = 80
	}
	// Estimate only. The reconciliation worker runs every 15 seconds.
	if b.Status == "pending" || b.Status == "stale" {
		b.NextCheckAt = now + 15
	}
}

func nextReset(at time.Time, period string) int64 {
	d := at.In(beijing)
	day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, beijing)
	switch period {
	case "day":
		return day.AddDate(0, 0, 1).Unix()
	case "week":
		return day.AddDate(0, 0, 7-(int(day.Weekday())+6)%7).Unix()
	case "month":
		return time.Date(d.Year(), d.Month()+1, 1, 0, 0, 0, 0, beijing).Unix()
	}
	return 0
}

func (in *BudgetInput) validate() error {
	if in.TenantID == "" || in.TargetID == "" || in.Scope != "pool" && in.Scope != "account" {
		return fmt.Errorf("%w: 请选择用户和账号或号池", ErrInvalid)
	}
	if in.State == "" {
		in.State = "observe"
	}
	if in.State != "off" && in.State != "enforce" && in.State != "observe" {
		return fmt.Errorf("%w: 未知的额度状态", ErrInvalid)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Extra < 0 || in.Extra > maxBudget || len([]rune(in.Reason)) > 200 || in.Version < 0 {
		return fmt.Errorf("%w: 请检查临时补额、版本和变更原因", ErrInvalid)
	}
	switch in.Mode {
	case "tokens":
		switch in.Period {
		case "once", "day", "week", "month":
		default:
			return fmt.Errorf("%w: 请选择额度周期", ErrInvalid)
		}
		if in.Tokens < 0 || in.Tokens > maxBudget {
			return fmt.Errorf("%w: Token 额度超出范围", ErrInvalid)
		}
		in.Plan = ""
		in.BasisPoints = 0
	case "plan":
		if in.Period != "week" || budget.PlanFactor(in.Plan) == 0 || in.BasisPoints < 0 || in.BasisPoints > 1_000_000 {
			return fmt.Errorf("%w: 请选择按周套餐并检查分配比例", ErrInvalid)
		}
		in.Tokens = 0
	default:
		return fmt.Errorf("%w: 未知的额度类型", ErrInvalid)
	}
	return nil
}

func budgetJSON(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	if string(raw) == "null" {
		return ""
	}
	return string(raw)
}

const budgetSelect = `SELECT b.id,b.tenant_id,b.scope,b.target_id,b.state,b.version,b.policy,b.next_policy,b.start_ms,b.end_at,b.extra,b.calibration,b.cap,b.spent,b.checked_at,b.generation,b.revision,b.uncertain,b.uncertain_reason,b.frozen,b.enforced,b.exhaustion_seq,
    CASE b.scope WHEN 'pool' THEN coalesce(p.name,'已删除的号池') WHEN 'account' THEN CASE WHEN a.deleted_at<>0 THEN '已删除 · '||coalesce(nullif(a.email,''),a.label) ELSE coalesce(a.label,'已删除的账号') END END,
    b.scope='pool' AND t.access_mode='pool_managed' AND b.state='enforce', COALESCE(a.deleted_at<>0,0)
    FROM budget_rules b JOIN tenants t ON b.tenant_id=t.id
    LEFT JOIN pools p ON b.scope='pool' AND p.id=b.target_id
    LEFT JOIN accounts a ON b.scope='account' AND a.id=b.target_id `

func readBudgets(q BudgetQuery, now int64, filter string, args ...any) ([]Budget, error) {
	rows, err := q.Query(budgetSelect+filter+` ORDER BY b.tenant_id,b.scope,b.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Budget{}
	for rows.Next() {
		var b Budget
		var policy, next, cal string
		if err := rows.Scan(&b.ID, &b.TenantID, &b.Scope, &b.TargetID, &b.State, &b.Version, &policy, &next, &b.StartMs, &b.ResetAt, &b.Extra, &cal, &b.Limit, &b.Used, &b.CheckedAt, &b.Generation, &b.Revision, &b.Unknown, &b.UncertainReason, &b.Frozen, &b.Enforced, &b.ExhaustionSeq, &b.Name, &b.Managed, &b.Deleted); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(policy), &b.BudgetPolicy); err != nil {
			return nil, err
		}
		if next != "" {
			if err = json.Unmarshal([]byte(next), &b.Next); err != nil {
				return nil, err
			}
		}
		if cal != "" {
			if err = json.Unmarshal([]byte(cal), &b.Calibration); err != nil {
				return nil, err
			}
			b.CalibrationVersion = b.Calibration.Version
		}
		b.summarize(now)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) Budgets(tenant string) ([]Budget, error) {
	if tenant == "" {
		return readBudgets(s.db, s.Now().Unix(), "")
	}
	return readBudgets(s.db, s.Now().Unix(), "WHERE b.tenant_id=?", tenant)
}

func publishedBudget(q BudgetQuery) (*budget.Calibration, []string, error) {
	var data, ids string
	err := q.QueryRow("SELECT published,account_ids FROM budget_calibration WHERE singleton=1").Scan(&data, &ids)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var c budget.Calibration
	var a []string
	if err = json.Unmarshal([]byte(data), &c); err != nil {
		return nil, nil, err
	}
	if err = json.Unmarshal([]byte(ids), &a); err != nil {
		return nil, nil, err
	}
	return &c, a, nil
}
func (s *Store) PublishedBudget() (*budget.Calibration, []string, error) {
	return publishedBudget(s.db)
}

func (s *Store) PublishBudget(c budget.Calibration, accounts []string, actor string) error {
	if !c.Ready || c.Version == "" || c.Capacity <= 0 || len(accounts) == 0 || len(c.Weights) == 0 || budgetJSON(c) == "" {
		return fmt.Errorf("%w: Plus 样本尚未通过验证", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range accounts {
		var plus bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=? AND lower(trim(plan_type))='plus')", id).Scan(&plus); err != nil {
			return err
		}
		if !plus {
			return fmt.Errorf("%w: 只能使用 Plus 账号标定", ErrInvalid)
		}
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO budget_calibration(singleton,account_ids,published) VALUES (1,?,?)", budgetJSON(accounts), budgetJSON(c)); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "发布 Plus 额度基准", "budget", c.Version, fmt.Sprintf("样本 %d，容量 %d", c.Samples, c.Capacity), s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func writeBudget(tx *sql.Tx, b Budget) error {
	_, err := tx.Exec(`INSERT INTO budget_rules(id,tenant_id,scope,target_id,state,version,policy,next_policy,start_ms,end_at,extra,calibration,cap,spent,checked_at,generation,revision,uncertain,uncertain_reason,frozen,enforced)
     VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
     ON CONFLICT(id) DO UPDATE SET state=excluded.state,version=excluded.version,policy=excluded.policy,next_policy=excluded.next_policy,
     start_ms=excluded.start_ms,end_at=excluded.end_at,extra=excluded.extra,calibration=excluded.calibration,cap=excluded.cap,spent=excluded.spent,checked_at=excluded.checked_at,
     generation=excluded.generation,revision=excluded.revision,uncertain=excluded.uncertain,uncertain_reason=excluded.uncertain_reason,frozen=excluded.frozen,enforced=excluded.enforced`,
		b.ID, b.TenantID, b.Scope, b.TargetID, b.State, b.Version, budgetJSON(b.BudgetPolicy), budgetJSON(b.Next), b.StartMs, b.ResetAt, b.Extra, budgetJSON(b.Calibration), b.Limit, b.Used, b.CheckedAt, b.Generation, b.Revision, b.Unknown, b.UncertainReason, b.Frozen, b.Enforced)
	return err
}
