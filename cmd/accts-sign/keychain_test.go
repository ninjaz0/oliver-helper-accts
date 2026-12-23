package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// memoryKeychain stands for the login keychain.
type memoryKeychain struct {
	mu     sync.Mutex
	items  map[string]string
	locked error
	forget bool // says that it stored something, but did not
}

func (k *memoryKeychain) store(item, password string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.locked != nil {
		return k.locked
	}
	if !k.forget {
		k.items[item] = password
	}
	return nil
}

func (k *memoryKeychain) load(item string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.locked != nil {
		return "", k.locked
	}
	if k.items[item] == "" {
		return "", keychainError(44)
	}
	return k.items[item], nil
}

func (k *memoryKeychain) remove(item string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.items, item)
	return nil
}

func TestKeychainSigning(t *testing.T) {
	dir := t.TempDir()
	list, private, release := filepath.Join(dir, "keys.txt"), filepath.Join(dir, "private", "main.json"), filepath.Join(dir, "release")
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	kc := &memoryKeychain{items: map[string]string{}}
	var out bytes.Buffer
	var known []update.ReleaseKey
	// Nothing below may ask a question, except where answers are given.
	run := func(args ...string) error {
		return tool{out: &out, password: answers(), confirm: answers(), keychain: kc, keys: known}.run(args)
	}
	const pw = "correct horse battery"
	if err := os.WriteFile(list, []byte("# comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main", "backup"} {
		file := filepath.Join(dir, "private", name+"-old.json")
		if err := (tool{out: &out, password: answers(pw, pw)}).run([]string{"keygen", "-name", name, "-private", file, "-keys", list}); err != nil {
			t.Fatal(err)
		}
	}
	before := read(list)
	old, _ := update.ParseReleaseKeys(before)

	keygen := []string{"keygen", "-name", "main", "-private", private, "-keys", list, "-keychain"}
	replace := append(keygen, "-replace")
	refused := func(why string, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("accepted:", why)
		}
		if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) || read(list) != before || len(kc.items) != 0 {
			t.Fatal("left something behind:", why)
		}
	}
	refused("a second main key without -replace", run(keygen...))
	refused("the spare key in the keychain", run("keygen", "-name", "backup", "-private", private, "-keys", list, "-keychain", "-replace"))
	refused("another system", tool{out: &out, password: answers(pw, pw)}.run(replace))
	kc.locked = keychainError(36)
	refused("a locked keychain", run(replace...))
	kc.locked, kc.forget = nil, true
	refused("a keychain that lost the password", run(replace...))
	kc.forget = false
	if err := run(replace...); err != nil {
		t.Fatal(err)
	}
	known, _ = update.ParseReleaseKeys(read(list))
	if len(known) != 2 || known[0].ID() == old[0].ID() || read(list) != strings.Replace(before, old[0].String(), known[0].String(), 1) {
		t.Fatalf("changed more than one line:\n%s", read(list))
	}
	var password string
	for _, password = range kc.items {
	}
	if len(kc.items) != 1 || len(password) < 64 {
		t.Fatal("the password is too short, or there are several")
	}
	if err := run("check", "-private", private, "-keychain"); err != nil {
		t.Fatal(err)
	}

	writeRelease(t, release, program("new", known...))
	signature, record := filepath.Join(release, "signed", "710.json"), filepath.Join(dir, "private", signedLog)
	sign := func(args ...string) error {
		return run(append([]string{"sign", "-private", private, "-dir", release}, args...)...)
	}
	kc.locked = keychainError(36)
	if err := sign("-keychain", "-version", "0.7.1", "-build", "710"); err == nil || !strings.Contains(err.Error(), "锁定") {
		t.Fatal(err)
	}
	kc.locked = nil
	for _, args := range [][]string{
		{"-keychain"}, {"-keychain", "-version", "0.7.1"}, {"-keychain", "-build", "710"},
		{"-keychain", "-version", "0.7.2", "-build", "710"}, {"-keychain", "-version", "0.7.1", "-build", "711"},
		{}, // the keychain is never used unasked, and nobody else knows the password
	} {
		if sign(args...) == nil {
			t.Fatal("signed with", args)
		}
	}
	if run("sign", "-private", filepath.Join(dir, "private", "main-old.json"), "-dir", release, "-keychain", "-version", "0.7.1", "-build", "710") == nil {
		t.Fatal("signed with a key that is not in the keychain")
	}
	for _, name := range []string{signature, record} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a refusal left", name)
		}
	}
	// No signature without a record.
	if err := os.Mkdir(record, 0o700); err != nil {
		t.Fatal(err)
	}
	if sign("-keychain", "-version", "0.7.1", "-build", "710") == nil {
		t.Fatal("signed without a record")
	}
	if _, err := os.Lstat(signature); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the signature exists without a record")
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}

	if err := sign("-keychain", "-version", "0.7.1", "-build", "710"); err != nil {
		t.Fatal(err)
	}
	if err := run("verify", "-dir", release); err != nil {
		t.Fatal(err)
	}
	if sign("-keychain", "-version", "0.7.1", "-build", "710") == nil {
		t.Fatal("replaced a signature")
	}
	want := fmt.Sprintf(" 0.7.1 710 sha256:%x %s\n", sha256.Sum256([]byte(read(filepath.Join(release, "release-710.json")))), known[0].ID())
	if got := read(record); strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, want) {
		t.Fatalf("record %q, want %q", got, want)
	}

	// The spare key still signs by hand, and leaves a record as well.
	if err := os.Remove(signature); err != nil {
		t.Fatal(err)
	}
	spare := tool{out: &out, password: answers(pw), confirm: answers("0.7.1"), keychain: kc, keys: known}
	if err := spare.run([]string{"sign", "-private", filepath.Join(dir, "private", "backup-old.json"), "-dir", release}); err != nil {
		t.Fatal(err)
	}
	if got := read(record); strings.Count(got, "\n") != 2 || !strings.HasSuffix(got, known[1].ID()+"\n") {
		t.Fatal(got)
	}

	// The password is nowhere but in the keychain.
	for _, text := range []string{out.String(), read(private), read(record), read(list)} {
		if strings.Contains(text, password) {
			t.Fatal("the password got out")
		}
	}
}

