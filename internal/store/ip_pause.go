package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Pausing by address, see docs/ip-quality.
//
// A row in ip_holds means that a computer may not use an account for now.
// Nothing else changes: the grant, its term and the account stay as they are.
// The computer is confirmed for a few seconds only while it still has the
// login, and gets none. Without the row everything goes on. The rows never
// contain an address. An earlier server ignores these tables, which ends all
// pauses, and startup drops those that nobody has looked at since.
const ipPauseSchema = `
CREATE TABLE IF NOT EXISTS ip_holds (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    rule TEXT NOT NULL CHECK(rule IN ('region','score')),
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    country TEXT NOT NULL DEFAULT '',
    place TEXT NOT NULL DEFAULT '',
    score INTEGER NOT NULL DEFAULT 0,
    -- A keyed digest of the address, to tell whether it has changed.
    mark TEXT NOT NULL DEFAULT '',
    held_at INTEGER NOT NULL,
    -- When the server could last judge this.
    checked_at INTEGER NOT NULL,
    PRIMARY KEY (device_id, rule)
);
CREATE INDEX IF NOT EXISTS idx_ip_holds_tenant ON ip_holds(tenant_id);

CREATE TABLE IF NOT EXISTS ip_changes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id TEXT NOT NULL DEFAULT '',
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    rule TEXT NOT NULL DEFAULT '',
    -- hit, clear: what would have been done. pause, resume: what was done.
    -- pass, unpass: an administrator. ban: an account in use was closed.
    kind TEXT NOT NULL,
    country TEXT NOT NULL DEFAULT '',
    place TEXT NOT NULL DEFAULT '',
    score INTEGER NOT NULL DEFAULT 0,
    detail TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT '',
    -- 1 for a pause that an administrator has seen coming.
    confirmed INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ip_changes_device ON ip_changes(device_id, at DESC);
CREATE INDEX IF NOT EXISTS idx_ip_changes_kind ON ip_changes(kind, at DESC);

CREATE TABLE IF NOT EXISTS ip_passes (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    until INTEGER NOT NULL DEFAULT 0, -- 0 = without end
    actor TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);

-- The user of a computer wants to go on with a card in spite of a low score,
-- and has been told that a card that gets closed then is not replaced. This
-- and what follows from it keep the address: they decide about money.
CREATE TABLE IF NOT EXISTS ip_waivers (
    device_id TEXT NOT NULL,
    card_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    device_name TEXT NOT NULL DEFAULT '',
    ip TEXT NOT NULL,
    score INTEGER NOT NULL,
    notice TEXT NOT NULL, -- what the user read
    actor TEXT NOT NULL,
    at INTEGER NOT NULL,
    PRIMARY KEY (device_id, card_id)
);
-- A time in which the score rule would have paused the computer, had its user
-- not chosen to go on. Shorter times leave nothing here.
CREATE TABLE IF NOT EXISTS ip_uses (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id TEXT NOT NULL,
    card_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    ip TEXT NOT NULL,
    score INTEGER NOT NULL,
    first_at INTEGER NOT NULL,
    last_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ip_uses_card ON ip_uses(card_id, last_at DESC);
-- An order whose card was closed after such a use. Written once, when the
-- server learns that the card is closed.
CREATE TABLE IF NOT EXISTS ip_exclusions (
    order_id TEXT NOT NULL REFERENCES shop_orders(id),
    card_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    device_name TEXT NOT NULL,
    closed_at INTEGER NOT NULL,
    waived_at INTEGER NOT NULL,
    waived_ip TEXT NOT NULL,
    waived_score INTEGER NOT NULL,
    notice TEXT NOT NULL,
    used_ip TEXT NOT NULL,
    used_score INTEGER NOT NULL,
    used_from INTEGER NOT NULL,
    used_to INTEGER NOT NULL,
    -- When an administrator let the order into after-sales all the same.
    lifted_at INTEGER NOT NULL DEFAULT 0,
    lifted_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (order_id, card_id)
);

-- Computers whose client leaves its own logins alone while it is paused.
CREATE TABLE IF NOT EXISTS ip_clients (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    at INTEGER NOT NULL
);
`

