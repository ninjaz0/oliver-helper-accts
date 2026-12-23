package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Who signs in to exclusive cards on their own computer.
const (
	ClientLoginOff  = "off"
	ClientLoginTest = "test" // the users that the administrator picked
	ClientLoginOn   = "on"

	clientLoginModeSQL = `COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key='client_login'),'off')`
	// clientLoginSQL is true for a user (alias t) whose computers sign in.
	clientLoginSQL = `(CASE ` + clientLoginModeSQL + ` WHEN 'on' THEN 1 WHEN 'test' THEN t.client_login ELSE 0 END)=1`
)

// How a card reaches one computer.
const (
	LoginDevice   = "device"   // with the login of that computer
	LoginServer   = "server"   // with the login that the server holds
	LoginRequired = "required" // not before somebody signs in there
	LoginBroken   = "broken"   // the login of that computer stopped working
)

// deliveredVersionSQL is what a grant (alias g) delivers: the version of the
// computer's own login, 0 once that has ended, or the generation of the
// server's login. a names the row that has the generation.
func deliveredVersionSQL(g, a string) string {
	return `CASE WHEN ` + g + `.login_id='' THEN ` + a + `.generation
 ELSE COALESCE((SELECT l.version FROM exclusive_logins l WHERE l.id=` + g + `.login_id AND l.state='active'),0) END`
}

// reachTx works out how each card reaches a computer.
func reachTx(tx *sql.Tx, device string, cards ...*ExclusiveCard) error {
	var capable, enabled bool
	err := tx.QueryRow(`SELECT d.client_login,`+clientLoginSQL+` FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE d.id=?`, device).Scan(&capable, &enabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	type login struct {
		id, state string
		version   int64
	}
	own := map[string]login{}
	rows, err := tx.Query(`SELECT card_id,id,version,state FROM exclusive_logins WHERE device_id=? AND state IN ('active','broken')`, device)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var l login
		if err = rows.Scan(&id, &l.id, &l.version, &l.state); err != nil {
			return err
		}
		own[id] = l
	}
	for _, a := range cards {
		l := own[a.ID]
		a.Login, a.LoginVersion, a.loginID = "", 0, ""
		if a.Status != "assigned" && a.Status != "needs_relogin" {
			continue
		}
		a.Status = "assigned"
		switch {
		case capable && l.state == "active":
			a.Login, a.LoginVersion, a.loginID = LoginDevice, l.version, l.id
		case a.serverReady():
			a.Login = LoginServer
			a.computers = false // only the server's token counts here
		case capable && l.state == "broken":
			a.Login = LoginBroken
		case capable && enabled:
			a.Login = LoginRequired
		case enabled || a.computers:
			a.Status = "update_required"
		default:
			a.Status = "needs_relogin"
		}
		a.judgeQuota()
	}
	return rows.Err()
}

// usable explains why a card cannot be used at all on the computer it was read
// for. A card that only waits for a sign-in is usable.
func (a *ExclusiveCard) usable() error {
	switch a.Status {
	case "assigned":
		return nil
	case "fault":
		return conflict("card_fault", "OpenAI 没有接受这个账号的登录，请联系管理员处理")
	case "update_required":
		return conflict("client_update", "这个账号要在电脑上登录，请先把 Oliver ACCTS 更新到最新版本")
	default:
		return fmt.Errorf("%w: 账号已到期、需要重新授权或正在核验授权", ErrConflict)
	}
}

// ---------- the switch ----------

type ClientLoginSettings struct {
	Mode string `json:"mode"`
	// Testers are the users that take part while the mode is test.
	Testers []string `json:"testers"`
	// Rules replace the ones that clients were built with, empty for none.
	Rules string `json:"rules"`
	// Waiting cards can only be sold while the switch is on.
	Unverified int64 `json:"unverified"`
}

func (s *Store) ClientLoginSettings() (ClientLoginSettings, error) {
	out := ClientLoginSettings{}
	err := s.db.QueryRow(`SELECT `+clientLoginModeSQL+`,COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key='signin_rules'),''),
 (SELECT count(*) FROM exclusive_accounts WHERE tenant_id IS NULL AND generation=0 AND plan_type<>'' AND fault='')`).Scan(&out.Mode, &out.Rules, &out.Unverified)
	if err != nil {
		return out, err
	}
	out.Testers, err = s.queryIDs(`SELECT id FROM tenants WHERE client_login=1 ORDER BY created_at`)
	if out.Testers == nil {
		out.Testers = []string{}
	}
	return out, err
}

func setMetaTx(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(`INSERT INTO meta(key,value) VALUES(?1,?2) ON CONFLICT(key) DO UPDATE SET value=?2`, key, value)
	return err
}

