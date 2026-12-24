package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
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
	said = `"ip":{"place":"美国 洛杉矶","asking":true},`
	if !read() || shown() != `{"place":"美国 洛杉矶","asking":true}` {
		t.Fatal("does not show that a score will come", shown())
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
	c.connectionState = "online"
	status = 401
	if !read() || shown() != "null" {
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
	c.hearAddressLocked(nil, &AddressPause{Rule: "region", Text: "paused"}, c.clock())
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
		c.hearAddressLocked(nil, &AddressPause{Rule: "region"}, c.clock())
		c.mu.Unlock()
		fmt.Fprint(w, `{"value":"fixture"}`)
	}))
	defer ts.Close()
	useGateway(t, c, ts.URL)
	if value, err := c.exclusiveSecret(t.Context(), json.RawMessage(`{"id":"a","field":"password"}`)); err == nil || value != nil {
		t.Fatal("late login detail reached the window")
	}
}

func TestAddressSnapshotDoesNotMixIdentities(t *testing.T) {
	c, _ := newTestCore(t)
	c.cfg.DeviceID = "first"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	c.cfg.ServerURL = "https://example.test"
	c.connectionState = "online"
	c.hearAddressLocked(&AddressQuality{Place: "first"}, nil, c.clock())
	s := c.snapshot(func([]string) store.AppInfo {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.cfg.DeviceID == "first" {
			c.identityGen++
			c.cfg.DeviceID = "second"
			c.forgetCardsLocked()
			c.hearAddressLocked(&AddressQuality{Place: "second"}, &AddressPause{Rule: "region"}, c.clock())
		}
		return store.AppInfo{}
	})
	if s.Config.DeviceID != "second" || s.View.Address == nil || s.View.Address.Place != "second" || s.View.Pause == nil {
		t.Fatal("snapshot crossed an identity change")
	}
}

func TestAddressExpiryAcrossSleep(t *testing.T) {
	c, _ := newTestCore(t)
	wall, mono := time.Now(), time.Now()
	c.Now = func() time.Time { return wall }
	c.Steady = c.Now
	c.NowMono = func() time.Time { return mono }
	c.cfg.DeviceID = "dev"
	c.cfg.ServerURL = "https://example.test"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	c.connectionState = "online"
	q, p := &AddressQuality{Place: "here"}, &AddressPause{Rule: "region"}
	c.hearAddressLocked(q, p, c.clock())
	if s := c.snapshot(nil); s.AddressUntil != wall.Add(addressAge).UnixMilli() {
		t.Fatal("window did not receive the original deadline")
	}
	wall = wall.Add(addressAge + time.Second)
	if s := c.snapshot(nil); s.Address != nil || s.Pause != nil || s.AddressUntil != 0 {
		t.Error("retained a reading across sleep")
	}
	c.hearAddressLocked(q, nil, c.clock())
	if !c.snapshot(nil).PauseOver {
		t.Error("slept through the end of the pause and does not say why the login waits")
	}
	mono = mono.Add(addressAge + time.Second)
	if c.snapshot(nil).PauseOver {
		t.Error("recovery notice outlived its reading")
	}
	c.hearAddressLocked(nil, nil, c.clock())
	if !c.snapshot(nil).PauseOver {
		t.Error("forgot the pause because the address has no quality to show")
	}
}

func TestAddressRejectsOutdatedConfirmationLocally(t *testing.T) {
	c, _ := newTestCore(t)
	c.cfg.DeviceID = "dev"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent consent for an outdated question")
		w.WriteHeader(http.StatusConflict)
	}))
	defer ts.Close()
	useGateway(t, c, ts.URL)
	c.connectionState = "online"
	now := time.Now()
	c.NowMono = func() time.Time { return now }
	c.hearAddressLocked(nil, &AddressPause{Rule: "score", CanContinue: true, CardID: "a", HeldAt: 2}, c.clock())
	reject := func(raw string) {
		t.Helper()
		if _, err := c.continueAddress(t.Context(), json.RawMessage(raw)); err == nil {
			t.Error("accepted outdated consent")
		}
	}
	reject(`{"cardId":"b","heldAt":2}`)
	reject(`{"cardId":"a","heldAt":1}`)
	now = now.Add(addressAge + time.Second)
	reject(`{"cardId":"a","heldAt":2}`)
}

