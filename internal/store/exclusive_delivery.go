package store

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Exclusive cards and their carriers share an ID. Legacy accounts use acc_.
func IsExclusiveID(id string) bool { return strings.HasPrefix(id, "exc_") }

// A grant on a carrier row is valid only for the card's owner (alias g).
const exclusiveOwnedSQL = `NOT EXISTS(SELECT 1 FROM exclusive_accounts ox WHERE ox.id=g.account_id AND ox.tenant_id IS NOT g.tenant_id)`

// A release without exclusive cards lists carrier rows as ordinary accounts.
// These triggers stay in the database file after a rollback, so that release
// cannot grant a card to anyone but its owner. Startup closes any grant made
// before the triggers existed and drops stray references to carrier rows.
const exclusiveCarrierGuards = `
CREATE TRIGGER IF NOT EXISTS grants_exclusive_owner BEFORE INSERT ON grants
WHEN EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=NEW.account_id AND x.tenant_id IS NOT NEW.tenant_id)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier_owner'); END;
CREATE TRIGGER IF NOT EXISTS grants_exclusive_owner_update BEFORE UPDATE OF tenant_id,account_id ON grants
WHEN EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=NEW.account_id AND x.tenant_id IS NOT NEW.tenant_id)
BEGIN SELECT RAISE(ABORT, 'exclusive_carrier_owner'); END;`

func guardExclusiveCarriers(tx *sql.Tx, now int64) error {
	if _, err := tx.Exec(exclusiveCarrierGuards); err != nil {
		return err
	}
	rows, err := tx.Query(`UPDATE grants SET status=CASE WHEN status='standby' OR ends_at=0 OR ends_at>? THEN 'revoked' ELSE 'expired' END,
        return_outcome='revoked',closed_at=?
        WHERE status IN ('active','standby','returning')
        AND EXISTS(SELECT 1 FROM accounts a WHERE a.id=grants.account_id AND a.exclusive_id IS NOT NULL)
        AND NOT EXISTS(SELECT 1 FROM exclusive_accounts x JOIN tenants t ON t.id=x.tenant_id
            WHERE x.id=grants.account_id AND x.tenant_id=grants.tenant_id AND t.user_kind='exclusive')
        RETURNING device_id`, now, now)
	if err != nil {
		return err
	}
	var devices []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		devices = append(devices, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range devices {
		if err = bumpDevice(tx, id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`DELETE FROM pool_accounts WHERE account_id IN (SELECT id FROM accounts WHERE exclusive_id IS NOT NULL);
        UPDATE tenants SET single_account_id='' WHERE single_account_id IN (SELECT id FROM accounts WHERE exclusive_id IS NOT NULL);
        UPDATE tenants SET current_account_id='' WHERE current_account_id IN (SELECT id FROM accounts WHERE exclusive_id IS NOT NULL);`)
	return err
}

// DeliveryAccount is separate from GetAccount so even a direct admin lookup
// cannot pass an exclusive card to the pooled refresh or lease machinery.
// An exclusive card is only described to its owner's grants. A rollback to a
// release without these checks could otherwise leave another user's grant on
// the carrier row.
func (s *Store) DeliveryAccount(id, tenant, device string) (Account, error) {
	a, _, err := s.deliveryAccount(id, tenant, device)
	return a, err
}

// Keep the login identity separate from the name sent to the shell.
func (s *Store) deliveryAccount(id, tenant, device string) (Account, string, error) {
	if !IsExclusiveID(id) {
		a, err := s.GetAccount(id)
		return a, a.Email, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Account{}, "", err
	}
	defer tx.Rollback()
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, id), s.Now().Unix())
	if errors.Is(err, ErrNotFound) {
		return Account{}, "", deletedOrMissing(tx, id)
	}
	if err != nil {
		return Account{}, "", err
	}
	if err = reachTx(tx, device, &a); err != nil {
		return Account{}, "", err
	}
	if !a.delivers() || tenant == "" || a.TenantID != tenant {
		return Account{}, "", ErrConflict
	}
	out := Account{
		ID: id, Label: a.Email, Email: a.Email, PlanType: a.PlanType,
		ChatGPTAccountID: a.AccountID, ChatGPTUserID: a.UserID,
		Generation: a.Generation, ATExpiresAt: a.ATExpiresAt,
		Mode: ModeShared, RefreshOwner: RefreshOwnerServer, DispatchMode: GrantShare,
	}
	if a.Login == LoginDevice {
		out.OwnLogin, out.Generation = true, a.LoginVersion
		if err = tx.QueryRow(`SELECT chatgpt_account_id,chatgpt_user_id,at_expires_at FROM exclusive_logins WHERE card_id=? AND device_id=? AND state='active'`, id, device).
			Scan(&out.ChatGPTAccountID, &out.ChatGPTUserID, &out.ATExpiresAt); err != nil {
			return Account{}, "", err
		}
	}
	if a.HideInfo {
		out.Email = a.DisplayName
		out.Label = out.Email
	}
	return out, a.Email, nil
}

