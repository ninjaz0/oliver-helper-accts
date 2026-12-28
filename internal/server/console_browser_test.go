package server

import (
	"bufio"
	"fmt"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// Run by web/tests/administrators.browser.mjs. No scheduler or external
// services. Advancing the test clock exercises the real freshness checks.
func TestConsoleBrowserFixture(t *testing.T) {
	if os.Getenv("ACCTS_CONSOLE_FIXTURE") != "1" {
		t.Skip("browser fixture")
	}
	f := newGatewayFixture(t, nil)
	var offset atomic.Int64
	f.store.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load()) * time.Second) })
	server := httptest.NewServer(f.Handler())
	defer server.Close()
	fmt.Println("LISTEN", server.URL)
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		if input.Text() == "advance" {
			offset.Add(601)
		}
		fmt.Println("CLOCK", f.store.Now().Unix())
	}
}
