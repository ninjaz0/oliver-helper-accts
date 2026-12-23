package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ClientUpdates is the decision of the administrator about the desktop client.
// Without any, nobody is asked to update and no version is refused.
type ClientUpdates struct {
	// All is the build that every computer has to run, 0 for none.
	All   int   `json:"all"`
	AllAt int64 `json:"allAt,omitempty"`
	// Prev was All before, for when a release has to be held back.
	Prev int `json:"prev,omitempty"`
	// Test is the build for the computers of the testers only.
	Test    int      `json:"test,omitempty"`
	TestAt  int64    `json:"testAt,omitempty"`
	Testers []string `json:"testers"`
	// Held is a build that was pushed and then held back, and why.
	Held    int    `json:"held,omitempty"`
	HeldWhy string `json:"heldWhy,omitempty"`
	// BlockLegacy refuses hosting to versions before the first one that updates
	// itself. They do not say which version they are.
	BlockLegacy bool `json:"blockLegacy,omitempty"`
}

const clientUpdatesKey = "client_updates"

// Target returns the build for the computers of a user and since when.
func (c ClientUpdates) Target(tenant string) (build int, since int64) {
	if c.Test > c.All && slices.Contains(c.Testers, tenant) {
		return c.Test, c.TestAt
	}
	return c.All, c.AllAt
}

func readClientUpdates(q interface {
	QueryRow(string, ...any) *sql.Row
}) (ClientUpdates, error) {
	out := ClientUpdates{Testers: []string{}}
	var raw string
	err := q.QueryRow(`SELECT value FROM meta WHERE key=?`, clientUpdatesKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &out)
	}
	if out.Testers == nil {
		out.Testers = []string{}
	}
	return out, err
}

func (s *Store) ClientUpdates() (ClientUpdates, error) { return readClientUpdates(s.db) }

