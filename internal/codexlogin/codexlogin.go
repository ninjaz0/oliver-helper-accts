// Package codexlogin turns a sign-in on OpenAI's pages into tokens. The Codex
// program that comes with ChatGPT does this if there is one, in a directory of
// its own, so that the login of this computer stays as it is. Without it, this
// package takes the same way as the server.
package codexlogin

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const tempPrefix = "accts-login-"

// Sweep removes what a crash during a sign-in left behind, here or in the
// window of the desktop app, which uses the same names. No sign-in takes this
// long.
func Sweep() {
	found, _ := os.ReadDir(os.TempDir())
	for _, e := range found {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 20*time.Minute {
			_ = os.RemoveAll(filepath.Join(os.TempDir(), e.Name()))
		}
	}
}

// Command builds a command that opens no console window.
type Command func(ctx context.Context, name string, args ...string) *exec.Cmd

// Attempt is one sign-in. Somebody opens Link and signs in there, and Wait
// returns what came of it. End always has to follow.
type Attempt struct {
	Link string
	Wait func(context.Context) (vault.TokenBundle, error)
	// Agreed is closed once OpenAI has agreed and the login is on its way. Another
	// version of Codex may not say so. Then nothing is known until Wait returns.
	Agreed <-chan struct{}
	End    func()
}

