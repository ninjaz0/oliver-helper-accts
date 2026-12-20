//go:build darwin || linux || windows

package agent

import (
	"path/filepath"
	"testing"
)

func TestAcquireStateLockContention(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	release, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := AcquireStateLock(dir)
	release()
	if err == nil {
		second()
		t.Fatal("second lock unexpectedly succeeded")
	}
	if err.Error() != "另一个 Agent 实例正在使用当前数据目录" {
		t.Fatal(err)
	}
	release, err = AcquireStateLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
