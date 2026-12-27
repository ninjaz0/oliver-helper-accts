package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/openaistatus"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type banner struct {
	ID          string    `json:"id"`
	Revision    int64     `json:"revision"`
	Kind        string    `json:"kind"`
	Level       string    `json:"level"`
	Text        string    `json:"text"`
	Compact     string    `json:"compactText"`
	Action      string    `json:"action"`
	Dismissible bool      `json:"dismissible"`
	Expires     time.Time `json:"expiresAt"`
}

type bulletinFields struct {
	Banners           []banner               `json:"banners,omitempty"`
	OpenAIStatus      *openaistatus.Incident `json:"openaiStatus,omitempty"`
	HasAnnouncements  bool                   `json:"hasAnnouncements,omitempty"`
	MoreAnnouncements int                    `json:"moreAnnouncements,omitempty"`
	Version           string                 `json:"announcementsVersion,omitempty"`
}

// Bound the data before it is re-encoded in the 8 MiB local IPC frame.
// A 2 MiB response can expand considerably when JSON escapes HTML or fills
// omitted fields. Never shorten identifiers or links into different ones.
const (
	maxHistory    = 100
	maxBannerText = 160
)

func clipped(s string, limit int) string {
	for i := range s {
		if limit == 0 {
			return s[:i]
		}
		limit--
	}
	return s
}

func (f *bulletinFields) bound() {
	if len(f.Version) > 128 || f.HasAnnouncements && f.Version == "" {
		f.HasAnnouncements, f.Version = false, ""
	}
	if v := f.OpenAIStatus; v != nil {
		if len(v.ID) > 128 || len(v.Level) > 16 || len(v.Scope) > 32 || len(v.Source) > 16 ||
			len(v.Components) > 16 || slices.ContainsFunc(v.Components, func(s string) bool { return len(s) > 32 }) {
			f.OpenAIStatus = nil
		} else {
			v.Text, v.Compact = clipped(v.Text, maxBannerText), clipped(v.Compact, maxBannerText)
		}
	}
	rows := make([]banner, 0, 2)
	for _, b := range f.Banners {
		if len(b.ID) > 128 || len(b.Level) > 16 || len(b.Action) > 32 || (b.Kind != "incident" && b.Kind != "announcement") ||
			slices.ContainsFunc(rows, func(old banner) bool { return old.Kind == b.Kind }) {
			continue
		}
		n := maxBannerText
		if b.Kind == "announcement" {
			n = 40
		}
		b.Text, b.Compact = clipped(b.Text, n), clipped(b.Compact, n)
		rows = append(rows, b)
		if len(rows) == 2 {
			break
		}
	}
	f.Banners = rows
}

func boundHistory(items []store.ReceivedAnnouncement) []store.ReceivedAnnouncement {
	rows := make([]store.ReceivedAnnouncement, 0, min(len(items), maxHistory))
	for _, item := range items {
		if len(item.ID) > 100 || len(item.Level) > 16 {
			continue
		}
		item.Title, item.Body = clipped(item.Title, 40), clipped(item.Body, 300)
		if len(item.Link) > 2048 {
			item.Link = ""
		}
		rows = append(rows, item)
		if len(rows) == maxHistory {
			break
		}
	}
	return rows
}

// Bulletins is an immutable, memory-only reading. Windows use the original
// request time even if the shell serves the same snapshot again after sleep.
type Bulletins struct {
	bulletinFields
	ServerTime time.Time `json:"serverTime"`
	SentAt     int64     `json:"sentAt"`
	Until      int64     `json:"until"`
}

type bulletinCache struct {
	data     *Bulletins
	gen, seq uint64
	sent     sentAt
	reads    BulletinReads
}

const bulletinLifetime = 2 * ClientPresenceInterval

func (c *Core) clearBulletinsLocked(gen, seq uint64) bool {
	if gen != c.identityGen || seq < c.bulletins.seq || seq < c.appliedStateRefreshSeq {
		return false
	}
	changed := c.bulletins.data != nil
	reads := c.bulletins.reads
	if c.bulletins.gen != gen {
		reads = nil
	}
	c.bulletins = bulletinCache{gen: gen, seq: seq, reads: reads}
	return changed
}

func (c *Core) hearBulletinsLocked(remote RemoteDeviceState, seq uint64, sent sentAt) bool {
	if seq < c.bulletins.seq {
		return false
	}
	previous := c.bulletins.data
	changed := c.clearBulletinsLocked(c.identityGen, seq)
	fields := remote.bulletins
	at, err := time.Parse(time.RFC3339Nano, remote.ServerTime)
	if err != nil || remote.invalidBulletins || c.clock().since(sent) >= bulletinLifetime {
		return changed
	}
	start := time.Now().Add(-c.clock().since(sent))
	c.bulletins.sent = sent
	b := &Bulletins{fields, at, start.UnixMilli(), start.Add(bulletinLifetime).UnixMilli()}
	c.bulletins.data = c.bulletins.reads.Apply(seq, b)
	// A fresh empty reading confirms the last withdrawal. A missing
	// reading (network failure or expiry) says nothing about it.
	if !fields.HasAnnouncements && len(fields.Banners) == 0 {
		return previous == nil || previous.HasAnnouncements || len(previous.Banners) > 0
	}
	// Refresh the windows' deadline, without asking the server again.
	return true
}

func (c *Core) currentBulletinsLocked() *Bulletins {
	b := c.bulletins
	if b.data == nil || b.gen != c.identityGen || c.connectionState == "revoked" || c.connectionState == "login_required" || c.clock().since(b.sent) >= bulletinLifetime {
		return nil
	}
	return b.data
}

