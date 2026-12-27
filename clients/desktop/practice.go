//go:build practice

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin/practice"
)

// A practice build tries the sign-in window on a computer without an account:
//
//	go build -tags practice . && ./desktop --practice-signin -scene human,self
//
// It signs in to a practice site on this computer twice. It never contacts
// OpenAI, and leaves the logins of this computer alone.

var practiceSite string

func signinRules(raw string) *signin.Rules {
	r := signin.RulesOr([]byte(raw))
	if practiceSite != "" {
		r = r.On(practiceSite)
	}
	return r
}

func practiceMain(args []string) (code int, ran bool) {
	if len(args) > 1 && args[1] == "--practice-check" {
		return practiceCheckMain(args[2:]), true
	}
	if len(args) < 2 || args[1] != "--practice-signin" {
		return 0, false
	}
	f := flag.NewFlagSet("practice", flag.ExitOnError)
	scene := f.String("scene", "", "deviations, see internal/signin/practice/site.html")
	shots := f.String("shots", "", "directory for pictures of the window (macOS)")
	keep := f.Bool("keep", false, "leave the window open until somebody closes it")
	once := f.Bool("once", false, "sign in once instead of twice")
	looks := f.Bool("looks", false, "only show what the cover can look like, a few seconds each")
	_ = f.Parse(args[2:])
	return practiceLoop(func() int {
		run := func() error { return practiceRounds(*scene, *shots, *keep, map[bool]int{true: 1, false: 2}[*once]) }
		if *looks {
			run = practiceLooks
		}
		err := run()
		if !signinRemoved(15*time.Second) && err == nil {
			err = errors.New("窗口关闭后临时目录没有删除")
		}
		if err != nil {
			fmt.Println("失败:", err)
			return 1
		}
		fmt.Println("通过")
		return 0
	}), true
}

// practiceLooks goes through what a sign-in on the practice site does not show.
func practiceLooks() error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(l)
	defer srv.Close()
	w, err := openSigninWindow("http://" + l.Addr().String() + "/")
	if err != nil {
		return err
	}
	defer w.close()
	until := func(d time.Duration) int64 { return time.Now().Add(d).UnixMilli() }
	for _, s := range []struct {
		status signin.Status
		stays  time.Duration
	}{
		{signin.Status{Step: signin.StepPassword}, 2 * time.Second},
		{signin.Status{Step: signin.StepMailWait, Until: until(600 * time.Second)}, 5 * time.Second},
		{signin.Status{Step: signin.StepMailWait, Until: until(68 * time.Second)}, 5 * time.Second},
		{signin.Status{Step: "还没收到验证码", Ask: true, Show: signin.ShowLate}, 5 * time.Second},
		{signin.Status{Step: "没有登录成功", Note: "打不开 OpenAI 的登录页，请检查网络或代理。", Ask: true, Show: signin.ShowError}, 6 * time.Second},
	} {
		w.say(s.status)
		select {
		case <-time.After(s.stays):
		case event := <-w.events():
			fmt.Println("  窗口:", event)
			if event == signinClosed {
				return errors.New("窗口关闭了")
			}
		}
	}
	return nil
}

func practiceRounds(scene, shots string, keep bool, rounds int) error {
	site, err := practice.Start(scene, "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer site.Close()
	practiceSite = site.URL
	for round := 1; round <= rounds; round++ {
		fmt.Printf("第 %d 次\n", round)
		if err = practiceOnce(site, scene, shots, round, keep); err != nil {
			return err
		}
		if !signinRemoved(15 * time.Second) {
			return errors.New("窗口关闭后临时目录没有删除")
		}
		if site.Returning() {
			return errors.New("窗口关闭后还留着上次的 Cookie")
		}
	}
	return nil
}

func practiceOnce(site *practice.Site, scene, shots string, round int, keep bool) error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	arrived := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<!doctype html><title>ok</title>")
		arrived <- struct{}{}
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	defer srv.Close()

	begin := time.Now()
	link := site.URL + "/oauth/authorize?state=s&redirect_uri=" + url.QueryEscape("http://"+l.Addr().String()+"/auth/callback")
	// The first window is there before its page is ready, like in the client.
	first := link
	if round == 1 {
		first = blankPage
	}
	w, err := openSigninWindow(first)
	if err != nil {
		return err
	}
	defer w.close()
	if !practiceShown(w) {
		return errors.New("窗口没有马上出现")
	}
	fmt.Printf("  %5.1f 秒 窗口出现\n", time.Since(begin).Seconds())
	if round == 1 {
		time.Sleep(1500 * time.Millisecond)
		w.load(link)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	n := 0
	var keys atomic.Bool // they reach the page although it is covered
	g := &signin.Guide{Window: w, Rules: signinRules(""), Email: practice.Email, Mail: strings.Contains(scene, "mailbox"), Mailbox: strings.Contains(scene, "mailbox"), Again: func() { w.load(link) },
		Secret: func(_ context.Context, field string) (string, time.Duration, error) {
			if field == "password" {
				return practice.Password, 0, nil
			}
			code, left := practice.Code(time.Now())
			return code, left, nil
		},
		// "await" waits for a code as if an administrator had to enter it.
		MailCode: func(context.Context, signin.MailAsk) (string, time.Duration, error) {
			if left := 68*time.Second - time.Since(begin); strings.Contains(scene, "await") && left > 45*time.Second {
				return "", left, nil
			}
			return site.Mail(), 0, nil
		},
		Say: func(s signin.Status) {
			fmt.Printf("  %5.1f 秒 %s %s\n", time.Since(begin).Seconds(), s.Step, s.Note)
			w.say(s)
			if s.Show == signin.ShowCover {
				time.Sleep(200 * time.Millisecond)
				if has, _, err := w.Eval(ctx, "String(document.hasFocus())"); err == nil && has == "true" {
					keys.Store(true)
				}
			}
			if shots != "" && round == 1 {
				n++
				time.Sleep(200 * time.Millisecond)
				if err := practiceShot(w, filepath.Join(shots, fmt.Sprintf("%02d", n))); err != nil {
					fmt.Println("  没有截图:", err)
				}
			}
		},
		Log: func(s string) { fmt.Println("    日志:", s) }}
	ended := make(chan error, 1)
	go func() { ended <- g.Run(ctx) }()
	refused := 0
	for {
		select {
		case <-arrived:
			fmt.Printf("  %5.1f 秒 登录完成\n", time.Since(begin).Seconds())
			w.say(signin.Status{Step: stepSignedIn})
			time.Sleep(500 * time.Millisecond)
			if keys.Load() {
				return errors.New("盖着的时候，键盘会打进网页")
			}
			if err := practiceAsked(scene, w, refused); err != nil {
				return err
			}
			if keep {
				for event := range w.events() {
					fmt.Println("  窗口:", event)
					if event == signinClosed {
						break
					}
				}
			}
			return nil
		case err := <-ended:
			return err
		case event := <-w.events():
			fmt.Println("  窗口:", event)
			switch event {
			case practiceRefused:
				refused++
			case signinClosed:
				return errors.New("窗口关闭了")
			}
		}
	}
}

func init() { _ = os.Setenv("NO_PROXY", "127.0.0.1,localhost") }
