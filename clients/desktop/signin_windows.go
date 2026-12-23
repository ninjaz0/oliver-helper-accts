package main

import (
	"bufio"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"
)

// WebView2 keeps the cookies of a program in one folder, and this app's own
// windows need theirs. So the sign-in window is a process of its own. Its folder
// is deleted when it ends, and if it crashes, the sign-in goes on in the browser.
const signinWindowArg = "--signin-window"

func openSigninWindow(link string) (signinWindow, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "accts-login-") // see codexlogin.Sweep
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, signinWindowArg, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return startSigninChild(cmd, dir, link)
}

// ---------- the other process ----------

// signinProcess is the window. It shows one page, runs the scripts it is given
// and knows nothing about accounts.
type signinProcess struct {
	app    *application.App
	window *application.WebviewWindow
	outMu  sync.Mutex
	loaded sync.Once
}

// signinProcessMain is the whole program when it was started as the window.
func signinProcessMain(args []string) (code int, ran bool) {
	if len(args) != 3 || args[1] != signinWindowArg {
		return 0, false
	}
	return runSigninWindow(args[2]), true
}

func runSigninWindow(dir string) int {
	p := &signinProcess{}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 8<<20)
	var first signinMessage
	if !in.Scan() || json.Unmarshal(in.Bytes(), &first) != nil || first.Do != "open" {
		return 1
	}
	p.app = application.New(application.Options{
		Name:   appName,
		Assets: application.AssetOptions{DisableLogging: true},
		// The answers of the scripts. OpenAI's page could send something as well,
		// but all that this can do is describe that page.
		RawMessageHandler: func(_ application.Window, text string, from *application.OriginInfo) {
			var m signinMessage
			if json.Unmarshal([]byte(text), &m) != nil || m.Do != "result" || from == nil {
				return
			}
			m.Origin = originOf(from.TopOrigin)
			if m.Origin == "" || m.Origin != originOf(from.Origin) {
				return // from a frame inside the page
			}
			p.send(m)
		},
		Windows: application.WindowsOptions{WebviewUserDataPath: dir},
	})
	// Wails puts it in the middle of the main screen, which begins at 0,0.
	var room int
	screen, dpi, ok := monitorAt(winPoint{})
	if ok {
		room = screen.RcWork.toRect().H
	}
	height, least := signinHeight(room, dpi)
	p.window = p.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "signin", Title: "登录 ChatGPT 账号", URL: first.Text, Width: 540, Height: height, MinWidth: 420, MinHeight: least,
		BackgroundColour: application.NewRGB(255, 255, 255),
		Windows:          application.WindowsWindow{Menu: p.menu()},
	})
	p.window.RegisterHook(events.Common.WindowClosing, func(*application.WindowEvent) {
		p.send(signinMessage{Do: "event", Text: signinClosed})
		go p.app.Quit()
	})
	go func() {
		time.Sleep(300 * time.Millisecond)
		p.send(signinMessage{Do: "ready"})
		for in.Scan() {
			var m signinMessage
			if json.Unmarshal(in.Bytes(), &m) == nil {
				p.do(m)
			}
		}
		p.app.Quit()
	}()
	if p.app.Run() != nil {
		return 1
	}
	return 0
}

func (p *signinProcess) menu() *application.Menu {
	menu := application.NewMenu()
	for _, item := range [][2]string{{"复制邮箱", "email"}, {"复制密码", "password"}, {"复制两步码", "code"}, {"改用浏览器", signinBrowser}} {
		menu.Add(item[0]).OnClick(func(*application.Context) { p.send(signinMessage{Do: "event", Text: item[1]}) })
	}
	return menu
}

func (p *signinProcess) send(m signinMessage) {
	raw, _ := json.Marshal(m)
	p.outMu.Lock()
	defer p.outMu.Unlock()
	_, _ = os.Stdout.Write(append(raw, '\n'))
}

func (p *signinProcess) do(m signinMessage) {
	switch m.Do {
	case "eval":
		// Pages from outside do not load the toolkit's own scripts, which would
		// otherwise announce themselves before anything may run.
		p.loaded.Do(func() { p.window.HandleMessage("wails:runtime:ready") })
		id, _ := json.Marshal(m.ID)
		p.window.ExecJS(`(() => { const m = { do: "result", id: ` + string(id) + ` };
 try { m.text = String(` + m.Text + `); } catch (e) { m.problem = String(e); }
 window.chrome.webview.postMessage(JSON.stringify(m)); })()`)
	case "load":
		p.window.SetURL(m.Text)
	case "say":
		title := m.Step
		if m.Note != "" {
			title += "：" + m.Note
		}
		p.window.SetTitle(title)
	case "show":
		p.window.Restore()
		p.window.Focus()
	}
}

func originOf(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
