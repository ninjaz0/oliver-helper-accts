package codexlogin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

// The test program plays Codex when it is started as such.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "app-server" {
		say := func(v any) { b, _ := json.Marshal(v); fmt.Println(string(b)) }
		for sc := bufio.NewScanner(os.Stdin); sc.Scan(); {
			var in struct {
				ID     *int
				Method string
			}
			_ = json.Unmarshal(sc.Bytes(), &in)
			switch in.Method {
			case "initialize":
				say(map[string]any{"method": "remoteControl/status/changed", "params": map[string]any{}})
				say(map[string]any{"id": in.ID, "result": map[string]string{"userAgent": "x"}})
			case "account/login/start":
				if os.Getenv("FAKE_CODEX") == "old" {
					say(map[string]any{"id": in.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
					continue
				}
				say(map[string]any{"id": in.ID, "result": map[string]string{"type": "chatgpt", "loginId": "l", "authUrl": "https://auth.openai.com/oauth/authorize?x=1"}})
				switch os.Getenv("FAKE_CODEX") {
				case "fail":
					say(map[string]any{"method": "account/login/completed", "params": map[string]any{"success": false, "error": "denied"}})
				case "crash":
					os.Exit(3)
				case "slow":
				case "agreed": // like version 0.179, in two pieces
					fmt.Fprint(os.Stderr, "INFO codex_login::server: received login callback\nINFO codex_login::server: starting oauth to")
					time.Sleep(50 * time.Millisecond)
					fmt.Fprint(os.Stderr, "ken exchange redirect_uri=x\n")
				default:
					b, _ := json.Marshal(map[string]any{"tokens": map[string]string{"id_token": "id", "access_token": "at", "refresh_token": "rt", "account_id": "ws"}})
					_ = os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"), b, 0600)
					say(map[string]any{"method": "account/login/completed", "params": map[string]any{"success": true}})
				}
			}
		}
		return
	}
	os.Exit(m.Run())
}

func codex(t *testing.T, mood string) (*Attempt, func() int, error) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("FAKE_CODEX", mood)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a, err := withCodex(t.Context(), exec.CommandContext, exe)
	return a, func() int {
		found, _ := filepath.Glob(filepath.Join(tmp, tempPrefix+"*"))
		return len(found)
	}, err
}

func TestSignInWithCodex(t *testing.T) {
	a, files, err := codex(t, "")
	if err != nil || !strings.HasPrefix(a.Link, "https://auth.openai.com/") || files() != 1 {
		t.Fatal(a, err)
	}
	b, err := a.Wait(t.Context())
	if err != nil || b.AccessToken != "at" || b.RefreshToken != "rt" || b.IDToken != "id" || b.ChatGPTAccountID != "ws" {
		t.Fatal(b, err)
	}
	a.End()
	a.End()
	if files() != 0 {
		t.Fatal("the login stayed on the disk")
	}
}

func TestCodexThatDoesNotHelp(t *testing.T) {
	if _, files, err := codex(t, "old"); err == nil || files() != 0 {
		t.Fatal("a Codex without this feature", err, files())
	}
	for _, mood := range []string{"fail", "crash"} {
		a, files, err := codex(t, mood)
		if err != nil {
			t.Fatal(mood, err)
		}
		if _, err = a.Wait(t.Context()); err == nil {
			t.Fatal(mood, "succeeded")
		}
		a.End()
		if files() != 0 {
			t.Fatal(mood, "left files")
		}
	}
	a, files, err := codex(t, "slow")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err = a.Wait(ctx); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	a.End()
	if files() != 0 {
		t.Fatal("left files")
	}
}