// SetClientLogin changes who signs in on their own computer. Sign-ins that
// exist go on until their service ends.
func (s *Store) SetClientLogin(mode string, testers []string, actor string) error {
	if mode != ClientLoginOff && mode != ClientLoginTest && mode != ClientLoginOn {
		return fmt.Errorf("%w: 请选择关闭、仅试用用户或全部", ErrInvalid)
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = setMetaTx(tx, "client_login", mode); err != nil {
		return err
	}
	if testers != nil {
		if _, err = tx.Exec(`UPDATE tenants SET client_login=0 WHERE client_login=1`); err != nil {
			return err
		}
		for _, id := range testers {
			if err = requireOne(tx.Exec(`UPDATE tenants SET client_login=1 WHERE id=? AND user_kind='exclusive'`, id)); err != nil {
				return fmt.Errorf("%w: 试用名单里只能是独享用户", ErrInvalid)
			}
		}
	}
	name := map[string]string{ClientLoginOff: "关闭", ClientLoginTest: "仅试用用户", ClientLoginOn: "全部"}[mode]
	if err = s.recordAuditTx(tx, "", actor, "exclusive.client_login", "settings", "client_login", "在用户电脑上登录："+name, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// SetSigninRules stores page rules that the caller has checked. Empty rules
// bring back the built-in ones.
func (s *Store) SetSigninRules(rules, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	detail := "登录页识别规则已更新"
	if rules == "" {
		detail = "登录页识别规则已恢复默认"
		_, err = tx.Exec(`DELETE FROM meta WHERE key='signin_rules'`)
	} else {
		err = setMetaTx(tx, "signin_rules", rules)
	}
	if err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "exclusive.signin_rules", "settings", "signin_rules", detail, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// SetDeviceFeatures records whether the client on a computer can sign in. A
// change of clients may change how its card is delivered.
func (s *Store) SetDeviceFeatures(tenant, device string, clientLogin bool) error {
	var same bool
	err := s.db.QueryRow(`SELECT client_login=? FROM devices WHERE id=? AND status='active'`, clientLogin, device).Scan(&same)
	if errors.Is(err, sql.ErrNoRows) || same {
		return nil
	}
	if err != nil {
		return err
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE devices SET client_login=? WHERE id=?`, clientLogin, device); err != nil {
		return err
	}
	var exclusive bool
	if err = tx.QueryRow(`SELECT user_kind='exclusive' FROM tenants WHERE id=?`, tenant).Scan(&exclusive); err != nil {
		return err
	}
	if !exclusive {
		return tx.Commit()
	}
	return s.commitExclusive(tx, tenant, "", false)
}

// ---------- sign-ins of computers ----------

// DeviceLoginInput is what a computer uploads. The identity comes from the
// tokens, not from separate fields.
type DeviceLoginInput struct {
	Version     int64
	Bundle      vault.TokenBundle
	Email       string
	AccountID   string
	UserID      string
	PlanType    string
	ATExpiresAt int64
	// PasswordRefused: only the emailed code worked.
	PasswordRefused bool
}

func (DeviceLoginInput) String() string   { return "[REDACTED DeviceLoginInput]" }
func (DeviceLoginInput) GoString() string { return "[REDACTED DeviceLoginInput]" }

// StartDeviceLogin authorizes a sign-in on a computer and says what it needs.
type DeviceLoginStart struct {
	Flow                      string
	Email, Plan, Inbox, Rules string
}

func (DeviceLoginStart) String() string   { return "[REDACTED DeviceLoginStart]" }
func (DeviceLoginStart) GoString() string { return "[REDACTED DeviceLoginStart]" }

// maxFaults is how often OpenAI may refuse an account in a row. Trying on
// could lock it.
const maxFaults = 2

// signinLife is how long after its start the result of a sign-in counts. A
// computer gives up after 15 minutes.
const signinLife = 60 * 60

func (s *Store) StartDeviceLogin(tenant, device, card string) (DeviceLoginStart, error) {
	var out DeviceLoginStart
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	a, err := s.signinCardTx(tx, tenant, device, card)
	if err != nil {
		return out, err
	}
	if a.faultCount >= maxFaults {
		return out, conflict("card_fault", "这个账号连续登录失败，已停止自动登录。请联系管理员处理")
	}
	var sealed []byte
	err = tx.QueryRow(`SELECT enc_profile,COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key='signin_rules'),'') FROM exclusive_accounts WHERE id=?`, card).Scan(&sealed, &out.Rules)
	if err != nil {
		return out, err
	}
	p, err := s.vault.OpenExclusiveProfile(card, a.Email, sealed)
	if err != nil {
		return out, err
	}
	now := s.Now().Unix()
	out.Flow, out.Email, out.Plan, out.Inbox = NewID("sgn"), a.Email, a.PlanType, p.Inbox
	if _, err = tx.Exec(`DELETE FROM exclusive_signins WHERE began_at<=?`, now-signinLife); err != nil {
		return out, err
	}
	if _, err = tx.Exec(`INSERT INTO exclusive_signins(flow,card_id,device_id,turn,began_at) SELECT ?,id,?,signin_turn,? FROM exclusive_accounts WHERE id=?`, out.Flow, device, now, card); err != nil {
		return out, err
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "exclusive.login_start", "exclusive", card, "电脑开始登录账号", now); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

// signinCardTx returns a card that this computer may sign in to right now.
func (s *Store) signinCardTx(tx *sql.Tx, tenant, device, card string) (ExclusiveCard, error) {
	a, err := ownedExclusiveTx(tx, tenant, device, card, s.Now().Unix())
	if err != nil {
		return a, err
	}
	var capable, enabled bool
	if err = tx.QueryRow(`SELECT d.client_login,`+clientLoginSQL+` FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE d.id=?`, device).Scan(&capable, &enabled); err != nil {
		return a, err
	}
	// A computer that signed in before may do so again after the switch.
	if !capable || !enabled && a.Login != LoginDevice && a.Login != LoginBroken {
		return a, conflict("client_login_off", "这个账号目前不需要在电脑上登录，请直接上号")
	}
	return a, nil
}

// checkUpload compares an uploaded login with the card it is meant for.
func (s *Store) checkUploadTx(tx *sql.Tx, a ExclusiveCard, except string, in DeviceLoginInput) (string, error) {
	if in.Version < 1 || in.AccountID == "" || in.UserID == "" || in.Bundle.AccessToken == "" || !in.Bundle.HasRefreshToken() ||
		in.Bundle.RefreshToken == vault.PlaceholderRefreshToken || in.ATExpiresAt <= s.Now().Unix() {
		return "", fmt.Errorf("%w: 登录信息不完整或已过期，请重新登录", ErrInvalid)
	}
	if !strings.EqualFold(strings.TrimSpace(in.Email), a.Email) {
		return "", conflict("wrong_account", "登录的不是这个账号，请重新登录")
	}
	if a.UserID != "" && a.UserID != in.UserID {
		return "", conflict("wrong_account", "登录的用户和这张卡不一致，请联系管理员")
	}
	fp := s.rtFingerprint(in.Bundle)
	var taken bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE rt_fingerprint=?1 AND id<>?2 AND state IN ('active','ending'))
 OR EXISTS(SELECT 1 FROM exclusive_accounts WHERE rt_fingerprint=?1) OR EXISTS(SELECT 1 FROM accounts WHERE rt_fingerprint=?1)
 OR EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=?1)`, fp, except).Scan(&taken)
	if err != nil {
		return "", err
	}
	if taken {
		return "", conflict("login_reused", "这份登录已在别处使用，请重新登录")
	}
	return fp, nil
}

// ErrPlanMismatch: the sign-in worked, but not for what was sold.
var ErrPlanMismatch = conflict("plan_mismatch", "账号的套餐和购买的不同")

// SaveDeviceLogin stores a finished sign-in. It replaces an earlier one of the
// same computer, which is revoked.
func (s *Store) SaveDeviceLogin(tenant, device, card string, in DeviceLoginInput) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	a, err := s.signinCardTx(tx, tenant, device, card)
	if err != nil {
		return err
	}
	// The answer to an upload can get lost. Repeating it changes nothing.
	var saved bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE card_id=? AND device_id=? AND state='active' AND rt_fingerprint=?)`, card, device, s.rtFingerprint(in.Bundle)).Scan(&saved); err != nil || saved {
		return err
	}
	fp, err := s.checkUploadTx(tx, a, "", in)
	if err != nil {
		return err
	}
	plan := ExclusivePlan(in.PlanType)
	if plan == "" || a.PlanType != "" && plan != a.PlanType {
		return ErrPlanMismatch
	}
	if err = s.endLoginsTx(tx, `card_id=? AND device_id=?`, "重新登录", true, now, card, device); err != nil {
		return err
	}
	id := NewID("lgn")
	sealed, err := s.vault.Encrypt(id, in.Bundle)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO exclusive_logins(id,card_id,device_id,tenant_id,version,state,enc_tokens,rt_fingerprint,chatgpt_account_id,chatgpt_user_id,plan_type,at_expires_at,created_at,uploaded_at,used_at)
 VALUES(?,?,?,?,?,'active',?,?,?,?,?,?,?,?,?)`, id, card, device, tenant, in.Version, sealed, fp, in.AccountID, in.UserID, plan, in.ATExpiresAt, now, now, now); err != nil {
		return err
	}
	note := ""
	if in.PasswordRefused {
		note = "OpenAI 没有接受密码，这次用邮箱验证码登录"
	}
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET plan_type=?,verified_at=CASE WHEN verified_at=0 THEN ? ELSE verified_at END,fault='',fault_at=0,fault_count=0,login_note=?,signin_turn=signin_turn+1 WHERE id=?`, plan, now, note, card); err != nil {
		return err
	}
	if err = resumeOrderTx(tx, card, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "exclusive.device_login", "exclusive", card, cmp.Or(note, "已在电脑上登录"), now); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", true)
}

// ownLoginTx finds a computer's login. What becomes of it counts while its card
// waits for the administrator as well: that decides what goes on afterwards.
func (s *Store) ownLoginTx(tx *sql.Tx, tenant, device, card string) (id string, version int64, fp, account, user string, err error) {
	if a, e := ownedExclusiveTx(tx, tenant, device, card, s.Now().Unix()); e != nil && a.Status != "fault" {
		err = e
		return
	}
	err = tx.QueryRow(`SELECT id,version,rt_fingerprint,chatgpt_account_id,chatgpt_user_id FROM exclusive_logins WHERE card_id=? AND device_id=? AND state='active'`, card, device).
		Scan(&id, &version, &fp, &account, &user)
	if errors.Is(err, sql.ErrNoRows) {
		err = conflict("login_ended", "这台电脑的登录已结束，请重新登录")
	}
	return
}

// RenewDeviceLogin stores what the computer got when it renewed its login.
// Repeating an upload changes nothing.
func (s *Store) RenewDeviceLogin(tenant, device, card string, in DeviceLoginInput) error {
	return s.replaceTokens(tenant, device, card, in, DeviceOwner(device))
}

func (s *Store) replaceTokens(tenant, device, card string, in DeviceLoginInput, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=? AND tenant_id=?`, card, tenant), now)
	if err != nil {
		return err
	}
	id, version, old, account, user, err := s.ownLoginTx(tx, tenant, device, card)
	if err != nil {
		return err
	}
	fp, err := s.checkUploadTx(tx, a, id, in)
	if err != nil {
		return err
	}
	if in.AccountID != account || in.UserID != user {
		return conflict("wrong_account", "续签后的身份和登录时不同，请重新登录")
	}
	if in.Version <= version {
		if in.Version == version && fp == old {
			return tx.Commit()
		}
		return conflict("login_outdated", "服务器有更新的登录，请先取回")
	}
	sealed, err := s.vault.Encrypt(id, in.Bundle)
	if err != nil {
		return err
	}
	if err = requireOne(tx.Exec(`UPDATE exclusive_logins SET version=?,enc_tokens=?,rt_fingerprint=?,at_expires_at=?,uploaded_at=?,used_at=? WHERE id=? AND version=?`,
		in.Version, sealed, fp, in.ATExpiresAt, now, now, id, version)); err != nil {
		return err
	}
	// OpenAI renewed it, so the account was not gone before it was taken out of
	// use, whatever another computer said.
	if _, err = tx.Exec(`UPDATE shop_orders SET paused_at=max(paused_at,(SELECT fault_at FROM exclusive_accounts WHERE id=?1)) WHERE card_id=?1 AND status='aftersale' AND reissue=0`, card); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "exclusive.device_renew", "exclusive", card, fmt.Sprintf("电脑上的登录已续签，第 %d 次", in.Version-1), now); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if s.OnExclusiveDelivery != nil {
		s.OnExclusiveDelivery(ExclusiveDelivery{DeviceID: device, Refresh: true})
	}
	return nil
}

