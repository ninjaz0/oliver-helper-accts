package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// official does what OpenAI's installer does, on a computer where it has another
// way to lock.
func (b *bench) official(version string) {
	b.t.Helper()
	fail := func(err error) {
		b.t.Helper()
		if err != nil {
			b.t.Fatal(err)
		}
	}
	put := func(p, text string) {
		b.t.Helper()
		fail(errors.Join(os.MkdirAll(filepath.Dir(p), 0755), os.WriteFile(p+".tmp", []byte(text), 0755), os.Rename(p+".tmp", p)))
	}
	relink := func(target, p string) {
		b.t.Helper()
		if occupied(p) {
			fail(os.Remove(p))
		}
		fail(errors.Join(os.MkdirAll(filepath.Dir(p), 0755), b.link(target, p)))
	}
	current, release := filepath.Join(b.root(), "current"), filepath.Join(b.root(), "releases", version+"-here")
	// A complete one stays as it is.
	if raw, _ := os.ReadFile(filepath.Join(release, "codex-package.json")); string(raw) != strings.Replace(aboutCodex, "1.2.3", version, 1) {
		fail(os.RemoveAll(release))
		put(filepath.Join(release, "bin", "codex"), "program")
		put(filepath.Join(release, "bin", "codex-code-mode-host"), "helper")
		put(filepath.Join(release, "codex-package.json"), strings.Replace(aboutCodex, "1.2.3", version, 1))
	}
	if !leadsTo(current, release) {
		relink(release, current)
		if keepsHistory {
			text, err := selection(version+"-here", "", current)
			fail(err)
			put(filepath.Join(b.root(), "selection-history"), text)
		}
	}
	put(filepath.Join(b.root(), "auto-update-version"), version+"-here")
	for _, l := range codexLinks(b.bin, current) {
		if !keepsHistory && leadsTo(l.Path, l.Target) {
			continue // On Windows a link that is right stays.
		}
		relink(l.Target, l.Path)
	}
}

