package store

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// ErrBusy means too many passwords are being verified at the moment.
var ErrBusy = errors.New("busy")

// --- Limits ---

type limitRule struct {
	max    int64
	window int64   // a count older than this starts again
	waits  []int64 // how long to wait at max, max+1, ...
}

var (
	loginPairRule   = limitRule{5, 24 * 3600, []int64{60, 300, 900, 1800}}
	loginSourceRule = limitRule{30, 600, []int64{600}}
	loginKeyRule    = limitRule{3, 24 * 3600, []int64{900}}
)

const (
	loginUserMax    = 20
	loginUserWindow = 3600
	loginTrust      = 1800
)

// hitTx counts one attempt, or returns how long to wait without counting it.
func hitTx(tx *sql.Tx, key string, r limitRule, now int64) (int64, error) {
	var n, since, until int64
	err := tx.QueryRow(`SELECT n,since,until FROM auth_limits WHERE key=?`, key).Scan(&n, &since, &until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if until > now {
		return until - now, nil
	}
	if now-since >= r.window || since > now {
		n, since = 0, now
	}
	n, until = n+1, 0
	if n >= r.max {
		until = now + r.waits[min(n-r.max, int64(len(r.waits)-1))]
	}
	_, err = tx.Exec(`INSERT INTO auth_limits(key,n,since,until) VALUES(?,?,?,?) ON CONFLICT(key) DO UPDATE SET n=excluded.n,since=excluded.since,until=excluded.until`, key, n, since, until)
	return 0, err
}

// Hit is a persistent fixed-window limit for rare actions.
func (s *Store) Hit(key string, limit int64, window time.Duration) (wait int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now, sec := s.Now().Unix(), int64(window/time.Second)
	var n, since int64
	err = tx.QueryRow(`SELECT n,since FROM auth_limits WHERE key=?`, key).Scan(&n, &since)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if now-since >= sec || since > now {
		n, since = 0, now
	}
	if n >= limit {
		return since + sec - now, nil
	}
	if _, err = tx.Exec(`INSERT INTO auth_limits(key,n,since) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET n=excluded.n,since=excluded.since,until=0`, key, n+1, since); err != nil {
		return 0, err
	}
	return 0, tx.Commit()
}

// Held is what Hit would say, without counting. For attempts that only count if they
// fail, tried one at a time.
func (s *Store) Held(key string, limit int64, window time.Duration) (wait int64, err error) {
	now, sec := s.Now().Unix(), int64(window/time.Second)
	var n, since int64
	err = s.db.QueryRow(`SELECT n,since FROM auth_limits WHERE key=?`, key).Scan(&n, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || n < limit || now-since >= sec || since > now {
		return 0, err
	}
	return since + sec - now, nil
}

// Unhit returns one use of Hit after an attempt that should not count.
func (s *Store) Unhit(key string) error {
	_, err := s.db.Exec(`UPDATE auth_limits SET n=max(n-1,0) WHERE key=?`, key)
	return err
}

type loginKeys struct{ pair, source, user, trust string }

func newLoginKeys(username, source string) loginKeys {
	u := HashSHA256(normalizeUsername(username))[:24]
	return loginKeys{"login:" + u + "|" + source, "login-ip:" + source, "login-user:" + u, "login-ok:" + u + "|" + source}
}

type LoginVerdict struct {
	Wait      int64 // seconds; 0 = go ahead
	Challenge bool  // solve a challenge first
}

// AdmitLogin counts an attempt before the password is checked, so parallel
// guesses cannot outrun the limit. LoginSucceeded takes the count back.
// An account that many places guess at is never locked. It only asks for a
// challenge, except where its owner signed in recently.
func (s *Store) AdmitLogin(username, source string, solved bool) (LoginVerdict, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return LoginVerdict{}, err
	}
	defer tx.Rollback()
	now, k := s.Now().Unix(), newLoginKeys(username, source)
	var guesses int64
	var trusted bool
	if err = tx.QueryRow(`SELECT COALESCE((SELECT n FROM auth_limits WHERE key=? AND since>?),0),EXISTS(SELECT 1 FROM auth_limits WHERE key=? AND until>?)`,
		k.user, now-loginUserWindow, k.trust, now).Scan(&guesses, &trusted); err != nil {
		return LoginVerdict{}, err
	}
	if guesses >= loginUserMax && !trusted && !solved {
		return LoginVerdict{Challenge: true}, nil
	}
	for _, l := range []struct {
		key  string
		rule limitRule
	}{{k.pair, loginPairRule}, {k.source, loginSourceRule}} {
		wait, err := hitTx(tx, l.key, l.rule, now)
		if err != nil {
			return LoginVerdict{}, err
		}
		if wait > 0 {
			return LoginVerdict{Wait: wait}, nil // rolls back the other count
		}
	}
	if _, err = tx.Exec(`INSERT INTO auth_limits(key,n,since) VALUES(?1,1,?2) ON CONFLICT(key) DO UPDATE SET n=CASE WHEN since>?3 THEN n+1 ELSE 1 END,since=CASE WHEN since>?3 THEN since ELSE ?2 END`,
		k.user, now, now-loginUserWindow); err != nil {
		return LoginVerdict{}, err
	}
	if guesses+1 == loginUserMax {
		var name string
		if err = tx.QueryRow(`SELECT COALESCE((SELECT username FROM tenants WHERE username=?),'')`, normalizeUsername(username)).Scan(&name); err != nil {
			return LoginVerdict{}, err
		}
		if name != "" {
			if err = alertTx(tx, "account_guessing", name, "1 小时内登录失败次数过多，已要求额外验证", now); err != nil {
				return LoginVerdict{}, err
			}
		}
	}
	return LoginVerdict{}, tx.Commit()
}

// Without forget it takes back this one attempt only.
func (s *Store) LoginSucceeded(username, source string, forget bool) error {
	now, k := s.Now().Unix(), newLoginKeys(username, source)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if forget {
		_, err = tx.Exec(`DELETE FROM auth_limits WHERE key=?`, k.pair)
	} else {
		_, err = tx.Exec(`UPDATE auth_limits SET n=max(n-1,0),until=CASE WHEN n<=? THEN 0 ELSE until END WHERE key=?`, loginPairRule.max, k.pair)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE auth_limits SET n=max(n-1,0),until=CASE WHEN n<=? THEN 0 ELSE until END WHERE key IN (?,?)`, loginSourceRule.max, k.source, k.user); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO auth_limits(key,n,since,until) VALUES(?,0,?,?) ON CONFLICT(key) DO UPDATE SET until=excluded.until`, k.trust, now, now+loginTrust); err != nil {
		return err
	}
	return tx.Commit()
}

// AdmitAdminKey limits guesses at the emergency key.
func (s *Store) AdmitAdminKey(source string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	wait, err := hitTx(tx, "login-key:"+source, loginKeyRule, s.Now().Unix())
	if err != nil || wait > 0 {
		return wait, err
	}
	return 0, tx.Commit()
}

func (s *Store) AdminKeyResult(source string, ok bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now, kind, detail := s.Now().Unix(), "admin_key_failed", "管理密钥登录失败"
	if ok {
		kind, detail = "admin_key_used", "使用管理密钥登录了后台"
		if _, err = tx.Exec(`DELETE FROM auth_limits WHERE key=?`, "login-key:"+source); err != nil {
			return err
		}
	}
	if ok {
		if _, err = tx.Exec(`INSERT INTO security_alerts(kind,subject,detail,first_at,last_at) SELECT ?,?,?,?,? WHERE EXISTS(SELECT 1 FROM tenants WHERE `+usableAdmin+")", kind, source, detail, now, now, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err = alertTx(tx, kind, source, detail, now); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Password work ---

// hashSlots bounds how much CPU sign-in attempts can take at once.
var hashSlots = make(chan struct{}, 4)

// dummyHash makes an unknown user cost the same as a known one.
var dummyHash = sync.OnceValue(func() string {
	h, err := HashPassword(NewSecret())
	if err != nil {
		panic(err)
	}
	return h
})

func verifyLimited(password, stored string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case hashSlots <- struct{}{}:
	case <-ctx.Done():
		return false, ErrBusy
	}
	defer func() { <-hashSlots }()
	if stored == "" {
		VerifyPassword(password, dummyHash())
		return false, nil
	}
	return VerifyPassword(password, stored), nil
}

const tempPasswordTTL = 24 * 3600

// ChangePassword is the user's own change. It ends every other browser
// session; signing out computers is a separate choice of the caller.
func (s *Store) ChangePassword(tenant, session, old, next string) error {
	var username, stored string
	if err := s.db.QueryRow(`SELECT username,password_hash FROM tenants WHERE id=?`, tenant).Scan(&username, &stored); err != nil {
		return err
	}
	ok, err := verifyLimited(old, stored)
	if err != nil {
		return err
	}
	if !ok {
		return coded(ErrForbidden, "wrong_password", "原密码不正确")
	}
	if old == next {
		return fmt.Errorf("%w: 新密码不能与原密码相同", ErrInvalid)
	}
	if err = CheckNewPassword(username, next); err != nil {
		return err
	}
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = requireOne(tx.Exec(`UPDATE tenants SET password_hash=?,key_version=key_version+1,temp_password_until=0 WHERE id=? AND password_hash=?`, hash, tenant, stored)); err != nil {
		return conflict("password_changed", "密码已在其他地方修改，请重新登录")
	}
	if _, err = tx.Exec(`DELETE FROM sessions WHERE tenant_id=? AND token_hash<>?`, tenant, session); err != nil {
		return err
	}
	// An administrator without two-step codes sets them up next.
	if _, err = tx.Exec(`UPDATE sessions SET restricted=CASE WHEN EXISTS(SELECT 1 FROM tenants WHERE id=? AND is_admin=1 AND totp_ready=0 AND NOT EXISTS(SELECT 1 FROM administrator_passkeys WHERE tenant_id=tenants.id)) THEN 'totp' ELSE '' END
 WHERE token_hash=? AND restricted='password'`, tenant, session); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO administrator_directory(tenant_id,last_login)
 SELECT tenant_id,? FROM sessions WHERE token_hash=? AND role='platform' AND restricted='' AND verified_at>0
 ON CONFLICT(tenant_id) DO NOTHING`, s.Now().Unix(), session); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, "tenant:"+tenant, "修改密码", "tenant", tenant, "", s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func temporaryPassword() (string, error) {
	b := make([]byte, 14)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(inviteAlphabet))))
		if err != nil {
			return "", err
		}
		b[i] = inviteAlphabet[n.Int64()]
	}
	return string(b), nil
}

// ResetPassword returns a temporary password, shown just once.
func (s *Store) ResetPassword(tenant, actor string) (string, error) {
	return s.resetPassword(tenant, actor, false)
}

// Continue only a pending first sign-in with a still-temporary password.
// The key holder confirms the target. A concurrent enrollment wins.
func (s *Store) ResumeAdministrator(tenant, actor string) (string, error) {
	if actor != "platform_key" {
		return "", ErrForbidden
	}
	return s.resetPassword(tenant, actor, true)
}

func (s *Store) resetPassword(tenant, actor string, resume bool) (string, error) {
	temp, err := temporaryPassword()
	if err != nil {
		return "", err
	}
	hash, err := HashPassword(temp)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if resume {
		var pending bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants t WHERE id=? AND is_admin=1 AND status='active' AND temp_password_until>0 AND totp_ready=0 AND NOT EXISTS(SELECT 1 FROM administrator_passkeys WHERE tenant_id=t.id)) AND NOT EXISTS(SELECT 1 FROM tenants WHERE `+usableAdmin+")", tenant, now).Scan(&pending); err != nil {
			return "", err
		}
		if !pending {
			return "", conflict("setup_changed", "设置状态已改变，请重新登录")
		}
	}
	res, err := tx.Exec(`UPDATE tenants SET password_hash=?,key_version=key_version+1,temp_password_until=? WHERE id=? AND username<>''`, hash, now+tempPasswordTTL, tenant)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", fmt.Errorf("%w: 用户不存在或没有登录账号", ErrNotFound)
	}
	if _, err = tx.Exec(`DELETE FROM sessions WHERE tenant_id=?`, tenant); err != nil {
		return "", err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "重置密码", "tenant", tenant, "已生成一次性临时密码", now); err != nil {
		return "", err
	}
	return temp, tx.Commit()
}