// DeviceLoginTokens returns a computer's own login to that computer, if the
// server has a newer version. That happens after the administrator renewed it.
func (s *Store) DeviceLoginTokens(tenant, device, card string, have int64) (int64, vault.TokenBundle, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, vault.TokenBundle{}, err
	}
	defer tx.Rollback()
	id, version, _, _, _, err := s.ownLoginTx(tx, tenant, device, card)
	if err != nil {
		return 0, vault.TokenBundle{}, err
	}
	if version <= have {
		return version, vault.TokenBundle{}, nil
	}
	var sealed []byte
	if err = tx.QueryRow(`SELECT enc_tokens FROM exclusive_logins WHERE id=?`, id).Scan(&sealed); err != nil {
		return 0, vault.TokenBundle{}, err
	}
	b, err := s.vault.Decrypt(id, sealed)
	if err != nil {
		return 0, vault.TokenBundle{}, err
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "exclusive.device_fetch", "exclusive", card, "电脑取回了服务器代为续签的登录", s.Now().Unix()); err != nil {
		return 0, vault.TokenBundle{}, err
	}
	return version, b, tx.Commit()
}

// LoseDeviceLogin records that OpenAI does not accept a computer's login any
// more. The card leaves that computer until somebody signs in again.
func (s *Store) LoseDeviceLogin(tenant, device, card string, version int64) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id, current, _, _, _, err := s.ownLoginTx(tx, tenant, device, card)
	if err != nil {
		return err
	}
	if version < current {
		return conflict("login_outdated", "服务器有更新的登录，请先取回")
	}
	now := s.Now().Unix()
	if err = requireOne(tx.Exec(`UPDATE exclusive_logins SET state='broken',enc_tokens=NULL,rt_fingerprint='',end_reason='OpenAI 不再接受这份登录',lost_at=? WHERE id=? AND state='active'`, now, id)); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "exclusive.device_lost", "exclusive", card, "电脑上的登录已失效，等待重新登录", now); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", true)
}

