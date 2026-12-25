//go:build windows

package agent

import (
	"testing"
	"time"
)

func TestAwakeUptime(t *testing.T) {
	from, all := awakeUptime(), computerUptime()
	time.Sleep(300 * time.Millisecond)
	if d := awakeUptime() - from; from <= 0 || d < 250*time.Millisecond || d > 5*time.Second {
		t.Fatal("awake for", from, "and then", d)
	}
	if from > all+time.Second {
		t.Fatal("awake for", from, "of", all)
	}
	t.Log("awake for", from, "of", all)
}
