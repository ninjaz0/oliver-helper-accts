package agent_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func overwrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

// disturb is what ChatGPT, Codex or the person did to the files of a hosted
// login. want says which login is there in the end, "" for none.
type disturb struct {
	name string
	do   func(t *testing.T, home, state string)
	want func(own string) string
}

const signedInSince = `{"OPENAI_API_KEY":"signed in since"}`

func disturbances() []disturb {
	own := func(s string) string { return s }
	auth := func(change func(old string) string) func(*testing.T, string, string) {
		return func(t *testing.T, home, _ string) {
			raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			overwrite(t, filepath.Join(home, "auth.json"), change(string(raw)))
		}
	}
	config := func(text string) func(*testing.T, string, string) {
		return func(t *testing.T, home, _ string) { overwrite(t, filepath.Join(home, "config.toml"), text) }
	}
	remove := func(t *testing.T, pattern string) {
		found, _ := filepath.Glob(pattern)
		if len(found) != 1 {
			t.Fatal(pattern, found)
		}
		if err := os.Remove(found[0]); err != nil {
			t.Fatal(err)
		}
	}
	return []disturb{
		{"nothing", func(*testing.T, string, string) {}, own},
		{"written again", auth(func(s string) string { return strings.Replace(s, "{", `{"last_refresh_try":1,`, 1) }), own},
		{"signed out by itself", func(t *testing.T, home, _ string) { remove(t, filepath.Join(home, "auth.json")) }, own},
		{"emptied", auth(func(string) string { return "" }), own},
		{"half written", auth(func(s string) string { return s[:len(s)/2] }), own},
		{"other store", config("cli_auth_credentials_store = \"keyring\"\n"), own},
		{"broken config", config("a = [\n"), own},
		{"no config", func(t *testing.T, home, _ string) { remove(t, filepath.Join(home, "config.toml")) }, own},
		{"broken marker", func(t *testing.T, home, _ string) { overwrite(t, filepath.Join(home, ".accts-managed.json"), "{") }, own},
		{"no backup", func(t *testing.T, _, state string) { remove(t, filepath.Join(state, "stash", "*", "auth.json.bak")) }, func(string) string { return "" }},
		{"person signed in", auth(func(string) string { return signedInSince }), func(string) string { return signedInSince }},
	}
}

// Whatever happened to the files, a person whose computer was revoked gets out
// and in again, and still has every login they had.
func TestRevokedWithChangedFiles(t *testing.T) {
	besideEachOther(t)
	for _, kind := range []string{store.GrantShare, store.GrantLease} {
		for _, d := range disturbances() {
			ways := []string{"login"}
			if d.name == "signed out by itself" || d.name == "written again" {
				ways = []string{"login", "logout", "logout_if_match", "restart", "keep_local", "by itself"}
			}
			for _, way := range ways {
				t.Run(kind+"/"+d.name+"/"+way, func(t *testing.T) {
					t.Parallel()
					h := hostingBeside(t, kind)
					hosted := h.auth()
					h.status.Store(503)
					d.do(t, h.home, h.dir)
					h.revoke()
					settled := func(s agent.LocalSnapshot) bool { return len(s.Lifecycle.Conflicts) == 0 && !h.pending() }
					switch way {
					case "logout":
						h.must(way, "")
					case "logout_if_match":
						h.wait("cannot sign out", func(s agent.LocalSnapshot) bool {
							_, err := h.call(way, `{"expectedVersion":"`+s.Version+`"}`)
							return err == nil
						})
					case "restart":
						h.core.ShutdownLocal(context.Background())
						h.start()
					case "keep_local":
						h.must("resolve_conflict", `{"action":"keep_local"}`)
						h.wait("the button does nothing", settled)
					case "by itself":
						h.must("stop_hosting", `{}`)
						h.wait("waits for a click", settled)
					}
					h.must("login", `{"username":"one","password":"password-fixture-1"}`)
					if s := h.core.Snapshot(); len(s.Lifecycle.Conflicts) != 0 || h.pending() {
						t.Fatal(s.Lifecycle)
					}
					if got, want := h.auth(), d.want(h.personal); got != want {
						t.Fatalf("has %q, want %q", got, want)
					}
					if _, err := os.Stat(filepath.Join(h.home, ".accts-managed.json")); !os.IsNotExist(err) {
						t.Fatal("still marked", err)
					}
					if d.name == "person signed in" && !h.keeps(h.personal) {
						t.Fatal("lost the original")
					}
					if d.name == "written again" && kind == store.GrantShare && way == "login" && hosted == "" {
						t.Fatal("nothing was hosted")
					}
				})
			}
		}
	}
}

// keeps finds a login anywhere in the private folder.
func (h *hostedComputer) keeps(login string) (found bool) {
	_ = filepath.WalkDir(h.dir, func(path string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			raw, _ := os.ReadFile(path)
			found = found || string(raw) == login
		}
		return nil
	})
	return found
}

