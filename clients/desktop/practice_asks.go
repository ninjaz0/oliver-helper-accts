//go:build practice

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

// In the scene "asks" the practice site sends requests to the window itself. The
// window refuses them, and in a practice build it says so each time.
const (
	practiceAsks    = 2
	practiceRefused = "refused" // an event of the window
)

func refusedRequest() {
	line, _ := json.Marshal(signinMessage{Do: "event", Text: practiceRefused})
	_, _ = os.Stdout.Write(append(line, '\n'))
}

// practiceAsked looks at the window after a sign-in in which it has refused that
// many requests so far. On other systems than Windows none can get there.
func practiceAsked(scene string, w signinWindow, refused int) error {
	want := 0
	if strings.Contains(scene, "asks") && runtime.GOOS == "windows" {
		want = practiceAsks
	}
	for late := time.After(5 * time.Second); refused < want; {
		select {
		case event := <-w.events():
			if event == practiceRefused {
				refused++
			}
		case <-late:
			return fmt.Errorf("窗口拒绝了网页的 %d 个请求，应该是 %d 个", refused, want)
		}
	}
	if refused != want {
		return fmt.Errorf("窗口拒绝了网页的 %d 个请求，应该是 %d 个", refused, want)
	}
	if want > 0 {
		time.Sleep(500 * time.Millisecond)
		if !practiceShown(w) {
			return errors.New("窗口不见了")
		}
		fmt.Printf("  窗口拒绝了网页的 %d 个请求\n", refused)
	}
	return nil
}