// What the security command is asked, and that the password is no argument.
func TestSecurityCommand(t *testing.T) {
	const path = "/Users/some one/Library/Keychains/login.keychain-db"
	item, password := newKeychainItem()
	var stored string
	status := 0
	k := macKeychain{run: func(stdin string, args ...string) (string, int, error) {
		if strings.Contains(strings.Join(args, " "), password) {
			t.Fatal("the password is an argument")
		}
		switch args[0] {
		case "login-keychain":
			return "    \"" + path + "\"\n", 0, nil
		case "-i":
			if want := "add-generic-password -a release -s " + item + " -w " + password + " \"" + path + "\"\n"; stdin != want {
				t.Fatalf("%q", stdin)
			}
			stored = password
		case "find-generic-password":
			if status != 0 {
				return "", status, nil
			}
			if got := strings.Join(args[1:], "|"); got != "-a|release|-s|"+item+"|-w|"+path {
				t.Fatal(got)
			}
			return stored + "\n", 0, nil
		default:
			t.Fatal(args)
		}
		return "", 0, nil
	}}
	if err := k.store(item, password); err != nil {
		t.Fatal(err)
	}
	if got, err := k.load(item); err != nil || got != password {
		t.Fatal("not read back", err)
	}
	for code, text := range map[int]string{44: "没有这把密钥", 36: "已锁定", 1: "(1)"} {
		status = code
		if _, err := k.load(item); err == nil || !strings.Contains(err.Error(), text) {
			t.Fatal(code, err)
		}
	}
	for _, bad := range []string{"", "-w", item + "\ndelete-keychain", "release-key-x"} {
		if k.store(bad, password) == nil {
			t.Fatalf("stored as %q", bad)
		}
		if _, err := k.load(bad); err == nil {
			t.Fatalf("loaded %q", bad)
		}
	}
	if k.store(item, "short") == nil || k.store(item, password+"\nquit") == nil {
		t.Fatal("stored a bad password")
	}
	k.run = func(string, ...string) (string, int, error) { return "security: error\n", 1, nil }
	if k.store(item, password) == nil {
		t.Fatal("no login keychain, but no error")
	}
}