// SaveDeviceQuota takes a reading that a computer made with its own login. It
// reports whether the subscription looks wrong. The caller then asks OpenAI
// itself, because a computer can report anything.
// readAt is when it was made, 0 for now: readings of several computers can
// arrive in another order.
func (s *Store) SaveDeviceQuota(tenant, device, card, plan string, q QuotaSnapshot, problem string, readAt int64) (suspicious bool, err error) {
	now := s.Now().Unix()
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer s.rollbackTx(tx)
	a, err := ownedExclusiveTx(tx, tenant, device, card, now)
	if err != nil {
		return false, err
	}
	if a.Login != LoginDevice {
		return false, conflict("login_ended", "这台电脑的登录已结束，请重新登录")
	}
	if readAt <= 0 || readAt > now {
		readAt = now
	}
	if readAt < a.sampledAt {
		return false, nil // a newer one is known
	}
	var windows []ExclusiveWindow
	problem = strings.TrimSpace(problem)
	if problem == "" {
		if plan != "" && ExclusivePlan(plan) != a.PlanType {
			problem, suspicious = "订阅和购买的不同，正在核对", true
		} else {
			windows, problem = exclusiveWindows(a.PlanType, q, now)
		}
	} else if r := []rune(problem); len(r) > 60 {
		problem = string(r[:60])
	}
	if err = a.saveReadingTx(tx, windows, s.sanitizeText(problem), readAt, now); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE exclusive_logins SET used_at=? WHERE card_id=? AND device_id=? AND state='active'`, now, card, device); err != nil {
		return false, err
	}
	// Automatic switching looks at the new reading right away.
	return suspicious, s.commitExclusive(tx, tenant, "", false)
}

// ---------- accounts that cannot be signed in to ----------

// What happened to the order behind an account that OpenAI refused.
const (
	FaultReplaced = "replaced" // another card was delivered
	FaultWaiting  = "waiting"  // the next card in stock will be
	FaultManual   = "manual"   // an administrator has to look
)

var faultNotes = map[string]string{
	"password": "OpenAI 不接受密码", "code": "OpenAI 不接受两步码", "blocked": "OpenAI 已停用这个账号", "missing": "这个邮箱没有注册 OpenAI 账号",
	"mail": "必须用邮箱验证码登录，但取不到验证码", "plan": "登录后的套餐和录入的不同",
}

type FaultOutcome struct {
	Outcome string `json:"outcome"`
	// CardID is the card that took the place of the broken one.
	CardID string `json:"id,omitempty"`
}

// lostFaults say that the account itself is gone. The others can also mean that
// its owner changed something.
var lostFaults = map[string]bool{"blocked": true, "missing": true, "plan": true}

// FailDeviceLogin records that an account cannot be signed in to. A card that
// has never worked is replaced on the spot, once per order. One that worked and
// is gone waits for the administrator, and its clock stops. flow names the
// sign-in, see StartDeviceLogin.
func (s *Store) FailDeviceLogin(tenant, device, card, flow, fault string) (FaultOutcome, error) {
	note, known := faultNotes[fault]
	if !known {
		return FaultOutcome{}, fmt.Errorf("%w: 不认识的失败原因", ErrInvalid)
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return FaultOutcome{}, err
	}
	defer s.rollbackTx(tx)
	now, actor := s.Now().Unix(), DeviceOwner(device)
	var current bool
	var began int64
	err = tx.QueryRow(`SELECT n.turn=x.signin_turn,n.began_at FROM exclusive_signins n JOIN exclusive_accounts x ON x.id=n.card_id
 WHERE n.flow=? AND n.card_id=? AND n.device_id=? AND n.began_at>?`, flow, card, device, now-signinLife).Scan(&current, &began)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !current {
		return FaultOutcome{}, conflict("flow_missing", "账号状态已变化，请重新点「一键上号」")
	}
	if err != nil {
		return FaultOutcome{}, err
	}
	a, err := s.signinCardTx(tx, tenant, device, card)
	if a.Status == "expired" && a.VerifiedAt != "" && lostFaults[fault] {
		return s.failLateTx(tx, a, device, fault, began, now)
	}
	if err != nil {
		return FaultOutcome{}, err
	}
	out := FaultOutcome{Outcome: FaultManual}
	if err = s.recordAuditTx(tx, tenant, actor, "exclusive.login_failed", "exclusive", card, note, now); err != nil {
		return out, err
	}
	if a.VerifiedAt != "" && lostFaults[fault] {
		if _, err = tx.Exec(`UPDATE exclusive_accounts SET fault=?,fault_at=?,fault_count=fault_count+1,login_note=? WHERE id=?`, fault, now, note, card); err != nil {
			return out, err
		}
		since, err := lostSinceTx(tx, a, device, now)
		if err != nil {
			return out, err
		}
		if err = pauseOrderTx(tx, card, note, since, now); err != nil {
			return out, err
		}
		return out, s.commitExclusive(tx, tenant, "", true)
	}
	if a.VerifiedAt != "" {
		// It worked before. The owner may have changed the password, and other
		// computers go on with the login they have.
		if _, err = tx.Exec(`UPDATE exclusive_accounts SET fault_count=fault_count+1,login_note=? WHERE id=?`, note, card); err != nil {
			return out, err
		}
		return out, tx.Commit()
	}
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET fault=?,fault_at=?,fault_count=fault_count+1,login_note=? WHERE id=?`, fault, now, note, card); err != nil {
		return out, err
	}
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.card_id=? AND o.status='active' AND o.ends_at>?`, card, now))
	if errors.Is(err, ErrNotFound) {
		return out, s.commitExclusive(tx, tenant, "", true)
	}
	if err != nil {
		return out, err
	}
	var replaced bool
	if err = tx.QueryRow(`SELECT auto_replaced FROM shop_orders WHERE id=?`, o.ID).Scan(&replaced); err != nil {
		return out, err
	}
	if replaced {
		if err = pauseOrderTx(tx, card, note, now, now); err != nil {
			return out, err
		}
		return out, s.commitExclusive(tx, tenant, "", true)
	}
	if err = s.reissueTx(tx, o, note+"，自动更换", "system", now); err != nil {
		return out, err
	}
	if err = requireOne(tx.Exec(`UPDATE shop_orders SET auto_replaced=1 WHERE id=?`, o.ID)); err != nil {
		return out, err
	}
	out.Outcome = FaultWaiting
	if out.CardID, err = s.deliverWaitingTx(tx, o.ID, now); err != nil {
		return out, err
	}
	if out.CardID != "" {
		out.Outcome = FaultReplaced
	}
	return out, s.commitExclusive(tx, tenant, "", true)
}

// lostSinceTx tells since when the owner of a card that is gone could not use it:
// since this computer's login ended, or since the card last proved to work
// anywhere after that. Without such an end it is now.
func lostSinceTx(tx *sql.Tx, a ExclusiveCard, device string, now int64) (int64, error) {
	var lost, worked int64
	err := tx.QueryRow(`SELECT COALESCE(max(CASE WHEN device_id=? THEN lost_at END),0),COALESCE(max(uploaded_at),0) FROM exclusive_logins WHERE card_id=? AND tenant_id=?`, device, a.ID, a.TenantID).Scan(&lost, &worked)
	if err != nil || lost == 0 {
		return now, err
	}
	return min(max(lost, worked, a.sampledAt, a.AuthorizedAt), now), nil
}

// failLateTx keeps the time that was left when a card was lost before its
// service ended, although OpenAI's word on it came after the end. The server
// must have known the loss, and the sign-in must have begun, before the end.
// Both are times of the server, so nobody can claim them later.
func (s *Store) failLateTx(tx *sql.Tx, a ExclusiveCard, device, fault string, began, now int64) (FaultOutcome, error) {
	over := conflict("card_over", "这个账号的服务已结束")
	since, err := lostSinceTx(tx, a, device, now)
	if err != nil {
		return FaultOutcome{}, err
	}
	var id string
	err = tx.QueryRow(`UPDATE shop_orders SET status='aftersale',paused_at=?1,closed_at=0 WHERE card_id=?2 AND tenant_id=?3 AND effect='exclusive' AND parent_id=''
 AND status IN ('active','ended') AND ends_at>?1 AND ends_at>?4 RETURNING id`, since, a.ID, a.TenantID, began).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return FaultOutcome{}, over
	}
	if err != nil {
		return FaultOutcome{}, err
	}
	note := faultNotes[fault]
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET fault=?,fault_at=?,fault_count=fault_count+1,login_note=?,ends_at=? WHERE id=?`, fault, now, note, int64(stockEndsAt), a.ID); err != nil {
		return FaultOutcome{}, err
	}
	if err = orderEventTx(tx, id, OrderAftersale, "system", note+"，到期前已失效，剩余时间已保留", now); err != nil {
		return FaultOutcome{}, err
	}
	if err = s.recordAuditTx(tx, a.TenantID, DeviceOwner(device), "exclusive.login_failed", "exclusive", a.ID, note, now); err != nil {
		return FaultOutcome{}, err
	}
	return FaultOutcome{Outcome: FaultManual}, s.commitExclusive(tx, a.TenantID, "", true)
}

