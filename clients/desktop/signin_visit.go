package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Some accounts have their mail on a website that wants to know that a person is
// there. While OpenAI's page waits for a code, a second window lies over the
// first one, looks the same, and shows nothing of the website but that check. The
// person clicks on it, and the rest goes by itself. Whatever goes wrong, the
// administrator enters the code as for every other account.

const maxVisits = 2 // in one sign-in, the second one if OpenAI refused the code

// mailVisits is what became of the website in one sign-in.
type mailVisits struct {
	mu     sync.Mutex
	stop   context.CancelFunc // nil if none is under way
	n      int
	since  time.Time // the sign-in began
	failed bool
	code   string
	used   []string
}

// next hands out a code once, and otherwise says what to tell the server.
func (v *mailVisits) next() (code, able string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.code != "" {
		code, v.code = v.code, ""
		v.used = append(v.used, code)
		return code, ""
	}
	if v.failed || v.stop == nil && v.n >= maxVisits {
		return "", "failed"
	}
	return "", "able"
}

func (v *mailVisits) begin(ctx context.Context) (context.Context, []string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stop != nil || v.failed || v.code != "" || v.n >= maxVisits {
		return nil, nil, false
	}
	v.n++
	ctx, v.stop = context.WithCancel(ctx)
	return ctx, slices.Clone(v.used), true
}

func (v *mailVisits) end(code string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stop != nil {
		v.stop()
	}
	v.stop, v.code, v.failed = nil, code, code == ""
}

// later is for a visit that the server has only put off.
func (v *mailVisits) later() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stop != nil {
		v.stop()
	}
	v.stop = nil
	v.n--
}

// over ends a visit that is not needed any more.
func (v *mailVisits) over() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stop != nil {
		v.stop()
	}
}

// mailCode asks the server for a code, and looks for it on the website if the
// server says so.
func (c *signinController) mailCode(ctx context.Context, flow string, v *mailVisits, about signin.MailAsk) (string, time.Duration, error) {
	code, able := v.next()
	if code != "" {
		return code, 0, nil
	}
	res, err := c.call(ctx, "exclusive_login_secret", map[string]any{"flow": flow, "field": "mail", "passwordRefused": about.Refused, "resent": about.Resent, "visit": able})
	if err != nil {
		return "", 0, errors.New(agent.UserErrorText(err.Error()))
	}
	got, ok := res.(store.ExclusiveSecret)
	if !ok {
		return "", 0, errors.New("操作未完成，请稍后重试。")
	}
	left := time.Duration(got.ExpiresInMs) * time.Millisecond
	if got.Value != "" {
		v.over()
	} else if got.Visit {
		if ctx, used, ok := v.begin(ctx); ok {
			go func() {
				code, err := c.visitMail(ctx, flow, used, v.since, time.Now().Add(left))
				if err != nil && putOff(err.Error()) {
					v.later()
					return
				}
				if err != nil && ctx.Err() == nil {
					c.note("取件网站：" + err.Error())
				}
				v.end(code)
			}()
		}
	}
	return got.Value, left, nil
}

// visitMail opens the website and returns the code that it shows. What it takes
// is only in memory, for as long as this runs.
func (c *signinController) visitMail(ctx context.Context, flow string, used []string, since, until time.Time) (string, error) {
	raw, _, err := c.secret(ctx, flow, "visit", signin.MailAsk{})
	if err != nil {
		return "", err
	}
	var job mailsite.Job
	if json.Unmarshal([]byte(raw), &job) != nil || job.Site.URL == "" {
		return "", errors.New("服务器响应无效")
	}
	w, err := c.open(job.Site.URL)
	if err != nil {
		return "", err
	}
	defer w.close()
	ctx, leave := context.WithCancel(ctx)
	defer leave()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case event := <-w.events():
				switch event {
				case signinCancel:
					go c.cancelled(clicked(ctx))
				case signinClosed: // the first window is still there, and the administrator can help
					leave()
				}
			}
		}
	}()
	asked := false
	var said signin.Status
	visitor := &mailsite.Visitor{Window: w, Job: job, Used: used, Since: since, Until: until,
		OTP: func(ctx context.Context) (string, error) {
			code, _, err := c.secret(ctx, flow, "code", signin.MailAsk{})
			return code, err
		},
		Say: func(s signin.Status) {
			w.say(s)
			if s.Ask && !asked {
				w.show()
			}
			asked, said = s.Ask, s
			c.set(func(state *signinState) {
				if state.Phase == "window" {
					state.Status = s
				}
			})
		}}
	defer c.set(func(state *signinState) { // the first window goes on waiting
		if state.Status == said && said.Ask {
			state.Status = signin.Status{Step: signin.StepMailWait, Until: until.UnixMilli()}
		}
	})
	return visitor.Run(ctx)
}
