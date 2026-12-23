package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func testKey(name string, seed byte) (update.ReleaseKey, ed25519.PrivateKey) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32))
	return update.ReleaseKey{Name: name, Public: priv.Public().(ed25519.PublicKey)}, priv
}

// seal writes a private key in the format of the keys that are in use. It does
// not go through keygen, so a change of the format would be noticed.
func seal(t *testing.T, name string, k update.ReleaseKey, priv ed25519.PrivateKey, password string) {
	t.Helper()
	salt, nonce := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{8}, 12)
	key, err := pbkdf2.Key(sha256.New, password, salt, 1_000_000, 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString
	text := fmt.Sprintf(`{"format":"oliver-accts-release-key-v1","name":%q,"public":%q,"rounds":1000000,"salt":%q,"nonce":%q,"sealed":%q}`,
		k.Name, k.String(), b64(salt), b64(nonce), b64(aead.Seal(nil, nonce, priv.Seed(), []byte(k.String()))))
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A release is only signed, and only passes as signed, if clients can make the
// programs of it, and if those trust the keys of this tool and no others.
func TestReleaseContents(t *testing.T) {
	main, priv := testKey("main", 1)
	backup, _ := testKey("backup", 2)
	stranger, _ := testKey("main", 3)
	keys := []update.ReleaseKey{main, backup}
	const pw = "correct horse battery"
	private := filepath.Join(t.TempDir(), "main.json")
	seal(t, private, main, priv, pw)

	good, old := program("new", keys...), program("old", keys...)
	file := func(dir string, b *update.BundleRelease) string {
		return filepath.Join(dir, "files", b.Files[0].GzSHA256+".gz")
	}
	// patch adds one from 0.7.0, made of these programs.
	patch := func(dir string, from, to []byte) func(*update.BundleRelease) {
		return func(b *update.BundleRelease) {
			p, err := update.CreateDelta(from, to)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.MkdirAll(filepath.Join(dir, "deltas"), 0o755), os.WriteFile(filepath.Join(dir, "deltas", "a.oad"), p, 0o644)); err != nil {
				t.Fatal(err)
			}
			b.Deltas = []update.DeltaArtifact{{FromVersion: "0.7.0", Path: update.WindowsProgram, SourceSHA256: digest(old), TargetSHA256: digest(good),
				PatchURL: "/downloads/deltas/a.oad", PatchSHA256: digest(p), PatchSize: int64(len(p))}}
		}
	}
	// hosted replaces the packed file and says so, as a broken packer would.
	hosted := func(dir string, blob []byte) func(*update.BundleRelease) {
		return func(b *update.BundleRelease) {
			f := &b.Files[0]
			f.GzSHA256, f.GzSize, f.GzURL = digest(blob), int64(len(blob)), "/downloads/files/"+digest(blob)+".gz"
			if err := os.WriteFile(file(dir, b), blob, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	previous := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(previous, "0.7.0", "windows-amd64"), 0o755),
		os.WriteFile(filepath.Join(previous, "0.7.0", "windows-amd64", update.WindowsProgram), old, 0o644)); err != nil {
		t.Fatal(err)
	}
	type change = func(*update.BundleRelease)
	for _, c := range []struct {
		name  string
		data  []byte
		make  func(dir string) []change
		prev  string
		wrong string // part of the refusal, "" = fine
	}{
		{"a good release", good, nil, "", ""},
		{"not packed at all", good, func(dir string) []change { return []change{hosted(dir, []byte("compressed"))} }, "", "解压后"},
		{"another program inside", good, func(dir string) []change { return []change{hosted(dir, packed(t, program("bad", keys...)))} }, "", "解压后"},
		{"a longer program inside", good, func(dir string) []change { return []change{hosted(dir, packed(t, append(bytes.Clone(good), 1)))} }, "", "解压后"},
		{"packed file cut off", good, func(dir string) []change { b := packed(t, good); return []change{hosted(dir, b[:len(b)-6])} }, "", "解压后"},
		{"a client without keys", program("new"), nil, "", "没有内置发布公钥"},
		{"a client with another main key", program("new", stranger, backup), nil, "", "不一致"},
		{"a client with one key more", append(program("new", keys...), program("", stranger)...), nil, "", "不一致"},
		{"same patch with conflicting metadata", good, func(dir string) []change {
			return []change{patch(dir, old, good), func(b *update.BundleRelease) {
				d := b.Deltas[0]
				d.PatchSHA256 = digest([]byte("different"))
				b.Deltas = append(b.Deltas, d)
			}}
		}, previous, "与发布信息不符"},
		{"invalid source version", good, func(dir string) []change {
			return []change{patch(dir, old, good), func(b *update.BundleRelease) { b.Deltas[0].FromVersion = "0.7.0/" }}
		}, previous, "增量条目无效"},
		{"unservable patch name", good, func(dir string) []change {
			return []change{patch(dir, old, good), func(b *update.BundleRelease) {
				if err := os.Rename(filepath.Join(dir, "deltas", "a.oad"), filepath.Join(dir, "deltas", "a.tmp")); err != nil {
					t.Fatal(err)
				}
				b.Deltas[0].PatchURL = "/downloads/deltas/a.tmp"
			}}
		}, previous, "增量条目无效"},
		{"a good patch", good, func(dir string) []change { return []change{patch(dir, old, good)} }, previous, ""},
		{"a patch, but no old programs", good, func(dir string) []change { return []change{patch(dir, old, good)} }, "", "-prev-dir"},
		{"a patch and the wrong folder", good, func(dir string) []change { return []change{patch(dir, old, good)} }, t.TempDir(), "旧文件"},
		{"a patch to something else", good, func(dir string) []change { return []change{patch(dir, old, program("bad", keys...))} }, previous, "还原不出"},
		{"a patch from something else", good, func(dir string) []change { return []change{patch(dir, good, good)} }, previous, "还原不出"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			var changes []change
			if c.make != nil {
				changes = c.make(dir)
			}
			writeRelease(t, dir, c.data, changes...)
			run := func(cmd string) error {
				args := []string{cmd, "-dir", dir, "-prev-dir", c.prev}
				if cmd == "sign" {
					args = append(args, "-private", private)
				}
				return tool{out: io.Discard, password: answers(pw), confirm: answers("0.7.1"), keys: keys}.run(args)
			}
			signature := filepath.Join(dir, "signed", "710.json")
			err := run("sign")
			if c.wrong == "" {
				if err != nil {
					t.Fatal(err)
				}
				if err = run("verify"); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wrong) {
				t.Fatalf("got %v, want %q", err, c.wrong)
			}
			if _, err := os.Lstat(signature); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("signed anyway")
			}
			// A signature made elsewhere does not help.
			payload, _ := os.ReadFile(filepath.Join(dir, "release-710.json"))
			raw, err := update.SignRelease(payload, priv)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.MkdirAll(filepath.Dir(signature), 0o755), os.WriteFile(signature, raw, 0o644)); err != nil {
				t.Fatal(err)
			}
			if err := run("verify"); err == nil || !strings.Contains(err.Error(), c.wrong) {
				t.Fatalf("verified: %v", err)
			}
		})
	}
}

