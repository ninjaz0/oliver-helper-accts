package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var quotaBase = time.Date(2026, 12, 7, 20, 0, 0, 0, time.Local)

func quotaAt(minutes int) string {
	return quotaBase.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339)
}
func quotaSnap(minutes int, five, week float64) desktopSnapshot {
	a := store.ExclusiveCard{ID: "fake-card", Email: "atlas@example.test", Status: "assigned", PlanType: "plus", IsCurrent: true, EndsAt: quotaAt(20000),
		AutoCandidate: five > 0 && week > 0, QuotaUpdatedAt: quotaAt(minutes), QuotaValidUntil: quotaAt(minutes + 45),
		Quota: []store.ExclusiveWindow{{Seconds: fiveHours, Remaining: five, ResetAt: quotaAt(150)}, {Seconds: oneWeek, Remaining: week, ResetAt: quotaAt(7200)}}}
	if minutes >= 150 {
		a.Quota[0].ResetAt = quotaAt(450)
	}
	var s desktopSnapshot
	s.Enrolled = true
	s.ConnectionState = "online"
	s.View.ServerTime = quotaAt(minutes)
	s.QuotaSessionAt = 1
	s.Lifecycle.Intent = "auto"
	s.Config = agent.UIConfig{ServerURL: "https://example.test", TenantID: "fake-tenant", NotifyExpiry: true}
	s.Grant = agent.GrantSnapshot{GrantID: "fake-grant", AccountID: a.ID}
	s.ActiveAccount.Source, s.ActiveAccount.ID = "cloud", s.Grant.GrantID
	s.ExclusiveState = &store.ExclusiveState{UserKind: store.UserKindExclusive, ExclusiveCurrentID: a.ID, ExclusiveAccounts: []store.ExclusiveCard{a}}
	return s
}

type quotaFixture struct {
	r    *quotaReminders
	n    *backendNotifier
	sent []notification
}

func quotaTest(t *testing.T) *quotaFixture {
	f := &quotaFixture{r: &quotaReminders{dir: t.TempDir()}, n: &backendNotifier{needsConsent: true}}
	f.n.b.Check = func() (bool, error) { return true, nil }
	f.n.b.Authorize = func() (bool, error) { t.Fatal("prompt"); return false, nil }
	f.n.b.Send = func(n notification) error {
		if log, err := agent.LoadQuotaReminderLog(f.r.dir); err != nil || len(log) == 0 {
			t.Error("not reserved before delivery", err)
		}
		if strings.Contains(n.ID+n.Title+n.Body, "fake-") || strings.ContainsAny(n.Title+n.Body, "@%") {
			t.Error("non-private message", n)
		}
		f.sent = append(f.sent, n)
		return nil
	}
	return f
}
func (f *quotaFixture) step(s desktopSnapshot) {
	if send := f.r.next(s, f.n); send != nil {
		send()
	}
}
func (f *quotaFixture) check(t *testing.T, want ...string) {
	t.Helper()
	if len(f.sent) != len(want) {
		t.Fatalf("got %v, want %v", f.sent, want)
	}
	for i, title := range want {
		if f.sent[i].Title != title {
			t.Fatalf("got %v, want %v", f.sent, want)
		}
	}
}