// Start prepares a sign-in.
func Start(ctx context.Context, oa *oauth.Client, command Command) (*Attempt, error) {
	for _, path := range programs(ctx, command) {
		if a, err := withCodex(ctx, command, path); err == nil {
			return a, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return withoutCodex(oa)
}

func complete(b vault.TokenBundle) (vault.TokenBundle, error) {
	if b.AccessToken == "" || !b.HasRefreshToken() {
		return vault.TokenBundle{}, errors.New("登录完成了，但没有拿到完整的登录信息，请重试")
	}
	return b, nil
}

// withoutCodex receives OpenAI's answer itself, on the port that belongs to
// Codex's sign-in.
func withoutCodex(oa *oauth.Client) (*Attempt, error) {
	ch, err := oa.StartPKCE()
	if err != nil {
		return nil, err
	}
	type answer struct {
		code string
		err  error
	}
	got, agreed := make(chan answer, 1), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		q, a := r.URL.Query(), answer{}
		switch {
		case q.Get("state") != ch.State:
			// Any page can send this. It must not end the sign-in.
			http.Error(w, "unknown sign-in", http.StatusBadRequest)
			return
		case q.Get("code") == "":
			a.err = errors.New("OpenAI 没有同意登录：" + oauth.SanitizeText(cmp.Or(q.Get("error_description"), q.Get("error"), "没有说明原因")))
		default:
			a.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		text := "登录完成，可以关闭这个页面了。"
		if a.err != nil {
			text = a.err.Error()
		}
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Oliver ACCTS</title><p style="font:16px system-ui;text-align:center;margin-top:30vh">%s</p>`, html.EscapeString(text))
		select {
		case got <- a:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	open := 0
	for _, addr := range []string{"127.0.0.1:1455", "[::1]:1455"} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		open++
		go srv.Serve(l)
	}
	if open == 0 {
		return nil, errors.New("本机 1455 端口被占用，请先关闭其他正在登录的 Codex 再重试")
	}
	return &Attempt{Link: ch.AuthorizeURL, End: func() { _ = srv.Close() },
		Agreed: agreed, Wait: func(ctx context.Context) (vault.TokenBundle, error) {
			var none vault.TokenBundle
			select {
			case <-ctx.Done():
				return none, ctx.Err()
			case a := <-got:
				if a.err != nil {
					return none, a.err
				}
				close(agreed)
				res, err := exchange(ctx, oa, ch, a.code)
				if err != nil {
					return none, errors.New("换取登录失败：" + oauth.SanitizeError(err))
				}
				return complete(res.Bundle)
			}
		}}, nil
}

// exchange turns OpenAI's agreement into the login. The network can be gone for a
// moment just then, and nobody should have to sign in again for that.
func exchange(ctx context.Context, oa *oauth.Client, ch *oauth.PKCEChallenge, code string) (res *oauth.AuthResult, err error) {
	for try := range 4 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(exchangeAgain):
			}
		}
		var no *oauth.UpstreamError
		if res, err = oa.ExchangeAuthCode(ctx, code, ch.CodeVerifier, ch.RedirectURI, ""); err == nil || errors.As(err, &no) && no.Status < 500 {
			break
		}
	}
	return res, err
}

var exchangeAgain = 3 * time.Second // a variable for tests

// programs lists where Codex may be, the one of the ChatGPT app first.
func programs(ctx context.Context, command Command) []string {
	home, _ := os.UserHomeDir()
	var dirs, files []string
	exe := "codex"
	switch runtime.GOOS {
	case "darwin":
		for _, base := range []string{"/Applications", filepath.Join(home, "Applications")} {
			for _, app := range []string{"ChatGPT.app", "Codex.app"} {
				dirs = append(dirs, filepath.Join(base, app, "Contents", "Resources"))
			}
		}
		files = []string{"/opt/homebrew/bin/codex", "/usr/local/bin/codex", filepath.Join(home, ".local", "bin", "codex")}
	case "windows":
		exe = "codex.exe"
		local := os.Getenv("LOCALAPPDATA")
		dirs = append(dirs, filepath.Join(local, "Programs", "ChatGPT"), filepath.Join(local, "Programs", "Codex"))
		limit, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, _ := command(limit, "powershell", "-NoProfile", "-NonInteractive", "-Command", "Get-AppxPackage *OpenAI* | ForEach-Object { $_.InstallLocation }").Output()
		cancel()
		for line := range strings.SplitSeq(string(out), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				dirs = append(dirs, line)
			}
		}
	}
	var out []string
	for _, dir := range dirs {
		out = append(out, search(dir, exe)...)
	}
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			out = append(out, f)
		}
	}
	if p, err := exec.LookPath("codex"); err == nil {
		out = append(out, p)
	}
	return slices.Compact(out)
}

func search(dir, exe string) (out []string) {
	seen := 0
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if seen++; seen > 40000 {
			return fs.SkipAll
		}
		if d == nil {
			return nil
		}
		if d.IsDir() && (err != nil || strings.Count(strings.TrimPrefix(p, dir), string(filepath.Separator)) > 7) {
			return fs.SkipDir
		}
		if err == nil && d.Type().IsRegular() && strings.EqualFold(d.Name(), exe) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// listener waits for one line of Codex's log. It keeps nothing of the rest.
type listener struct {
	tail  []byte
	found chan struct{}
	done  bool
}

const codexAgreed = "starting oauth token exchange"

func (l *listener) Write(p []byte) (int, error) {
	if !l.done {
		l.tail = append(l.tail, p...)
		if l.done = bytes.Contains(l.tail, []byte(codexAgreed)); l.done {
			close(l.found)
			l.tail = nil
		} else {
			l.tail = l.tail[max(0, len(l.tail)-len(codexAgreed)):]
		}
	}
	return len(p), nil
}

type message struct {
	ID     *int            `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Params json.RawMessage `json:"params"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// withCodex lets the program sign in to a directory that only exists for this.
func withCodex(ctx context.Context, command Command, path string) (_ *Attempt, err error) {
	home, err := os.MkdirTemp("", tempPrefix)
	if err != nil {
		return nil, err
	}
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	end := sync.OnceFunc(func() {
		stop()
		// Windows keeps files of a program until it is gone.
		for range 20 {
			if os.RemoveAll(home) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	defer func() {
		if err != nil {
			end()
		}
	}()
	if err = os.WriteFile(filepath.Join(home, "config.toml"), []byte("cli_auth_credentials_store = \"file\"\n"), 0600); err != nil {
		return nil, err
	}
	cmd := command(run, path, "app-server")
	// Codex gets OpenAI's answer itself, and only its log says when.
	cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home, "RUST_LOG=codex_login::server=info", "NO_COLOR=1")
	heard := &listener{found: make(chan struct{})}
	cmd.Stderr = heard
	cmd.WaitDelay = 2 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	gone := make(chan struct{})
	lines := make(chan message, 64)
	go func() {
		defer close(gone)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			var m message
			if json.Unmarshal(sc.Bytes(), &m) != nil || m.ID == nil && !strings.HasPrefix(m.Method, "account/") {
				continue
			}
			select {
			case lines <- m:
			case <-run.Done():
			}
		}
		close(lines)
		_, _ = io.Copy(io.Discard, out)
		_ = cmd.Wait()
	}()
	drop := end
	end = func() {
		stop()
		<-gone
		drop()
	}

	send := func(v any) error {
		b, _ := json.Marshal(v)
		_, err := in.Write(append(b, '\n'))
		return err
	}
	call := func(id int, method string, params any) (json.RawMessage, error) {
		if err := send(map[string]any{"id": id, "method": method, "params": params}); err != nil {
			return nil, err
		}
		limit := time.NewTimer(15 * time.Second)
		defer limit.Stop()
		for {
			select {
			case m, ok := <-lines:
				switch {
				case !ok:
					return nil, errGone
				case m.ID == nil || *m.ID != id:
				case m.Error != nil:
					return nil, errors.New(oauth.SanitizeText(m.Error.Message))
				default:
					return m.Result, nil
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-limit.C:
				return nil, errors.New("Codex 没有回应")
			}
		}
	}
	if _, err = call(0, "initialize", map[string]any{"clientInfo": map[string]string{"name": "oliver_accts", "title": "Oliver ACCTS", "version": "1"}}); err != nil {
		return nil, err
	}
	if err = send(map[string]any{"method": "initialized", "params": struct{}{}}); err != nil {
		return nil, err
	}
	raw, err := call(1, "account/login/start", map[string]string{"type": "chatgpt"})
	if err != nil {
		return nil, err
	}
	var start struct{ AuthURL string }
	if json.Unmarshal(raw, &start) != nil || !strings.HasPrefix(start.AuthURL, "https://") {
		return nil, errors.New("Codex 没有返回登录链接")
	}
	return &Attempt{Link: start.AuthURL, End: end, Agreed: heard.found, Wait: func(ctx context.Context) (vault.TokenBundle, error) {
		for {
			select {
			case <-ctx.Done():
				return vault.TokenBundle{}, ctx.Err()
			case m, ok := <-lines:
				if !ok {
					return vault.TokenBundle{}, errGone
				}
				if m.Method == "account/login/completed" {
					return readLogin(home, m.Params)
				}
			}
		}
	}}, nil
}

var errGone = errors.New("Codex 提前退出了，请重试")

func readLogin(home string, params json.RawMessage) (vault.TokenBundle, error) {
	var p struct {
		Success bool
		Error   string
	}
	if json.Unmarshal(params, &p) != nil || !p.Success {
		return vault.TokenBundle{}, errors.New("OpenAI 没有完成登录：" + oauth.SanitizeText(cmp.Or(p.Error, "没有说明原因")))
	}
	raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
	var doc struct {
		Tokens struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		return vault.TokenBundle{}, errors.New("登录成功了，但 Codex 没有写出登录文件，请重试")
	}
	t := doc.Tokens
	return complete(vault.TokenBundle{AuthMode: "chatgpt", AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, IDToken: t.IDToken, ChatGPTAccountID: t.AccountID})
}
