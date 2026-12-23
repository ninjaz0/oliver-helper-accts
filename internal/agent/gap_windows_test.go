package agent

import (
	"path/filepath"
	"testing"
	"time"
)

// How the files of an update were written before. Only counts.
func TestGapOfReplaceFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "update-handoff.json")
	stop := time.Now().Add(5 * time.Second)
	done := make(chan int)
	if err := atomicWriteFile(p, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	go func() {
		n := 0
		for ; time.Now().Before(stop); n++ {
			_ = atomicWriteFile(p, []byte("x"), 0600)
		}
		done <- n
	}()
	reads, gone, failed := 0, 0, 0
	for ; time.Now().Before(stop); reads++ {
		if b, err := readOptionalFile(p); err != nil {
			failed++
		} else if b == nil {
			gone++
		}
	}
	t.Logf("%d writes, %d reads: no file %d times, unreadable %d times", <-done, reads, gone, failed)
}
