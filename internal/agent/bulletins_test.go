package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBulletinsStateAndReceipt(t *testing.T) {
	c, _ := newTestCore(t)
	var state, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing device authentication")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /agent/v1/state":
			switch state.Add(1) {
			case 1, 3, 5:
				fmt.Fprint(w, `{"grants":[],"deviceId":"dev","serverTime":"2026-12-28T11:00:00Z","hasAnnouncements":true,"announcementsVersion":"v","banners":[{"kind":"announcement","id":"one","revision":1},{"kind":"incident","id":"two"}],"openaiStatus":{"id":"two"}}`)
			case 2:
				fmt.Fprint(w, `{"grants":[]}`)
			case 4:
				w.WriteHeader(503)
			default:
				fmt.Fprint(w, `{"grants":[],"banners":"future"}`)
			}
		case "GET /agent/v1/announcements":
			if r.URL.Query().Get("id") != "one" {
				t.Error("wrong announcement")
			}
			fmt.Fprint(w, `{"items":[{"id":"one","revision":1,"title":"notice"}],"serverTime":"2026-12-28T11:01:00Z"}`)
		case "POST /agent/v1/announcements/read":
			var p AnnouncementQuery
			if json.NewDecoder(r.Body).Decode(&p) != nil || p.ID != "one" || p.Revision != 1 {
				t.Error("wrong receipt")
			}
			reads.Add(1)
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Error("unexpected request")
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c.unconfirmedServer = false
	c.cfg.ServerURL, c.cfg.DeviceID = srv.URL, "dev"
	if err := atomicWriteFile(c.tokenPath, []byte("fake"), 0600); err != nil {
		t.Fatal(err)
	}
	refresh := func(want, failed bool) {
		t.Helper()
		_, err := c.refreshCloudGrants(t.Context())
		if (err != nil) != failed || (c.Snapshot().Bulletins != nil) != want {
			t.Fatalf("bulletin refresh %d: %v, %v", state.Load(), c.Snapshot().Bulletins, err)
		}
	}
	refresh(true, false)
	before := c.Snapshot().Bulletins
	if len(before.Banners) != 2 || before.OpenAIStatus.ID != "two" {
		t.Fatal("missing incident")
	}
	p := json.RawMessage(`{"deviceId":"dev","version":"v","id":"one","revision":1}`)
	result, err := c.announcementRequest(t.Context(), "announcements", p)
	if err != nil || result.(announcementReply).Items[0].Title != "notice" || reads.Load() != 0 {
		t.Fatalf("detail: %v", err)
	}
	if _, err = c.announcementRequest(t.Context(), "announcement_read", p); err != nil {
		t.Fatal(err)
	}
	if after := c.Snapshot().Bulletins; len(after.Banners) != 1 || after.Banners[0].Kind != "incident" || len(before.Banners) != 2 || reads.Load() != 1 || state.Load() != 1 {
		t.Fatal("receipt must only remove the announcement and never poll")
	}
	c.hearBulletinsLocked(RemoteDeviceState{}, c.stateRefreshSeq, c.clock())
	if c.Snapshot().Bulletins == nil {
		t.Fatal("late state overtook receipt")
	}
	refresh(false, false)
	refresh(true, false)
	refresh(false, true)
	refresh(true, false)
	refresh(false, false)
}

func TestBulletinsRejectLateReadAndSleep(t *testing.T) {
	c, _ := newTestCore(t)
	now := time.Now()
	c.Steady = func() time.Time { return now }
	remote := RemoteDeviceState{ServerTime: now.Format(time.RFC3339), bulletins: bulletinFields{HasAnnouncements: true, Version: "v"}}
	c.hearBulletinsLocked(remote, 2, c.clock())
	if c.clearBulletinsLocked(c.identityGen, 1) || c.currentBulletinsLocked() == nil {
		t.Fatal("stale error erased fresh data")
	}
	now = now.Add(time.Hour)
	if c.currentBulletinsLocked() != nil {
		t.Fatal("stale data after sleep")
	}
	c.hearBulletinsLocked(remote, 3, c.clock())
	c.identityGen++
	if c.currentBulletinsLocked() != nil {
		t.Fatal("new login inherited data")
	}
}

func TestIdleAnnouncementsCheckDeviceAndServer(t *testing.T) {
	c, _ := newTestCore(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/agent/v1/announcements" || r.Method != "GET" || r.URL.RawQuery != "" {
			t.Error("unexpected request")
		}
		fmt.Fprint(w, `{"items":[],"serverTime":"2026-12-28T11:01:00Z"}`)
	}))
	defer srv.Close()
	c.cfg.ServerURL, c.cfg.DeviceID, c.cfg.InsecureLocal = srv.URL, "dev", true
	if err := c.saveConfigLocked(); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(c.tokenPath, []byte("fake"), 0600); err != nil {
		t.Fatal(err)
	}
	p := AnnouncementQuery{DeviceID: "dev", ServerURL: srv.URL}
	if _, err := InspectAnnouncements(t.Context(), c.stateDir, p); err != nil {
		t.Fatal(err)
	}
	p.DeviceID = "different"
	if _, err := InspectAnnouncements(t.Context(), c.stateDir, p); err == nil {
		t.Fatal("accepted a stale device")
	}
	p.ServerURL, p.DeviceID = "https://example.invalid", "dev"
	if _, err := InspectAnnouncements(t.Context(), c.stateDir, p); err == nil || hits.Load() != 1 {
		t.Fatal("accepted wrong server or requested extra state")
	}
}

func TestAnnouncementReplyCannotCrossLogins(t *testing.T) {
	c, _ := newTestCore(t)
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, `{"items":[{"id":"one","revision":1,"title":"previous"}],"serverTime":"2026-12-28T11:01:00Z"}`)
	}))
	defer srv.Close()
	c.cfg.DeviceID, c.cfg.ServerURL, c.unconfirmedServer = "dev", srv.URL, false
	if err := atomicWriteFile(c.tokenPath, []byte("fake"), 0600); err != nil {
		t.Fatal(err)
	}
	c.hearBulletinsLocked(RemoteDeviceState{ServerTime: time.Now().Format(time.RFC3339), bulletins: bulletinFields{HasAnnouncements: true, Version: "v"}}, 1, c.clock())
	done := make(chan error, 1)
	go func() {
		_, err := c.announcementRequest(t.Context(), "announcements", json.RawMessage(`{"deviceId":"dev","version":"v","id":"one"}`))
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("unexpected early result: %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("missing request")
	}
	c.mu.Lock()
	c.identityGen++
	c.mu.Unlock()
	close(release)
	if err := <-done; err != errBulletinsChanged {
		t.Fatalf("previous user's reply accepted: %v", err)
	}
}
