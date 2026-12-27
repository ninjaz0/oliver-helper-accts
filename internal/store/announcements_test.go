package store

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestAnnouncementDeliveryAndAudiences(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1800000000, 0).UTC()
	s.SetClock(func() time.Time { return now })
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`INSERT INTO tenants(id,name,insider,created_at) VALUES('x','甲',1,0),('y','乙',0,0)`)
	exec(`INSERT INTO shop_products(id,name,price,effect,created_at,updated_at) VALUES('p','月卡',1,'exclusive',0,0)`)
	exec(`INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,ends_at,idem)
 VALUES('o','y','p','月卡','exclusive_renew','plus',1,0,1,0,'active',0,?,'i')`, now.Unix()+120)
	create := func(audience string, ids ...string) AnnouncementInput {
		in := AnnouncementInput{Announcement: Announcement{Level: "normal", Title: audience, StartsAt: now.Add(time.Minute), ExpiresAt: now.Add(time.Hour)}, Audience: audience, Recipients: ids, RequestID: NewID("request")}
		for range 2 {
			if err := s.ChangeAnnouncement("create", in, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		in.Title = "other"
		if err := s.ChangeAnnouncement("create", in, "admin"); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		return in
	}
	for _, a := range []string{"all", "insiders", "plus", "pro", "paid"} {
		create(a)
	}
	create("selected", "x", "x")
	summary := func(id string, n int) AnnouncementSummary {
		t.Helper()
		v, err := s.AnnouncementSummary(id)
		if err != nil || v.Unread != n {
			t.Fatal(id, v, err)
		}
		return v
	}
	if summary("x", 0).History || count("SELECT count(*) FROM audit_logs WHERE action='announcement.create'") != 6 {
		t.Fatal("early delivery or duplicate create")
	}
	now = now.Add(time.Minute)
	summary("x", 3)
	summary("y", 3)
	check := func(id, want string) {
		t.Helper()
		rows, err := s.ReceivedAnnouncements(id, "")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range rows {
			got = append(got, a.Title)
		}
		if strings.Join(got, ",") != want {
			t.Fatal(got, want)
		}
	}
	check("x", "selected,insiders,all")
	check("y", "paid,plus,all")
	writes := count("SELECT total_changes()")
	summary("y", 3)
	before := summary("x", 3)
	a := before.Current
	if writes != count("SELECT total_changes()") {
		t.Fatal("repeated state wrote to database")
	}
	if err := s.ReadAnnouncement("y", a.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := s.ReadAnnouncement("x", a.ID, 1); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if v := summary("x", 2).Version; v == "" || v != before.Version {
		t.Fatal("reading changed content version")
	}
	rows, err := s.AdminAnnouncements(0)
	if err != nil || len(rows) != 6 || rows[0].Reads != 1 || rows[0].ID != a.ID {
		t.Fatal(rows, err)
	}
	edit := rows[0].AnnouncementInput
	edit.Title = "更正"
	if err := s.ChangeAnnouncement("edit", edit, "admin"); err != nil {
		t.Fatal(err)
	}
	if summary("x", 2).Version == before.Version {
		t.Fatal("edit did not invalidate detail")
	}
	if err := s.ReadAnnouncement("x", a.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.ChangeAnnouncement("withdraw", edit, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	edit.Revision++
	if err := s.ChangeAnnouncement("withdraw", edit, "admin"); err != nil {
		t.Fatal(err)
	}
	check("x", "insiders,all")
	exec("UPDATE tenants SET status='suspended' WHERE id='x'")
	check("x", "")
	summary("x", 0)
	exec("UPDATE shop_orders SET plan='pro'")
	check("y", "paid,pro,all")
	now = now.Add(time.Minute)
	check("y", "all")
	// An aftersale freezes remaining service, including when the original
	// end date has passed and a replacement card is pending.
	exec("UPDATE shop_orders SET status='aftersale', paused_at=ends_at-30, reissue=1")
	check("y", "paid,pro,all")
	summary("y", 3)
	now = now.Add(58 * time.Minute)
	check("y", "paid,pro,all")
	exec("UPDATE shop_orders SET status='refunded'")
	check("y", "all")
	if !summary("y", 0).History {
		t.Fatal("natural expiry lost history")
	}
	exec(`INSERT INTO tenants(id,name,created_at) VALUES('z','丙',0)`)
	check("z", "")
	now = now.Add(30 * 24 * time.Hour)
	check("y", "")
	if summary("y", 0).History {
		t.Fatal("old history retained")
	}
}

func TestAnnouncementUpgradeAndValidation(t *testing.T) {
	v, _ := vault.New(make([]byte, 32))
	file := filepath.Join(t.TempDir(), "db")
	open := func() *Store {
		s, err := Open(file, v)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if _, err := s.db.Exec("DROP TABLE announcement_receipts; DROP TABLE announcements; DROP TABLE openai_status_settings"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	in := AnnouncementInput{Announcement: Announcement{Title: "标题", Level: "normal", ExpiresAt: s.Now().Add(time.Hour)}, Audience: "all", RequestID: NewID("req")}
	for _, link := range []string{"http://example.com", "https://user@example.com", "javascript:void(0)", "https:///path", "https://a.test/\nb", "https://a.test/\\path"} {
		in.Link = link
		if err := s.ChangeAnnouncement("create", in, "admin"); !errors.Is(err, ErrInvalid) {
			t.Fatal(link, err)
		}
	}
	in.Link = "https://example.com/path?q=1"
	if err := s.ChangeAnnouncement("create", in, "admin"); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 700 {
		t.Fatal(version, err)
	}
}

func TestAnnouncementScheduledChanges(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1800000000, 0).UTC()
	s.SetClock(func() time.Time { return now })
	if _, err := s.db.Exec("INSERT INTO tenants(id,name,created_at) VALUES('customer','林',0)"); err != nil {
		t.Fatal(err)
	}
	in := AnnouncementInput{Announcement: Announcement{Title: "定时", Level: "normal", StartsAt: now.Add(time.Hour), ExpiresAt: now.Add(2 * time.Hour)}, Audience: "all", RequestID: NewID("req")}
	change := func(action string, a AnnouncementInput, want error) {
		t.Helper()
		if err := s.ChangeAnnouncement(action, a, "admin"); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", action, err, want)
		}
	}
	invalid := in
	invalid.ExpiresAt = in.StartsAt
	change("create", invalid, ErrInvalid)
	invalid = in
	invalid.Title = strings.Repeat("字", 41)
	change("create", invalid, ErrInvalid)
	invalid = in
	invalid.Audience, invalid.Recipients = "selected", []string{"unknown"}
	change("create", invalid, ErrInvalid)
	change("create", in, nil)
	rows, err := s.AdminAnnouncements(0)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	edit := rows[0].AnnouncementInput
	edit.Level = "important"
	edit.Audience, edit.Recipients = "selected", []string{"customer"}
	edit.StartsAt = now.Add(30 * time.Minute)
	change("edit", edit, nil)
	edit.Revision++
	change("withdraw", edit, nil)
	change("create", in, nil) // A lost reply must not bring a cancelled item back.
	in.RequestID = NewID("req")
	change("create", in, nil)
	now = in.StartsAt
	v, err := s.AnnouncementSummary("customer")
	if err != nil || v.Unread != 1 || v.Current.ID == edit.ID {
		t.Fatal(v, err)
	}
	in.ID, in.Revision = v.Current.ID, 1
	in.Audience = "insiders"
	change("edit", in, ErrConflict)
	in.Audience = "all"
	in.ExpiresAt = in.ExpiresAt.Add(time.Second)
	change("edit", in, ErrConflict)
	now = now.Add(time.Hour)
	change("withdraw", in, ErrConflict)
}

func TestAnnouncementAuditAndBody(t *testing.T) {
	s := openTestStore(t)
	in := AnnouncementInput{Announcement: Announcement{Title: "原题", Body: "原文\t第一行\r\n第二行", Level: "normal", ExpiresAt: s.Now().Add(time.Hour)}, Audience: "all", RequestID: NewID("req")}
	if err := s.ChangeAnnouncement("create", in, "admin"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.AdminAnnouncements(0)
	if err != nil || len(rows) != 1 || rows[0].Body != "原文 第一行\n第二行" {
		t.Fatal(rows, err)
	}
	edit := rows[0].AnnouncementInput
	edit.Title, edit.Body = "新题", strings.Repeat("字", 270)+" ?code=demo 改过的正文"
	if err := s.ChangeAnnouncement("edit", edit, "admin"); err != nil {
		t.Fatal(err)
	}
	edit.Revision++
	if err := s.ChangeAnnouncement("withdraw", AnnouncementInput{Announcement: Announcement{ID: edit.ID, Revision: edit.Revision}}, "admin"); err != nil {
		t.Fatal(err)
	}
	logs, n, err := s.AuditLogsPage(HistoryFilter{TargetType: "announcement"})
	if err != nil || n != 3 || len(logs) != 3 {
		t.Fatal(logs, n, err)
	}
	if strings.Contains(logs[1].Detail, "?code=demo") {
		t.Fatal("audit detail did not redact the query value")
	}
	for i, want := range [][]string{{"新题"}, {"原题", "原文 第一行", "第二行", "新题", "改过的正文"}, {"原题", "原文 第一行"}} {
		for _, part := range want {
			if !strings.Contains(logs[i].Detail, part) {
				t.Errorf("missing %q in %q", part, logs[i].Detail)
			}
		}
	}
}

func TestAnnouncementLinkOnlyAudit(t *testing.T) {
	s := openTestStore(t)
	const first = "https://example.org/old?code=demo"
	const next = "https://example.org/new?lang=zh"
	in := AnnouncementInput{Announcement: Announcement{Title: "维护", Body: "详情见链接", Link: first, Level: "normal", ExpiresAt: s.Now().Add(time.Hour)}, Audience: "all", RequestID: NewID("req")}
	if err := s.ChangeAnnouncement("create", in, "admin"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.AdminAnnouncements(0)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	edit := rows[0].AnnouncementInput
	for _, link := range []string{next, ""} {
		edit.Link = link
		if err := s.ChangeAnnouncement("edit", edit, "admin"); err != nil {
			t.Fatal(err)
		}
		edit.Revision++
	}
	logs, n, err := s.AuditLogsPage(HistoryFilter{TargetType: "announcement"})
	if err != nil || n != 3 || len(logs) != 3 {
		t.Fatal(logs, n, err)
	}
	if !strings.Contains(logs[2].Detail, "https://example.org/old") || strings.Contains(logs[2].Detail, "code=demo") {
		t.Fatal("missing or unredacted link on create", logs[2].Detail)
	}
	before, after, ok := strings.Cut(logs[1].Detail, "修改后")
	if !ok || !strings.Contains(before, "https://example.org/old") || strings.Contains(before, "code=demo") || !strings.Contains(after, next) {
		t.Fatal("missing or unredacted link change", logs[1].Detail)
	}
	before, after, ok = strings.Cut(logs[0].Detail, "修改后")
	if !ok || !strings.Contains(before, "链接已更改") || !strings.Contains(before, next) || strings.Contains(after, next) {
		t.Fatal("missing link removal", logs[0].Detail)
	}
}
