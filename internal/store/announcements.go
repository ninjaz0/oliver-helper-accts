package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/redact"
)

const announcementSchema = `
CREATE TABLE IF NOT EXISTS announcements (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE, revision INTEGER NOT NULL,
 request_id TEXT NOT NULL UNIQUE, request_hash TEXT NOT NULL,
 title TEXT NOT NULL, body TEXT NOT NULL, link TEXT NOT NULL, level TEXT NOT NULL,
 audience TEXT NOT NULL, recipients TEXT NOT NULL,
 starts INTEGER NOT NULL, expires INTEGER NOT NULL, withdrawn INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS announcements_live ON announcements(expires) WHERE withdrawn=0;
CREATE TABLE IF NOT EXISTS announcement_receipts (
 announcement_id TEXT NOT NULL REFERENCES announcements(id),
 tenant_id TEXT NOT NULL,
 received INTEGER NOT NULL, seen INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY (announcement_id, tenant_id)
);`

// Only Announcement goes to recipients. The audience and read counts stay in the console.
type Announcement struct {
	ID        string    `json:"id"`
	Revision  int64     `json:"revision"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Link      string    `json:"link"`
	Level     string    `json:"level"`
	StartsAt  time.Time `json:"startsAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type AnnouncementInput struct {
	Announcement
	Audience   string   `json:"audience"`
	Recipients []string `json:"recipients,omitempty"`
	RequestID  string   `json:"requestId,omitempty"`
}
type AdminAnnouncement struct {
	AnnouncementInput
	WithdrawnAt *time.Time `json:"withdrawnAt,omitempty"`
	Reads       int        `json:"reads"`
}