const (
	IPRegion = "region"
	IPScore  = "score"

	IPOff     = "off"
	IPObserve = "observe"
	IPPause   = "pause"

	// ipShortTerm is how many seconds a paused computer is confirmed for while
	// it still has the login. Its client puts its own login back after that.
	ipShortTerm = 10
	// ipConfirmTTL is how long an administrator's word about computers counts.
	ipConfirmTTL = 15 * 60
	ipRulesKey   = "ip_rules"
	ipHour       = 3600
	ipDay        = 86400
	// IPUnjudged is how long a pause lasts that the server cannot judge.
	IPUnjudged = ipHour
	ipHistory  = 180 * ipDay
)

// IPRules is what the administrator has set.
type IPRules struct {
	Region    string   `json:"region"`
	Countries []string `json:"countries"`
	Score     string   `json:"score"`
	Line      int      `json:"line"`
	Version   int64    `json:"version"`
	LineAt    int64    `json:"lineAt,omitempty"` // when Line was changed last
	// Confirmed computers were on screen when pausing was switched on.
	Confirmed   []string `json:"confirmed,omitempty"`
	ConfirmedAt int64    `json:"confirmedAt,omitempty"`
}

// DefaultIPRules only observe.
func DefaultIPRules() IPRules {
	return IPRules{Region: IPObserve, Countries: []string{"CN", "HK", "MO"}, Score: IPObserve, Line: 60, Version: 1}
}

// Listed reports whether a country is one of those that are not supported.
func (r IPRules) Listed(iso string) bool { return iso != "" && slices.Contains(r.Countries, iso) }

// Stage returns the stage of one rule.
func (r IPRules) Stage(rule string) string {
	if rule == IPScore {
		return r.Score
	}
	return r.Region
}

// Check puts the rules in order and refuses invalid ones.
func (r *IPRules) Check() error {
	for _, stage := range []string{r.Region, r.Score} {
		if stage != IPOff && stage != IPObserve && stage != IPPause {
			return fmt.Errorf("%w: 规则的档位无效", ErrInvalid)
		}
	}
	if r.Line < 1 || r.Line > 100 {
		return fmt.Errorf("%w: 分数线须为 1 到 100", ErrInvalid)
	}
	var list []string
	for _, iso := range r.Countries {
		iso = strings.ToUpper(strings.TrimSpace(iso))
		if len(iso) != 2 || iso[0] < 'A' || iso[0] > 'Z' || iso[1] < 'A' || iso[1] > 'Z' {
			return fmt.Errorf("%w: 国家或地区代码无效", ErrInvalid)
		}
		if !slices.Contains(list, iso) {
			list = append(list, iso)
		}
	}
	if len(list) > 250 {
		return fmt.Errorf("%w: 国家或地区过多", ErrInvalid)
	}
	if len(list) == 0 && r.Region == IPPause {
		return fmt.Errorf("%w: 请至少添加一个地区", ErrInvalid)
	}
	r.Countries = append([]string{}, list...)
	return nil
}

func readIPRules(q queryRower) (IPRules, error) {
	var raw string
	err := q.QueryRow(`SELECT value FROM meta WHERE key=?`, ipRulesKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultIPRules(), nil
	}
	var r IPRules
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &r); err == nil {
			err = r.Check()
		}
	}
	return r, err
}

func writeIPRules(tx *sql.Tx, r IPRules) error {
	raw, err := json.Marshal(r)
	if err == nil {
		_, err = tx.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, ipRulesKey, string(raw))
	}
	return err
}

func (s *Store) IPRules() (IPRules, error) { return readIPRules(s.db) }