// deliverWaitingTx serves one order at once if it is next in line.
func (s *Store) deliverWaitingTx(tx *sql.Tx, order string, now int64) (string, error) {
	o, err := orderTx(tx, order)
	if err != nil {
		return "", err
	}
	head, card, err := nextDeliveryTx(tx, o.Plan, now)
	if err != nil || head.ID != order {
		return "", err
	}
	return card, s.deliverOrderTx(tx, head, card, now)
}

// ConfirmFault takes a card out of use after the server itself found that the
// subscription ended. The time that is left is kept for the owner.
func (s *Store) ConfirmFault(card, fault string) error {
	note, known := faultNotes[fault]
	if !known {
		return ErrInvalid
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, card), now)
	if err != nil || a.Fault != "" || a.Status == "expired" {
		return err
	}
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET fault=?,fault_at=?,login_note=? WHERE id=?`, fault, now, note, card); err != nil {
		return err
	}
	if err = pauseOrderTx(tx, card, note, now, now); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, a.TenantID, "scheduler", "exclusive.fault", "exclusive", card, note, now); err != nil {
		return err
	}
	return s.commitExclusive(tx, a.TenantID, "", true)
}

// ExclusiveEdit changes what an administrator entered. Empty fields stay.
type ExclusiveEdit struct {
	Password   string `json:"password"`
	TOTPSecret string `json:"totpSecret"`
	// InboxURL replaces the link, nil keeps it and "" removes it.
	InboxURL *string `json:"inboxUrl"`
	Plan     string  `json:"plan"`
}

func (ExclusiveEdit) String() string   { return "[REDACTED ExclusiveEdit]" }
func (ExclusiveEdit) GoString() string { return "[REDACTED ExclusiveEdit]" }

// EditExclusive corrects a card and clears its fault. A card that was taken
// back from its owner returns to stock only with a new password, because the
// owner has seen the old one.
func (s *Store) EditExclusive(id string, in ExclusiveEdit, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), now)
	if errors.Is(err, ErrNotFound) {
		return deletedOrMissing(tx, id)
	}
	if err != nil {
		return err
	}
	var sealed []byte
	if err = tx.QueryRow(`SELECT enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&sealed); err != nil {
		return err
	}
	p, err := s.vault.OpenExclusiveProfile(id, a.Email, sealed)
	if err != nil {
		return err
	}
	old := p
	var changed []string
	if in.Password != "" {
		if err = checkPassword(in.Password); err != nil {
			return err
		}
		if p.Password = in.Password; p.Password != old.Password {
			changed = append(changed, "密码")
		}
	}
	if in.TOTPSecret != "" {
		if p.TOTPSecret, err = cleanSeed(in.TOTPSecret); err != nil {
			return err
		}
		if p.TOTPSecret != old.TOTPSecret {
			changed = append(changed, "两步验证密钥")
		}
	}
	if in.InboxURL != nil {
		if p.Inbox, err = cleanInbox(*in.InboxURL); err != nil {
			return err
		}
		if p.Inbox != old.Inbox {
			changed = append(changed, "取信链接")
		}
	}
	plan := a.PlanType
	if in.Plan != "" && in.Plan != plan {
		if in.Plan != "plus" && in.Plan != "pro" {
			return fmt.Errorf("%w: 请选择 Plus 或 Pro", ErrInvalid)
		}
		if a.VerifiedAt != "" && a.Fault != "plan" {
			return conflict("plan_fixed", "登录过的账号，套餐以登录结果为准，不能修改")
		}
		plan = in.Plan
		changed = append(changed, "套餐")
	}
	if len(changed) == 0 && a.Fault == "" && a.faultCount == 0 {
		return nil
	}
	over := a.TenantID != "" && a.endsUnix <= now
	if over && a.Fault == "" {
		return conflict("card_over", "这个账号的服务已结束，不能再修改")
	}
	restock := over
	if restock && p.Password == old.Password {
		return conflict("password_seen", "这个账号交付过，用户可能看过密码。请先换新密码，再重新入库")
	}
	if sealed, err = s.vault.SealExclusiveProfile(id, a.Email, p); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE exclusive_accounts SET enc_profile=?,has_inbox=?,plan_type=?,fault='',fault_at=0,fault_count=0,login_note='',signin_turn=signin_turn+1 WHERE id=?`, sealed, p.Inbox != "", plan, id); err != nil {
		return err
	}
	detail := "已清除登录失败的记录"
	if len(changed) > 0 {
		detail = "已修改" + strings.Join(changed, "、")
	}
	owner := a.TenantID
	if restock {
		detail += "，账号重新入库"
		if err = s.endLoginsTx(tx, `card_id=?`, "账号重新入库", true, now, id); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE exclusive_accounts SET tenant_id=NULL,ends_at=?,service_started_at=0,verified_at=0,quota_json='',quota_updated_at=0,quota_error='',sample_id='' WHERE id=?`, int64(stockEndsAt), id); err != nil {
			return err
		}
	} else if owner != "" && (a.computers || a.serverReady()) {
		// A login survived the trouble, so the card is in use from now on.
		if err = resumeOrderTx(tx, id, now); err != nil {
			return err
		}
	}
	if err = s.recordAuditTx(tx, owner, actor, "exclusive.edit", "exclusive", id, detail, now); err != nil {
		return err
	}
	return s.commitExclusive(tx, owner, "", true)
}