func TestQuotaMessages(t *testing.T) {
	f := quotaTest(t)
	f.step(quotaSnap(-5, 28, 65))
	low := quotaSnap(0, 18, 64)
	low.ExclusiveAccounts[0].QuotaForecast = &store.QuotaForecast{Seconds: fiveHours, EmptyAt: quotaAt(60), ValidUntil: quotaAt(15)}
	f.step(low)
	f.step(low)
	f.step(quotaSnap(60, 0, 60))
	f.step(quotaSnap(150, 100, 60))
	f.check(t, "5 小时额度快用完了", "5 小时额度已用完", "额度已恢复")
	if f.sent[0].Body != "照现在的速度，今晚 9 点左右用完。" || f.sent[1].Body != "今晚 10 点半重置。" || f.sent[2].Body != "" {
		t.Fatal(f.sent)
	}
	b, err := os.ReadFile(filepath.Join(f.r.dir, "quota-reminders.json"))
	if err != nil || strings.Contains(string(b), "fake-") || strings.Contains(string(b), "example.test") {
		t.Fatal("log", err)
	}
}
func TestQuotaComputerCyclesAndRestart(t *testing.T) {
	for _, f := range []*quotaFixture{quotaTest(t), quotaTest(t)} {
		f.step(quotaSnap(0, 35, 90))
		f.step(quotaSnap(1, 20, 84))
		f.r = &quotaReminders{dir: f.r.dir}
		f.step(quotaSnap(2, 21, 80))
		drift := quotaSnap(3, 18, 79)
		drift.ExclusiveAccounts[0].Quota[0].ResetAt = quotaAt(155)
		f.step(drift)
		f.step(quotaSnap(4, 0, 74))
		f.r = &quotaReminders{dir: f.r.dir}
		f.step(quotaSnap(5, 0, 74))
		incomplete := quotaSnap(150, 100, 74)
		incomplete.ExclusiveAccounts[0].Quota = incomplete.ExclusiveAccounts[0].Quota[:1]
		f.step(incomplete)
		f.check(t, "5 小时额度快用完了", "5 小时额度已用完")
		f.step(quotaSnap(151, 95, 73))
		f.step(quotaSnap(165, 10, 70))
		f.check(t, "5 小时额度快用完了", "5 小时额度已用完", "额度已恢复", "5 小时额度快用完了")
		if f.sent[0].Body != "" {
			t.Fatal("old server invented forecast")
		}
	}
}
func TestQuotaSwitchAndRecovery(t *testing.T) {
	for _, switched := range []bool{true, false} {
		f := quotaTest(t)
		f.step(quotaSnap(0, 30, 40))
		zero := quotaSnap(2, 0, 0)
		zero.ExclusiveAutoSwitch = true
		f.step(zero)
		f.check(t)
		if switched {
			zero.ExclusiveCurrentID = "next"
			f.step(zero)
			f.step(quotaSnap(3, 70, 80))
			f.check(t)
			continue
		}
		zero.ExclusiveAllExhausted = true
		f.step(zero)
		f.step(quotaSnap(150, 100, 0))
		f.check(t, "本周额度已用完")
		f.step(quotaSnap(151, 95, 100))
		f.step(quotaSnap(152, 93, 0))
		f.step(quotaSnap(153, 90, 70))
		f.check(t, "本周额度已用完", "额度已恢复")
	}
}
func TestQuotaBaselinesAndSuppression(t *testing.T) {
	for name, change := range map[string]func(*desktopSnapshot){
		"off":        func(s *desktopSnapshot) { s.Config.QuotaRemindersOff = true },
		"system":     func(s *desktopSnapshot) { s.Config.NotifyExpiry = false },
		"stopped":    func(s *desktopSnapshot) { s.Lifecycle.Intent = "stopped" },
		"paused":     func(s *desktopSnapshot) { s.Lifecycle.ExclusiveHold = true },
		"offline":    func(s *desktopSnapshot) { s.ConnectionState = "reconnecting" },
		"sleep":      func(s *desktopSnapshot) { s.QuotaSessionAt++ },
		"stale":      func(s *desktopSnapshot) { s.Stale = true },
		"pool":       func(s *desktopSnapshot) { s.ExclusiveState = nil },
		"switch":     func(s *desktopSnapshot) { s.View.ExclusiveSwitching = true },
		"logout":     func(s *desktopSnapshot) { s.Enrolled = false },
		"other":      func(s *desktopSnapshot) { s.Grant.AccountID = "other" },
		"expired":    func(s *desktopSnapshot) { s.ExclusiveAccounts[0].QuotaValidUntil = s.View.ServerTime },
		"error":      func(s *desktopSnapshot) { s.ExclusiveAccounts[0].QuotaError = "unknown" },
		"old":        func(s *desktopSnapshot) { s.ExclusiveAccounts[0].QuotaUpdatedAt = quotaAt(-60) },
		"reset":      func(s *desktopSnapshot) { s.ExclusiveAccounts[0].Quota[0].ResetAt = quotaAt(0) },
		"regression": func(s *desktopSnapshot) { s.ExclusiveAccounts[0].QuotaUpdatedAt = quotaAt(-1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := quotaTest(t)
			f.step(quotaSnap(0, 50, 50))
			interrupted := quotaSnap(5, 0, 40)
			change(&interrupted)
			f.step(interrupted)
			f.step(quotaSnap(10, 55, 40))
			f.check(t)
		})
	}
}
func TestQuotaQuietChannel(t *testing.T) {
	for _, mode := range []string{"denied", "disabled", "failed", "cancelled", "windows"} {
		t.Run(mode, func(t *testing.T) {
			f := quotaTest(t)
			switch mode {
			case "denied":
				f.n.asked = true
				f.n.b.Check = func() (bool, error) { return false, nil }
			case "disabled", "windows":
				f.n.needsConsent = false
				f.n.channelStatus = func() string {
					if mode == "disabled" {
						return "disabled"
					}
					return "authorized"
				}
			case "failed":
				f.n.b.Send = func(notification) error { return errors.New("unavailable") }
			}
			f.step(quotaSnap(0, 21, 87))
			send := f.r.next(quotaSnap(1, 0, 75), f.n)
			if send == nil {
				t.Fatal("no delivery attempt")
			}
			if mode == "cancelled" {
				s := quotaSnap(2, 0, 75)
				s.Config.QuotaRemindersOff = true
				f.step(s)
			}
			send()
			f.n = quotaTest(t).n
			f.n.b.Send = func(n notification) error { f.sent = append(f.sent, n); return nil }
			f.step(quotaSnap(3, 90, 75))
			if mode == "windows" {
				f.check(t, "5 小时额度已用完", "额度已恢复")
			} else {
				f.check(t)
			}
		})
	}
}