// IPChange is one entry of the history.
type IPChange struct {
	ID        int64  `json:"id"`
	DeviceID  string `json:"deviceId,omitempty"`
	TenantID  string `json:"-"`
	Rule      string `json:"rule,omitempty"`
	Kind      string `json:"kind"`
	Country   string `json:"country,omitempty"`
	Place     string `json:"place,omitempty"`
	Score     int    `json:"score,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Actor     string `json:"-"`
	Confirmed bool   `json:"-"`
	At        int64  `json:"at"`
}

func recordIPChange(tx *sql.Tx, c IPChange) error {
	_, err := tx.Exec(`INSERT INTO ip_changes(device_id,tenant_id,rule,kind,country,place,score,detail,actor,confirmed,at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		c.DeviceID, c.TenantID, c.Rule, c.Kind, c.Country, c.Place, c.Score, c.Detail, c.Actor, c.Confirmed, c.At)
	return err
}

// IPHold is one reason why a computer is paused.
type IPHold struct {
	DeviceID, TenantID, Rule string
	Country, Place           string
	Score                    int
	Mark                     string
	HeldAt, CheckedAt        int64
}

const ipHoldColumns = `device_id,tenant_id,rule,country,place,score,mark,held_at,checked_at`

func ipHolds(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]IPHold, error) {
	rows, err := q.Query(`SELECT `+ipHoldColumns+` FROM ip_holds `+where+` ORDER BY held_at,device_id,rule`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IPHold
	for rows.Next() {
		var h IPHold
		if err := rows.Scan(&h.DeviceID, &h.TenantID, &h.Rule, &h.Country, &h.Place, &h.Score, &h.Mark, &h.HeldAt, &h.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// IPHolds lists all pauses.
func (s *Store) IPHolds() ([]IPHold, error) { return ipHolds(s.db, "") }

// IPHoldsOf lists the pauses of one computer.
func (s *Store) IPHoldsOf(device string) ([]IPHold, error) {
	return ipHolds(s.db, "WHERE device_id=?", device)
}

// Reason says why, for the user of the computer. The line is 0 if unknown.
func (h IPHold) Reason(line int) string {
	if h.Rule == IPScore && line <= 0 {
		return "当前 IP 评分过低"
	}
	if h.Rule == IPScore {
		return fmt.Sprintf("当前 IP 评分低于 %d", line)
	}
	return "当前 IP 在" + IPCountryName(h.Country, h.Place)
}

// Remedy says what to do about it.
func (h IPHold) Remedy() string {
	if h.Rule == IPScore {
		return "换 IP "
	}
	return "换到支持的地区"
}

// Again and GoesOn end what a refused computer is told. Clients know a refusal
// for its place by these words, since the reason itself names the place.
func (h IPHold) Again() string  { return h.Remedy() + "后再试" }
func (h IPHold) GoesOn() string { return h.Remedy() + "后自动继续登录" }

// IPCountryName names a country the way the console does.
func IPCountryName(iso, name string) string {
	switch iso {
	case "CN":
		return "中国大陆"
	case "HK":
		return "中国香港"
	case "MO":
		return "中国澳门"
	}
	if name != "" {
		return name
	}
	if iso != "" {
		return iso
	}
	return "不支持的地区"
}

// IPMark digests an address with the master key. It tells whether two
// addresses are the same, and nobody can get the address back from it.
func (s *Store) IPMark(addr netip.Addr) string { return s.vault.Fingerprint("ip", addr.String()) }

// ipGateTx tells whether a computer is paused, and whether its client has
// reported since then that the login is gone.
func ipGateTx(q queryRower, device string) (paused, clean bool, err error) {
	var since int64
	err = q.QueryRow(`SELECT COALESCE(max(h.held_at),0),COALESCE(max(d.client_local_state='clean' AND d.last_client_seen_at>h.held_at),0)
 FROM ip_holds h JOIN devices d ON d.id=h.device_id WHERE h.device_id=?`, device).Scan(&since, &clean)
	return since > 0, clean, err
}

// ErrIPPaused refuses something to a paused computer.
var ErrIPPaused = conflict("ip_paused", "当前 IP 暂时不能使用账号")

// IPPauseRequest asks to pause a computer.
type IPPauseRequest struct {
	DeviceID, TenantID, Rule string
	Country, Place           string
	Score                    int
	Mark                     string
	// Version is of the rules that this follows from.
	Version int64
	// Limit is how many computers may be paused within an hour, -1 for any.
	Limit int
}

// What came of a request to pause.
type IPPauseResult string

const (
	IPPaused  IPPauseResult = "paused"
	IPSkipped IPPauseResult = "skipped" // it does not apply any more
	IPLimited IPPauseResult = "limited" // waits for the administrator
)

// PauseIP pauses a computer, unless something has changed meanwhile.
func (s *Store) PauseIP(in IPPauseRequest) (IPPauseResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return IPSkipped, err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	rules, err := readIPRules(tx)
	if err != nil || rules.Version != in.Version || rules.Stage(in.Rule) != IPPause {
		return IPSkipped, err
	}
	var allowed bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices d JOIN tenants t ON t.id=d.tenant_id
 WHERE d.id=?1 AND t.id=?2 AND d.status='active' AND t.status='active' AND d.dispatch_enabled=1
 AND EXISTS(SELECT 1 FROM grants g WHERE g.device_id=d.id AND g.status='active' AND g.kind='share')
 AND NOT EXISTS(SELECT 1 FROM ip_passes p WHERE p.tenant_id=t.id AND (p.until=0 OR p.until>?3))
 AND NOT EXISTS(SELECT 1 FROM ip_holds h WHERE h.device_id=d.id AND h.rule=?4)
 AND NOT (?4='score' AND EXISTS(SELECT 1 FROM grants g JOIN ip_waivers w ON w.device_id=g.device_id AND w.card_id=g.account_id AND w.tenant_id=g.tenant_id
  WHERE g.device_id=d.id AND g.status='active'))
 AND NOT `+ipOwnLoginSQL+`)`, in.DeviceID, in.TenantID, now, in.Rule).Scan(&allowed); err != nil || !allowed {
		return IPSkipped, err
	}
	confirmed := now-rules.ConfirmedAt < ipConfirmTTL && slices.Contains(rules.Confirmed, in.DeviceID)
	if in.Limit >= 0 && !confirmed {
		// Every computer counts once, also if it goes on again by now.
		var others int
		var counted bool
		if err = tx.QueryRow(`SELECT count(DISTINCT CASE WHEN device_id<>?1 THEN device_id END),COALESCE(max(device_id=?1),0) FROM ip_changes
 WHERE kind='pause' AND confirmed=0 AND at>?2`, in.DeviceID, now-ipHour).Scan(&others, &counted); err != nil {
			return IPSkipped, err
		}
		if !counted && others >= in.Limit {
			return IPLimited, nil
		}
	}
	if _, err = tx.Exec(`INSERT INTO ip_holds(`+ipHoldColumns+`) VALUES(?,?,?,?,?,?,?,?,?)`,
		in.DeviceID, in.TenantID, in.Rule, in.Country, in.Place, in.Score, in.Mark, now, now); err != nil {
		return IPSkipped, err
	}
	if err = recordIPChange(tx, IPChange{DeviceID: in.DeviceID, TenantID: in.TenantID, Rule: in.Rule, Kind: "pause", Country: in.Country, Place: in.Place,
		Score: in.Score, Actor: "scheduler", Confirmed: confirmed, At: now}); err != nil {
		return IPSkipped, err
	}
	return IPPaused, tx.Commit()
}

// ipOwnLoginSQL is true for a computer (d) that is signed in to a card itself,
// with a client that would go on using that login from the same address.
const ipOwnLoginSQL = `(EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.device_id=d.id AND l.state='active') AND NOT EXISTS(SELECT 1 FROM ip_clients c WHERE c.device_id=d.id))`

// resumeIPTx ends pauses and returns the computers that are free now.
func resumeIPTx(tx *sql.Tx, now int64, why, actor, where string, args ...any) ([]string, error) {
	held, err := ipHolds(tx, where, args...)
	if err != nil {
		return nil, err
	}
	var touched []string
	for _, h := range held {
		if err := requireOne(tx.Exec(`DELETE FROM ip_holds WHERE device_id=? AND rule=?`, h.DeviceID, h.Rule)); err != nil {
			return nil, err
		}
		if err := recordIPChange(tx, IPChange{DeviceID: h.DeviceID, TenantID: h.TenantID, Rule: h.Rule, Kind: "resume", Country: h.Country, Place: h.Place,
			Score: h.Score, Detail: why, Actor: actor, At: now}); err != nil {
			return nil, err
		}
		if !slices.Contains(touched, h.DeviceID) {
			touched = append(touched, h.DeviceID)
		}
	}
	var free []string
	for _, id := range touched {
		paused, _, err := ipGateTx(tx, id)
		if err != nil {
			return nil, err
		}
		if !paused {
			free = append(free, id)
		}
	}
	return free, nil
}

// ResumeIP ends one pause of a computer. It reports whether none is left.
func (s *Store) ResumeIP(device, rule, why string) (bool, error) {
	free, err := s.resumeIP(why, "scheduler", `WHERE device_id=? AND rule=?`, device, rule)
	return len(free) > 0, err
}

func (s *Store) resumeIP(why, actor, where string, args ...any) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	free, err := resumeIPTx(tx, s.now().Unix(), why, actor, where, args...)
	if err != nil {
		return nil, err
	}
	return free, tx.Commit()
}

// ResumeUnjudgedIP ends the pauses that the server could not judge for too
// long, also because it was off, or because an earlier version was running.
func (s *Store) ResumeUnjudgedIP() ([]string, error) {
	var any bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ip_holds WHERE checked_at<=?)`, s.now().Unix()-IPUnjudged).Scan(&any); err != nil || !any {
		return nil, err
	}
	return s.resumeIP("无法判断", "scheduler", `WHERE checked_at<=?`, s.now().Unix()-IPUnjudged)
}

// JudgedIP notes that one pause could be judged just now.
func (s *Store) JudgedIP(device, rule string) error {
	now := s.now().Unix()
	_, err := s.db.Exec(`UPDATE ip_holds SET checked_at=? WHERE device_id=? AND rule=? AND checked_at<?`, now, device, rule, now-30)
	return err
}

// SetIPRules changes the rules and returns the computers that this sets free.
// confirmed are the computers that the administrator saw would be paused.
func (s *Store) SetIPRules(in IPRules, confirmed []string, actor string) (IPRules, []string, error) {
	if err := in.Check(); err != nil {
		return in, nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return in, nil, err
	}
	defer tx.Rollback()
	was, err := readIPRules(tx)
	if err != nil {
		return in, nil, err
	}
	if was.Version != in.Version {
		return was, nil, conflict("rules_changed", "规则已被修改，请重新打开")
	}
	now := s.now().Unix()
	next := IPRules{Region: in.Region, Countries: in.Countries, Score: in.Score, Line: in.Line, Version: was.Version + 1, LineAt: was.LineAt, Confirmed: confirmed, ConfirmedAt: now}
	if next.Line != was.Line {
		next.LineAt = now
	}
	if err = writeIPRules(tx, next); err != nil {
		return was, nil, err
	}
	free, err := settleIPTx(tx, next, now, actor)
	if err != nil {
		return was, nil, err
	}
	stage := map[string]string{IPOff: "关", IPObserve: "只观察", IPPause: "自动停用"}
	names := make([]string, len(next.Countries))
	for n, iso := range next.Countries {
		names[n] = IPCountryName(iso, "")
	}
	if err = s.recordAuditTx(tx, "", actor, "ip.rules", "ip_rules", "", fmt.Sprintf("地区 %s（%s），评分低于 %d %s", stage[next.Region], strings.Join(names, "、"), next.Line, stage[next.Score]), now); err != nil {
		return was, nil, err
	}
	return next, free, tx.Commit()
}

// settleIPTx ends the pauses that do not follow from the rules any more.
func settleIPTx(tx *sql.Tx, r IPRules, now int64, actor string) ([]string, error) {
	var free []string
	for _, rule := range []string{IPRegion, IPScore} {
		held, err := ipHolds(tx, "WHERE rule=?", rule)
		if err != nil {
			return nil, err
		}
		for _, h := range held {
			if r.Stage(rule) == IPPause && (rule == IPRegion && r.Listed(h.Country) || rule == IPScore && h.Score < r.Line) {
				continue
			}
			got, err := resumeIPTx(tx, now, "规则已改", actor, `WHERE device_id=? AND rule=?`, h.DeviceID, rule)
			if err != nil {
				return nil, err
			}
			free = append(free, got...)
		}
	}
	return free, nil
}

// ConfirmIP lets computers be paused that wait because there were too many.
func (s *Store) ConfirmIP(devices []string, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := readIPRules(tx)
	if err != nil {
		return err
	}
	now := s.now().Unix()
	if now-r.ConfirmedAt < ipConfirmTTL {
		devices = uniqueNonEmpty(append(slices.Clone(r.Confirmed), devices...))
	}
	r.Confirmed, r.ConfirmedAt = devices, now
	if err = writeIPRules(tx, r); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "ip.confirm", "ip_rules", "", fmt.Sprintf("确认停用 %d 台电脑", len(devices)), now); err != nil {
		return err
	}
	return tx.Commit()
}