// ---------- the end of a sign-in ----------

// endLoginsTx ends the open sign-ins that match, and lets the server revoke
// them if it still can.
func (s *Store) endLoginsTx(tx *sql.Tx, where, reason string, revoke bool, now int64, args ...any) error {
	_, err := tx.Exec(`UPDATE exclusive_logins SET ended_at=?1,end_reason=?2,next_attempt_at=?1,
 state=CASE WHEN enc_tokens IS NOT NULL AND ?3 THEN 'ending' ELSE 'ended' END,
 revoke_status=CASE WHEN enc_tokens IS NOT NULL AND ?3 THEN 'pending' ELSE '' END,
 enc_tokens=CASE WHEN ?3 THEN enc_tokens ELSE NULL END,
 rt_fingerprint=CASE WHEN ?3 THEN rt_fingerprint ELSE '' END
 WHERE state IN ('active','broken') AND `+numbered(where, 4), append([]any{now, reason, revoke}, args...)...)
	return err
}

// loginsToRevokeTx reads the refresh tokens of the sign-ins that a deletion
// ends. Earlier ones are being revoked already.
func (s *Store) loginsToRevokeTx(tx *sql.Tx, card string) ([]string, error) {
	rows, err := tx.Query(`SELECT id,enc_tokens FROM exclusive_logins WHERE card_id=? AND state='active' ORDER BY id`, card)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		var sealed []byte
		if err = rows.Scan(&id, &sealed); err != nil {
			return nil, err
		}
		if b, err := s.vault.Decrypt(id, sealed); err == nil {
			out = append(out, strings.TrimSpace(b.RefreshToken))
		}
	}
	return out, rows.Err()
}

