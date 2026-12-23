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
	// Test is the build for the computers of insiders only.
	Test   int   `json:"test,omitempty"`
	TestAt int64 `json:"testAt,omitempty"`
	// Tested are the builds that insiders got and that are not for everybody yet.
	Tested []int `json:"tested,omitempty"`
	// Held is a build that was pushed and then held back, and why.
	Held    int    `json:"held,omitempty"`
	HeldWhy string `json:"heldWhy,omitempty"`
}

const clientUpdatesKey = "client_updates"

// Target returns the build for the computers of a user and since when.
func (c ClientUpdates) Target(insider bool) (build int, since int64) {
	if c.Test > c.All && insider {
		return c.Test, c.TestAt
	}
	return c.All, c.AllAt
}

// Beta reports whether a build has only been given to insiders so far.
func (c ClientUpdates) Beta(build int) bool { return build > c.All && slices.Contains(c.Tested, build) }

// IsInsider reports whether a user gets releases before the others. Nobody is,
// if there is no such user.
func (s *Store) IsInsider(tenant string) (bool, error) {
	var yes bool
	err := s.db.QueryRow(`SELECT insider FROM tenants WHERE id=?`, tenant).Scan(&yes)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return yes, err
}

func (s *Store) setInsiderTx(tx *sql.Tx, tenant string, want *bool, actor string, now int64) error {
	if want == nil {
		return nil
	}
	res, err := tx.Exec(`UPDATE tenants SET insider=?1 WHERE id=?2 AND insider<>?1`, *want, tenant)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.recordAuditTx(tx, tenant, actor, "tenant.insider", "tenant", tenant, map[bool]string{true: "设为内测用户", false: "取消内测用户"}[*want], now)
}

func readClientUpdates(q interface {
	QueryRow(string, ...any) *sql.Row
}) (ClientUpdates, error) {
	var out ClientUpdates
	var raw string
	err := q.QueryRow(`SELECT value FROM meta WHERE key=?`, clientUpdatesKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &out)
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

// PushClientTest asks the computers of insiders to update.
func (s *Store) PushClientTest(build int, version, actor string) error {
	return s.changeClientUpdates(actor, "client_update.test", fmt.Sprintf("推送测试版 v%s（构建 %d）给内测用户", version, build), func(tx *sql.Tx, c *ClientUpdates) error {
		if build <= c.All || build < c.Test {
			return fmt.Errorf("%w: 只能推送更新的版本", ErrInvalid)
		}
		n, err := countInsiders(tx)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: 还没有内测用户，请先在用户管理里勾选", ErrInvalid)
		}
		c.Test, c.TestAt = build, s.Now().Unix()
		if !slices.Contains(c.Tested, build) {
			c.Tested = append(c.Tested, build)
		}
		if c.Held == build {
			c.Held, c.HeldWhy = 0, ""
		}
		return nil
	})
}

func countInsiders(q queryRower) (n int, err error) {
	return n, q.QueryRow(`SELECT count(*) FROM tenants WHERE insider=1 AND status='active'`).Scan(&n)
}

func (s *Store) CountInsiders() (int, error) { return countInsiders(s.db) }

// ClientTrial is how a release did on one system.
type ClientTrial struct {
	OS string `json:"os"`
	// Computers of insiders that could take a release, lately in use.
	Computers int `json:"computers"`
	Updated   int `json:"updated"`
}

const clientLately = 30 * 24 * time.Hour