// IPPass exempts a user from both rules.
type IPPass struct {
	TenantID string `json:"tenantId"`
	Until    int64  `json:"until"` // 0 = without end
	At       int64  `json:"at"`
}

// SetIPPass exempts a user for a number of days, 0 for good, and returns the
// computers that this sets free.
func (s *Store) SetIPPass(tenant string, days int, actor string) ([]string, error) {
	if days < 0 || days > 3650 {
		return nil, fmt.Errorf("%w: 放行天数无效", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=?)`, tenant).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: 用户不存在", ErrNotFound)
	}
	now, until, detail := s.now().Unix(), int64(0), "一直"
	if days > 0 {
		until, detail = now+int64(days)*ipDay, fmt.Sprintf("%d 天", days)
	}
	if _, err = tx.Exec(`INSERT INTO ip_passes(tenant_id,until,actor,at) VALUES(?,?,?,?) ON CONFLICT(tenant_id) DO UPDATE SET until=excluded.until,actor=excluded.actor,at=excluded.at`,
		tenant, until, actor, now); err != nil {
		return nil, err
	}
	if err = recordIPChange(tx, IPChange{TenantID: tenant, Kind: "pass", Detail: detail, Actor: actor, At: now}); err != nil {
		return nil, err
	}
	free, err := resumeIPTx(tx, now, "已放行", actor, `WHERE tenant_id=?`, tenant)
	if err != nil {
		return nil, err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "ip.pass", "tenant", tenant, "放行 IP 规则，"+detail, now); err != nil {
		return nil, err
	}
	return free, tx.Commit()
}

// EndIPPass applies the rules to a user again.
func (s *Store) EndIPPass(tenant, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM ip_passes WHERE tenant_id=?`, tenant)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	now := s.now().Unix()
	if err = recordIPChange(tx, IPChange{TenantID: tenant, Kind: "unpass", Actor: actor, At: now}); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "ip.unpass", "tenant", tenant, "取消放行 IP 规则", now); err != nil {
		return err
	}
	return tx.Commit()
}

