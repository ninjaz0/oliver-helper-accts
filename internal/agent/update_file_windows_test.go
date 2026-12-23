package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A virus scanner keeps the file to itself for a moment.
func TestUpdateFileInUse(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "update-handoff.json")
	if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	hold := func(d time.Duration) {
		t.Helper()
		name, _ := windows.UTF16PtrFromString(p)
		h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(d, func() { windows.CloseHandle(h) })
	}
	hold(200 * time.Millisecond)
	if b, err := readUpdateFile(p); err != nil || string(b) != "old" {
		t.Fatalf("%q %v", b, err)
	}
	hold(200 * time.Millisecond)
	if err := writeUpdateFile(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, err := readUpdateFile(p); err != nil || string(b) != "new" {
		t.Fatalf("%q %v", b, err)
	}
	hold(200 * time.Millisecond)
	if err := ClearUpdateRecord(dir); err != nil {
		t.Fatal(err)
	}
	if b, err := readUpdateFile(p); err != nil || b != nil {
		t.Fatalf("%q %v", b, err)
	}
}
