package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// ApplyPushForTest lets external tests take a login over.
func (d *Daemon) ApplyPushForTest(msg hub.ServerMessage) error {
	_, err := d.applyPush(msg)
	return err
}

// PrivateFileForTest lets external integration tests check native permissions.
func PrivateFileForTest(path string, info os.FileInfo) bool {
	if runtime.GOOS != "windows" {
		return info.Mode().Perm() == 0600
	}
	return isPrivateFilePermOK(path, info)
}

func TestHardenPrivatePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "device-token")
	writeTestFile(t, file, "token")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(file, 0644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(file)
		if err != nil || isPrivateFilePermOK(file, info) {
			t.Fatalf("broad permissions accepted: %v", err)
		}
	}
	for _, path := range []string{dir, file} {
		if err := hardenPrivatePath(path, path == dir); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || !isPrivateFilePermOK(path, info) {
			t.Fatalf("not private: %s (%v)", path, err)
		}
		if runtime.GOOS != "windows" {
			want := os.FileMode(0600)
			if path == dir {
				want = 0700
			}
			if info.Mode().Perm() != want {
				t.Errorf("mode %o, want %o", info.Mode().Perm(), want)
			}
		}
	}
}

func TestPrivatePublish(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	dst := filepath.Join(dir, "auth.json")
	for _, data := range []string{"first", "replacement"} {
		if err := publishFile(dst, []byte(data), 0600, func(src, target string) error {
			info, err := os.Stat(src)
			if err != nil || !PrivateFileForTest(src, info) {
				t.Fatalf("staged file not private: %v", err)
			}
			return replaceFile(src, target, nil)
		}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{dir, dst} {
			info, err := os.Stat(path)
			if err != nil || !isPrivateFilePermOK(path, info) {
				t.Fatalf("not private: %s (%v)", path, err)
			}
		}
		wantFile(t, dst, data)
	}
}

// config.toml belongs to the person, so its access stays as it was. The login
// and our own record are for nobody else, whatever the access was before.
func TestAccessDuringHosting(t *testing.T) {
	for _, wide := range []bool{false, true} {
		w := testWriter(t)
		home := w.PrimaryHome()
		auth, cfg := filepath.Join(home, "auth.json"), filepath.Join(home, "config.toml")
		for _, p := range []string{auth, cfg} {
			if err := os.WriteFile(p, []byte("model = 'mine'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if wide {
				if err := widen(p); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeTestFile(t, auth, personalLogin)
		access := accessOf(cfg)
		check := func(when string, private ...string) {
			t.Helper()
			if got := accessOf(cfg); got != access {
				t.Fatalf("wide=%v, %s: config.toml has %s, had %s", wide, when, got, access)
			}
			for _, p := range private {
				if info, err := os.Stat(p); err != nil || !PrivateFileForTest(p, info) {
					t.Fatalf("wide=%v, %s: %s is not private: %s", wide, when, filepath.Base(p), accessOf(p))
				}
			}
		}
		applyTestGrant(t, w, "g", "share")
		if readTestFile(t, cfg) == "model = 'mine'\n" {
			t.Fatal("the config was not changed")
		}
		check("hosted", auth, filepath.Join(home, managedMarkerFile))
		applyTestGrant(t, w, "g", "share")
		check("renewed", auth, filepath.Join(home, managedMarkerFile))
		wantWipe(t, w, true)
		wantFile(t, auth, personalLogin)
		wantFile(t, cfg, "model = 'mine'\n")
		check("restored", auth)
	}
}