// tempPassword reports whether a password is a temporary one, and an error
// once it is too old to use.
func (s *Store) tempPassword(tenant string) (bool, error) {
	var until int64
	if err := s.db.QueryRow(`SELECT temp_password_until FROM tenants WHERE id=?`, tenant).Scan(&until); err != nil {
		return false, err
	}
	if until != 0 && until <= s.Now().Unix() {
		return true, fmt.Errorf("%w: 临时密码已过期，请联系管理员重新重置", ErrForbidden)
	}
	return until != 0, nil
}

func (s *Store) MustChangePassword(tenant string) (bool, error) { return s.tempPassword(tenant) }

// --- Sessions ---

const (
	RestrictPassword = "password" // must replace a temporary password
	RestrictTOTP     = "totp"     // administrator must set up two-step codes

	adminIdle = 2 * 3600
	stepUpFor = 600
)

type SessionInfo struct {
	Restricted string
	VerifiedAt int64
}

// DescribeSession records where a session came from.
func (s *Store) DescribeSession(hash, ip, agent, restricted string, verified bool) error {
	now := s.Now().Unix()
	at := int64(0)
	if verified {
		at = now
	}
	_, err := s.db.Exec(`UPDATE sessions SET ip=?,agent=?,restricted=?,verified_at=?,created_at=?,seen_at=? WHERE token_hash=?`, ip, clip(agent, 200), restricted, at, now, now, hash)
	if err == nil && verified && restricted == "" {
		_, err = s.db.Exec(`INSERT INTO administrator_directory(tenant_id,last_login) SELECT tenant_id,? FROM sessions WHERE token_hash=? AND role='platform' AND tenant_id<>'' ON CONFLICT(tenant_id) DO UPDATE SET last_login=excluded.last_login`, now, hash)
	}
	return err
}

