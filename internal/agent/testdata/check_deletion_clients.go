// Run from the repository root with go run ./internal/agent/testdata/check_deletion_clients.go.
// Use the tagged agent sources, current protocol/server and current synthetic
// cleanup test. No checkout, enrollment on a real service or live login.
package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func check(tag string) error {
	dir, err := os.MkdirTemp("", "accts-cleanup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	const agent = "internal/agent"
	files, err := filepath.Glob(agent + "/*.go")
	if err != nil {
		return err
	}
	replace := make(map[string]string)
	for _, file := range files {
		switch filepath.Base(file) {
		case "account_deletion_test.go", "fullstack_v11_test.go": // test and its two shared fixture helpers
		default:
			replace[file] = ""
		}
	}
	archive, err := exec.Command("git", "archive", tag, "--", agent).Output()
	if err != nil {
		return fmt.Errorf("read local Git tag %s: %w", tag, err)
	}
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		entry, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(entry.Name)
		if !entry.FileInfo().Mode().IsRegular() || filepath.Dir(name) != filepath.FromSlash(agent) || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := io.ReadAll(reader)
		if err != nil {
			return err
		}
		path := filepath.Join(dir, filepath.Base(name))
		if err := os.WriteFile(path, raw, 0600); err != nil {
			return err
		}
		replace[name] = path
	}
	doc, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return err
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err = os.WriteFile(overlay, doc, 0600); err != nil {
		return err
	}
	cmd := exec.Command("go", "test", "-count=1", "-vet=off", "-overlay", overlay, "-v", "./internal/agent", "-run", "^TestTerminalLeaseDesktopCleanup$")
	output, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("--- PASS: TestTerminalLeaseDesktopCleanup (")) {
		return fmt.Errorf("compatibility check failed for %s\n%s", tag, output)
	}
	fmt.Printf("%s passed %d cleanup scenarios\n", tag, bytes.Count(output, []byte("--- PASS: TestTerminalLeaseDesktopCleanup/")))
	return nil
}

func main() {
	failed := false
	for _, tag := range []string{"v0.2.0", "v0.2.1", "v0.3.0", "v0.3.1", "v0.4.0", "v0.5.0", "v0.5.1"} {
		if err := check(tag); err != nil {
			fmt.Fprintln(os.Stderr, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