func TestQuotaProAndScope(t *testing.T) {
	f := quotaTest(t)
	for _, tenant := range []string{"one", "two", "one"} {
		for i, left := range []float64{45, 18, 0, 80} {
			s := quotaSnap(i, 0, left)
			s.Config.TenantID = tenant
			s.ExclusiveAccounts[0].PlanType = "pro"
			s.ExclusiveAccounts[0].Quota = s.ExclusiveAccounts[0].Quota[1:]
			f.step(s)
		}
	}
	f.check(t, "本周额度快用完了", "本周额度已用完", "额度已恢复", "本周额度快用完了", "本周额度已用完", "额度已恢复")
}

func TestQuotaDeferredLow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		start, next desktopSnapshot
		first       []string
	}{
		{"with-empty", quotaSnap(0, 10, 22), quotaSnap(1, 0, 19), []string{"5 小时额度已用完", "额度已恢复"}},
		{"with-recovery", quotaSnap(0, 10, 22), quotaSnap(1, 0, 21), []string{"5 小时额度已用完", "额度已恢复"}},
		{"both-low", quotaSnap(0, 25, 22), quotaSnap(1, 15, 19), []string{"5 小时额度快用完了"}},
		{"restart", quotaSnap(0, 25, 22), quotaSnap(1, 15, 19), []string{"5 小时额度快用完了"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := quotaTest(t)
			f.step(tc.start)
			f.step(tc.next)
			f.step(tc.next)
			if tc.name == "restart" {
				f.r = &quotaReminders{dir: f.r.dir}
				f.step(quotaSnap(2, 14, 18)) // first sync only
			}
			if tc.name == "with-empty" || tc.name == "with-recovery" {
				f.step(quotaSnap(2, 0, tc.next.ExclusiveAccounts[0].Quota[1].Remaining))
				f.step(quotaSnap(150, 1, 19))
			}
			f.check(t, tc.first...)
			f.step(quotaSnap(151, 1, 15))
			f.step(quotaSnap(152, 1, 8))
			f.check(t, append(tc.first, "本周额度快用完了")...)
		})
	}
}

func TestQuotaPendingCancelled(t *testing.T) {
	for _, reason := range []string{"reset", "above", "disabled", "account", "user"} {
		t.Run(reason, func(t *testing.T) {
			f := quotaTest(t)
			f.step(quotaSnap(0, 25, 22))
			f.step(quotaSnap(1, 15, 19))
			s := quotaSnap(2, 14, 18)
			switch reason {
			case "reset":
				s.ExclusiveAccounts[0].Quota[1].ResetAt = quotaAt(8000)
			case "above":
				s.ExclusiveAccounts[0].Quota[1].Remaining = 35
			case "disabled":
				s.Config.QuotaRemindersOff = true
			case "account":
				s.Grant.AccountID = "other"
				s.ExclusiveCurrentID = "other"
				s.ExclusiveAccounts[0].ID = "other"
			case "user":
				s.Config.TenantID = "other"
			}
			f.step(s)
			f.step(quotaSnap(3, 13, 18))
			f.step(quotaSnap(4, 12, 17))
			if reason == "above" {
				f.check(t, "5 小时额度快用完了", "本周额度快用完了") // a new crossing
			} else {
				f.check(t, "5 小时额度快用完了")
			}
		})
	}
}

