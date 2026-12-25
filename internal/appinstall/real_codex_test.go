//go:build darwin || windows

package appinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Does everything for real: OpenAI's address, the signatures, the folders and the
// PATH of this user. Only for a computer that is thrown away afterwards, see
// .github/workflows/install.yml.
func TestCodexForReal(t *testing.T) {
	if os.Getenv("ACCTS_DISPOSABLE_COMPUTER") != "yes" {
		t.Skip("this is somebody's computer")
	}
	newUser(t)
	if f := FindCodex(); f.State != Missing {
		t.Fatalf("not a new computer: %+v", f)
	}
	dir := t.TempDir()
	client := func() (*Job, *codexPlacer) {
		j, c := newCodex(dir)
		j.Open = func(a string) error { t.Error("opens", a); return nil }
		j.Log = func(s string) { t.Log(s) }
		last := ""
		j.Changed = func(s State) {
			if s.Phase != last || s.Percent%20 == 0 {
				t.Logf("%s  %+v", time.Now().Format("15:04:05"), s)
			}
			last = s.Phase
		}
		j.Prepare()
		return j, c
	}
	start := func(j *Job) {
		t.Helper()
		if err := j.Start(); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(j *Job, phase string) {
		t.Helper()
		for end := time.Now().Add(15 * time.Minute); j.busy() && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		}
		if s := j.State(); s.Phase != phase {
			t.Fatalf("%+v, not %q", s, phase)
		}
	}

	// Close it on the way, like somebody who shuts the computer down.
	j, c := client()
	pathBefore := pathOfUser(t)
	folders := func() (there []string) {
		for _, p := range []string{c.root(), filepath.Join(c.bin, "codex"+c.files.exe), c.journal()} {
			if exists(p) {
				there = append(there, p)
			}
		}
		return there
	}
	untouched := func(when string) {
		t.Helper()
		if left := folders(); len(left) > 0 {
			t.Fatal(when, "left behind:", left)
		}
		if now := pathOfUser(t); now != pathBefore {
			t.Fatalf("%s: PATH is %q, not %q", when, now, pathBefore)
		}
		if f := FindCodex(); f.State != Missing {
			t.Fatalf("%s: %+v", when, f)
		}
	}
	start(j)
	for end := time.Now().Add(5 * time.Minute); j.State().Percent < 10 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	j.Close()
	if _, at := j.image.have(); at == 0 {
		t.Fatal("nothing left to go on with")
	}
	untouched("closed")

	// It fails after the last change, so everything has to be taken back.
	j, c = client()
	if s := j.State(); s.Phase != Failed || s.Retry != "继续下载" {
		t.Fatalf("%+v", s)
	}
	c.step = func(step string) error {
		if step != "done" {
			return nil
		}
		if there := folders(); len(there) != 3 {
			t.Error("nothing to take back but", there)
		}
		if pathOfUser(t) == pathBefore {
			t.Error("PATH has not changed")
		}
		return errors.New("a failure on purpose")
	}
	start(j)
	finish(j, Failed)
	untouched("failed")
	j.Close()

	// Another archive than the one that OpenAI names.
	j, c = client()
	resolve := j.image.resolve
	j.image.resolve = func(ctx context.Context) error {
		err := resolve(ctx)
		c.sum = strings.Repeat("0", 64)
		return err
	}
	start(j)
	finish(j, Failed)
	t.Logf("wrong sum: %+v", j.State())
	untouched("wrong sum")
	j.Close()

	j, c = client()
	start(j)
	finish(j, Done)
	f := FindCodex()
	if f.State != Installed || !strings.EqualFold(f.Path, filepath.Join(c.bin, "codex"+c.files.exe)) {
		t.Fatalf("%+v", f)
	}
	finds := func() {
		t.Helper()
		found := true
		for name, how := range terminals {
			where, err := inTerminal(t.Context(), how, whereCodex)
			version, err2 := inTerminal(t.Context(), how, "codex --version")
			t.Logf("%s finds %q, %q", name, where, version)
			if err != nil || err2 != nil || !strings.EqualFold(where, f.Path) || version != "codex-cli "+f.Version {
				t.Errorf("%s does not find it: %v, %v", name, err, err2)
				found = false
			}
		}
		if !found {
			t.Fatalf("what a new terminal reads:\n%s", pathOfUser(t))
		}
	}
	f.Version = c.version
	finds()
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Error("left in the cache:", left)
	}

	// Now that there is one, nothing is downloaded or changed any more.
	pathBefore = pathOfUser(t)
	j, c = client()
	c.step = func(step string) error { t.Error("changes something:", step); return nil }
	j.Look()
	if j.State().Wanted {
		t.Error("still wants one")
	}
	start(j)
	finish(j, "")
	if now := pathOfUser(t); now != pathBefore {
		t.Errorf("PATH is %q, not %q", now, pathBefore)
	}
	// OpenAI's own update has to get along with what is there.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	said, err := newTerminal(ctx, "codex update")
	t.Logf("codex update: %v\n%s", err, said)
	if err != nil {
		t.Error("it cannot be updated")
	}
	if strings.Contains(said, "incomplete existing release") || strings.Contains(said, "selection-history") {
		t.Error("its installer misses something")
	}
	if version, err := newTerminal(t.Context(), "codex --version"); err != nil || !strings.HasPrefix(version, "codex-cli ") {
		t.Errorf("after the update: %q %v\nwhat a new terminal reads:\n%s", version, err, pathOfUser(t))
	}
	// Somebody deletes only the command, what OpenAI's installer has made stays.
	if err := os.Remove(codexLinks(c.bin, filepath.Join(c.root(), "current"))[0].Path); err != nil {
		t.Fatal(err)
	}
	if f := FindCodex(); f.State != Missing {
		t.Fatalf("%+v", f)
	}
	j, _ = client()
	start(j)
	finish(j, Done)
	finds()
	if left, _ := filepath.Glob(filepath.Join(c.root(), "*.accts-*")); len(left) > 0 || occupied(filepath.Join(c.root(), "current", markFile)) || occupied(c.journal()) {
		t.Error("not tidy:", left)
	}
}
