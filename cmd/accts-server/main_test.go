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
	fail := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServerStartupFailures$")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), want) {
			t.Fatalf("expected exit 1 with %q, got %v %s", want, err, out)
		}
	}
	if runtime.GOOS == "windows" {
		fail("0700")
		return
	}
	fail("listen tcp")
	keyPath := filepath.Join(dir, "master.key")
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	fail("master key missing")
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing database key silently replaced")
	}
}