func clip(s string, n int) string {
	r := []rune(strings.Map(func(c rune) rune {
		if c < 32 || c == 127 {
			return -1
		}
		return c
	}, s))
	return string(r[:min(len(r), n)])
}

// TouchSession reads the state of a session. An administrator session ends
// after two hours in which nobody used it; polling does not count as use.
func (s *Store) TouchSession(hash, role string, active bool) (SessionInfo, error) {
	var v SessionInfo
	var seen int64
	err := s.db.QueryRow(`SELECT restricted,verified_at,seen_at FROM sessions WHERE token_hash=?`, hash).Scan(&v.Restricted, &v.VerifiedAt, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	now := s.Now().Unix()
	if role == "platform" && seen > 0 && seen <= now-adminIdle {
		if err = s.DeleteSession(hash); err != nil {
			return v, err
		}
		return v, ErrNotFound
	}
	if seen == 0 || active && seen <= now-60 {
		_, err = s.db.Exec(`UPDATE sessions SET seen_at=? WHERE token_hash=?`, now, hash)
	}
	return v, err
}

// Fresh reports whether the person proved their second factor just now.
func (v SessionInfo) Fresh(now int64) bool {
	return v.VerifiedAt > now-stepUpFor && v.VerifiedAt <= now
}

func (s *Store) VerifySession(hash string) error {
	_, err := s.db.Exec(`UPDATE sessions SET verified_at=? WHERE token_hash=?`, s.Now().Unix(), hash)
	return err
}

type SessionView struct {
	Current   bool   `json:"current"`
	IP        string `json:"ip"`
	Agent     string `json:"agent"`
	CreatedAt string `json:"createdAt"`
	SeenAt    string `json:"seenAt"`
}

type AuthEvent struct {
	Kind  string `json:"kind"`
	OK    bool   `json:"ok"`
	IP    string `json:"ip"`
	Agent string `json:"agent"`
	At    string `json:"at"`
}

func (s *Store) AuthOverview(tenant, session string) ([]SessionView, []AuthEvent, error) {
	sessions, events := []SessionView{}, []AuthEvent{}
	rows, err := s.db.Query(`SELECT token_hash=?,ip,agent,created_at,seen_at FROM sessions WHERE tenant_id=? AND expires_at>? ORDER BY created_at DESC`, session, tenant, s.Now().Unix())
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var v SessionView
		var created, seen int64
		if err = rows.Scan(&v.Current, &v.IP, &v.Agent, &created, &seen); err != nil {
			rows.Close()
			return nil, nil, err
		}
		v.CreatedAt, v.SeenAt = FormatTime(created), FormatTime(seen)
		sessions = append(sessions, v)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = s.db.Query(`SELECT kind,ok,ip,agent,at FROM auth_events WHERE tenant_id=? ORDER BY id DESC LIMIT 30`, tenant)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v AuthEvent
		var at int64
		if err = rows.Scan(&v.Kind, &v.OK, &v.IP, &v.Agent, &at); err != nil {
			return nil, nil, err
		}
		v.At = FormatTime(at)
		events = append(events, v)
	}
	return sessions, events, rows.Err()
}