func TestQuotaFirstConsent(t *testing.T) {
	for _, answer := range []string{"allow", "deny", "disable", "switch", "timeout"} {
		t.Run(answer, func(t *testing.T) {
			f := quotaTest(t)
			asked := 0
			f.n.b.Check = func() (bool, error) { return false, nil }
			f.n.b.Authorize = func() (bool, error) {
				asked++
				s := quotaSnap(3, 19, 75)
				switch answer {
				case "disable":
					s.Config.QuotaRemindersOff = true
					f.step(s)
				case "switch":
					s.Config.TenantID = "other"
					f.step(s)
				case "timeout":
					time.Sleep(time.Minute)
				}
				return answer != "deny", nil
			}
			run := func() {
				f.step(quotaSnap(0, 35, 80))
				f.step(quotaSnap(1, 28, 76))
				if asked != 0 {
					t.Fatal("prompt without a reminder")
				}
				f.step(quotaSnap(2, 20, 75))
			}
			if answer == "timeout" {
				synctest.Test(t, func(t *testing.T) { run() })
			} else {
				run()
			}
			if asked != 1 {
				t.Fatalf("asked %d times", asked)
			}
			if answer == "allow" {
				f.check(t, "5 小时额度快用完了")
				return
			}
			f.check(t)
			log, err := agent.LoadQuotaReminderLog(f.r.dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range log {
				if m.Low {
					t.Fatal("counted a cancelled delivery")
				}
			}
			if answer == "deny" {
				f.step(quotaSnap(3, 0, 70))
				if asked != 1 {
					t.Fatal("prompt repeated")
				}
				f.check(t)
			}
		})
	}
}

func TestQuotaDamagedLog(t *testing.T) {
	for _, bad := range []string{"", "{", "[{},1]"} {
		f := quotaTest(t)
		path := filepath.Join(f.r.dir, "quota-reminders.json")
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		f.step(quotaSnap(0, 35, 80))
		f.step(quotaSnap(1, 19, 75))
		f.step(quotaSnap(2, 25, 70))
		f.step(quotaSnap(3, 18, 65))
		f.check(t, "5 小时额度快用完了")
	}
}

func TestQuotaPermissionDoesNotBlockSnapshots(t *testing.T) {
	f := quotaTest(t)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.n.b.Check = func() (bool, error) { return false, nil }
	f.n.b.Authorize = func() (bool, error) { close(entered); <-release; close(finished); return true, nil }
	f.r.observe(quotaSnap(0, 35, 90), f.n)
	f.r.observe(quotaSnap(1, 19, 85), f.n)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("missing consent request")
	}
	stopped := quotaSnap(2, 17, 80)
	stopped.Lifecycle.Intent = "stopped"
	f.r.observe(stopped, f.n)
	select {
	case <-f.r.prepared:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("blocked by consent")
	}
	close(release)
	<-finished
	f.n.mu.Lock()
	defer f.n.mu.Unlock()
	f.check(t)
}

func TestQuotaNoPromptForDuplicatesOrUnreportedRecovery(t *testing.T) {
	f := quotaTest(t)
	f.step(quotaSnap(0, 35, 90))
	f.step(quotaSnap(1, 18, 85))
	f.n.b.Check = func() (bool, error) { return false, nil }
	f.step(quotaSnap(2, 25, 80))
	f.step(quotaSnap(3, 18, 75))
	f.r = &quotaReminders{dir: f.r.dir}
	f.step(quotaSnap(4, 0, 70))
	f.step(quotaSnap(5, 1, 65))
	f.check(t, "5 小时额度快用完了")
}

func TestQuotaFailedLowAndUnreadableLedger(t *testing.T) {
	f := quotaTest(t)
	send := f.n.b.Send
	f.n.b.Send = func(notification) error { return errors.New("failed") }
	f.step(quotaSnap(0, 35, 80))
	f.step(quotaSnap(1, 19, 75))
	f.n.b.Send = send
	f.step(quotaSnap(2, 16, 70))
	f.step(quotaSnap(3, 12, 65))
	f.check(t, "5 小时额度快用完了")
	f = quotaTest(t)
	path := filepath.Join(f.r.dir, "quota-reminders.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	f.step(quotaSnap(0, 35, 80))
	f.step(quotaSnap(1, 19, 75))
	f.check(t)
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		t.Fatal("replaced an unreadable path", err)
	}
}

func TestQuotaFresherReadingOvertakesDelivery(t *testing.T) {
	f := quotaTest(t)
	f.step(quotaSnap(0, 25, 22))
	old := f.r.next(quotaSnap(1, 15, 19), f.n)
	if old == nil {
		t.Fatal("missing first attempt")
	}
	f.step(quotaSnap(2, 14, 18))
	old()
	f.step(quotaSnap(3, 12, 15))
	f.check(t, "5 小时额度快用完了", "本周额度快用完了")
}