func clientTrials(q queryRower, build int, since int64) ([]ClientTrial, error) {
	out := []ClientTrial{{OS: "darwin"}, {OS: "windows"}}
	for i := range out {
		if err := q.QueryRow(`SELECT
 (SELECT count(*) FROM client_devices c JOIN devices d ON d.id=c.device_id JOIN tenants t ON t.id=d.tenant_id
  WHERE t.insider=1 AND t.status='active' AND d.status='active' AND c.build>0 AND c.seen_at>=? AND d.os=?),
 (SELECT count(*) FROM client_devices c JOIN devices d ON d.id=c.device_id WHERE c.result='updated' AND c.result_build=? AND d.os=?)`,
			since, out[i].OS, build, out[i].OS).Scan(&out[i].Computers, &out[i].Updated); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) ClientTrials(build int) ([]ClientTrial, error) {
	return clientTrials(s.db, build, s.Now().Add(-clientLately).Unix())
}

// PromoteClient makes the release that insiders have the one for everybody. It
// must have worked on each system that it is for. Only where no insider has such
// a computer may the administrator go on regardless.
func (s *Store) PromoteClient(build int, version string, systems []string, untested bool, actor string) error {
	detail := fmt.Sprintf("把 v%s（构建 %d）转为正式版，推送给所有用户", version, build)
	return s.changeClientUpdates(actor, "client_update.all", detail, func(tx *sql.Tx, c *ClientUpdates) error {
		if build <= c.All {
			return fmt.Errorf("%w: 只能推送更新的版本", ErrInvalid)
		}
		if c.Test != build {
			return fmt.Errorf("%w: 请先作为测试版推送给内测用户", ErrInvalid)
		}
		trials, err := clientTrials(tx, build, s.Now().Add(-clientLately).Unix())
		if err != nil {
			return err
		}
		for _, t := range trials {
			if t.Updated > 0 || !slices.Contains(systems, t.OS) {
				continue
			}
			name := map[string]string{"darwin": "Mac", "windows": "Windows"}[t.OS]
			if t.Computers > 0 {
				return fmt.Errorf("%w: 还没有 %s 电脑成功更新到这个测试版", ErrInvalid, name)
			}
			if !untested {
				return fmt.Errorf("%w: 内测用户没有能自动更新的 %s 电脑，请确认后再转为正式版", ErrInvalid, name)
			}
		}
		var worked bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM client_devices WHERE result='updated' AND result_build=?)`, build).Scan(&worked); err != nil {
			return err
		}
		if !worked {
			return fmt.Errorf("%w: 还没有电脑成功更新到这个测试版", ErrInvalid)
		}
		c.Prev, c.All, c.AllAt = c.All, build, s.Now().Unix()
		c.Test, c.TestAt, c.Held, c.HeldWhy = 0, 0, 0, ""
		c.Tested = slices.DeleteFunc(c.Tested, func(b int) bool { return b <= build })
		return nil
	})
}

// HoldClientUpdate stops the last push. Computers that have updated stay as they
// are, the others may go on with what they have.
func (s *Store) HoldClientUpdate(why, actor string) error {
	return s.changeClientUpdates(actor, "client_update.hold", "暂停推送客户端更新："+why, func(_ *sql.Tx, c *ClientUpdates) error { return c.hold(max(c.Test, c.All), why) })
}

// hold takes one build back. A test release and one for everybody may be on
// their way at the same time.
func (c *ClientUpdates) hold(build int, why string) error {
	switch {
	case build > 0 && build == c.Test:
		c.Held, c.Test, c.TestAt = c.Test, 0, 0
	case build > 0 && build == c.All && c.Held != c.All:
		c.Held, c.All, c.Prev = c.All, c.Prev, 0
	default:
		return fmt.Errorf("%w: 没有正在推送的版本", ErrInvalid)
	}
	c.HeldWhy = why
	return nil
}

// ClientDevice is what a computer says about its program.
type ClientDevice struct {
	TenantID    string `json:"-"`
	Build       int    `json:"build"`
	Platform    string `json:"platform"`
	SeenAt      int64  `json:"seenAt"`
	Result      string `json:"result,omitempty"`
	ResultBuild int    `json:"resultBuild,omitempty"`
	ResultFrom  int    `json:"resultFrom,omitempty"`
	Reason      string `json:"reason,omitempty"`
	ResultAt    int64  `json:"resultAt,omitempty"`
}

// SawClient remembers the program of a computer. The same news is written again
// only once an hour.
func (s *Store) SawClient(device string, build int, platform string) error {
	now := s.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO client_devices(device_id,build,platform,seen_at) VALUES(?1,?2,?3,?4)
 ON CONFLICT(device_id) DO UPDATE SET build=?2,platform=?3,seen_at=?4
 WHERE build<>?2 OR platform<>?3 OR seen_at<?4-3600 OR seen_at>?4`, device, build, platform, now)
	return err
}

func (s *Store) ClientDevice(device string) (ClientDevice, error) {
	var d ClientDevice
	err := s.db.QueryRow(`SELECT d.tenant_id,c.build,c.platform,c.seen_at,c.result,c.result_build,c.result_from,c.reason,c.result_at
 FROM client_devices c JOIN devices d ON d.id=c.device_id WHERE c.device_id=?`, device).
		Scan(&d.TenantID, &d.Build, &d.Platform, &d.SeenAt, &d.Result, &d.ResultBuild, &d.ResultFrom, &d.Reason, &d.ResultAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ClientDevice{}, nil
	}
	return d, err
}

// ClientRefuses reports whether a release did not work on a computer.
func (s *Store) ClientRefuses(device string, build int) (yes bool, err error) {
	return yes, s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM client_refused WHERE device_id=? AND build=?)`, device, build).Scan(&yes)
}

const (
	// A release is held back by itself once so many computers went back to the
	// old version, if they are also that share of all that tried.
	holdAfterUndone = 3
	holdShare       = 10 // percent
)

// maxRefused is how many releases a computer remembers itself, see
// agent.MaxRefused.
const maxRefused = 500

// ReportClientUpdate stores the result of an update, and all releases that the
// computer does not install any more. That list replaces the last one, so both
// sides know the same. Without a list, nil, the last one stays. It reports true if the release was held
// back because of it.
func (s *Store) ReportClientUpdate(device, result string, from, build int, reason string, refused []int) (held bool, err error) {
	if result != "updated" && result != "undone" && result != "failed" || build <= 0 || build > 65535 || from < 0 || from > 65535 {
		return false, ErrInvalid
	}
	if len(refused) > maxRefused || slices.ContainsFunc(refused, func(b int) bool { return b <= 0 || b > 65535 }) {
		return false, ErrInvalid
	}
	replace := refused != nil
	if result == "undone" && !slices.Contains(refused, build) {
		refused = append(slices.Clone(refused), build)
	}
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	now := s.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if replace {
		if _, err := tx.Exec(`DELETE FROM client_refused WHERE device_id=?`, device); err != nil {
			return false, err
		}
	}
	for _, b := range refused {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO client_refused(device_id,build) VALUES(?,?)`, device, b); err != nil {
			return false, err
		}
	}
	// Nobody can fill the table with numbers.
	if _, err := tx.Exec(`DELETE FROM client_refused WHERE device_id=?1 AND build NOT IN (SELECT build FROM client_refused WHERE device_id=?1 ORDER BY build DESC LIMIT ?2)`, device, maxRefused); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO client_devices(device_id,seen_at,result,result_build,result_from,reason,result_at) VALUES(?1,?2,?3,?4,?5,?6,?2)
 ON CONFLICT(device_id) DO UPDATE SET seen_at=?2,result=?3,result_build=?4,result_from=?5,reason=?6,result_at=?2`, device, now, result, build, from, reason); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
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
		return c.hold(build, why)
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
	Insider    bool   `json:"insider,omitempty"`
	OS         string `json:"os"`
	LastSeenAt int64  `json:"lastSeenAt"`
	ClientDevice
}

// ClientOverview lists the computers that were in touch since a time.
func (s *Store) ClientOverview(since time.Time) ([]ClientOverviewRow, error) {
	rows, err := s.db.Query(`SELECT d.id,d.name,t.id,COALESCE(NULLIF(t.name,''),t.username),t.insider,d.os,MAX(COALESCE(d.last_seen_at,0),COALESCE(d.last_client_seen_at,0),COALESCE(c.seen_at,0)) AS seen,
 COALESCE(c.build,0),COALESCE(c.platform,''),COALESCE(c.seen_at,0),COALESCE(c.result,''),COALESCE(c.result_build,0),COALESCE(c.result_from,0),COALESCE(c.reason,''),COALESCE(c.result_at,0)
 FROM devices d JOIN tenants t ON t.id=d.tenant_id LEFT JOIN client_devices c ON c.device_id=d.id
 WHERE d.status='active' AND d.os IN ('darwin','windows') AND seen>=? ORDER BY seen DESC LIMIT 2000`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClientOverviewRow{}
	for rows.Next() {
		var r ClientOverviewRow
		if err := rows.Scan(&r.DeviceID, &r.DeviceName, &r.TenantID, &r.TenantName, &r.Insider, &r.OS, &r.LastSeenAt,
			&r.Build, &r.Platform, &r.SeenAt, &r.Result, &r.ResultBuild, &r.ResultFrom, &r.Reason, &r.ResultAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
