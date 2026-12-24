package agent_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// readLive reads a file that a running core may replace at any time, the way the
// core itself does. On Windows, os.ReadFile neither lets others replace the file
// meanwhile nor waits until they have done so.
func readLive(path string) (raw []byte, err error) {
	for until := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		raw, err = agent.ReadShared(path)
		if err == nil || os.IsNotExist(err) || time.Now().After(until) {
			return raw, err
		}
	}
}

// stateFiles calls do with everything that the program has written to a folder.
// A running core holds its lock files, and Windows lets nobody read those. They
// have to be empty, so nothing is left out.
func stateFiles(t *testing.T, dir string, do func(path string, raw []byte)) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil // a file on its way to another name
		}
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			info, err := d.Info()
			if err == nil && info.Size() != 0 {
				t.Errorf("%s is not empty", path)
			}
			return err
		}
		raw, err := readLive(path)
		if err == nil {
			do(path, raw)
		} else if os.IsNotExist(err) {
			err = nil
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// copyState makes a folder the same as another one, except for the lock files.
func copyState(t *testing.T, from, to string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(to, 0o700))
	old, err := os.ReadDir(to)
	must(err)
	for _, e := range old {
		must(os.RemoveAll(filepath.Join(to, e.Name())))
	}
	stateFiles(t, from, func(path string, raw []byte) {
		rel, err := filepath.Rel(from, path)
		must(err)
		must(os.MkdirAll(filepath.Dir(filepath.Join(to, rel)), 0o700))
		must(os.WriteFile(filepath.Join(to, rel), raw, 0o600))
	})
}