// IPPasses returns the users that are exempt now.
func (s *Store) IPPasses() (map[string]IPPass, error) {
	rows, err := s.db.Query(`SELECT tenant_id,until,at FROM ip_passes WHERE until=0 OR until>?`, s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]IPPass{}
	for rows.Next() {
		var p IPPass
		if err := rows.Scan(&p.TenantID, &p.Until, &p.At); err != nil {
			return nil, err
		}
		out[p.TenantID] = p
	}
	return out, rows.Err()
}

// IPDevice is a signed-in computer as the rules need it.
type IPDevice struct {
	ID, TenantID, TenantName, Name, OS string
	// Local is what the client last said about the login on the computer, and
	// LocalAt when.
	Local   string
	LocalAt int64
	// OwnLogin: it cannot be paused, see ipOwnLoginSQL.
	OwnLogin bool
	// Account and EndsAt belong to the account in use, if there is one.
	Account string
	EndsAt  int64
	// CardID is the account if it is this user's own, WaivedAt when the user of
	// this computer chose to go on with it in spite of a low score.
	CardID   string
	WaivedAt int64
}

const ipDeviceSQL = `SELECT d.id,t.id,t.name,d.name,d.os,d.client_local_state,d.last_client_seen_at,` + ipOwnLoginSQL + `,
 COALESCE((SELECT COALESCE(NULLIF(x.email,''),a.email) FROM grants g JOIN accounts a ON a.id=g.account_id LEFT JOIN exclusive_accounts x ON x.id=a.exclusive_id WHERE g.device_id=d.id AND g.status='active'),''),
 COALESCE((SELECT g.ends_at FROM grants g WHERE g.device_id=d.id AND g.status='active'),0),
 COALESCE((SELECT a.exclusive_id FROM grants g JOIN accounts a ON a.id=g.account_id WHERE g.device_id=d.id AND g.status='active'),''),
 COALESCE((SELECT w.at FROM grants g JOIN ip_waivers w ON w.device_id=g.device_id AND w.card_id=g.account_id AND w.tenant_id=g.tenant_id WHERE g.device_id=d.id AND g.status='active'),0)
 FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE d.status='active' AND t.status='active'`

