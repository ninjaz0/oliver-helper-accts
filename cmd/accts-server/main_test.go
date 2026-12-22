package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestAdminKeyPermissions(t *testing.T) {
	t.Setenv("ACCTS_ADMIN_KEY", "")
	dir := t.TempDir()
	key, err := loadOrCreateAdminKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The server currently requires POSIX permissions, even on Windows.
	if runtime.GOOS == "windows" {
		if _, err := loadOrCreateAdminKey(dir); err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("expected POSIX permission rejection: %v", err)
		}
		return
	}
	if same, err := loadOrCreateAdminKey(dir); err != nil || same != key {
		t.Fatal("admin key was not preserved")
	}
	if err := os.Chmod(filepath.Join(dir, "admin.key"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateAdminKey(dir); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("insecure key accepted: %v", err)
	}
}

func TestValidateAgentPublicURL(t *testing.T) {
	for _, raw := range []string{"", "https://example.test:8788", "https://[::1]:8788", "https://agent.test/gateway"} {
		if err := validateAgentPublicURL(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{"http://x.test", "x.test", "https://", "https://host:70000", "https://user:secret@host", "https://host?query=1", "https://bad host"} {
		if err := validateAgentPublicURL(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestServerStartupFailures(t *testing.T) {
	// Exercise the actual exit code and teardown in a separate process.
	if os.Getenv("ACCTS_TEST_SERVER_CHILD") == "1" {
		flag.CommandLine = flag.NewFlagSet("accts-server", flag.ExitOnError)
		os.Args = []string{"accts-server", "-data", os.Getenv("ACCTS_TEST_DIR"), "-listen", os.Getenv("ACCTS_TEST_ADDR"), "-agent-listen", "127.0.0.1:0"}
		if arg := os.Getenv("ACCTS_TEST_ARG"); arg != "" {
			os.Args = append(os.Args, arg)
		}
		main()
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACCTS_MASTER_KEY", "")
	t.Setenv("ACCTS_ADMIN_KEY", "")
	t.Setenv("ACCTS_TEST_DIR", dir)
	t.Setenv("ACCTS_TEST_ADDR", listener.Addr().String())
	t.Setenv("ACCTS_TEST_SERVER_CHILD", "1")
	fail := func(want string, also ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerStartupFailures$")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), want) {
			t.Fatalf("expected exit 1 with %q, got %v %s", want, err, out)
		}
		for _, w := range also {
			if !strings.Contains(string(out), w) {
				t.Fatalf("expected output to contain %q, got %s", w, out)
			}
		}
	}
	for _, name := range []string{"-refresh-lead", "-lease-offline-timeout"} {
		for _, d := range []string{"0", "-1s", "1500ms"} {
			t.Setenv("ACCTS_TEST_ARG", name+"="+d)
			fail(name, "正整数秒")
		}
	}
	t.Setenv("ACCTS_TEST_ARG", "-version")
	if out, err := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServerStartupFailures$").CombinedOutput(); err != nil || !strings.Contains(string(out), "revision=") {
		t.Fatalf("version: %s %v", out, err)
	}
	for _, arg := range []string{"-listen=bad", "-agent-listen=127.0.0.1:70000", "-agent-listen=127.0.0.1:"} {
		t.Setenv("ACCTS_TEST_ARG", arg)
		fail(strings.Split(arg, "=")[0])
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("unexpected startup writes: %v %v", files, err)
	}
	t.Setenv("ACCTS_TEST_ARG", "false")
	fail("位置参数")
	t.Setenv("ACCTS_TEST_ARG", "")
	if runtime.GOOS == "windows" {
		fail("0700")
		return
	}
	fail("listen tcp")
	// The usage ledger lives in its own database next to accts.db.
	if _, err := os.Stat(filepath.Join(dir, "usage.db")); err != nil {
		t.Fatalf("usage.db was not created: %v", err)
	}
	// A corrupt usage.db degrades usage statistics but never blocks startup:
	// the server still gets as far as binding its listener.
	usagePath := filepath.Join(dir, "usage.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(usagePath + suffix)
	}
	if err := os.WriteFile(usagePath, []byte(strings.Repeat("not a sqlite database ", 512)), 0600); err != nil {
		t.Fatal(err)
	}
	fail("listen tcp", "用量库初始化失败")
	keyPath := filepath.Join(dir, "master.key")
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	fail("master key missing")
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing database key silently replaced")
	}
}

func TestResolveUsageEnabled(t *testing.T) {
	for _, c := range []struct {
		set, val bool
		env      string
		want     bool
		err      bool
	}{
		{false, true, "", true, false},
		{false, true, "0", false, false},
		{false, true, "false", false, false},
		{false, true, " OFF ", false, false},
		{false, true, "1", true, false},
		{false, true, "maybe", false, true},
		{true, true, "0", true, false},   // an explicit flag wins over the env
		{true, false, "1", false, false}, // in both directions
	} {
		got, err := resolveUsageEnabled(c.set, c.val, c.env)
		if (err != nil) != c.err || (err == nil && got != c.want) {
			t.Errorf("%+v: got %v, %v", c, got, err)
		}
	}
}

func TestQuotaSampleFrom(t *testing.T) {
	reset := time.Unix(1_900_000_000, 0).UTC()
	s := quotaSampleFrom("acc", 123, store.QuotaSnapshot{
		HasPrimaryWindow: true, PrimaryUsedPercent: 0, PrimaryWindowSeconds: 18000, PrimaryResetAt: reset.Format(time.RFC3339),
		// A missing secondary window carries zero values that must not become 0%.
		SecondaryUsedPercent: 0, SecondaryWindowSeconds: 0,
	})
	if s.AccountID != "acc" || s.SampledAt != 123 {
		t.Fatalf("identity: %+v", s)
	}
	if s.PrimaryPercent == nil || *s.PrimaryPercent != 0 || s.PrimaryWindowSeconds == nil || *s.PrimaryWindowSeconds != 18000 ||
		s.PrimaryResetAt == nil || *s.PrimaryResetAt != reset.Unix() {
		t.Fatalf("primary: %+v", s)
	}
	if s.SecondaryPercent != nil || s.SecondaryWindowSeconds != nil || s.SecondaryResetAt != nil {
		t.Fatalf("absent secondary window must stay nil: %+v", s)
	}
	s = quotaSampleFrom("acc", 1, store.QuotaSnapshot{HasSecondaryWindow: true, SecondaryUsedPercent: 42.5, SecondaryResetAt: "not-a-time"})
	if s.PrimaryPercent != nil || s.SecondaryPercent == nil || *s.SecondaryPercent != 42.5 || s.SecondaryResetAt != nil || s.SecondaryWindowSeconds != nil {
		t.Fatalf("secondary only: %+v", s)
	}
}

func TestOpenUsageStoreDegrades(t *testing.T) {
	keyCheck := func(inst string, ver int) ([]byte, error) { return []byte("check-" + inst), nil }
	dir := t.TempDir()
	// Healthy database opens.
	us, _ := openUsageStore(dir, "inst-1", keyCheck, "Asia/Shanghai", true)
	if us == nil {
		t.Fatal("healthy usage.db did not open")
	}
	us.Close()

	// Invalid timezone: degraded, no panic, no error.
	if us, failed := openUsageStore(dir, "inst-1", keyCheck, "Not/AZone", true); us != nil || !failed {
		us.Close()
		t.Fatal("invalid timezone must degrade")
	}

	// Corrupt file: degraded.
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "usage.db"), []byte(strings.Repeat("garbage!", 1024)), 0600); err != nil {
		t.Fatal(err)
	}
	if us, failed := openUsageStore(bad, "inst-1", keyCheck, "Asia/Shanghai", true); us != nil || !failed {
		us.Close()
		t.Fatal("corrupt usage.db must degrade")
	}
	if us, failed := openUsageStore(bad, "inst-1", keyCheck, "Asia/Shanghai", false); us != nil || !failed {
		us.Close()
		t.Fatal("corrupt usage.db must degrade when disabled too")
	}

	// Unwritable location (data dir is a regular file): degraded.
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if us, failed := openUsageStore(file, "inst-1", keyCheck, "Asia/Shanghai", true); us != nil || !failed {
		us.Close()
		t.Fatal("unwritable usage.db path must degrade")
	}

	// Disabled and never created: skipped without creating the file.
	empty := t.TempDir()
	if us, failed := openUsageStore(empty, "inst-1", keyCheck, "Asia/Shanghai", false); us != nil || failed {
		us.Close()
		t.Fatal("disabled usage must not create usage.db")
	}
	if _, err := os.Stat(filepath.Join(empty, "usage.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("usage.db created while disabled: %v", err)
	}
	// Disabled but existing history: still opened for viewing.
	if us, failed := openUsageStore(dir, "inst-1", keyCheck, "Asia/Shanghai", false); us == nil || failed {
		t.Fatal("existing usage.db must open while disabled")
	} else {
		us.Close()
	}
}
