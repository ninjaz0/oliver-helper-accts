package agent

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BudgetView is the same per-person balance in the tray and account settings.
// The model and speed weights are applied on the server, never in the shell.
type BudgetView struct {
	Name     string `json:"name"`
	Balance  string `json:"balance"`
	Detail   string `json:"detail"`
	Footnote string `json:"footnote,omitempty"`
	Tone     string `json:"tone"`
	Percent  int    `json:"percent"` // -1 if the allowance has not been verified
}

func budgetCount(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func budgetAPIValue(n int64) string {
	digits := 2
	if n > 0 && n < 10000 {
		digits = 6
	}
	return "US$" + strconv.FormatFloat(float64(n)/1e6, 'f', digits, 64)
}

func budgetViews(s LocalSnapshot) []BudgetView {
	if !s.Enrolled {
		return nil
	}
	var rows []BudgetView
	tz := time.FixedZone("Asia/Shanghai", 8*3600)
	for _, b := range s.Budgets {
		if b.State != "enforce" && b.State != "observe" || b.Status == "off" {
			continue
		}
		r := BudgetView{Name: firstStr(strings.TrimSpace(b.Name), "个人额度"), Tone: "normal", Percent: -1}
		period := map[string]string{"once": "总包", "day": "今日", "week": "本周", "month": "本月"}[b.Period]
		if b.State == "observe" {
			r.Name += " · 试算"
		}
		switch b.Status {
		case "ok", "waiting", "exhausted":
			if b.Limit > 0 {
				r.Percent = int(min(100, max(0, float64(b.Used)*100/float64(b.Limit))))
			}
			if b.Mode == "plan" {
				plan := map[string]string{"plus": "Plus", "pro100": "Pro 100", "pro200": "Pro 200", "pro500": "Pro 500"}[b.Plan]
				if b.BasisPoints > 0 {
					plan += " × " + strconv.FormatFloat(float64(b.BasisPoints)/100, 'f', -1, 64) + "%"
				}
				r.Detail = fmt.Sprintf("%s · %s · 已用 %s / %s 等值单位", period, plan, budgetCount(b.Used), budgetCount(b.Limit))
				if b.Source == "codexradar" {
					r.Detail = fmt.Sprintf("%s · %s · CodexRadar API 等值已用 %s / %s", period, plan, budgetAPIValue(b.Used), budgetAPIValue(b.Limit))
				}
				if b.Limit > 0 {
					left := float64(b.Remaining) * 100 / float64(b.Limit)
					r.Balance = fmt.Sprintf("剩余 %.1f%%", left)
					if left > 0 && left < 0.1 {
						r.Balance = "剩余不足 0.1%"
					}
				}
			} else {
				r.Detail = fmt.Sprintf("%s已用 %s / %s Token", period, budgetCount(b.Used), budgetCount(b.Limit))
				r.Balance = "剩余 " + budgetCount(b.Remaining)
			}
			if b.Warning >= 80 {
				r.Tone = "warn"
			}
			if b.Status == "waiting" {
				r.Detail = "等待可用账号 · " + r.Detail
				if reason := strings.TrimSpace(b.WaitMessage); reason != "" {
					r.Detail = reason + "，" + r.Detail
				}
				r.Tone = "warn"
			}
			if b.Status == "exhausted" {
				r.Balance, r.Tone = "额度已用尽", "danger"
				if b.Limit == 0 {
					r.Balance = "额度已暂停"
				}
			}
		case "frozen":
			r.Balance, r.Detail, r.Tone = "暂停发放", "请联系管理员核对个人额度", "warn"
		case "pending":
			r.Balance, r.Detail, r.Tone = "待核对", "计量依据尚不完整", "warn"
		default:
			r.Balance, r.Detail, r.Tone = "待同步", "尚未取得最新用量", "warn"
		}
		var extra []string
		if b.Status == "waiting" && b.NextCheckAt > 0 {
			extra = append(extra, time.Unix(b.NextCheckAt, 0).In(tz).Format("01/02 15:04")+" 再次复核")
		}
		if b.ResetAt > 0 {
			extra = append(extra, time.Unix(b.ResetAt, 0).In(tz).Format("01/02 15:04")+" 重置")
		}
		if b.CheckedAt > 0 {
			extra = append(extra, time.Unix(b.CheckedAt, 0).In(tz).Format("01/02 15:04")+" 核对")
		}
		if len(extra) > 0 {
			r.Footnote = strings.Join(extra, " · ") + "（北京时间）"
		}
		rows = append(rows, r)
	}
	return rows
}
