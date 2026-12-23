package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// What somebody sees who reads a file while it is replaced, in both ways and
// without reading again. Only counts.
func TestGapOfReplacing(t *testing.T) {
	for name, publish := range map[string]func(string, string) error{
		"moveOver (POSIX rename)":       moveOver,
		"replaceFile, as for auth.json": func(src, dst string) error { return replaceFile(src, dst, nil) },
		"MoveFileEx": func(src, dst string) error {
			from, _ := windows.UTF16PtrFromString(src)
			to, _ := windows.UTF16PtrFromString(dst)
			return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "auth.json")
			if err := publishFile(p, []byte("x"), 0600, publish); err != nil {
				t.Fatal(err)
			}
			stop := time.Now().Add(20 * time.Second)
			done := make(chan [2]int)
			go func() {
				var n [2]int
				for time.Now().Before(stop) {
					if publishFile(p, []byte("x"), 0600, publish) == nil {
						n[0]++
					} else {
						n[1]++
					}
				}
				done <- n
			}()
			reads, seen := 0, map[string]int{}
			for ; time.Now().Before(stop); reads++ {
				b, err := os.ReadFile(p)
				var at *os.PathError
				switch {
				case errors.As(err, &at):
					seen[fmt.Sprintf("%s: %v", at.Op, at.Err)]++
				case string(b) != "x":
					seen[fmt.Sprintf("content %q", b)]++
				}
			}
			n := <-done
			t.Logf("COUNT %s: %d writes (%d failed), %d reads, not readable: %v", name, n[0], n[1], reads, seen)
		})
	}
}