// changeClientUpdates applies one decision and writes down who made it.
func (s *Store) changeClientUpdates(actor, action, detail string, change func(*sql.Tx, *ClientUpdates) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c, err := readClientUpdates(tx)
	if err != nil {
		return err
	}
	if err := change(tx, &c); err != nil {
		return err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := setMetaTx(tx, clientUpdatesKey, string(raw)); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, "", actor, action, "settings", clientUpdatesKey, detail, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// PushClientTest asks the computers of the testers to update.
func (s *Store) PushClientTest(build int, version, actor string) error {
	return s.changeClientUpdates(actor, "client_update.test", fmt.Sprintf("推送 v%s（构建 %d）给试用用户", version, build), func(_ *sql.Tx, c *ClientUpdates) error {
		if build <= c.All || build < c.Test {
			return fmt.Errorf("%w: 只能推送更新的版本", ErrInvalid)
		}
		if len(c.Testers) == 0 {
			return fmt.Errorf("%w: 请先选择试用用户", ErrInvalid)
		}
		c.Test, c.TestAt = build, s.Now().Unix()
		if c.Held == build {
			c.Held, c.HeldWhy = 0, ""
		}
		return nil
	})
}

// PushClientAll asks everybody to update. Somebody must have tried it first.
func (s *Store) PushClientAll(build int, version, actor string) error {
	return s.changeClientUpdates(actor, "client_update.all", fmt.Sprintf("推送 v%s（构建 %d）给所有用户", version, build), func(tx *sql.Tx, c *ClientUpdates) error {
		if build <= c.All {
			return fmt.Errorf("%w: 只能推送更新的版本", ErrInvalid)
		}
		if c.Test != build {
			return fmt.Errorf("%w: 请先推送给试用用户", ErrInvalid)
		}
		var tried int
		if err := tx.QueryRow(`SELECT count(*) FROM client_devices WHERE result='updated' AND result_build=?`, build).Scan(&tried); err != nil {
			return err
		}
		if tried == 0 {
			return fmt.Errorf("%w: 还没有试用电脑成功更新到这个版本", ErrInvalid)
		}
		c.Prev, c.All, c.AllAt = c.All, build, s.Now().Unix()
		c.Test, c.TestAt, c.Held, c.HeldWhy = 0, 0, 0, ""
		return nil
	})
}

// HoldClientUpdate stops the last push. Computers that have updated stay as they
// are, the others may go on with what they have.
func (s *Store) HoldClientUpdate(why, actor string) error {
	return s.changeClientUpdates(actor, "client_update.hold", "暂停推送客户端更新："+why, func(_ *sql.Tx, c *ClientUpdates) error { return c.hold(why) })
}

func (c *ClientUpdates) hold(why string) error {
	switch {
	case c.Test > c.All:
		c.Held, c.Test, c.TestAt = c.Test, 0, 0
	case c.All > 0 && c.Held != c.All:
		c.Held, c.All, c.Prev = c.All, c.Prev, 0
	default:
		return fmt.Errorf("%w: 没有正在推送的版本", ErrInvalid)
	}
	c.HeldWhy = why
	return nil
}

func (s *Store) SetClientTesters(tenants []string, actor string) error {
	return s.changeClientUpdates(actor, "client_update.testers", fmt.Sprintf("客户端更新的试用用户改为 %d 个", len(tenants)), func(tx *sql.Tx, c *ClientUpdates) error {
		seen := map[string]bool{}
		c.Testers = []string{}
		for _, id := range tenants {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM tenants WHERE id=?`, id).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("%w: 试用名单里有不存在的用户", ErrInvalid)
			}
			if !seen[id] {
				seen[id] = true
				c.Testers = append(c.Testers, id)
			}
		}
		return nil
	})
}

func (s *Store) BlockLegacyClients(block bool, actor string) error {
	detail := "恢复允许不能自动更新的旧版客户端"
	if block {
		detail = "停用不能自动更新的旧版客户端"
	}
	return s.changeClientUpdates(actor, "client_update.legacy", detail, func(_ *sql.Tx, c *ClientUpdates) error { c.BlockLegacy = block; return nil })
}

// ClientDevice is what a computer says about its program.
type ClientDevice struct {
	TenantID      string `json:"-"`
	Build         int    `json:"build"`
	Platform      string `json:"platform"`
	UpdatesItself bool   `json:"updatesItself"`
	SeenAt        int64  `json:"seenAt"`
	Result        string `json:"result,omitempty"`
	ResultBuild   int    `json:"resultBuild,omitempty"`
	ResultFrom    int    `json:"resultFrom,omitempty"`
	Reason        string `json:"reason,omitempty"`
	ResultAt      int64  `json:"resultAt,omitempty"`
}

// SawClient remembers the program of a computer. The same news is written again
// only once an hour.
func (s *Store) SawClient(device string, build int, platform string, updatesItself bool) error {
	now := s.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO client_devices(device_id,build,platform,updates_itself,seen_at) VALUES(?1,?2,?3,?4,?5)
 ON CONFLICT(device_id) DO UPDATE SET build=?2,platform=?3,updates_itself=?4,seen_at=?5
 WHERE build<>?2 OR platform<>?3 OR updates_itself<>?4 OR seen_at<?5-3600 OR seen_at>?5`, device, build, platform, updatesItself, now)
	return err
}

func (s *Store) ClientDevice(device string) (ClientDevice, error) {
	var d ClientDevice
	err := s.db.QueryRow(`SELECT d.tenant_id,c.build,c.platform,c.updates_itself,c.seen_at,c.result,c.result_build,c.result_from,c.reason,c.result_at
 FROM client_devices c JOIN devices d ON d.id=c.device_id WHERE c.device_id=?`, device).
		Scan(&d.TenantID, &d.Build, &d.Platform, &d.UpdatesItself, &d.SeenAt, &d.Result, &d.ResultBuild, &d.ResultFrom, &d.Reason, &d.ResultAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ClientDevice{}, nil
	}
	return d, err
}

const (
	// A release is held back by itself once so many computers went back to the
	// old version, if they are also that share of all that tried.
	holdAfterUndone = 3
	holdShare       = 10 // percent
)

// ReportClientUpdate stores the result of an update. It reports true if the
// release was held back because of it.
func (s *Store) ReportClientUpdate(device, result string, from, build int, reason string) (held bool, err error) {
	if result != "updated" && result != "undone" && result != "failed" || build <= 0 || build > 65535 || from < 0 || from > 65535 {
		return false, ErrInvalid
	}
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	now := s.Now().Unix()
	if _, err := s.db.Exec(`INSERT INTO client_devices(device_id,seen_at,result,result_build,result_from,reason,result_at) VALUES(?1,?2,?3,?4,?5,?6,?2)
 ON CONFLICT(device_id) DO UPDATE SET seen_at=?2,result=?3,result_build=?4,result_from=?5,reason=?6,result_at=?2`, device, now, result, build, from, reason); err != nil {
		return false, err
	}
	if result != "undone" {
		return false, nil
	}
	c, err := s.ClientUpdates()
	if err != nil || build != c.All && build != c.Test {
		return false, err
	}
	var undone, tried int
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(result='undone'),0),count(*) FROM client_devices WHERE result_build=? AND result IN ('undone','updated')`, build).Scan(&undone, &tried); err != nil {
		return false, err
	}
	if undone < holdAfterUndone || undone*100 < tried*holdShare {
		return false, nil
	}
	why := fmt.Sprintf("%d 台电脑更新后无法启动，已自动暂停", undone)
	err = s.changeClientUpdates("system", "client_update.hold", fmt.Sprintf("构建 %d：%s", build, why), func(_ *sql.Tx, c *ClientUpdates) error {
		if build != c.All && build != c.Test {
			return ErrConflict
		}
		return c.hold(why)
	})
	if errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) {
		return false, nil
	}
	return err == nil, err
}

// ClientOverviewRow is one computer in the console.
type ClientOverviewRow struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	TenantID   string `json:"tenantId"`
	TenantName string `json:"tenantName"`
	OS         string `json:"os"`
	LastSeenAt int64  `json:"lastSeenAt"`
	ClientDevice
}

// ClientOverview lists the computers that were in touch since a time.
func (s *Store) ClientOverview(since time.Time) ([]ClientOverviewRow, error) {
	rows, err := s.db.Query(`SELECT d.id,d.name,t.id,COALESCE(NULLIF(t.name,''),t.username),d.os,MAX(COALESCE(d.last_seen_at,0),COALESCE(d.last_client_seen_at,0),COALESCE(c.seen_at,0)) AS seen,
 COALESCE(c.build,0),COALESCE(c.platform,''),COALESCE(c.updates_itself,0),COALESCE(c.seen_at,0),COALESCE(c.result,''),COALESCE(c.result_build,0),COALESCE(c.result_from,0),COALESCE(c.reason,''),COALESCE(c.result_at,0)
 FROM devices d JOIN tenants t ON t.id=d.tenant_id LEFT JOIN client_devices c ON c.device_id=d.id
 WHERE d.status='active' AND d.os IN ('darwin','windows') AND seen>=? ORDER BY seen DESC LIMIT 2000`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClientOverviewRow{}
	for rows.Next() {
		var r ClientOverviewRow
		if err := rows.Scan(&r.DeviceID, &r.DeviceName, &r.TenantID, &r.TenantName, &r.OS, &r.LastSeenAt,
			&r.Build, &r.Platform, &r.UpdatesItself, &r.SeenAt, &r.Result, &r.ResultBuild, &r.ResultFrom, &r.Reason, &r.ResultAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
