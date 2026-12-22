package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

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
	pem := filepath.Join(dir, "device.pem")
	_, fp, err := LoadOrCreateIdentity(pem, true)
	if err != nil {
		t.Fatal(err)
	}
	if info := InspectIdentity(pem); !info.PermOK || info.Fingerprint != fp || info.Error != "" {
		t.Fatalf("identity: %+v", info)
	}
}