// IPDevices lists the signed-in computers of all users.
func (s *Store) IPDevices(ctx context.Context) ([]IPDevice, error) {
	return s.ipDevices(ctx, ipDeviceSQL+` ORDER BY t.name,d.created_at,d.id`)
}

// IPDevice returns one signed-in computer.
func (s *Store) IPDevice(ctx context.Context, id string) (IPDevice, error) {
	out, err := s.ipDevices(ctx, ipDeviceSQL+` AND d.id=?`, id)
	if err == nil && len(out) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return IPDevice{}, err
	}
	return out[0], nil
}

func (s *Store) ipDevices(ctx context.Context, query string, args ...any) ([]IPDevice, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IPDevice
	for rows.Next() {
		var d IPDevice
		if err := rows.Scan(&d.ID, &d.TenantID, &d.TenantName, &d.Name, &d.OS, &d.Local, &d.LocalAt, &d.OwnLogin, &d.Account, &d.EndsAt, &d.CardID, &d.WaivedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetIPClient notes whether the client of a computer pauses its own logins.
func (s *Store) SetIPClient(device string, capable bool) error {
	var known bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ip_clients WHERE device_id=?)`, device).Scan(&known); err != nil || known == capable {
		return err
	}
	if capable {
		_, err := s.db.Exec(`INSERT INTO ip_clients(device_id,at) SELECT id,? FROM devices WHERE id=? ON CONFLICT(device_id) DO NOTHING`, s.now().Unix(), device)
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM ip_clients WHERE device_id=?`, device); err != nil {
		return err
	}
	if err := protectOwnLoginTx(tx, device, s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// Either a sign-in or a change of client can make an existing hold unsafe.
func protectOwnLoginTx(tx *sql.Tx, device string, now int64) error {
	_, err := resumeIPTx(tx, now, "客户端不支持暂停自己的登录", "system",
		`WHERE device_id=?1 AND EXISTS(SELECT 1 FROM devices d WHERE d.id=?1 AND `+ipOwnLoginSQL+`)`, device)
	return err
}

// RecordIPHit writes down that a rule began to apply to a computer, or that it
// no longer does. It only writes a change.
func (s *Store) RecordIPHit(c IPChange, hit bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last string
	err = tx.QueryRow(`SELECT kind FROM ip_changes WHERE device_id=? AND rule=? AND kind IN ('hit','clear') ORDER BY id DESC LIMIT 1`, c.DeviceID, c.Rule).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if hit == (last == "hit") {
		return nil
	}
	c.Kind = "clear"
	if hit {
		c.Kind = "hit"
	}
	if c.At == 0 {
		c.At = s.now().Unix()
	}
	if err := recordIPChange(tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenIPHits returns the rules that apply to computers according to the
// history, as device and rule.
func (s *Store) OpenIPHits() (map[[2]string]bool, error) {
	rows, err := s.db.Query(`SELECT device_id,rule FROM ip_changes WHERE id IN (SELECT max(id) FROM ip_changes WHERE kind IN ('hit','clear') GROUP BY device_id,rule) AND kind='hit'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]bool{}
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// IPPausesToday counts how often each computer was paused within a day.
func (s *Store) IPPausesToday() (map[string]int, error) {
	// A second reason while the other rule is holding the same device is
	// still the same pause. IDs order events even within one second.
	rows, err := s.db.Query(`SELECT c.device_id,count(*) FROM ip_changes c WHERE c.kind='pause' AND c.at>?
 AND COALESCE((SELECT p.kind FROM ip_changes p WHERE p.device_id=c.device_id AND p.rule<>c.rule
 AND p.kind IN ('pause','resume') AND p.id<c.id ORDER BY p.id DESC LIMIT 1),'')<>'pause'
 GROUP BY c.device_id`, s.now().Unix()-ipDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// IPChanges returns the history of one user since then, the latest first.
func (s *Store) IPChanges(ctx context.Context, tenant string, since time.Time, limit int) ([]IPChange, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,device_id,rule,kind,country,place,score,detail,at FROM ip_changes WHERE tenant_id=? AND at>=? ORDER BY id DESC LIMIT ?`, tenant, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IPChange{}
	for rows.Next() {
		var c IPChange
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.Rule, &c.Kind, &c.Country, &c.Place, &c.Score, &c.Detail, &c.At); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RecordIPBans writes down which users had an account that OpenAI has closed,
// each account once, and removes what is too old.
func (s *Store) RecordIPBans() error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO ip_changes(tenant_id,kind,detail,at)
 SELECT x.tenant_id,'ban',x.email,x.fault_at FROM exclusive_accounts x WHERE x.fault='blocked' AND x.fault_at>?1 AND x.tenant_id IS NOT NULL
  AND NOT EXISTS(SELECT 1 FROM ip_changes c WHERE c.kind='ban' AND c.tenant_id=x.tenant_id AND c.detail=x.email)`, now-7*ipDay); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO ip_changes(tenant_id,kind,detail,at)
 SELECT DISTINCT g.tenant_id,'ban',COALESCE(NULLIF(a.email,''),a.label),a.health_checked_at FROM accounts a JOIN grants g ON g.account_id=a.id
 WHERE a.health_status='banned' AND a.exclusive_id IS NULL AND a.deleted_at=0 AND a.health_checked_at>?1 AND (g.closed_at=0 OR g.closed_at>a.health_checked_at-?2)
  AND NOT EXISTS(SELECT 1 FROM ip_changes c WHERE c.kind='ban' AND c.tenant_id=g.tenant_id AND c.detail=COALESCE(NULLIF(a.email,''),a.label) AND c.at>?1-?2)`, now-7*ipDay, 30*ipDay); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM ip_changes WHERE at<?`, now-ipHistory); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM ip_passes WHERE until>0 AND until<=?`, now); err != nil {
		return err
	}
	if err = expireIPWaiversTx(tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

// IPGeoSince remembers the first observation of this file across restarts.
func (s *Store) IPGeoSince(version string) (time.Time, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	var at int64
	err = tx.QueryRow(`SELECT value FROM meta WHERE key='ip_geo_since' AND (SELECT value FROM meta WHERE key='ip_geo_version')=?`, version).Scan(&at)
	if !errors.Is(err, sql.ErrNoRows) {
		return time.UnixMilli(at), err
	}
	now := s.now()
	if err := setMetaTx(tx, "ip_geo_version", version); err != nil {
		return time.Time{}, err
	}
	if err := setMetaTx(tx, "ip_geo_since", fmt.Sprint(now.UnixMilli())); err != nil {
		return time.Time{}, err
	}
	return now, tx.Commit()
}