// Two processes make a new everyday key at the same time. One of them wins, and
// what is in the list then belongs to a private key that can be opened.
func TestKeysMadeAtTheSameTime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("keys are only made on a Mac")
	}
	const pw = "correct horse battery"
	for _, same := range []bool{true, false} {
		for range 4 {
			dir := t.TempDir()
			list := filepath.Join(dir, "keys.txt")
			first, _ := testKey("main", 1)
			backup, _ := testKey("backup", 2)
			if err := os.WriteFile(list, []byte(first.String()+"\n"+backup.String()+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			kc := &memoryKeychain{items: map[string]string{}}
			names := []string{filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")}
			if same {
				names[1] = names[0]
			}
			errs := make([]error, 2)
			var both, begin sync.WaitGroup
			begin.Add(1)
			for i, private := range names {
				both.Go(func() {
					begin.Wait()
					errs[i] = tool{out: io.Discard, password: answers(), keychain: kc}.run([]string{"keygen", "-name", "main", "-private", private, "-keys", list, "-keychain", "-replace"})
				})
			}
			begin.Done()
			both.Wait()
			if (errs[0] == nil) == (errs[1] == nil) {
				t.Fatal("not exactly one of them succeeded:", errs)
			}
			winner := names[slices.Index(errs, nil)]
			text, _ := os.ReadFile(list)
			known, err := update.ParseReleaseKeys(string(text))
			if err != nil || len(known) != 2 || known[1].ID() != backup.ID() {
				t.Fatal(string(text), err)
			}
			if err := (tool{out: io.Discard, password: answers(), keychain: kc, keys: known}).run([]string{"check", "-private", winner, "-keychain"}); err != nil {
				t.Fatal("the list names a key that nobody has:", err)
			}
			left, _ := os.ReadDir(dir)
			if len(left) != 2 || len(kc.items) != 1 {
				t.Fatal("left behind", left, len(kc.items))
			}
		}
	}
}

// The disk fails while something is written. No half a file may remain under the
// name of the real one, the keys from before still work, and a second try does.
func TestDiskFailures(t *testing.T) {
	const pw = "correct horse battery"
	usual := save
	defer func() { save = usual }()
	broken := errors.New("disk full")
	// Fails at the n-th file, after a part of it or while it is flushed.
	failing := func(n int, part bool) {
		save = func(f *os.File, data []byte) error {
			if n--; n != 0 {
				return usual(f, data)
			}
			if part {
				data = data[:len(data)/2]
			}
			_, _ = f.Write(data)
			return broken
		}
	}
	for _, inKeychain := range []bool{true, false} {
		for _, part := range []bool{true, false} {
			for n := 1; n <= 2; n++ { // the private key, the list
				save = usual
				dir := t.TempDir()
				list, private := filepath.Join(dir, "keys.txt"), filepath.Join(dir, "new.json")
				first, priv := testKey("main", 1)
				backup, _ := testKey("backup", 2)
				before := first.String() + "\n" + backup.String() + "\n"
				if err := os.WriteFile(list, []byte(before), 0o644); err != nil {
					t.Fatal(err)
				}
				seal(t, filepath.Join(dir, "old.json"), first, priv, pw)
				kc := &memoryKeychain{items: map[string]string{}}
				run := func(cmd string) error {
					args := []string{cmd, "-private", private, "-keys", list, "-replace"}
					if cmd == "keygen" {
						args = append(args, "-name", "main")
					}
					if inKeychain {
						args = append(args, "-keychain")
					}
					return tool{out: io.Discard, password: answers(pw, pw), keychain: kc}.run(args)
				}
				failing(n, part)
				if err := run("keygen"); !errors.Is(err, broken) {
					t.Fatal(err)
				}
				save = usual
				if text, _ := os.ReadFile(list); string(text) != before {
					t.Fatalf("changed the list: %s", text)
				}
				if err := (tool{out: io.Discard, password: answers(pw), keys: []update.ReleaseKey{first, backup}}).run([]string{"check", "-private", filepath.Join(dir, "old.json")}); err != nil {
					t.Fatal("the key from before:", err)
				}
				// With a password somebody knows, a finished private key is kept.
				again := "keygen"
				if _, err := os.Lstat(private); err == nil {
					if n == 1 || inKeychain {
						t.Fatal("left a private key behind")
					}
					again = "adopt"
				}
				if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 || len(kc.items) != 0 {
					t.Fatal("left behind", left, len(kc.items))
				}
				if err := run(again); err != nil {
					t.Fatal("cannot go on:", err)
				}
			}
		}
	}

	// The signature.
	main, priv := testKey("main", 1)
	backup, _ := testKey("backup", 2)
	keys := []update.ReleaseKey{main, backup}
	dir, private := t.TempDir(), filepath.Join(t.TempDir(), "main.json")
	seal(t, private, main, priv, pw)
	writeRelease(t, dir, program("new", keys...))
	sign := func() error {
		return tool{out: io.Discard, password: answers(pw), confirm: answers("0.7.1"), keys: keys}.run([]string{"sign", "-private", private, "-dir", dir})
	}
	failing(1, true)
	if err := sign(); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	save = usual
	if left, _ := os.ReadDir(filepath.Join(dir, "signed")); len(left) != 0 {
		t.Fatal("left a part of a signature", left)
	}
	if err := sign(); err != nil {
		t.Fatal(err)
	}
}

func TestAdoptDoesNotOverwriteConcurrentReplacement(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "keys.txt")
	first, _ := testKey("main", 1)
	next, priv := testKey("main", 2)
	winner, _ := testKey("main", 3)
	private := filepath.Join(dir, "new.json")
	const pw = "correct horse battery"
	seal(t, private, next, priv, pw)
	if err := os.WriteFile(list, []byte(first.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Someone else finishes replacing the key during the password prompt.
	tool := tool{out: io.Discard, password: func(string) (string, error) {
		return pw, publish(winner, list, true)
	}}
	err := tool.run([]string{"adopt", "-replace", "-private", private, "-keys", list})
	if err == nil {
		t.Fatal("accepted a stale replacement")
	}
	got, err := published("main", list, true)
	if err != nil || got.ID() != winner.ID() {
		t.Fatal("lost the winning key", err)
	}
}

func TestMacHelperNeedsReleaseKeys(t *testing.T) {
	main, _ := testKey("main", 1)
	backup, _ := testKey("backup", 2)
	keys := []update.ReleaseKey{main, backup}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{program("helper"), program("helper", keys...)} {
		blob := packed(t, data)
		f := update.FileArtifact{Path: "Contents/Helpers/accts-agent", SHA256: digest(data), Size: int64(len(data)), GzSHA256: digest(blob), GzSize: int64(len(blob))}
		if err := os.WriteFile(filepath.Join(dir, "files", f.GzSHA256+".gz"), blob, 0o644); err != nil {
			t.Fatal(err)
		}
		err := (tool{keys: keys}).checkContents(dir, "", &update.Release{MacOS: &update.BundleRelease{Files: []update.FileArtifact{f}}})
		if (err == nil) != bytes.Contains(data, []byte(main.String())) {
			t.Errorf("helper key check: %v", err)
		}
	}
}

func TestSharedGzipSizeCheckedOnEveryPlatform(t *testing.T) {
	main, _ := testKey("main", 1)
	backup, _ := testKey("backup", 2)
	keys := []update.ReleaseKey{main, backup}
	dir := t.TempDir()
	writeRelease(t, dir, program("new", keys...))
	_, r, _, err := pending(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := r.Windows["amd64"].Files[0]
	f.GzSize++
	r.Windows["arm64"] = &update.BundleRelease{Files: []update.FileArtifact{f}}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (tool{keys: keys}).checkContents(dir, "", r); err == nil {
		t.Fatal("ignored a conflicting gzip size")
	}
}

func TestRollbackKeepsPasswordIfPrivateFileCannotBeRemoved(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "keys.txt")
	original, _ := testKey("main", 1)
	if err := os.WriteFile(list, []byte(original.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	keysDir := filepath.Join(dir, "private")
	private := filepath.Join(keysDir, "main.json")
	kc := &memoryKeychain{items: map[string]string{}}
	signer := tool{out: io.Discard, keychain: kc}
	usual := save
	defer func() { save = usual }()
	failure := errors.New("public list sync failed")
	save = func(f *os.File, data []byte) error {
		if filepath.Dir(f.Name()) != dir {
			return usual(f, data)
		}
		// The private key volume becomes unavailable during rollback.
		if err := os.Rename(keysDir, keysDir+".offline"); err != nil {
			t.Fatal(err)
		}
		return failure
	}
	err := signer.keygen("main", private, list, true, true)
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	save = usual
	if err := os.Rename(keysDir+".offline", keysDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := signer.open(private, true); err != nil {
		t.Fatal("rollback made the complete private key unusable", err)
	}
	if err := signer.run([]string{"adopt", "-private", private, "-keys", list, "-keychain", "-replace"}); err != nil {
		t.Fatal(err)
	}
}
