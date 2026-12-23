package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func answers(list ...string) func(string) (string, error) {
	return func(string) (string, error) {
		if len(list) == 0 {
			return "", errors.New("asked too often")
		}
		a := list[0]
		list = list[1:]
		return a, nil
	}
}

func TestKeysAndSigning(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys.txt")
	if err := os.WriteFile(keys, []byte("# comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	private := func(name string) string { return filepath.Join(dir, "private", name+".json") }
	var out bytes.Buffer
	gen := func(name string, passwords ...string) error {
		return tool{out: &out, password: answers(passwords...)}.run([]string{"keygen", "-name", name, "-private", private(name), "-keys", keys})
	}
	const pw = "correct horse battery"
	for _, bad := range [][]string{{"short", "short"}, {pw, pw + "x"}} {
		if gen("main", bad...) == nil {
			t.Fatal("accepted", bad)
		}
	}
	if err := (tool{out: &out, password: answers(pw, pw)}).run([]string{"keygen", "-name", "other", "-private", private("other"), "-keys", keys}); err == nil {
		t.Fatal("accepted another name")
	}
	if err := os.MkdirAll(filepath.Join(dir, "repo", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (tool{out: &out, password: answers(pw, pw)}).run([]string{"keygen", "-name", "main", "-private", filepath.Join(dir, "repo", "a", "main.json"), "-keys", keys}); err == nil {
		t.Fatal("put a private key into a repository")
	}
	// Made in the other order, the file still names the main key first.
	for _, name := range []string{"backup", "main"} {
		if err := gen(name, pw+name, pw+name); err != nil {
			t.Fatal(err)
		}
		if gen(name, pw, pw) == nil {
			t.Fatal("made the same key twice")
		}
	}
	info, err := os.Stat(private("main"))
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	text, _ := os.ReadFile(keys)
	known, err := update.ParseReleaseKeys(string(text))
	if err != nil || len(known) != 2 || known[0].Name != "main" || known[1].Name != "backup" || !strings.HasPrefix(string(text), "# comment\n") {
		t.Fatalf("%s %v", text, err)
	}

	// keygen was stopped between the two files: the same key is published later.
	partly := strings.Replace(string(text), known[0].String()+"\n", "", 1)
	if err := os.WriteFile(keys, []byte(partly), 0o644); err != nil {
		t.Fatal(err)
	}
	adopt := func(password string) error {
		return tool{out: &out, password: answers(password)}.run([]string{"adopt", "-private", private("main"), "-keys", keys})
	}
	if adopt("wrong password") == nil {
		t.Fatal("adopted a key without its password")
	}
	if err := adopt(pw + "main"); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(keys); string(again) != string(text) {
		t.Fatalf("%s", again)
	}
	if adopt(pw+"main") == nil {
		t.Fatal("published twice")
	}

	release := filepath.Join(dir, "release")
	writeRelease(t, release, program("new", known...))
	sign := func(typed string, passwords ...string) error {
		return tool{out: &out, password: answers(passwords...), confirm: answers(typed), keys: known}.run([]string{"sign", "-private", private("main"), "-dir", release})
	}
	if sign("0.7.1", "wrong password") == nil || sign("0.7.2", pw+"main") == nil {
		t.Fatal("signed without the password or the version")
	}
	stranger := tool{out: &out, password: answers(pw + "main"), confirm: answers("0.7.1"), keys: known[1:]}
	if stranger.run([]string{"sign", "-private", private("main"), "-dir", release}) == nil {
		t.Fatal("signed with a key that clients do not know")
	}
	unready := tool{out: &out, password: answers(pw + "main"), confirm: answers("0.7.1"), keysErr: update.ErrNoReleaseKeys}
	for _, cmd := range []string{"sign", "check", "verify", "keys"} {
		if err := unready.run([]string{cmd, "-private", private("main"), "-dir", release}); !errors.Is(err, update.ErrNoReleaseKeys) {
			t.Fatal(cmd, err)
		}
	}
	if err := sign("0.7.1", pw+"main"); err != nil {
		t.Fatal(err)
	}
	if sign("0.7.1", pw+"main") == nil {
		t.Fatal("replaced a signature")
	}
	verify := func() error {
		return tool{out: &out, keys: known}.run([]string{"verify", "-dir", release})
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(release, "signed", "710.json"))
	if r, err := update.OpenRelease(raw, known); err != nil || r.Build != 710 {
		t.Fatal(r, err)
	}
	file, _ := filepath.Glob(filepath.Join(release, "files", "*.gz"))
	if err := os.WriteFile(file[0], []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if verify() == nil {
		t.Fatal("did not notice a changed file")
	}
}

// program stands for what a client build contains: its keys and other bytes.
func program(text string, keys ...update.ReleaseKey) []byte {
	b := []byte("MZ" + text + "\n# keys\n")
	for _, k := range keys {
		b = append(b, k.String()+"\n"...)
	}
	return append(b, 0)
}

func packed(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, err := z.Write(data)
	if err := errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// writeRelease makes what accts-release leaves: a Windows program, packed, and
// its description. change edits the description before it is written.
func writeRelease(t *testing.T, dir string, data []byte, change ...func(*update.BundleRelease)) {
	t.Helper()
	blob := packed(t, data)
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &update.BundleRelease{Files: []update.FileArtifact{{Path: update.WindowsProgram, SHA256: digest(data), Size: int64(len(data)), Mode: 0o755,
		GzURL: "/downloads/files/" + digest(blob) + ".gz", GzSHA256: digest(blob), GzSize: int64(len(blob))}}}
	if err := os.WriteFile(filepath.Join(dir, "files", digest(blob)+".gz"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range change {
		f(b)
	}
	r := update.Release{Product: update.Product, Version: "0.7.1", Build: 710, PublishedAt: "2026-12-24T00:00:00Z", Windows: map[string]*update.BundleRelease{"amd64": b}}
	raw, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "release-710.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