// The server still knows the computer, only the hosted login is over or the
// person wants out. A shared account owes nothing, so that works as well.
func TestLeavingAChangedShare(t *testing.T) {
	besideEachOther(t)
	for _, d := range disturbances() {
		for _, way := range []string{"stop_hosting", "recheck", "keep_local", "logout"} {
			t.Run(d.name+"/"+way, func(t *testing.T) {
				t.Parallel()
				h := hostingBeside(t, store.GrantShare)
				h.status.Store(503)
				d.do(t, h.home, h.dir)
				switch way {
				case "stop_hosting":
					h.must(way, `{}`)
				case "logout":
					h.status.Store(0)
					h.must(way, "")
				default:
					h.must("resolve_conflict", `{"action":"`+way+`"}`)
				}
				s := h.core.Snapshot()
				if len(s.Lifecycle.Conflicts) != 0 {
					t.Fatal(s.Lifecycle.Conflicts)
				}
				if got, want := h.auth(), d.want(h.personal); got != want {
					t.Fatalf("has %q, want %q", got, want)
				}
			})
		}
	}
}

// The token of a lease is still owed. Nothing may push it aside.
func TestChangedLeaseStaysUntilItIsRevoked(t *testing.T) {
	h := hosting(t, store.GrantLease)
	h.status.Store(503)
	overwrite(t, filepath.Join(h.home, "config.toml"), "a = [\n")
	before := h.auth()
	_, _ = h.call("stop_hosting", `{}`)
	_, _ = h.call("resolve_conflict", `{"action":"keep_local"}`)
	if len(h.core.Snapshot().Lifecycle.Conflicts) == 0 || h.auth() != before {
		t.Fatal("let go of a lease", h.auth() == before)
	}
	if _, err := h.call("logout", ""); err == nil {
		t.Fatal("signed out with a lease")
	}
}

func TestReleaseEveryInterruption(t *testing.T) {
	besideEachOther(t)
	// These take the same steps. Together they are interrupted at each of them.
	alike := map[string]int{"other store": 0, "broken config": 1, "no config": 2, "broken marker": 0}
	for _, d := range disturbances() {
		if d.name == "nothing" || d.name == "no backup" {
			continue
		}
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			last, step := false, 1
			first, some := alike[d.name]
			if some {
				step = 3
			}
			for n := first; !last; n += step {
				h := hostingBeside(t, store.GrantShare)
				h.status.Store(503)
				d.do(t, h.home, h.dir)
				_, _ = h.call("disconnect", "")
				var writes atomic.Int32
				agent.RefusesWrites(h.core, func(string) error {
					if int(writes.Add(1)) > n {
						return errors.New("ended")
					}
					return nil
				})
				h.revoke()
				_, _ = h.call("login", `{"username":"one","password":"password-fixture-1"}`)
				last = int(writes.Load()) <= n
				if got := h.auth(); got != d.want(h.personal) && !h.keeps(h.personal) {
					t.Fatal(d.name, n, "the original is nowhere")
				}
				if !last {
					h.core.ShutdownLocal(context.Background())
					h.start()
					h.must("login", `{"username":"one","password":"password-fixture-1"}`)
				}
				if got, want := h.auth(), d.want(h.personal); got != want || h.pending() {
					t.Fatalf("%s after %d writes: has %q, want %q", d.name, n, got, want)
				}
				if n > 40 {
					t.Fatal("never ends")
				}
			}
		})
	}
}

// The administrator ends the sign-in to an own account, not the computer.
func TestOwnLoginEndedByTheAdministrator(t *testing.T) {
	for _, d := range disturbances() {
		if d.name != "nothing" && d.name != "written again" && d.name != "signed out by itself" {
			continue
		}
		for _, way := range []string{"stop_hosting", "keep_local", "logout"} {
			t.Run(d.name+"/"+way, func(t *testing.T) {
				g := newSigninGateway(t)
				id := g.sell("one", 5)
				g.run(t)
				g.login()
				g.signIn(id, "one")
				g.host(id)
				g.until("not installed", func() bool { return g.installed("one") })
				d.do(t, filepath.Dir(g.path), g.dir)
				own, err := g.db.OwnLogins(id)
				g.must(err)
				g.must(g.db.EndDeviceLogin(id, own[0].ID, "platform"))
				switch way {
				case "keep_local":
					g.call(t, "resolve_conflict", `{"action":"keep_local"}`)
				case "logout":
					g.call(t, way, "")
				default:
					g.call(t, way, `{}`)
				}
				g.until("not free again", func() bool {
					raw, _ := os.ReadFile(g.path)
					return string(raw) == g.personal && len(g.core.Snapshot().Lifecycle.Conflicts) == 0
				})
				if way == "logout" {
					g.login()
				}
			})
		}
	}
}

// Codex writes the file while hosting ends. The login of the person is not
// taken for a broken one because only half of it is there yet.
func TestReleaseWaitsForALoginBeingSaved(t *testing.T) {
	h := hosting(t, store.GrantShare)
	h.status.Store(503)
	path := filepath.Join(h.home, "auth.json")
	overwrite(t, path, signedInSince[:12])
	done := make(chan error, 1)
	time.AfterFunc(400*time.Millisecond, func() { done <- os.WriteFile(path, []byte(signedInSince), 0600) })
	h.revoke()
	h.must("login", `{"username":"one","password":"password-fixture-1"}`)
	if err := <-done; err != nil || h.auth() != signedInSince || !h.keeps(h.personal) {
		t.Fatal(err, h.auth())
	}
}