func (s *Store) EndOtherSessions(tenant, session string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE tenant_id=? AND token_hash<>?`, tenant, session)
	return err
}

// RecordAuth keeps a sign-in in the history of the user it names, if any.
func (s *Store) RecordAuth(username, kind string, ok bool, ip, agent string) error {
	_, err := s.db.Exec(`INSERT INTO auth_events(tenant_id,kind,ok,ip,agent,at) SELECT id,?,?,?,?,? FROM tenants WHERE username=?`,
		kind, ok, ip, clip(agent, 200), s.Now().Unix(), normalizeUsername(username))
	return err
}

// --- Two-step codes of administrators ---

var errTOTP = coded(ErrForbidden, "totp_invalid", "两步验证码不正确或已使用")

func (s *Store) IsAdmin(tenant string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT is_admin FROM tenants WHERE id=?`, tenant).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return ok, err
}

func (s *Store) HasTOTP(tenant string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT totp_ready FROM tenants WHERE id=?`, tenant).Scan(&ok)
	return ok, err
}

// StartTOTP stores a new secret that counts only after ConfirmTOTP.
func (s *Store) StartTOTP(tenant, session string) (string, error) {
	ready, err := s.HasTOTP(tenant)
	if err != nil {
		return "", err
	}
	if ready {
		return "", conflict("totp_exists", "已设置两步验证。更换前请让其他管理员或管理密钥重置")
	}
	raw := make([]byte, 20)
	if _, err = rand.Read(raw); err != nil {
		return "", err
	}
	seed := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	sealed, err := s.vault.SealSecret("admin-totp", tenant, seed)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err = adminSessionTx(tx, tenant, session, s.Now().Unix()); err != nil {
		return "", err
	}
	if err = requireOneRow(tx.Exec(`UPDATE tenants SET enc_totp=?,totp_last=0 WHERE id=? AND is_admin=1 AND totp_ready=0`, sealed, tenant)); err != nil {
		return "", err
	}
	return seed, tx.Commit()
}

// Wrong two-step codes of one administrator within totpWindow seconds, from
// wherever they come. Then no code counts until the window is over.
const (
	totpMax    = 20
	totpWindow = 86400
)

func totpKey(tenant string) string { return "totp:" + tenant }

// CheckTOTP accepts each code once, one period early or late. After too many
// wrong ones it returns how long to wait.
func (s *Store) CheckTOTP(tenant, code string) (wait int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now, key := s.Now().Unix(), totpKey(tenant)
	var n, since int64
	if err = tx.QueryRow(`SELECT n,since FROM auth_limits WHERE key=?`, key).Scan(&n, &since); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if now-since >= totpWindow || since > now {
		n, since = 0, now
	}
	if n >= totpMax {
		return since + totpWindow - now, nil
	}
	var ready bool
	if err = tx.QueryRow("SELECT totp_ready FROM tenants WHERE id=?", tenant).Scan(&ready); err != nil {
		return 0, err
	}
	if !ready {
		return 0, errTOTP
	}
	wrong := s.checkTOTPTx(tx, tenant, code)
	switch {
	case wrong == nil:
		_, err = tx.Exec(`DELETE FROM auth_limits WHERE key=?`, key)
	case !errors.Is(wrong, errTOTP):
		return 0, wrong
	default:
		_, err = tx.Exec(`INSERT INTO auth_limits(key,n,since) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET n=excluded.n,since=excluded.since,until=0`, key, n+1, since)
		if err == nil && n+1 == totpMax {
			var name string
			if err = tx.QueryRow(`SELECT name FROM tenants WHERE id=?`, tenant).Scan(&name); err == nil {
				err = alertTx(tx, "totp_guessing", clip(name, 100), fmt.Sprintf("24 小时内输错 %d 次，已暂停验证", totpMax), now)
			}
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	return 0, cmp.Or(err, wrong)
}

func (s *Store) checkTOTPTx(tx *sql.Tx, tenant, code string) error {
	var sealed []byte
	var last int64
	if err := tx.QueryRow(`SELECT enc_totp,totp_last FROM tenants WHERE id=?`, tenant).Scan(&sealed, &last); err != nil {
		return err
	}
	if len(sealed) == 0 {
		return errTOTP
	}
	seed, err := s.vault.OpenSecret("admin-totp", tenant, sealed)
	if err != nil {
		return err
	}
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	step := s.Now().Unix() / totpPeriod
	for _, n := range []int64{step, step - 1, step + 1} {
		want, _, err := totpCode(seed, time.Unix(n*totpPeriod, 0))
		if err != nil {
			return err
		}
		if n > last && hmac.Equal([]byte(want), []byte(code)) {
			_, err = tx.Exec(`UPDATE tenants SET totp_last=? WHERE id=?`, n, tenant)
			return err
		}
	}
	return errTOTP
}

func (s *Store) ConfirmTOTP(tenant, session, code string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = adminSessionTx(tx, tenant, session, s.Now().Unix()); err != nil {
		return err
	}
	if err = s.checkTOTPTx(tx, tenant, code); err != nil {
		return err
	}
	now := s.Now().Unix()
	if err = requireOneRow(tx.Exec(`UPDATE tenants SET totp_ready=1,key_version=key_version+1 WHERE id=? AND is_admin=1 AND totp_ready=0`, tenant)); err != nil {
		return err
	}
	// Other sessions were opened without the second factor.
	if _, err = tx.Exec(`DELETE FROM sessions WHERE tenant_id=? AND token_hash<>?`, tenant, session); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE sessions SET restricted='',verified_at=? WHERE token_hash=?`, now, session); err != nil {
		return err
	}
	if err = markAdminLogin(tx, tenant, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, "tenant:"+tenant, "设置两步验证", "tenant", tenant, "", now); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Alerts ---