// numbered gives the plain parameters of a condition the numbers that follow.
func numbered(where string, from int) string {
	var b strings.Builder
	for i, part := range strings.Split(where, "?") {
		if i > 0 {
			fmt.Fprintf(&b, "?%d", from+i-1)
		}
		b.WriteString(part)
	}
	return b.String()
}

// EndDeviceLogins ends every sign-in whose reason to exist is gone: the
// service ended, the card moved on or was deleted, the computer signed out, or
// the user was suspended. It reports whether there is anything to revoke.
func (s *Store) EndDeviceLogins() (bool, error) {
	now := s.Now().Unix()
	const over = `(NOT EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=exclusive_logins.card_id AND x.tenant_id=exclusive_logins.tenant_id AND x.ends_at>?)
 OR NOT EXISTS(SELECT 1 FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE d.id=exclusive_logins.device_id AND d.status='active'
  AND t.id=exclusive_logins.tenant_id AND t.status='active' AND t.user_kind='exclusive'))`
	var due bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE state IN ('active','broken') AND `+over+`)`, now).Scan(&due); err != nil || !due {
		return false, err
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = s.endLoginsTx(tx, over, "服务已结束", true, now, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// EndDeviceLogin ends one sign-in for the administrator.
func (s *Store) EndDeviceLogin(card, login, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var tenant, name string
	err = tx.QueryRow(`SELECT l.tenant_id,COALESCE(d.name,'') FROM exclusive_logins l LEFT JOIN devices d ON d.id=l.device_id WHERE l.id=? AND l.card_id=? AND l.state IN ('active','broken')`, login, card).Scan(&tenant, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 这份登录已经结束，请刷新列表", ErrNotFound)
	}
	if err != nil {
		return err
	}
	if err = s.endLoginsTx(tx, `id=?`, "管理员撤销", true, now, login); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "exclusive.device_revoke", "exclusive", card, "已撤销「"+name+"」上的登录", now); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", true)
}

// ProcessLoginRevocation makes one attempt to revoke an ended sign-in, outside
// all transactions. Only one worker runs. A crash can repeat an attempt but
// never drops one.
func (s *Store) ProcessLoginRevocation(ctx context.Context, revoke func(context.Context, string) error) (bool, error) {
	var id string
	var sealed []byte
	var attempts int
	var ended int64
	now := s.Now().Unix()
	err := s.db.QueryRowContext(ctx, `SELECT id,enc_tokens,revoke_attempts,ended_at FROM exclusive_logins WHERE state='ending' AND next_attempt_at<=? ORDER BY next_attempt_at,id LIMIT 1`, now).
		Scan(&id, &sealed, &attempts, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	until, status, next := ended+revokeWindow, "failed", int64(0)
	if b, openErr := s.vault.Decrypt(id, sealed); openErr == nil && now < until {
		call, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = revoke(call, b.RefreshToken)
		cancel()
		now = s.Now().Unix()
		switch {
		case err == nil:
			status = "accepted"
		case ctx.Err() != nil:
			return false, ctx.Err()
		case now < until:
			status, next = "pending", min(until, now+min(int64(3600), int64(30)<<min(attempts, 7)))
		}
	}
	return true, requireOne(s.db.Exec(`UPDATE exclusive_logins SET revoke_attempts=revoke_attempts+1,revoke_status=?1,next_attempt_at=?2,
 state=CASE WHEN ?1='pending' THEN 'ending' ELSE 'ended' END,
 enc_tokens=CASE WHEN ?1='pending' THEN enc_tokens ELSE NULL END,
 rt_fingerprint=CASE WHEN ?1='pending' THEN rt_fingerprint ELSE '' END WHERE id=?3 AND state='ending' AND revoke_attempts=?4`, status, next, id, attempts))
}

// ---------- the administrator's view ----------

// DeviceLoginView shows one sign-in without anything secret.
type DeviceLoginView struct {
	ID           string `json:"id"`
	DeviceID     string `json:"deviceId"`
	DeviceName   string `json:"deviceName"`
	State        string `json:"state"`
	Version      int64  `json:"version"`
	ATExpiresAt  string `json:"atExpiresAt,omitempty"`
	CreatedAt    string `json:"createdAt"`
	UploadedAt   string `json:"uploadedAt,omitempty"`
	UsedAt       string `json:"usedAt,omitempty"`
	EndedAt      string `json:"endedAt,omitempty"`
	EndReason    string `json:"endReason,omitempty"`
	RevokeStatus string `json:"revokeStatus,omitempty"`
}

// addLoginsTx lists the sign-ins of each card: the open ones, and those that
// ended within a week.
func addLoginsTx(tx *sql.Tx, cards []ExclusiveCard, now int64) error {
	at := map[string]int{}
	for i, a := range cards {
		at[a.ID] = i
	}
	rows, err := tx.Query(`SELECT l.id,l.card_id,l.device_id,COALESCE(d.name,'已移除的设备'),l.state,l.version,l.at_expires_at,l.created_at,l.uploaded_at,l.used_at,l.ended_at,l.end_reason,l.revoke_status
 FROM exclusive_logins l LEFT JOIN devices d ON d.id=l.device_id WHERE l.state<>'ended' OR l.ended_at>? ORDER BY l.ended_at>0,l.used_at DESC,l.id`, now-7*86400)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v DeviceLoginView
		var card string
		var exp, created, uploaded, used, ended int64
		if err = rows.Scan(&v.ID, &card, &v.DeviceID, &v.DeviceName, &v.State, &v.Version, &exp, &created, &uploaded, &used, &ended, &v.EndReason, &v.RevokeStatus); err != nil {
			return err
		}
		v.ATExpiresAt, v.CreatedAt, v.UploadedAt, v.UsedAt, v.EndedAt = FormatTime(exp), FormatTime(created), FormatTime(uploaded), FormatTime(used), FormatTime(ended)
		if i, ok := at[card]; ok {
			cards[i].Logins = append(cards[i].Logins, v)
		}
	}
	return rows.Err()
}

// OwnLogin is a computer's sign-in for work that the administrator asked for.
type OwnLogin struct {
	ID, CardID, DeviceID, TenantID string
	Email, Plan, AccountID, UserID string
	Version, ATExpiresAt, LastSeen int64
	Bundle                         vault.TokenBundle
}

func (OwnLogin) String() string   { return "[REDACTED OwnLogin]" }
func (OwnLogin) GoString() string { return "[REDACTED OwnLogin]" }

// OwnLogins returns the working sign-ins of a card, the most recently used
// first.
func (s *Store) OwnLogins(card string) ([]OwnLogin, error) {
	rows, err := s.db.Query(`SELECT l.id,l.card_id,l.device_id,l.tenant_id,x.email,l.plan_type,l.chatgpt_account_id,l.chatgpt_user_id,l.version,l.at_expires_at,l.enc_tokens,
 max(d.last_seen_at,d.last_client_seen_at) FROM exclusive_logins l JOIN exclusive_accounts x ON x.id=l.card_id JOIN devices d ON d.id=l.device_id
 WHERE l.card_id=? AND l.state='active' ORDER BY l.used_at DESC,l.id`, card)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnLogin
	for rows.Next() {
		var l OwnLogin
		var sealed []byte
		if err = rows.Scan(&l.ID, &l.CardID, &l.DeviceID, &l.TenantID, &l.Email, &l.Plan, &l.AccountID, &l.UserID, &l.Version, &l.ATExpiresAt, &sealed, &l.LastSeen); err != nil {
			return nil, err
		}
		if l.Bundle, err = s.vault.Decrypt(l.ID, sealed); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SaveOwnQuota stores a reading that the server made with a computer's login.
func (s *Store) SaveOwnQuota(l OwnLogin, q QuotaSnapshot, problem string) error {
	now := s.Now().Unix()
	windows, reason := exclusiveWindows(l.Plan, q, now)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, l.CardID), now)
	if err != nil {
		return err
	}
	if err = a.saveReadingTx(tx, windows, cmp.Or(problem, reason), now, now); err != nil {
		return err
	}
	return tx.Commit()
}

// saveReadingTx stores what a computer's login has shown. a is the card before
// that.
func (a *ExclusiveCard) saveReadingTx(tx *sql.Tx, windows []ExclusiveWindow, problem string, readAt, now int64) error {
	var due int64
	sample, raw := "", ""
	if problem == "" {
		encoded, err := json.Marshal(windows)
		if err != nil {
			return err
		}
		sample, raw, due = NewID("sample"), string(encoded), a.nextReading(windows, readAt)
	}
	return requireOne(tx.Exec(`UPDATE exclusive_accounts SET quota_error=?1,sample_id=?2,checked_at=?3,quota_due_at=?4,
 quota_json=CASE WHEN ?2<>'' THEN ?5 ELSE quota_json END,quota_updated_at=CASE WHEN ?2<>'' THEN ?7 ELSE quota_updated_at END WHERE id=?6`, problem, sample, now, due, raw, a.ID, readAt))
}

// RenewOwnLogin stores what the server got when it renewed a computer's login
// for the administrator. The computer fetches it when it is back.
func (s *Store) RenewOwnLogin(l OwnLogin, in DeviceLoginInput, actor string) error {
	in.Version = l.Version + 1
	return s.replaceTokens(l.TenantID, l.DeviceID, l.CardID, in, actor)
}

// IsFault reports whether a reason blames the account itself.
func IsFault(reason string) bool { return faultNotes[reason] != "" }