func badAnnouncement(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

func unsafeText(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029'
}
func (in *AnnouncementInput) validate() error {
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\t", " ").Replace(in.Body))
	in.Link = strings.TrimSpace(in.Link)
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 40 || strings.IndexFunc(in.Title, unsafeText) >= 0 {
		return badAnnouncement("请填写一行标题，最多 40 字")
	}
	if utf8.RuneCountInString(in.Body) > 300 || strings.IndexFunc(strings.ReplaceAll(in.Body, "\n", ""), unsafeText) >= 0 {
		return badAnnouncement("正文最多 300 字，请使用纯文本")
	}
	if in.Link != "" {
		u, err := url.Parse(in.Link)
		if err != nil || len(in.Link) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(in.Link, "\\") || strings.IndexFunc(in.Link, func(r rune) bool { return unsafeText(r) || unicode.IsSpace(r) }) >= 0 {
			return badAnnouncement("请填写完整的 HTTPS 链接或清空")
		}
	}
	if in.Level != "normal" && in.Level != "important" {
		return badAnnouncement("请选择公告级别")
	}
	switch in.Audience {
	case "all", "insiders", "plus", "pro", "paid":
		if len(in.Recipients) != 0 {
			return ErrInvalid
		}
	case "selected":
		if len(in.Recipients) == 0 || len(in.Recipients) > 100 {
			return badAnnouncement("请选择 1 至 100 位用户")
		}
		in.Recipients = slices.Clone(in.Recipients)
		slices.Sort(in.Recipients)
		in.Recipients = slices.Compact(in.Recipients)
	default:
		return badAnnouncement("请选择收件人")
	}
	return nil
}

const announcementFields = `a.id,a.revision,a.title,a.body,a.link,a.level,a.starts,a.expires`
const adminFields = announcementFields + `,a.audience,a.recipients,a.withdrawn,
 (SELECT count(*) FROM announcement_receipts r WHERE r.announcement_id=a.id AND r.seen>0)`

func scanAdminAnnouncement(row interface{ Scan(...any) error }) (AdminAnnouncement, error) {
	var a AdminAnnouncement
	var starts, expires, withdrawn int64
	var ids string
	err := row.Scan(&a.ID, &a.Revision, &a.Title, &a.Body, &a.Link, &a.Level, &starts, &expires, &a.Audience, &ids, &withdrawn, &a.Reads)
	if err != nil {
		return a, err
	}
	a.StartsAt = time.Unix(starts, 0).UTC()
	a.ExpiresAt = time.Unix(expires, 0).UTC()
	if withdrawn != 0 {
		t := time.Unix(withdrawn, 0).UTC()
		a.WithdrawnAt = &t
	}
	return a, json.Unmarshal([]byte(ids), &a.Recipients)
}

func (s *Store) AdminAnnouncements(offset int) ([]AdminAnnouncement, error) {
	now := s.Now().Unix()
	rows, err := s.db.Query(`SELECT `+adminFields+` FROM announcements a ORDER BY
 CASE WHEN withdrawn>0 OR expires<=?1 THEN 2 WHEN starts>?1 THEN 1 ELSE 0 END,
 CASE WHEN starts>?1 AND withdrawn=0 THEN starts END, starts DESC,seq DESC LIMIT 51 OFFSET ?2`, now, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminAnnouncement{}
	for rows.Next() {
		a, err := scanAdminAnnouncement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

var errAnnouncementChanged = fmt.Errorf("%w: 公告已变化，请刷新后重试", ErrConflict)

func (a Announcement) auditDetail() string {
	detail := "《" + a.Title + "》"
	if a.Body != "" {
		detail += "\n" + a.Body
	}
	if a.Link != "" {
		detail += "\n链接 " + redact.Text(a.Link)
	}
	return detail
}

// Revision check, schedule boundary and audit share one write transaction.
// The creation key survives edits and withdrawal, including a lost first reply.
func (s *Store) ChangeAnnouncement(action string, in AnnouncementInput, actor string) error {
	if action != "withdraw" {
		if err := in.validate(); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var old AdminAnnouncement
	var hash string
	switch action {
	case "create":
		if in.ID != "" || in.Revision != 0 || len(in.RequestID) < 16 || len(in.RequestID) > 100 {
			return ErrInvalid
		}
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		hash = HashSHA256(string(raw))
		var prev string
		err = tx.QueryRow("SELECT request_hash FROM announcements WHERE request_id=?", in.RequestID).Scan(&prev)
		if err == nil {
			if prev != hash {
				return errAnnouncementChanged
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		in.ID = NewID("ann")
	case "edit", "withdraw":
		old, err = scanAdminAnnouncement(tx.QueryRow("SELECT "+adminFields+" FROM announcements a WHERE a.id=?", in.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if old.Revision != in.Revision || old.WithdrawnAt != nil || old.ExpiresAt.Unix() <= now {
			return errAnnouncementChanged
		}
	default:
		return ErrInvalid
	}
	if action == "withdraw" {
		_, err = tx.Exec("UPDATE announcements SET withdrawn=?,revision=revision+1 WHERE id=?", now, in.ID)
	} else {
		starts, expires := in.StartsAt.Unix(), in.ExpiresAt.Unix()
		if in.StartsAt.IsZero() {
			starts = now
		}
		active := action == "edit" && old.StartsAt.Unix() <= now
		if active {
			if starts != old.StartsAt.Unix() || expires != old.ExpiresAt.Unix() || in.Level != old.Level || in.Audience != old.Audience || !slices.Equal(in.Recipients, old.Recipients) {
				return errAnnouncementChanged
			}
		} else if starts < now || expires <= starts || in.ExpiresAt.Year() > 9999 {
			return badAnnouncement("发布时间不能早于现在，撤下时间要晚于发布")
		}
		ids, _ := json.Marshal(in.Recipients)
		if in.Audience == "selected" && !active {
			var n int
			if err = tx.QueryRow(`SELECT count(*) FROM tenants WHERE status='active' AND id IN (SELECT value FROM json_each(?))`, string(ids)).Scan(&n); err != nil {
				return err
			}
			if n != len(in.Recipients) {
				return badAnnouncement("所选用户已变化，请重新选择")
			}
		}
		if action == "create" {
			_, err = tx.Exec(`INSERT INTO announcements(id,revision,request_id,request_hash,title,body,link,level,audience,recipients,starts,expires) VALUES(?,1,?,?,?,?,?,?,?,?,?,?)`, in.ID, in.RequestID, hash, in.Title, in.Body, in.Link, in.Level, in.Audience, string(ids), starts, expires)
		} else {
			_, err = tx.Exec(`UPDATE announcements SET revision=revision+1,title=?,body=?,link=?,level=?,audience=?,recipients=?,starts=?,expires=? WHERE id=?`, in.Title, in.Body, in.Link, in.Level, in.Audience, string(ids), starts, expires, in.ID)
		}
	}
	if err != nil {
		return err
	}
	var detail string
	switch action {
	case "create":
		detail = in.auditDetail()
	case "edit":
		detail = "修改前" + old.auditDetail() + "\n修改后" + in.auditDetail()
		if old.Link != in.Link {
			// Two links can look identical after their query values are redacted.
			detail = "链接已更改\n" + detail
		}
	case "withdraw":
		detail = old.Title
	}
	if err = s.recordAuditTx(tx, "", actor, "announcement."+action, "announcement", in.ID, detail, now); err != nil {
		return err
	}
	return tx.Commit()
}

// All recipient reads and acknowledgements apply the same live audience test.
// Never infer a purchase from a tenant's label or a product's current price.
const eligibleAnnouncements = `
 FROM announcements a JOIN tenants t ON t.id=?1 AND t.status='active'
 LEFT JOIN announcement_receipts r ON r.announcement_id=a.id AND r.tenant_id=t.id
 WHERE a.withdrawn=0 AND a.starts<=?2 AND a.expires>?2-2592000
 AND (a.expires>?2 OR (r.received IS NOT NULL AND a.starts>?2-2592000))
 AND CASE a.audience
 WHEN 'all' THEN 1
 WHEN 'insiders' THEN t.insider
 WHEN 'selected' THEN EXISTS(SELECT 1 FROM json_each(a.recipients) WHERE value=t.id)
 ELSE EXISTS(SELECT 1 FROM shop_orders o WHERE o.tenant_id=t.id
 AND ((o.status='active' AND o.ends_at>?2) OR o.status='aftersale')
 AND o.effect IN ('exclusive','exclusive_renew') AND o.plan IN ('plus','pro') AND (a.audience='paid' OR o.plan=a.audience))
 END`

type AnnouncementSummary struct {
	Current    *Announcement
	Unread     int
	History    bool
	Version    string
	ReceiptErr error // Recording delivery is best effort. The read remains valid.
}

func (s *Store) AnnouncementSummary(tenant string) (AnnouncementSummary, error) {
	var out AnnouncementSummary
	now := s.Now().Unix()
	rows, err := s.db.Query(`SELECT a.id,a.revision,a.level,a.title,a.expires,r.received IS NULL,COALESCE(r.seen,0)`+eligibleAnnouncements+`
 ORDER BY a.level='important' DESC,a.starts DESC,a.seq DESC`, tenant, now)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	// Invalidate open details on edits, withdrawal or loss of eligibility.
	// Reading a notice does not change its content.
	var version strings.Builder
	missing := false
	for rows.Next() {
		var a Announcement
		var expires, seen int64
		var first bool
		if err := rows.Scan(&a.ID, &a.Revision, &a.Level, &a.Title, &expires, &first, &seen); err != nil {
			return out, err
		}
		fmt.Fprintf(&version, "%s:%d;", a.ID, a.Revision)
		out.History = true
		missing = missing || first
		if seen == 0 && expires > now {
			out.Unread++
			if out.Current == nil {
				a.ExpiresAt = time.Unix(expires, 0).UTC()
				out.Current = &a
			}
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if out.History {
		out.Version = HashSHA256(version.String())[:32]
	}
	// The common state refresh is read-only. Only the first delivery batches
	// missing receipts. Recheck the audience and never overwrite concurrent reads.
	if missing {
		_, out.ReceiptErr = s.db.Exec(`INSERT INTO announcement_receipts(announcement_id,tenant_id,received)
 SELECT a.id,t.id,?2`+eligibleAnnouncements+` AND r.received IS NULL ON CONFLICT DO NOTHING`, tenant, now)
	}
	return out, nil
}

type ReceivedAnnouncement struct {
	Announcement
	Read bool `json:"read"`
}

func (s *Store) ReceivedAnnouncements(tenant, id string) ([]ReceivedAnnouncement, error) {
	rows, err := s.db.Query(`SELECT `+announcementFields+`,COALESCE(r.seen,0)>0`+eligibleAnnouncements+`
 AND (?3='' OR a.id=?3) ORDER BY a.expires>?2 DESC, COALESCE(r.seen,0)=0 DESC, a.level='important' DESC,a.starts DESC,a.seq DESC`, tenant, s.Now().Unix(), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReceivedAnnouncement{}
	for rows.Next() {
		var a ReceivedAnnouncement
		var starts, expires int64
		if err := rows.Scan(&a.ID, &a.Revision, &a.Title, &a.Body, &a.Link, &a.Level, &starts, &expires, &a.Read); err != nil {
			return nil, err
		}
		a.StartsAt = time.Unix(starts, 0).UTC()
		a.ExpiresAt = time.Unix(expires, 0).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ReadAnnouncement(tenant, id string, revision int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var current, seen int64
	err = tx.QueryRow("SELECT a.revision,COALESCE(r.seen,0)"+eligibleAnnouncements+" AND a.id=?3", tenant, now, id).Scan(&current, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if revision != current {
		return errAnnouncementChanged
	}
	if seen != 0 {
		return nil
	}
	_, err = tx.Exec(`INSERT INTO announcement_receipts(announcement_id,tenant_id,received,seen) VALUES(?,?,?,?)
 ON CONFLICT(announcement_id,tenant_id) DO UPDATE SET seen=excluded.seen`, id, tenant, now, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}
