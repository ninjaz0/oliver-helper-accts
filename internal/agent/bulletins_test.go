package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/openaistatus"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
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
	c.stateRefreshSeq++ // next state already in flight
	if _, err = c.announcementRequest(t.Context(), "announcement_read", p); err != nil {
		t.Fatal(err)
	}
	if after := c.Snapshot().Bulletins; len(after.Banners) != 1 || after.Banners[0].Kind != "incident" || len(before.Banners) != 2 || reads.Load() != 1 || state.Load() != 1 {
		t.Fatal("receipt must only remove the announcement and never poll")
	}
	late := RemoteDeviceState{ServerTime: before.ServerTime.Add(time.Second).Format(time.RFC3339), bulletins: before.bulletinFields}
	late.bulletins.Banners = []banner{before.Banners[0], {Kind: "incident", ID: "new"}}
	c.hearBulletinsLocked(late, c.stateRefreshSeq, c.clock())
	if after := c.Snapshot().Bulletins; after == nil || len(after.Banners) != 1 || after.Banners[0].ID != "new" || !after.ServerTime.After(before.ServerTime) {
		t.Fatal("late state must update the incident and clock without reviving the read notice")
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
		if r.URL.Query().Get("id") == "withdrawn" {
			w.WriteHeader(404)
			return
		}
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
	p.ID = "withdrawn"
	if result, err := InspectAnnouncements(t.Context(), c.stateDir, p); err != nil || !result.(announcementReply).Changed {
		t.Fatal("withdrawal not forwarded", err)
	}
	p.DeviceID = "different"
	if _, err := InspectAnnouncements(t.Context(), c.stateDir, p); err == nil {
		t.Fatal("accepted a stale device")
	}
	p.ServerURL, p.DeviceID = "https://example.invalid", "dev"
	if _, err := InspectAnnouncements(t.Context(), c.stateDir, p); err == nil || hits.Load() != 2 {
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

func TestBulletinIPCSize(t *testing.T) {
	long := strings.Repeat("中<&", 1024)
	f := bulletinFields{OpenAIStatus: &openaistatus.Incident{Text: long, Compact: long}}
	for i := 0; i < 500; i++ {
		f.Banners = append(f.Banners, banner{Kind: "announcement", Text: long, Compact: long, ID: "id"})
	}
	f.Banners = append(f.Banners, banner{Kind: "incident", ID: "incident", Text: long, Compact: long})
	f.bound()
	if len(f.Banners) != 2 || utf8.RuneCountInString(f.Banners[0].Text) != 40 || !utf8.ValidString(f.Banners[0].Text) || utf8.RuneCountInString(f.OpenAIStatus.Compact) != maxBannerText {
		t.Fatal("unexpected banner limits")
	}
	items := make([]store.ReceivedAnnouncement, 500)
	for i := range items {
		items[i].Title, items[i].Body, items[i].Link = long, long, strings.Repeat("<", 2048)
	}
	items[0].Link = "https://example.test/" + long
	rows := boundHistory(items)
	if len(rows) != maxHistory || utf8.RuneCountInString(rows[0].Title) != 40 || utf8.RuneCountInString(rows[0].Body) != 300 || rows[0].Link != "" {
		t.Fatal("history limits")
	}
	for _, v := range []any{f, announcementReply{Items: rows}} {
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil || len(raw) > 2<<20 {
			t.Fatalf("oversized payload: %v bytes %v", len(raw), err)
		}
	}
}

func TestBulletinReadsPreserveNewRevisions(t *testing.T) {
	var r BulletinReads
	b := &Bulletins{bulletinFields: bulletinFields{Banners: []banner{{Kind: "announcement", ID: "a", Revision: 1}, {Kind: "announcement", ID: "b", Revision: 1}, {Kind: "announcement", ID: "a", Revision: 2}}}}
	r.Record(4, b, AnnouncementQuery{ID: "a", Revision: 1})
	r.Record(5, b, AnnouncementQuery{ID: "b", Revision: 1})
	if got := r.Apply(4, b); len(got.Banners) != 1 || got.Banners[0].Revision != 2 {
		t.Fatal("wrong revision filtered")
	}
	if got := r.Apply(6, b); len(got.Banners) != 3 || len(r) != 0 {
		t.Fatal("receipts outlived in-flight reads")
	}
}
