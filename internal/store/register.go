package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// MinPasswordLength applies to passwords set from now on. Old ones keep working.
const MinPasswordLength = 10

var commonPasswords = []string{
	"1234567890", "0123456789", "12345678910", "123456789a", "a123456789", "1q2w3e4r5t", "qwertyuiop", "qwerty12345", "qwerty123456",
	"password12", "password123", "password1234", "passw0rd123", "iloveyou123", "abc1234567", "abcd123456", "abc123456789", "1qaz2wsx3edc",
	"woaini1314", "woaini520", "woaini1314520", "5201314520", "admin12345", "admin123456", "administrator", "qq123456789", "asdfghjkl1",
	"zxcvbnm123", "letmein1234", "welcome123", "1111111111", "0000000000", "88888888888", "123123123123", "9876543210", "0987654321",
}

// CheckNewPassword refuses short and widely guessed passwords.
func CheckNewPassword(username, password string) error {
	if n := len([]rune(password)); n < MinPasswordLength || len(password) > 128 {
		return fmt.Errorf("%w: 密码至少 %d 个字符", ErrInvalid, MinPasswordLength)
	}
	lower := strings.ToLower(password)
	weak := strings.Trim(lower, lower[:1]) == ""
	for _, p := range commonPasswords {
		weak = weak || lower == p
	}
	if u := normalizeUsername(username); u != "" && (lower == u || strings.Trim(strings.Replace(lower, u, "", 1), "0123456789") == "" && strings.Contains(lower, u)) {
		weak = true
	}
	if weak {
		return fmt.Errorf("%w: 密码过于简单，请不要使用常见密码或用户名", ErrInvalid)
	}
	return nil
}

type RegisterInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Invite   string `json:"invite"`
	// Gift is a gift code instead of an invitation. Computers do not send one.
	Gift string `json:"-"`
	// Team is the code of a team that the new user is going to join.
	Team string `json:"-"`
}

func (RegisterInput) String() string   { return "[REDACTED RegisterInput]" }
func (RegisterInput) GoString() string { return "[REDACTED RegisterInput]" }

// Register creates a user from an invitation. The inviter is fixed for good.
func (s *Store) Register(in RegisterInput) (id string, keyVersion int64, err error) {
	err = s.register(in, func(_ *sql.Tx, tenant string) error { id = tenant; return nil })
	return id, 1, err
}

// signup is what a registration comes with. Only one of gift and team is set.
type signup struct {
	gift                 giftCode
	team                 team
	code, inviter, group string
}

// admitSignupTx uses up an invitation, or looks at a gift or a team, for a name that
// is free. The code comes first: without one nobody learns which names exist.
func (s *Store) admitSignupTx(tx *sql.Tx, in RegisterInput, username string) (a signup, err error) {
	now := s.Now().Unix()
	switch {
	case in.Gift != "":
		if a.gift, err = giftByCodeTx(tx, in.Gift); err == nil {
			err = a.gift.usable()
		}
		if err == nil {
			a.code, a.inviter, err = giftInviterTx(tx, a.gift.buyer, now)
		}
	case in.Team != "":
		a.team, a.code, a.inviter, err = teamInviterTx(tx, in.Team, now)
	default:
		a.code, a.inviter, a.group, err = useInviteTx(tx, in.Invite, now)
	}
	if err != nil {
		return a, err
	}
	var taken bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE username=?)`, username).Scan(&taken); err == nil && taken {
		err = coded(ErrConflict, "username_taken", "登录账号已被占用")
	}
	return a, err
}

// register runs also in the same transaction, once the user exists.
func (s *Store) register(in RegisterInput, also func(tx *sql.Tx, tenant string) error) error {
	username, err := validateUsername(in.Username)
	if err != nil {
		return err
	}
	if username == "" {
		return fmt.Errorf("%w: 请填写登录账号", ErrInvalid)
	}
	if err = CheckNewPassword(username, in.Password); err != nil {
		return err
	}
	// Look before the password is hashed, which takes a while, and again when the
	// user is created.
	first, err := s.db.Begin()
	if err != nil {
		return err
	}
	_, err = s.admitSignupTx(first, in, username)
	first.Rollback()
	if err != nil {
		return err
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		return err
	}
	if in.Gift != "" {
		s.exclusiveMu.Lock()
		defer s.exclusiveMu.Unlock()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	now := s.Now().Unix()
	a, err := s.admitSignupTx(tx, in, username)
	if err != nil {
		return err
	}
	var taken bool
	id := NewID("ten")
	name := username
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE name=?)`, name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		r := []rune(name)
		name = string(r[:min(len(r), 57)]) + "-" + id[len(id)-6:]
	}
	if _, err = tx.Exec(`INSERT INTO tenants(id,name,username,password_hash,invited_by,invite_code,price_group,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		id, name, username, hash, a.inviter, a.code, a.group, now); err != nil {
		return err
	}
	from := "邀请码 " + a.code
	if in.Gift != "" {
		from = strings.TrimSuffix("礼品码尾号 "+a.gift.tail+" · 邀请码 "+a.code, " · 邀请码 ")
	}
	if in.Team != "" {
		from = strings.TrimSuffix("拼团 "+a.team.id+" · 邀请码 "+a.code, " · 邀请码 ")
	}
	if err = s.recordAuditTx(tx, id, "tenant:"+id, "注册", "tenant", id, from, now); err != nil {
		return err
	}
	if err = welcomeTx(tx, id, now); err != nil {
		return err
	}
	if err = also(tx, id); err != nil {
		return err
	}
	if in.Gift == "" {
		return tx.Commit()
	}
	_, delivered, err := s.redeemGiftTx(tx, a.gift, id)
	if err != nil {
		return err
	}
	return s.commitOrder(tx, id, delivered)
}

// IsGiftTaken reports whether somebody has redeemed the code already.
func IsGiftTaken(err error) bool { return errors.Is(err, errGiftRedeemed) }

// IsInviteError reports whether a registration failed on its invitation, the
// only failure that counts as guessing.
func IsInviteError(err error) bool {
	return errors.Is(err, errInvite) || errors.Is(err, ErrGiftUnknown) || errors.Is(err, errGiftGuess) || errors.Is(err, ErrTeamUnknown)
}

// RecentSignups counts new users of the code behind a user, to spot misuse.
func (s *Store) RecentSignups(tenant string, since int64) (code string, n int, err error) {
	err = s.db.QueryRow(`SELECT t.invite_code,(SELECT count(*) FROM tenants u WHERE u.invite_code=t.invite_code AND u.created_at>=?) FROM tenants t WHERE t.id=?`, since, tenant).Scan(&code, &n)
	return code, n, err
}
