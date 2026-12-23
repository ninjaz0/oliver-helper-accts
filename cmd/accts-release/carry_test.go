package main

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
	_ "modernc.org/sqlite"
)

// A deployment must not lose a release that clients still have to run.
func TestCarrySignedReleases(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is needed")
	}
	dir := t.TempDir()
	db, live, next := filepath.Join(dir, "accts.db"), filepath.Join(dir, "live"), filepath.Join(dir, "next")
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec1 := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run := func(ok bool, want string, args ...string) {
		t.Helper()
		out, err := exec.Command(python, append([]string{"-I", "carry_signed.py", db, live, next}, args...)...).CombinedOutput()
		if (err == nil) != ok || !strings.Contains(string(out), want) {
			t.Fatalf("%v: %s", err, out)
		}
	}
	for _, d := range []string{live, next} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 0.6.0 has never heard of signed releases, and a new 0.7.0 has pushed none.
	exec1(`CREATE TABLE other(x)`)
	run(true, "none has been pushed")
	exec1(`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`)
	run(true, "none has been pushed")
	run(true, "none has been pushed", "--check")

	publish := func(build int) string {
		blob := []byte(fmt.Sprint("program ", build))
		sum := sha256Hex(blob)
		r := update.Release{Product: update.Product, Version: "0.7." + fmt.Sprint(build%100), Build: build, PublishedAt: "2026-12-24T00:00:00Z", Windows: map[string]*update.BundleRelease{"amd64": {
			Files: []update.FileArtifact{{Path: update.WindowsProgram, SHA256: strings.Repeat("a", 64), Size: 9, Mode: 0o755, GzURL: "/downloads/files/" + sum + ".gz", GzSHA256: sum, GzSize: int64(len(blob))}}}}}
		payload, _ := json.Marshal(r)
		signed, err := update.SignRelease(payload, ed25519.NewKeyFromSeed(make([]byte, 32)))
		if err != nil {
			t.Fatal(err)
		}
		for p, data := range map[string][]byte{"files/" + sum + ".gz": blob, fmt.Sprintf("signed/%d.json", build): signed} {
			p = filepath.Join(live, p)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			writeFixture(t, p, data)
		}
		return filepath.Join("files", sum+".gz")
	}
	blob := publish(710)
	publish(720)
	publish(730) // never pushed
	exec1(`INSERT INTO meta VALUES('client_updates','{"all":710,"test":720,"testers":["a"]}')`)
	run(false, "MISSING signed/710.json", "--check")
	run(true, "710, 720")
	run(true, "710, 720", "--check")
	if _, err := os.Stat(filepath.Join(next, "signed", "730.json")); err == nil {
		t.Fatal("copied what nobody needs")
	}
	writeFixture(t, filepath.Join(next, blob), []byte("damaged 710"))
	run(false, "DAMAGED")
	if err := os.Remove(filepath.Join(next, blob)); err != nil {
		t.Fatal(err)
	}
	run(false, "DAMAGED", "--check")
	run(true, "710, 720")
	writeFixture(t, filepath.Join(next, "signed", "710.json"), []byte("{}"))
	run(false, "must never change")
}