// DeliveryTokens returns no tokens for a computer that keeps its own login.
func (s *Store) DeliveryTokens(id, tenant, device string) (Account, vault.TokenBundle, error) {
	if !IsExclusiveID(id) {
		return s.GetAccountTokens(id)
	}
	a, email, err := s.deliveryAccount(id, tenant, device)
	if err != nil || a.OwnLogin {
		return a, vault.TokenBundle{}, err
	}
	if a.ATExpiresAt <= s.Now().Unix() {
		return a, vault.TokenBundle{}, ErrConflict
	}
	b, err := s.ExclusiveTokens(ExclusiveCard{ID: id, Generation: a.Generation})
	if err != nil {
		return a, vault.TokenBundle{}, err
	}
	b.RefreshToken = ""
	identity := a
	identity.Email = email
	b.IDToken = deliveryIDToken(b.IDToken, identity)
	return a, b, nil
}

// codexObject reads one JSON object the way serde reads Codex's claims:
// names match exactly and none repeats. Go's decoder alone matches names
// case-insensitively and keeps the last of repeated ones.
func codexObject(raw []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	m := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		name, ok := t.(string)
		if _, repeated := m[name]; err != nil || !ok || repeated {
			return nil, false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		m[name] = v
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	_, err := dec.Token()
	return m, err == io.EOF
}

// codexNested reads an optional object claim; null counts as absent.
func codexNested(claims map[string]json.RawMessage, name string) (map[string]json.RawMessage, bool) {
	v, found := claims[name]
	if !found || string(v) == "null" {
		return nil, true
	}
	return codexObject(v)
}

// codexReadable applies Codex's parse of the id_token: three non-empty parts,
// a strict unpadded base64url JSON object, and each claim Codex declares with
// its type. Every claim is optional, but Codex rejects the whole auth.json
// when a present one has another type, and its fedramp flag is a plain bool,
// so null is an error there rather than absent.
func codexReadable(token string, a Account) bool {
	p := strings.Split(token, ".")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" || strings.ContainsAny(p[1], "\r\n") {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(p[1])
	if err != nil || !utf8.Valid(raw) {
		return false
	}
	claims, ok := codexObject(raw)
	profile, okProfile := codexNested(claims, "https://api.openai.com/profile")
	auth, okAuth := codexNested(claims, "https://api.openai.com/auth")
	if !ok || !okProfile || !okAuth {
		return false
	}
	var email, profileEmail, accountID *string
	for _, c := range []struct {
		claims map[string]json.RawMessage
		name   string
		value  **string
	}{
		{claims, "email", &email}, {profile, "email", &profileEmail}, {auth, "chatgpt_account_id", &accountID},
		{auth, "chatgpt_plan_type", new(*string)}, {auth, "chatgpt_user_id", new(*string)}, {auth, "user_id", new(*string)},
	} {
		if v, found := c.claims[c.name]; found && json.Unmarshal(v, c.value) != nil {
			return false
		}
	}
	if v, found := auth["chatgpt_account_is_fedramp"]; found && string(v) != "true" && string(v) != "false" {
		return false
	}
	// Codex shows the profile email when the token has no top-level one.
	if email == nil {
		email = profileEmail
	}
	// Saving the login already compared its identity; never describe another.
	if email != nil && a.Email != "" && !strings.EqualFold(*email, a.Email) {
		return false
	}
	return accountID == nil || a.ChatGPTAccountID == "" || *accountID == a.ChatGPTAccountID
}

// Codex refuses an auth.json whose id_token it cannot parse, so the login's
// own id_token is delivered as pooled shares do. A card stored without a
// readable one gets an unsigned token that carries only the card's identity.
func deliveryIDToken(stored string, a Account) string {
	if codexReadable(stored, a) {
		return stored
	}
	auth := map[string]string{}
	for k, v := range map[string]string{"chatgpt_account_id": a.ChatGPTAccountID, "chatgpt_user_id": a.ChatGPTUserID, "user_id": a.ChatGPTUserID, "chatgpt_plan_type": a.PlanType} {
		if v != "" {
			auth[k] = v
		}
	}
	claims := map[string]any{"https://api.openai.com/auth": auth}
	if a.Email != "" {
		claims["email"] = a.Email
	}
	part := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return part(map[string]string{"alg": "none", "typ": "JWT"}) + "." + part(claims) + "." + base64.RawURLEncoding.EncodeToString([]byte("unsigned"))
}

type ExclusiveState struct {
	UserKind              string          `json:"userKind"`
	ExclusiveAutoSwitch   bool            `json:"exclusiveAutoSwitch"`
	ExclusiveCurrentID    string          `json:"exclusiveCurrentId"`
	ExclusiveAllExhausted bool            `json:"exclusiveAllExhausted"`
	ExclusiveAccounts     []ExclusiveCard `json:"exclusiveAccounts"`
	// ExclusiveClientLogin asks this computer to sign in to its cards itself.
	ExclusiveClientLogin bool `json:"exclusiveClientLogin,omitempty"`
	// Wanted is the card to read now, so that this computer can go on when its
	// own one runs out. Usually there is none.
	Wanted *ExclusiveCard `json:"-"`
}

// exclusiveStateTx is the owner's card list with one computer's selection.
func exclusiveStateTx(tx *sql.Tx, tenant, device string, now int64) (ExclusiveState, error) {
	var v ExclusiveState
	var active, hosts bool
	err := tx.QueryRow(`SELECT t.user_kind,t.status='active',t.exclusive_auto_switch,d.exclusive_current_id,d.client_login=1 AND `+clientLoginSQL+`,
 d.dispatch_enabled=1 AND d.excluded_account_id=''
 FROM tenants t JOIN devices d ON d.tenant_id=t.id WHERE t.id=? AND d.id=?`, tenant, device).Scan(&v.UserKind, &active, &v.ExclusiveAutoSwitch, &v.ExclusiveCurrentID, &v.ExclusiveClientLogin, &hosts)
	if err != nil {
		return v, err
	}
	if v.UserKind != UserKindExclusive || !active {
		v.ExclusiveCurrentID, v.ExclusiveClientLogin = "", false
		if v.UserKind == UserKindExclusive {
			v.ExclusiveAccounts = []ExclusiveCard{} // a suspended owner sees no cards
		}
		return v, nil
	}
	cards, err := ownerCardsTx(tx, tenant, device, v.ExclusiveCurrentID, now)
	if err != nil {
		return v, err
	}
	ordered := slices.Clone(cards)
	choice := effectiveExclusive(ordered, v.ExclusiveCurrentID, v.ExclusiveAutoSwitch, now)
	v.ExclusiveCurrentID = choice.current
	v.ExclusiveAllExhausted = v.ExclusiveAutoSwitch && choice.exhausted
	if v.ExclusiveAutoSwitch && hosts {
		v.Wanted = wantedReading(ordered, choice.current, now)
	}
	v.ExclusiveAccounts = []ExclusiveCard{}
	for _, a := range cards {
		// The owner never sees an expired card or administrator-only fields.
		if a.endsUnix <= now {
			continue
		}
		card := *a
		card.forOwner()
		card.TenantID = ""
		card.IsCurrent = card.ID == choice.current
		v.ExclusiveAccounts = append(v.ExclusiveAccounts, card)
	}
	return v, nil
}

// Pool devices read their state often. Skip the transaction for them.
func (s *Store) ExclusiveState(tenant, device string) (ExclusiveState, error) {
	kind, err := s.TenantUserKind(tenant)
	if err != nil {
		return ExclusiveState{}, err
	}
	if kind != UserKindExclusive {
		return ExclusiveState{UserKind: kind}, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ExclusiveState{}, err
	}
	defer tx.Rollback()
	return exclusiveStateTx(tx, tenant, device, s.Now().Unix())
}

type ExclusiveDelivery struct {
	DeviceID          string
	Previous, Current Grant
	Refresh           bool
}

func (s *Store) EnsureExclusiveDeviceGrant(tenant, device string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if device == "" {
		return ErrForbidden
	}
	if err = requireExclusiveActor(tx, tenant, DeviceOwner(device)); err != nil {
		return err
	}
	// A login can race the expiry scan. commitExclusive selects the next
	// eligible card before it pins any fallback or reconciles siblings.
	return s.commitExclusive(tx, tenant, "", false)
}

// Compare and rotate in the same BEGIN IMMEDIATE transaction as the change
// of owner/current card. No callbacks may run with the DB connection held.
// Every path that can pin a card first applies the automatic switching rules
// to the full candidate set, including an expired selection.
func (s *Store) commitExclusive(tx *sql.Tx, tenant, refresh string, notify bool) error {
	if tenant == "" {
		return tx.Commit()
	}
	now := s.Now().Unix()
	if err := s.resumeOrdersTx(tx, tenant, now); err != nil {
		return err
	}
	// Switching to a personal login or releasing the share pauses a device
	// until its owner selects the cloud account again on that device.
	rows, err := tx.Query(`SELECT id,dispatch_enabled=1 AND excluded_account_id='' FROM devices WHERE tenant_id=? AND status='active'`, tenant)
	if err != nil {
		return err
	}
	type dest struct {
		id      string
		enabled bool
	}
	var devices []dest
	for rows.Next() {
		var d dest
		if err = rows.Scan(&d.id, &d.enabled); err != nil {
			rows.Close()
			return err
		}
		devices = append(devices, d)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var events []ExclusiveDelivery
	wanted := map[string]ExclusiveCard{} // by device
	for _, d := range devices {
		switched, err := s.evaluateExclusiveTx(tx, tenant, d.id, now)
		if err != nil {
			return err
		}
		state, err := exclusiveStateTx(tx, tenant, d.id, now)
		if err != nil {
			return err
		}
		if state.Wanted != nil {
			wanted[d.id] = *state.Wanted
		}
		var target ExclusiveCard
		for _, a := range state.ExclusiveAccounts {
			if a.IsCurrent {
				target = a
				break
			}
		}
		// Pin the initial choice on first delivery so expiry is distinguishable
		// from a user who has never selected an account.
		if target.ID != "" {
			if _, err = tx.Exec(`UPDATE devices SET exclusive_current_id=? WHERE id=? AND exclusive_current_id<>?`, target.ID, d.id, target.ID); err != nil {
				return err
			}
		}
		ev, err := s.reconcileExclusiveTx(tx, tenant, d.id, d.enabled, target, now)
		if err != nil {
			return err
		}
		ev.Refresh = ev.Refresh || refresh != "" && target.ID == refresh && d.enabled
		if notify || switched || ev.Refresh || ev.Previous.ID != "" || ev.Current.ID != "" {
			events = append(events, ev)
		}
	}
	var activity []GrantActivityEvent
	if s.grantActivityEnabled() {
		for _, ev := range events {
			if ev.Previous.ID != "" {
				activity = append(activity, grantEvent(ev.Previous, ev.Previous.Status))
			}
			if ev.Current.ID != "" {
				action := GrantActivityActivated
				if ev.Current.Status == GrantStatusStandby {
					action = GrantActivityStandby
				}
				activity = append(activity, grantEvent(ev.Current, action))
			}
		}
	}
	if err = s.commitTx(tx, activity...); err != nil {
		return err
	}
	if s.OnExclusiveDelivery != nil {
		for _, ev := range events {
			s.OnExclusiveDelivery(ev)
		}
	}
	if s.OnExclusiveWanted != nil {
		for device, a := range wanted {
			s.OnExclusiveWanted(device, a.ID, a.Login == LoginDevice)
		}
	}
	return nil
}

func (s *Store) reconcileExclusiveTx(tx *sql.Tx, tenant, device string, enabled bool, target ExclusiveCard, now int64) (ExclusiveDelivery, error) {
	ev := ExclusiveDelivery{DeviceID: device}
	old := Grant{TenantID: tenant, DeviceID: device, Kind: GrantShare}
	err := tx.QueryRow(`SELECT g.id,g.account_id,g.status,g.ends_at,g.login_id FROM grants g JOIN accounts a ON a.id=g.account_id
 WHERE g.device_id=? AND g.status IN ('active','standby') AND a.exclusive_id IS NOT NULL`, device).Scan(&old.ID, &old.AccountID, &old.Status, &old.EndsAt, &old.LoginID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ev, err
	}
	err = nil
	status := GrantStatusActive
	if !enabled {
		status = GrantStatusStandby
	}
	// Another login starts another grant. A computer accepts only newer
	// versions within one grant, and each login counts its own.
	same := old.ID != "" && old.AccountID == target.ID && old.LoginID == target.loginID && old.Status == status
	if same && old.EndsAt > now && old.EndsAt != target.endsUnix {
		// A renewal keeps the login on the computer and only moves its end.
		if err = requireOne(tx.Exec(`UPDATE grants SET ends_at=? WHERE id=? AND status=?`, target.endsUnix, old.ID, old.Status)); err != nil {
			return ev, err
		}
		ev.Refresh = true
		return ev, bumpDevice(tx, device)
	}
	if old.ID != "" {
		if same && old.EndsAt == target.endsUnix {
			return ev, nil
		}
		old.PreviousStatus = old.Status
		old.Status = GrantStatusRevoked
		if old.EndsAt <= now {
			old.Status = GrantStatusExpired
		}
		if err = requireOne(tx.Exec(`UPDATE grants SET status=?,return_outcome=?,closed_at=? WHERE id=? AND status=?`, old.Status, old.Status, now, old.ID, old.PreviousStatus)); err != nil {
			return ev, err
		}
		ev.Previous = old
	}
	if target.ID != "" {
		// Migrated owners may still be returning a legacy lease.
		var busy bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE device_id=? AND status IN ('active','standby','returning'))`, device).Scan(&busy); err != nil {
			return ev, err
		}
		if !busy {
			if err = requireOne(tx.Exec(`INSERT INTO accounts(id,exclusive_id,label,mode,generation,at_expires_at,enc_tokens,created_at,updated_at)
     VALUES(?,?,'','shared',?,?,X'',?,?) ON CONFLICT(id) DO UPDATE SET mode='shared',generation=excluded.generation,at_expires_at=excluded.at_expires_at,updated_at=excluded.updated_at WHERE accounts.exclusive_id=excluded.exclusive_id`, target.ID, target.ID, target.Generation, target.ATExpiresAt, now, now)); err != nil {
				return ev, err
			}
			g := Grant{ID: NewID("grt"), TenantID: tenant, DeviceID: device, AccountID: target.ID, Kind: GrantShare, Status: status, StartsAt: now, EndsAt: target.endsUnix, CreatedAt: now, LoginID: target.loginID}
			if err = insertGrantTx(tx, g); err != nil {
				return ev, err
			}
			if err = s.recordAuditTx(tx, tenant, "scheduler", "exclusive.deliver", "exclusive", target.ID, "device="+device+" card="+target.ID, now); err != nil {
				return ev, err
			}
			ev.Current = g
		}
	}
	if ev.Previous.ID != "" || ev.Current.ID != "" {
		err = bumpDevice(tx, device)
	}
	return ev, err
}