func TestAddressPauseOutranksOnlyGenericErrors(t *testing.T) {
	s := LocalSnapshot{Enrolled: true, ConnectionState: "reconnecting", LastError: "WS 4002 JWT",
		Pause: &AddressPause{Rule: "region", Text: "paused"}, Lifecycle: LifecycleSnapshot{ProtocolVersion: 2}}
	check := func(want string) {
		t.Helper()
		v := BuildSnapshotView(s, time.Now())
		if len(v.Notices) == 0 || v.Notices[0].ID != want || want == "ip_pause" && len(v.Notices) != 1 {
			t.Errorf("wanted %s, got %v", want, noticeIDs(v.Notices))
		}
	}
	check("ip_pause")
	s.LastError = "network is unreachable"
	check("last_error")
	s.ConnectionState = "login_required"
	check("login_required")
	s.ConnectionState = "reconnecting"
	s.Lifecycle.DesktopPhase = "waiting_cleanup"
	check("desktop_transition")
	s.Lifecycle.Conflicts = map[string]string{"/test": changedLogin}
	check("lifecycle_conflict")
}

// The list was made before the stream was refused but reached the computer
// afterwards. It must not put the previous pause back.
func TestAddressRefusedStreamRetiresPendingRead(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			c, _ := newTestCore(t)
			started, finish := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/agent/v1/state" {
					close(started)
					select {
					case <-finish:
						fmt.Fprint(w, `{"deviceId":"dev","grants":[],"ipPause":{"rule":"region"}}`)
					case <-r.Context().Done():
					}
					return
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.life.Intent = "auto"
			c.daemon.ServerURL = srv.URL
			c.daemon.HTTPClient = srv.Client()
			c.connectionState = "online"
			c.hearAddressLocked(nil, &AddressPause{Rule: "region"}, c.clock())
			done := make(chan error, 1)
			go func() {
				_, err := c.refreshCloudGrants(t.Context())
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatal("no request", err)
			}
			err := c.runV2(t.Context(), c.daemon, "", c.life.Epoch)
			close(finish)
			if readErr := <-done; readErr != nil || err != errAccessDenied {
				t.Fatal(readErr, err)
			}
			if c.pause != nil || c.pauseOver {
				t.Fatal("an old response revived the pause")
			}
		})
	}
}

// A score that comes within seconds is not left to the next presence.
func TestAddressIsAskedAgainWhenDue(t *testing.T) {
	c, _ := newTestCore(t)
	var reads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/state" {
			w.WriteHeader(404)
			return
		}
		said := `"asking":true,"soon":true`
		if reads.Add(1) > 1 {
			said = `"score":83`
		}
		fmt.Fprintf(w, `{"deviceId":"dev","ip":{"place":"日本 东京",%s},"grants":[]}`, said)
	}))
	defer ts.Close()
	c.cfg.DeviceID = "dev"
	writeTestFile(t, filepath.Join(c.stateDir, "device-token"), "tok\n")
	useGateway(t, c, ts.URL)
	c.connectionState = "online"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.grantsRefreshLoop(ctx) }()
	defer func() { cancel(); <-done }()
	c.triggerGrantsRefresh()
	for until := time.Now().Add(ClientPresenceInterval - 5*time.Second); ; time.Sleep(20 * time.Millisecond) {
		if q := c.Snapshot().Address; q != nil && q.Score != nil {
			return
		}
		if time.Now().After(until) {
			t.Fatal("reads", reads.Load())
		}
	}
}
