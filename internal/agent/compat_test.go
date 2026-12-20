package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckCompatReadOnly(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	home := filepath.Join(root, "home")
	check := func(ok bool) {
		t.Helper()
		h, err := CheckCompat(dir, []string{home}, 2, SnapshotSchemaVersion)
		if (err == nil) != ok || h.Compatible != ok || h.Build == "" {
			t.Fatalf("hello=%+v err=%v", h, err)
		}
	}
	check(true)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created state")
	}
	if _, err := CheckCompat(dir, []string{home}, 1, SnapshotSchemaVersion); err == nil {
		t.Fatal("incompatible protocol")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, managedMarkerFile)
	if err := os.WriteFile(marker, []byte(`{"managed_by":"oliver-accts","phase":"managed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("created lifecycle files")
	}
	for _, path := range []string{marker, filepath.Join(dir, "lifecycle.json"), filepath.Join(dir, "ui-config.json"), filepath.Join(dir, "offline-park.json"), filepath.Join(dir, "pending-upload.json")} {
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		check(false)
		if raw, _ := os.ReadFile(path); string(raw) != "{" {
			t.Fatal("changed file")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
func TestStoppedLaunchDoesNotServe(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	c, err := NewCore(dir, "", []string{home})
	if err != nil {
		t.Fatal(err)
	}
	c.HostMode = "background"
	c.SystemLaunch = true
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := c.run(ctx, func() error { t.Fatal("bound socket despite stop"); return nil }); err != nil || ctx.Err() != nil {
		t.Fatal(err, ctx.Err())
	}
	release, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(filepath.Join(dir, "lifecycle.json")); err != nil {
		t.Fatal("cleanup skipped", err)
	}
}
func TestSocketFallback(t *testing.T) {
	dir := strings.Repeat("文", 30)
	p := DefaultSocketPath(dir)
	if filepath.Dir(p) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(p), "oliver-accts-") || p == DefaultSocketPath(dir+"x") {
		t.Fatal(p)
	}
}
