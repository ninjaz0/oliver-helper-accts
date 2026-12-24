package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What the server says about the address reaches the windows, for as long as it
// says something about the present.
func TestAddressQualityReachesTheView(t *testing.T) {
	c, _ := newTestCore(t)
	now := time.Now()
	c.NowMono = func() time.Time { return now }
	said, status := `"ip":{"place":"日本 东京","score":83,"grade":"A","type":"住宅","low":false},`, 200
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/state" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"deviceId":%q,%s"grants":[]}`, c.cfg.DeviceID, said)
	}))
	defer ts.Close()
	c.cfg.DeviceID = "dev"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	useGateway(t, c, ts.URL)
	read := func() bool {
		t.Helper()
		changed, err := c.refreshCloudGrants(t.Context())
		if err != nil && status == 200 {
			t.Fatal(err)
		}
		return changed
	}
	shown := func() string {
		raw, _ := json.Marshal(c.Snapshot().View.Address)
		return string(raw)
	}
	if !read() || shown() != `{"place":"日本 东京","score":83,"grade":"A","type":"住宅"}` {
		t.Fatal(shown())
	}
	if read() {
		t.Fatal("the same answer is no change")
	}
	now = now.Add(addressAge + time.Second)
	if shown() != "null" {
		t.Fatal("shown long after the last word", shown())
	}
	// A server that does not know, or an older one.
	if !read() {
		t.Fatal("not shown again")
	}
	said = `"ip":{"place":"美国 洛杉矶","score":0,"low":true},`
	if !read() || !strings.Contains(shown(), `"score":0,"low":true`) {
		t.Fatal(shown())
	}
	said = ""
	if !read() || shown() != "null" {
		t.Fatal(shown())
	}
	said = `"ip":{"place":"日本"},`
	read()
	status = 401
	if read(); shown() != "null" {
		t.Fatal("kept after the sign-in ended")
	}
}

func TestAddressHiddenPauseStillProtectsSecrets(t *testing.T) {
	c, _ := newTestCore(t)
	c.cfg.DeviceID = "dev"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("requested a field while paused")
		w.WriteHeader(http.StatusConflict)
	}))
	defer ts.Close()
	useGateway(t, c, ts.URL)
	c.connectionState = "disconnected"
	c.hearAddressLocked(nil, &AddressPause{Rule: "region", Text: "paused"}, c.NowMono())
	v := c.snapshot(nil).View
	raw, _ := json.Marshal(v)
	if v.Pause != nil || !strings.Contains(string(raw), `"secretsPaused":true`) {
		t.Error("idle view should silently withhold login details")
	}
	if _, err := c.exclusiveSecret(t.Context(), json.RawMessage(`{"id":"a","field":"code"}`)); err == nil {
		t.Error("paused read was accepted")
	}
}

func TestAddressPauseDropsLateSecret(t *testing.T) {
	c, _ := newTestCore(t)
	c.cfg.DeviceID = "dev"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.hearAddressLocked(nil, &AddressPause{Rule: "region"}, c.NowMono())
		c.mu.Unlock()
		fmt.Fprint(w, `{"value":"fixture"}`)
	}))
	defer ts.Close()
	useGateway(t, c, ts.URL)
	if value, err := c.exclusiveSecret(t.Context(), json.RawMessage(`{"id":"a","field":"password"}`)); err == nil || value != nil {
		t.Fatal("late login detail reached the window")
	}
}
