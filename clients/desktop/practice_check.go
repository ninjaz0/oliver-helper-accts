//go:build practice

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin/practice"
)

// --practice-check shows nothing of a website but its check for people. With
// -cloudflare that is Cloudflare's own box with their key for tests, and somebody
// has to click on it. No account is involved.
func practiceCheckMain(args []string) int {
	f := flag.NewFlagSet("practice", flag.ExitOnError)
	real := f.Bool("cloudflare", false, "use Cloudflare's key for tests, which wants a person to click")
	shots := f.String("shots", "", "directory for pictures of the window")
	slow := f.Bool("slow", false, "a part of the page takes long to load, like over a bad connection")
	_ = f.Parse(args)
	return practiceLoop(func() int {
		err := practiceCheck(*real, *slow, *shots)
		if !signinRemoved(15*time.Second) && err == nil {
			err = errors.New("窗口关闭后临时目录没有删除")
		}
		if err != nil {
			fmt.Println("失败:", err)
			return 1
		}
		fmt.Println("通过")
		return 0
	})
}

// practiceSight compares what the page believes with what is on the screen. On
// Windows the window only appears once its first page has loaded, which takes
// seconds the first time. Until then the page is right to think that nobody sees
// it. From then on it must know that it can be seen, whatever lies over it.
type practiceSight struct {
	begun, shown, hidden time.Time // hidden: since when the page is wrong
	seen                 bool      // the page knew that it can be seen
}

const (
	practiceAppears = 60 * time.Second // for the window
	practiceNotices = 2 * time.Second  // for the page, once the window is there
	// Wails hides a page for a moment and shows it again when the first one in a
	// window has loaded.
	practiceBlinks = 500 * time.Millisecond
)

// look takes whether the window was on the screen, and then whether the page
// answered and believed that it can be seen.
func (s *practiceSight) look(now time.Time, shown, answered, visible bool) error {
	switch {
	case !shown && !s.shown.IsZero():
		return errors.New("窗口又不见了")
	case !shown && now.Sub(s.begun) > practiceAppears:
		return errors.New("窗口一直没有出现")
	case !shown:
		return nil
	}
	if s.shown.IsZero() {
		s.shown = now
	}
	switch {
	case !answered:
	case visible:
		s.seen, s.hidden = true, time.Time{}
	case s.hidden.IsZero():
		s.hidden = now
	case s.seen && now.Sub(s.hidden) > practiceBlinks:
		return errors.New("窗口还在，网页却以为自己看不见了")
	case now.Sub(s.hidden) > practiceNotices:
		return errors.New("窗口已经出现，网页还以为自己看不见")
	}
	return nil
}

func practiceCheck(real, slow bool, shots string) error {
	key := ""
	if real {
		key = practice.ClickKey
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow.png" {
			time.Sleep(12 * time.Second)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page := practice.CheckPage(key, false)
		if slow {
			page = strings.Replace(page, "<h2>", `<img src="/slow.png" alt=""><h2>`, 1)
		}
		_, _ = io.WriteString(w, page)
	})}
	go srv.Serve(l)
	defer srv.Close()
	w, err := openSigninWindow("http://" + l.Addr().String() + "/")
	if err != nil {
		return err
	}
	defer w.close()
	begin := time.Now()
	if !practiceShown(w) {
		return errors.New("窗口没有马上出现")
	}
	say := func(text string) { fmt.Printf("  %5.1f 秒 %s\n", time.Since(begin).Seconds(), text) }
	w.say(signin.Status{Step: "正在查邮箱验证码"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	var hole signin.Rect
	var clicked bool
	sight := practiceSight{begun: begin}
	for {
		select {
		case <-ctx.Done():
			return errors.New("两分钟内没有通过")
		case event := <-w.events():
			say("窗口: " + event)
			if event == signinClosed || event == signinCancel {
				return errors.New("没有完成就关掉了")
			}
		case <-tick.C:
			// In this order: a window that appears in between is no contradiction.
			shown := practiceShown(w)
			if shown && sight.shown.IsZero() {
				say("窗口出现了")
			}
			p, _, err := mailsite.Look(ctx, w, mailsite.Site{})
			answered := err == nil && p.Check != nil
			first := !sight.seen
			if err := sight.look(time.Now(), shown, answered, p.Visible == "visible"); err != nil {
				return err
			}
			if !answered || !sight.seen {
				continue
			}
			if first {
				say("网页知道自己看得见")
			}
			if p.Check.Passed {
				w.say(signin.Status{Step: "验证通过"})
				say("验证通过，盖回去了")
				if hole == (signin.Rect{}) {
					return errors.New("没有露出小框就通过了")
				}
				if shots != "" {
					time.Sleep(300 * time.Millisecond)
					_ = practiceShot(w, filepath.Join(shots, "check-3-passed"))
				}
				return nil
			}
			at := p.Check.Hole
			if at.W == 0 {
				continue
			}
			if !p.Check.Whole {
				_ = mailsite.Centre(ctx, w)
				continue
			}
			if at == hole {
				if !real && !clicked {
					clicked = practiceClick(w, at)
				}
				continue
			}
			hole = at
			w.say(signin.Status{Step: "完成邮箱验证", Note: "点一下，完成邮箱验证", Ask: true, Show: signin.ShowHole, Hole: at})
			w.show()
			say(fmt.Sprintf("露出小框 %d×%d（网页上的位置 %d,%d）", at.W, at.H, at.X, at.Y))
			if shots != "" {
				time.Sleep(700 * time.Millisecond)
				if err := practiceShot(w, filepath.Join(shots, "check-2-hole")); err != nil {
					fmt.Println("  没有截图:", err)
				}
			}
		}
	}
}
