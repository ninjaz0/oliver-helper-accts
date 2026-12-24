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
	_ = f.Parse(args)
	return practiceLoop(func() int {
		err := practiceCheck(*real, *shots)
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

func practiceCheck(real bool, shots string) error {
	key := ""
	if real {
		key = practice.ClickKey
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, practice.CheckPage(key, false))
	})}
	go srv.Serve(l)
	defer srv.Close()
	w, err := openSigninWindow("http://" + l.Addr().String() + "/")
	if err != nil {
		return err
	}
	defer w.close()
	begin := time.Now()
	say := func(text string) { fmt.Printf("  %5.1f 秒 %s\n", time.Since(begin).Seconds(), text) }
	w.say(signin.Status{Step: "正在查邮箱验证码"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	var hole signin.Rect
	var clicked, seen bool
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
			p, _, err := mailsite.Look(ctx, w, mailsite.Site{})
			if err != nil || p.Check == nil {
				continue
			}
			// The page can be there a moment before the window is. After that it must
			// not notice the cover.
			if p.Visible != "visible" {
				if seen || time.Since(begin) > 5*time.Second {
					return errors.New("网页以为自己看不见")
				}
				continue
			}
			if !seen {
				seen = true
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