func TestSignInWithoutCodex(t *testing.T) {
	var verifier string
	var trouble atomic.Int32
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n := trouble.Load(); n {
		case 2:
			trouble.Store(1)
			panic(http.ErrAbortHandler)
		case 1:
			trouble.Store(0)
			w.WriteHeader(503)
			return
		}
		if r.URL.Path != "/oauth/token" || r.FormValue("code") != "good" {
			w.WriteHeader(400)
			return
		}
		verifier = r.FormValue("code_verifier")
		io.WriteString(w, `{"access_token":"at","refresh_token":"rt","id_token":"id","expires_in":3600}`)
	}))
	defer openai.Close()
	oa := oauth.NewClient()
	oa.AuthBaseURL = openai.URL
	answer := func(query string) int {
		t.Helper()
		res, err := http.Get("http://127.0.0.1:1455/auth/callback?" + query)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	a, err := withoutCodex(oa)
	if err != nil {
		t.Skip(err) // the port is taken on this computer
	}
	defer a.End()
	u, err := url.Parse(a.Link)
	if err != nil {
		t.Fatal(err)
	}
	// Another page cannot slip its own sign-in in, nor end this one.
	if answer("code=stolen&state=other") != 400 {
		t.Fatal("took a foreign answer")
	}
	if answer("code=good&state="+url.QueryEscape(u.Query().Get("state"))) != 200 {
		t.Fatal("refused its own answer")
	}
	select {
	case <-a.Agreed:
		t.Fatal("nobody has asked for the login yet")
	default:
	}
	// OpenAI is out of reach just then.
	exchangeAgain = time.Millisecond
	trouble.Store(2)
	b, err := a.Wait(t.Context())
	if err != nil || b.RefreshToken != "rt" || verifier == "" || trouble.Load() != 0 {
		t.Fatal(b, err)
	}
	<-a.Agreed
	a.End()

	if a, err = withoutCodex(oa); err != nil {
		t.Fatal(err)
	}
	defer a.End()
	u, _ = url.Parse(a.Link)
	answer("error=access_denied&state=" + url.QueryEscape(u.Query().Get("state")))
	if _, err = a.Wait(t.Context()); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatal(err)
	}
}

// Codex gets OpenAI's answer itself. Its log is the only place that tells when.
func TestCodexTellsWhenOpenAIHasAgreed(t *testing.T) {
	a, _, err := codex(t, "agreed")
	if err != nil {
		t.Fatal(err)
	}
	defer a.End()
	select {
	case <-a.Agreed:
	case <-time.After(5 * time.Second):
		t.Fatal("does not say so")
	}
	b, _, err := codex(t, "slow")
	if err != nil {
		t.Fatal(err)
	}
	defer b.End()
	select {
	case <-b.Agreed:
		t.Fatal("nobody has agreed")
	case <-time.After(200 * time.Millisecond):
	}
	l := &listener{found: make(chan struct{})}
	for range 1000 {
		_, _ = l.Write([]byte("something else entirely, again and again\n"))
	}
	if len(l.tail) > len(codexAgreed) {
		t.Fatal("keeps the log", len(l.tail))
	}
}

func TestSearchStopsInTime(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "a", "b")
	deep := filepath.Join(dir, "1", "2", "3", "4", "5", "6", "7", "8", "9")
	for _, d := range []string{at, deep} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "codex"), nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if got := search(dir, "codex"); len(got) != 1 || got[0] != filepath.Join(at, "codex") {
		t.Fatal(got)
	}
	if got := search(filepath.Join(dir, "missing"), "codex"); got != nil {
		t.Fatal(got)
	}
}

// Asks the real Codex of this computer for a link, and gives up on it. Nobody
// signs in anywhere.
func TestOfficialCodex(t *testing.T) {
	if os.Getenv("ACCTS_OFFICIAL_CODEX") == "" {
		t.Skip("only on request")
	}
	begin := time.Now()
	found := programs(t.Context(), exec.CommandContext)
	t.Log("found", found, "in", time.Since(begin))
	if len(found) == 0 {
		t.Fatal("no Codex on this computer")
	}
	begin = time.Now()
	a, err := withCodex(t.Context(), exec.CommandContext, found[0])
	if err != nil {
		t.Fatal(err)
	}
	defer a.End()
	u, err := url.Parse(a.Link)
	if err != nil || u.Host != "auth.openai.com" || u.Query().Get("state") == "" || !strings.HasSuffix(u.Query().Get("redirect_uri"), "/auth/callback") {
		t.Fatal("unexpected link to", u.Host, u.Path)
	}
	t.Log("ready in", time.Since(begin))
}

func TestSweep(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	long := time.Now().Add(-time.Hour)
	for _, name := range []string{tempPrefix + "crashed", tempPrefix + "running", "something-else"} {
		dir := filepath.Join(tmp, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if name != tempPrefix+"running" {
			if err := os.Chtimes(dir, long, long); err != nil {
				t.Fatal(err)
			}
		}
	}
	Sweep()
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 2 || left[0].Name() != tempPrefix+"running" || left[1].Name() != "something-else" {
		t.Fatal(left, err)
	}
}
