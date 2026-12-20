//go:build windows

package agent

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsReplaceWithOpenReader(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new"), filepath.Join(dir, "old")
	writeTestFile(t, src, "new")
	writeTestFile(t, dst, "old")
	ptr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := os.NewFile(uintptr(h), dst)
	defer reader.Close()
	if err := replaceFile(src, dst); err != nil {
		t.Fatal(err)
	}
	wantFile(t, dst, "new")
	if got, err := io.ReadAll(reader); err != nil || string(got) != "old" {
		t.Fatalf("existing reader got %q, %v", got, err)
	}
}