// installed is what a finished installation consists of.
func (b *bench) installed(version string) (list []string) {
	b.t.Helper()
	command := filepath.Join(b.bin, "codex")
	if raw, err := os.ReadFile(command); err != nil || string(raw) != "program" {
		b.t.Fatalf("the command is gone: %q %v", raw, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(b.root(), "auto-update-version")); string(raw) != version+"-here" {
		b.t.Fatalf("the marker is %q", raw)
	}
	for _, line := range b.tree() {
		if !strings.Contains(line, ".accts") && !strings.HasPrefix(line, "cache") && !strings.Contains(line, "install.lock") {
			list = append(list, line)
		}
	}
	return list
}

func (b *bench) sameInstalled(before []string, version, when string) {
	b.t.Helper()
	if after := b.installed(version); !slices.Equal(before, after) {
		b.t.Fatalf("%s:\n%s\nbefore\n%s", when, strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	if occupied(b.journal()) {
		b.t.Fatal(when, "the journal is still there")
	}
}

// Somebody runs OpenAI's installer while this one is busy with the archive.
func TestLeavesTheOfficialOneInTheMeantime(t *testing.T) {
	for _, version := range []string{"1.2.3", "9.9.9"} {
		t.Run(version, func(t *testing.T) {
			b := newBench(t, goodPackage(t))
			var before []string
			b.answer = func(context.Context, string) (string, error) {
				b.official(version)
				before = b.installed(version)
				return "1.2.3", nil
			}
			if _, err := b.install(t.Context(), b.archive); !errors.Is(err, errTaken) {
				t.Fatal(err)
			}
			b.sameInstalled(before, version, "in the meantime")
		})
	}
}

// Our installation is killed, somebody uses OpenAI's installer instead, and later
// the client starts again.
func TestLeavesTheOfficialOneAfterwards(t *testing.T) {
	steps := []string{"release", "link 1", "link 2", "marker", "path", "done"}
	if keepsHistory {
		steps = append(steps, "link 3", "history")
	}
	for _, version := range []string{"1.2.3", "9.9.9"} {
		for _, leftovers := range []bool{false, true} {
			for _, at := range steps {
				t.Run(fmt.Sprint(version, " ", leftovers, " ", at), func(t *testing.T) {
					b := newBench(t, goodPackage(t))
					if leftovers {
						b.leftovers()
					}
					b.killAt(at)
					b.official(version)
					before := b.installed(version)
					b.placer().sweep()
					b.sameInstalled(before, version, at)
					if all := strings.Join(b.tree(), "\n"); strings.Contains(all, ".accts") {
						t.Fatal("not tidy:\n" + all)
					}
				})
			}
		}
	}
}

// The first try does not get to the end. By the second one, much of what has shown
// that somebody else was here is gone.
func TestLeavesTheOfficialOneInTwoGoes(t *testing.T) {
	b := newBench(t, goodPackage(t))
	b.leftovers()
	b.killAt("marker")
	b.official("1.2.3")
	before := b.installed("1.2.3")
	raw, err := os.ReadFile(b.journal())
	if err != nil {
		t.Fatal(err)
	}
	var j journal
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	free := hinder(t, j.saved(j.Release))
	if err := b.placer().tidy(t.Context(), 0); !errors.Is(err, errUnfinished) {
		t.Fatal(err)
	}
	free()
	if err := b.placer().tidy(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	b.sameInstalled(before, "1.2.3", "two goes")
	if all := strings.Join(b.tree(), "\n"); strings.Contains(all, ".accts") {
		t.Fatal("not tidy:\n" + all)
	}
}

func (b *bench) killAt(at string) {
	b.t.Helper()
	seen := map[string]int{}
	b.step = func(step string) error {
		if seen[step]++; step == at || fmt.Sprint(step, " ", seen[step]) == at {
			panic(errHere)
		}
		return nil
	}
	defer func() {
		if recover() == nil {
			b.t.Fatal("there is no step", at)
		}
	}()
	_, err := b.install(b.t.Context(), b.archive)
	b.t.Fatal(err)
}

// While OpenAI's installer is at work, this one waits for it.
func TestWaitsForTheLock(t *testing.T) {
	b := newBench(t, goodPackage(t))
	if err := os.MkdirAll(b.root(), 0755); err != nil {
		t.Fatal(err)
	}
	f, _, err := tryLock(filepath.Join(b.root(), "install.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { f.Close() }() // whichever it is by then
	ended := make(chan error, 1)
	go func() {
		_, err := b.install(t.Context(), b.archive)
		ended <- err
	}()
	select {
	case err := <-ended:
		t.Fatal("did not wait:", err)
	case <-time.After(600 * time.Millisecond):
	}
	b.official("9.9.9")
	before := b.installed("9.9.9")
	f.Close()
	if err := <-ended; !errors.Is(err, errTaken) {
		t.Fatal(err)
	}
	b.sameInstalled(before, "9.9.9", "waited")
	// And it can be cancelled.
	if f, _, err = tryLock(filepath.Join(b.root(), "install.lock")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := b.install(ctx, b.archive); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	b.sameInstalled(before, "9.9.9", "cancelled")
}

// Everything that runs has to be OpenAI's, wherever it is in the archive.
func TestChecksEveryProgram(t *testing.T) {
	const machO, library = "\xcf\xfa\xed\xfe program", "MZ library"
	data := pack(t, entry{"bin/codex", "program", 0}, entry{"bin/codex-code-mode-host", "helper", 0}, entry{"codex-package.json", aboutCodex, 0},
		entry{"codex-path/rg", "rg", 0}, entry{"codex-resources/sandbox", machO, 0}, entry{"codex-resources/setup", library, 0},
		entry{"codex-resources/run", "#!/bin/sh", 0}, entry{"codex-resources/voice/lib/z.dylib", "z", 0}, entry{"codex-resources/voice/z.DLL", "z", 0},
		entry{"codex-resources/voice/runtime.json", "{}", 0}, entry{"codex-resources/voice/empty", "", 0})
	want := []string{"bin/codex", "bin/codex-code-mode-host", "codex-path/rg", "codex-resources/run", "codex-resources/sandbox", "codex-resources/setup",
		"codex-resources/voice/lib/z.dylib", "codex-resources/voice/z.DLL"}
	b := newBench(t, data)
	var got []string
	b.verify = func(_ context.Context, program, name string) error {
		if !exists(program) {
			t.Error("not there:", program)
		}
		got = append(got, name)
		return nil
	}
	if _, err := b.install(t.Context(), b.archive); err != nil {
		t.Fatal(err)
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("%q, not %q", got, want)
	}
	for _, bad := range want {
		b := newBench(t, data)
		before := b.tree()
		b.verify = func(_ context.Context, _, name string) error {
			if name == bad {
				return errBroken
			}
			return nil
		}
		if _, err := b.install(t.Context(), b.archive); !errors.Is(err, errBroken) {
			t.Fatal(bad, err)
		}
		b.same(before, bad)
	}
}

// The old journal is whole until the new one is.
func TestJournalIsReplacedAsAWhole(t *testing.T) {
	b := newBench(t, goodPackage(t))
	if err := b.write(&journal{Mark: "one"}); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(b.journal())
	if err != nil {
		t.Fatal(err)
	}
	was, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	old.Close() // or Windows would not replace it
	if err := b.write(&journal{Mark: "two"}); err != nil {
		t.Fatal(err)
	}
	if is, err := os.Stat(b.journal()); err != nil || os.SameFile(was, is) {
		t.Fatal("written over", err)
	}
	if raw, _ := os.ReadFile(b.journal()); !strings.Contains(string(raw), `"two"`) {
		t.Fatalf("%s", raw)
	}
}

// What the last one could not take back is not forgotten.
func TestUnfinishedStopsTheNext(t *testing.T) {
	b := newBench(t, goodPackage(t))
	b.killAt("done")
	raw, err := os.ReadFile(b.journal())
	if err != nil {
		t.Fatal(err)
	}
	var j journal
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	free := hinder(t, j.Release)
	next := b.placer()
	next.version = "1.2.4"
	for _, try := range []func() error{
		func() error { return next.ready(t.Context()) },
		func() error { _, err := next.install(t.Context(), b.archive); return err },
	} {
		err := try()
		if !errors.Is(err, errUnfinished) {
			t.Fatal(err)
		}
		var s State
		if (&Job{name: codexName}).explain(&s, err); !strings.Contains(s.Text, "重启电脑") {
			t.Fatalf("%+v", s)
		}
		if now, _ := os.ReadFile(b.journal()); string(now) != string(raw) {
			t.Fatalf("the journal has changed: %s", now)
		}
	}
	free()
	if err := next.tidy(t.Context(), 0); err != nil || occupied(j.Release) || occupied(b.root()) {
		t.Fatal(err)
	}
}