// AnnouncementQuery carries the expected identity, never credentials.
type AnnouncementQuery struct {
	ServerURL string `json:"serverUrl"`
	Read      bool   `json:"read"`
	DeviceID  string `json:"deviceId"`
	Version   string `json:"version"`
	ID        string `json:"id"`
	Revision  int64  `json:"revision"`
}

type announcementReply struct {
	Items      []store.ReceivedAnnouncement `json:"items,omitempty"`
	ServerTime time.Time                    `json:"serverTime"`
	OK         bool                         `json:"ok,omitempty"`
	Changed    bool                         `json:"changed,omitempty"`
}

var errBulletinsChanged = errors.New("公告已变化，请重新查看")

func (c *Core) matchesBulletinsLocked(p AnnouncementQuery) bool {
	b := c.currentBulletinsLocked()
	return p.DeviceID != "" && p.DeviceID == c.cfg.DeviceID && b != nil && b.HasAnnouncements && p.Version != "" && b.Version == p.Version
}

// Only opening a list/detail or explicitly reading/dismissing a notice goes
// here. Never let a window choose the host, path or account to authenticate.
func (c *Core) announcementRequest(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p AnnouncementQuery
	read := method == "announcement_read"
	if json.Unmarshal(raw, &p) != nil {
		return nil, errBulletinsChanged
	}
	c.mu.Lock()
	if !c.matchesBulletinsLocked(p) {
		c.mu.Unlock()
		return nil, errBulletinsChanged
	}
	gen, server := c.identityGen, c.cfg.ServerURL
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p.Read = read
	reply, err := fetchAnnouncements(ctx, hc, server, p)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if gen != c.identityGen || !c.matchesBulletinsLocked(p) {
		c.mu.Unlock()
		return nil, errBulletinsChanged
	}
	if read {
		c.bulletins.data = c.bulletins.reads.Record(c.stateRefreshSeq, c.bulletins.data, p)
	}
	c.mu.Unlock()
	if read {
		c.publishSnapshot()
	}
	return reply, nil
}

type bulletinKey struct {
	id       string
	revision int64
}

// BulletinReads filters only matching revisions from state requests already
// in flight when a receipt succeeds. It belongs to one login and is used
// under the same lock as the snapshot, also by the idle Mac helper.
type BulletinReads map[bulletinKey]uint64

func (r *BulletinReads) Record(seq uint64, b *Bulletins, p AnnouncementQuery) *Bulletins {
	if *r == nil {
		*r = make(BulletinReads)
	}
	(*r)[bulletinKey{p.ID, p.Revision}] = seq
	return r.Apply(0, b) // only an accepted state response retires receipts
}

func (r BulletinReads) Apply(seq uint64, b *Bulletins) *Bulletins {
	for k, last := range r {
		if last < seq {
			delete(r, k)
		}
	}
	if b == nil || len(r) == 0 {
		return b
	}
	next := *b
	next.Banners = slices.DeleteFunc(slices.Clone(b.Banners), func(row banner) bool {
		_, read := r[bulletinKey{row.ID, row.Revision}]
		return row.Kind == "announcement" && read
	})
	return &next
}

// InspectAnnouncements is for a Mac without a running Core. Its helper
// reads the configured destination and compares it with the window's
// identity, never starting a session or making an extra state request.
func InspectAnnouncements(ctx context.Context, dir string, p AnnouncementQuery) (any, error) {
	c := loadCore(dir, nil)
	if _, err := ValidateServerURL(c.cfg.ServerURL, c.cfg.InsecureLocal); err != nil || p.DeviceID == "" || p.DeviceID != c.cfg.DeviceID || p.ServerURL != c.cfg.ServerURL {
		return nil, errBulletinsChanged
	}
	hc, _, err := c.buildClientLocked()
	if err != nil {
		return nil, err
	}
	return fetchAnnouncements(ctx, hc, c.cfg.ServerURL, p)
}

func fetchAnnouncements(ctx context.Context, hc *http.Client, server string, p AnnouncementQuery) (any, error) {
	defer hc.CloseIdleConnections()
	read := p.Read
	if len(p.ID) > 100 || read && (p.ID == "" || p.Revision < 1) {
		return nil, errBulletinsChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := strings.TrimSuffix(server, "/") + "/agent/v1/announcements"
	verb := http.MethodGet
	var body io.Reader
	if read {
		verb, endpoint = http.MethodPost, endpoint+"/read"
		data, _ := json.Marshal(map[string]any{"id": p.ID, "revision": p.Revision})
		body = bytes.NewReader(data)
	} else if p.ID != "" {
		endpoint += "?id=" + url.QueryEscape(p.ID)
	}
	req, err := http.NewRequestWithContext(ctx, verb, endpoint, body)
	if err != nil {
		return nil, errBulletinsChanged
	}
	announce(req)
	if read {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := hc.Do(req)
	unavailable := errors.New("公告同步失败，请稍后重试")
	if err != nil {
		return nil, unavailable
	}
	defer res.Body.Close()
	if res.StatusCode == 404 || res.StatusCode == 409 {
		if !read {
			return announcementReply{Changed: true}, nil
		}
		return nil, errBulletinsChanged
	}
	if res.StatusCode != 200 {
		return nil, unavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	var reply announcementReply
	if err != nil || len(data) > 2<<20 || json.Unmarshal(data, &reply) != nil || read && !reply.OK || !read && (reply.Items == nil || reply.ServerTime.IsZero()) {
		return nil, unavailable
	}
	if read {
		return announcementReply{OK: true}, nil
	}
	return announcementReply{Items: boundHistory(reply.Items), ServerTime: reply.ServerTime}, nil
}