type SecurityAlert struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
	Count   int64  `json:"count"`
	FirstAt string `json:"firstAt"`
	LastAt  string `json:"lastAt"`
	Seen    bool   `json:"seen"`
}

// alertTx joins repeats within an hour into one line.
func alertTx(tx *sql.Tx, kind, subject, detail string, now int64) error {
	res, err := tx.Exec(`UPDATE security_alerts SET n=n+1,last_at=?,detail=? WHERE id=(SELECT id FROM security_alerts WHERE kind=? AND subject=? AND seen=0 AND last_at>? ORDER BY id DESC LIMIT 1)`, now, detail, kind, subject, now-3600)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = tx.Exec(`INSERT INTO security_alerts(kind,subject,detail,first_at,last_at) VALUES(?,?,?,?,?)`, kind, subject, detail, now, now)
	return err
}

func (s *Store) Alert(kind, subject, detail string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = alertTx(tx, kind, clip(subject, 100), clip(detail, 300), s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Alerts(limit int) ([]SecurityAlert, error) {
	rows, err := s.db.Query(`SELECT id,kind,subject,detail,n,first_at,last_at,seen FROM security_alerts ORDER BY seen,last_at DESC,id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SecurityAlert{}
	for rows.Next() {
		var a SecurityAlert
		var first, last int64
		if err = rows.Scan(&a.ID, &a.Kind, &a.Subject, &a.Detail, &a.Count, &first, &last, &a.Seen); err != nil {
			return nil, err
		}
		a.FirstAt, a.LastAt = FormatTime(first), FormatTime(last)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) MarkAlertsSeen(upTo int64) error {
	_, err := s.db.Exec(`UPDATE security_alerts SET seen=1 WHERE id<=?`, upTo)
	return err
}

// PruneAuth drops old limits, sign-ins, settled alerts and ended requests.
func (s *Store) PruneAuth() error {
	now := s.Now().Unix()
	for _, q := range []struct {
		sql string
		at  int64
	}{
		{`DELETE FROM auth_limits WHERE max(since,until)<?`, now - 2*86400},
		{`DELETE FROM auth_events WHERE at<?`, now - 90*86400},
		{`DELETE FROM security_alerts WHERE seen=1 AND last_at<?`, now - 90*86400},
		{`DELETE FROM client_requests WHERE ` + endedRequest + ` AND created_at<?`, now - closedKept},
	} {
		if _, err := s.db.Exec(q.sql, q.at); err != nil {
			return err
		}
	}
	return nil
}
