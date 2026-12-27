package main

import (
	"fmt"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func (q quotaReading) message(m agent.QuotaReminderCycle, w quotaWindow) notification {
	name := "5 小时额度"
	if w.seconds == oneWeek {
		name = "本周额度"
	}
	if w.left == 0 {
		return notification{ID: quotaID(m, "empty"), Title: name + "已用完", Body: quotaResetText(q.now.Local(), w.reset.Local()) + "重置。"}
	}
	msg := notification{ID: quotaID(m, "low"), Title: name + "快用完了"}
	if p := q.forecast; p != nil && p.Seconds == w.seconds {
		until, _ := agent.ParseISO8601(p.ValidUntil)
		empty, _ := agent.ParseISO8601(p.EmptyAt)
		if until.After(q.now) && empty.After(q.now) && empty.Before(w.reset) && empty.Before(q.end) {
			msg.Body = "照现在的速度，" + quotaForecastText(q.now.Local(), empty.Local(), w) + "。"
		}
	}
	return msg
}

func quotaWeekday(at time.Time) string {
	return "周" + string([]rune("日一二三四五六")[at.Weekday()])
}

func quotaTime(now, at time.Time, clock bool) string {
	today := now.Format(time.DateOnly) == at.Format(time.DateOnly)
	day := "明天"
	if today {
		day = "今天"
	}
	h := at.Hour()
	switch {
	case h < 6:
		day += "凌晨"
	case h < 12:
		day += "上午"
	case h < 13:
		day += "中午"
	case h < 18:
		day += "下午"
	case today:
		day = "今晚"
	default:
		day = "明晚"
	}
	if !clock {
		return day
	}
	if h > 12 {
		h -= 12
	}
	return fmt.Sprintf("%s %d 点", day, h)
}

func quotaResetText(now, reset time.Time) string {
	if reset.Sub(now) > 24*time.Hour {
		return reset.Format("1 月 2 日 15:04 ")
	}
	switch reset.Minute() {
	case 0:
		return quotaTime(now, reset, true)
	case 30:
		return quotaTime(now, reset, true) + "半"
	}
	return reset.Format("15:04 ")
}

// Match web/home.js. Only the short window gives an approximate hour.
func quotaForecastText(now, empty time.Time, w quotaWindow) string {
	switch delta := empty.Sub(now); {
	case delta <= 30*time.Minute:
		return "半小时内用完"
	case delta > 48*time.Hour:
		return "撑不到" + quotaWeekday(w.reset.Local()) + "重置"
	case delta > 24*time.Hour:
		return quotaWeekday(empty) + "用完"
	case w.seconds == fiveHours:
		return quotaTime(now, empty.Add(30*time.Minute), true) + "左右用完"
	default:
		return quotaTime(now, empty, false) + "用完"
	}
}
