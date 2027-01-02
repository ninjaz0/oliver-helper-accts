package store

import (
	"crypto/hmac"
	"crypto/sha1"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
)

const (
	ExclusiveFieldPassword = "password"
	ExclusiveFieldCode     = "code"

	totpPeriod = 30
)

// ExclusiveSecret is one login field for the card's owner. The authenticator
// secret itself never leaves the server: devices only get the current code.
type ExclusiveSecret struct {
	Value string `json:"value"`
	// How long the code stays valid, so a device needs no accurate clock.
	ExpiresInMs int64 `json:"expiresInMs,omitempty"`
	// Visit: the computer shall look for the code on the website of the server.
	Visit bool `json:"visit,omitempty"`
}

func (ExclusiveSecret) String() string   { return "[REDACTED ExclusiveSecret]" }
func (ExclusiveSecret) GoString() string { return "[REDACTED ExclusiveSecret]" }

// ownedExclusiveTx returns a card that the device may sign in with right now.
// It refuses suspended owners, revoked devices, other owners' cards and cards
// that expired or need a new authorization.
func ownedExclusiveTx(tx *sql.Tx, tenant, device, id string, now int64) (ExclusiveCard, error) {
	if device == "" {
		return ExclusiveCard{}, ErrForbidden
	}
	if err := requireExclusiveActor(tx, tenant, DeviceOwner(device)); err != nil {
		return ExclusiveCard{}, err
	}
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=? AND tenant_id=?`, id, tenant), now)
	if errors.Is(err, ErrNotFound) {
		return a, fmt.Errorf("%w: 账号已移除或不再可用，请刷新列表", ErrNotFound)
	}
	if err != nil {
		return a, err
	}
	if err = reachTx(tx, device, &a); err != nil {
		return a, err
	}
	return a, a.usable()
}

// ExclusiveSecret reads one login field for a device of the card's owner.
// Reading a password is audited; the code is read every period while shown.
func (s *Store) ExclusiveSecret(tenant, device, id, field string) (ExclusiveSecret, error) {
	return s.ExclusiveSigninSecret(tenant, device, id, field, "")
}

// ExclusiveSigninWindow matches the desktop window. Uploading an existing
// result has its own, longer deadline.
const ExclusiveSigninWindow = 18 * time.Minute

// ExclusiveSigninSecret gets a flow only from a live automatic sign-in.
// Recheck the flow and visibility under the same lock as the secret.
func (s *Store) ExclusiveSigninSecret(tenant, device, id, field, flow string) (ExclusiveSecret, error) {
	var out ExclusiveSecret
	if field != ExclusiveFieldPassword && field != ExclusiveFieldCode {
		return out, fmt.Errorf("%w: 请选择要查看的资料", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	at := s.Now()
	a, err := ownedExclusiveTx(tx, tenant, device, id, at.Unix())
	if err != nil {
		return out, err
	}
	if flow != "" {
		if _, err = signinWindow(tx, device, id, flow, at); err != nil {
			if !errors.Is(err, ErrForbidden) {
				return out, err
			}
			flow = ""
		}
	}
	if a.HideInfo && flow == "" {
		return out, ErrForbidden
	}
	var sealed []byte
	if err = tx.QueryRow(`SELECT enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&sealed); err != nil {
		return out, err
	}
	profile, err := s.vault.OpenExclusiveProfile(id, a.Email, sealed)
	if err != nil {
		return out, err
	}
	if field == ExclusiveFieldCode {
		out.Value, out.ExpiresInMs, err = totpCode(profile.TOTPSecret, at)
		return out, err
	}
	out.Value = profile.Password
	action, detail := "exclusive.password_view", "设备读取了账号密码"
	if flow != "" {
		action, detail = "exclusive.password_fill", "设备自动填写密码"
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), action, "exclusive", id, detail, at.Unix()); err != nil {
		return ExclusiveSecret{}, err
	}
	if err = tx.Commit(); err != nil {
		return ExclusiveSecret{}, err
	}
	return out, nil
}

// MailSource is where a code sent to a card's address can come from: a method,
// see internal/inbox, and otherwise somebody who is told who needs it. It must
// not reach a device.
type MailSource struct {
	HideInfo         bool
	Card, Address    string
	Kind, URL        string
	Proof            string        // see inbox.ProofOf
	Website          inbox.Website // empty if the channel is none
	Tenant, Customer string
	Order            string // the order that could get another card
}

func (MailSource) String() string   { return "[REDACTED MailSource]" }
func (MailSource) GoString() string { return "[REDACTED MailSource]" }

func (s *Store) ExclusiveInbox(tenant, device, id string) (out MailSource, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := ownedExclusiveTx(tx, tenant, device, id, now)
	if err != nil {
		return out, err
	}
	var sealed []byte
	out = MailSource{Card: id, Address: a.Email, Tenant: tenant, HideInfo: a.HideInfo}
	err = tx.QueryRow(`SELECT enc_profile,(SELECT name FROM tenants WHERE id=?),
 COALESCE((SELECT id FROM shop_orders WHERE card_id=x.id AND status='active' AND reissue=0 AND ends_at>? AND `+unusedCard+`),'')
 FROM exclusive_accounts x WHERE id=?`, tenant, now, id).Scan(&sealed, &out.Customer, &out.Order)
	if err != nil {
		return out, err
	}
	profile, err := s.vault.OpenExclusiveProfile(id, a.Email, sealed)
	if err != nil {
		return out, err
	}
	return out, out.fillTx(tx, profile)
}

// ExclusiveMailbox is the same for the administrator, who asks whether the
// website has the mailbox.
func (s *Store) ExclusiveMailbox(id string) (out MailSource, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var sealed []byte
	out.Card = id
	if err = tx.QueryRow(`SELECT email,enc_profile FROM exclusive_accounts WHERE id=?`, id).Scan(&out.Address, &sealed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
		return out, err
	}
	profile, err := s.vault.OpenExclusiveProfile(id, out.Address, sealed)
	if err != nil {
		return out, err
	}
	return out, out.fillTx(tx, profile)
}

// ExclusiveRefreshable authorizes a device's request to read the quota again.
// The boolean reports whether the last check is older than the given seconds.
func (s *Store) ExclusiveRefreshable(tenant, device, id string, older int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if _, err = ownedExclusiveTx(tx, tenant, device, id, now); err != nil {
		return false, err
	}
	var checked int64
	err = tx.QueryRow(`SELECT checked_at FROM exclusive_accounts WHERE id=?`, id).Scan(&checked)
	return checked > now || checked <= now-older, err
}

// totpCode is RFC 6238 with SHA-1, six digits and 30 seconds, the form that
// authenticator apps assume for a bare secret.
func totpCode(seed string, at time.Time) (string, int64, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(seed)
	if err != nil {
		return "", 0, errors.New("invalid authenticator secret")
	}
	defer clear(key)
	ms := at.UnixMilli()
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(ms/(totpPeriod*1000)))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000), totpPeriod*1000 - ms%(totpPeriod*1000), nil
}
