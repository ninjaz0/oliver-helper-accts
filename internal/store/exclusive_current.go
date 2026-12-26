package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var errNotExclusive = fmt.Errorf("%w: 仅个人独享用户可使用此功能", ErrConflict)

// quotaState tells which limit the last reading found used up. It is trusted
// for the given number of seconds.
// scanExclusive already invalidates windows across a known reset boundary.
// Retained display values after a failed check are never switching evidence.
func (a *ExclusiveCard) quotaState(now, age int64) (reason string, trusted bool) {
	// The reading of a computer with its own login says that this login works.
	if a.Status != "assigned" || a.QuotaError != "" || !a.hasSample || !a.computers && a.ATExpiresAt <= now || a.sampledAt <= now-age || a.sampledAt > now {
		return "", false
	}
	var five, week *ExclusiveWindow
	for i := range a.Quota {
		w := &a.Quota[i]
		if !(w.Remaining >= 0 && w.Remaining <= 100) {
			return "", false
		}
		switch w.Seconds {
		case 18000:
			if five != nil {
				return "", false
			}
			five = w
		case 604800:
			if week != nil {
				return "", false
			}
			week = w
		}
	}
	if week == nil || (a.PlanType != "plus" && a.PlanType != "pro") {
		return "", false
	}
	if a.PlanType == "plus" {
		if five == nil {
			return "", false
		}
		if five.Remaining == 0 {
			return "5 小时额度用完", true
		}
	}
	if week.Remaining == 0 {
		return "周额度用完", true
	}
	return "", true
}

type exclusiveChoice struct {
	current, next, reason string
	exhausted             bool     // the current card is used up, and so are the others as far as anybody can tell
	locked                []string // cards that wait for a sign-in on this computer
}

// delivers reports whether the card reaches the computer it was read for
// without anybody signing in first.
func (a *ExclusiveCard) delivers() bool {
	return a.Status == "assigned" && (a.Login == LoginDevice || a.Login == LoginServer)
}

// The pointers belong to a single tenant. Sort a separate slice so the UI's
// original card order stays intact.
func chooseExclusive(cards []*ExclusiveCard, stored string, auto bool, now int64) exclusiveChoice {
	slices.SortFunc(cards, func(a, b *ExclusiveCard) int {
		return cmp.Or(cmp.Compare(a.endsUnix, b.endsUnix), cmp.Compare(a.ID, b.ID))
	})
	current := -1
	expired := false
	for i, a := range cards {
		if a.ID == stored && a.Status == "expired" {
			expired = true
		}
		// A card that takes the place of one that is gone should have quota left.
		if a.delivers() && (current < 0 || a.ID == stored || auto && cards[current].ID != stored && cards[current].spent() && !a.spent()) {
			current = i
		}
	}
	if current < 0 {
		return exclusiveChoice{}
	}
	c := exclusiveChoice{current: cards[current].ID}
	start := current + 1
	if expired {
		c.reason = "账号到期"
		start = 0
	} else {
		c.exhausted = cards[current].spent() && !slices.ContainsFunc(substitutes(cards, current), func(a *ExclusiveCard) bool { return !a.failed })
		c.reason, _ = cards[current].quotaState(now, ExclusiveSampleTTL)
		if c.reason == "" {
			return c
		}
	}
	for offset := range len(cards) {
		target := cards[(start+offset)%len(cards)]
		if reason, ok := target.quotaState(now, ExclusiveSampleTTL); ok && reason == "" && target.delivers() {
			c.next, c.exhausted = target.ID, false
			break
		}
	}
	if expired && c.next == "" {
		c.next = c.current
	}
	return c
}

// lostReason explains a switch away from a stored card that is neither
// usable nor expired, so the scan never sampled a replacement for it.
func lostReason(cards []*ExclusiveCard, stored string) string {
	i := slices.IndexFunc(cards, func(a *ExclusiveCard) bool { return a.ID == stored })
	switch {
	case i < 0:
		return "当前账号已收回"
	case cards[i].Status == "needs_relogin":
		return "当前账号需重新授权"
	case cards[i].Login == LoginBroken || cards[i].Login == LoginRequired:
		return "当前账号需要重新登录"
	case cards[i].Status == "quota_pending":
		return "当前账号额度待核验"
	default:
		return "当前账号不可用"
	}
}

// Without automatic switching, losing the selected card ends delivery
// until it is authorized again or the owner selects a new one. With it,
// report the card that the next evaluation adopts.
func effectiveExclusive(cards []*ExclusiveCard, stored string, auto bool, now int64) exclusiveChoice {
	choice := chooseExclusive(cards, stored, auto, now)
	if !auto {
		if stored != "" && choice.current != stored {
			return exclusiveChoice{}
		}
		return choice
	}
	if choice.next != "" {
		choice.current = choice.next
	}
	return choice
}

// ownerCardsTx returns the owner's unexpired cards in display order, plus an
// expired stored selection. Only that card can tell expiry from a user who
// never selected one. The cards are read for one computer.
func ownerCardsTx(tx *sql.Tx, tenant, device, stored string, now int64) ([]*ExclusiveCard, error) {
	rows, err := tx.Query(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE tenant_id=? AND (ends_at>? OR id=?)
        ORDER BY created_at DESC,rowid DESC`, tenant, now, stored)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cards []*ExclusiveCard
	for rows.Next() {
		a, err := scanExclusive(rows, now)
		if err != nil {
			return nil, err
		}
		cards = append(cards, &a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if stored != "" && !slices.ContainsFunc(cards, func(a *ExclusiveCard) bool { return a.ID == stored }) {
		moved, err := movedCardTx(tx, tenant, stored)
		if err != nil {
			return nil, err
		}
		if moved != nil {
			cards = append(cards, moved)
		}
	}
	return cards, reachTx(tx, device, cards...)
}

// ownerChoiceTx reads the visible cards for one computer, and adds an expired
// stored selection that the caller's list omits. The caller's cards and their
// order are preserved.
func ownerChoiceTx(tx *sql.Tx, tenant, device, stored string, auto bool, visible []*ExclusiveCard, now int64) (exclusiveChoice, error) {
	cards := make([]*ExclusiveCard, len(visible))
	for i, a := range visible {
		card := *a
		cards[i] = &card
	}
	if err := reachTx(tx, device, cards...); err != nil {
		return exclusiveChoice{}, err
	}
	if stored != "" && !slices.ContainsFunc(cards, func(a *ExclusiveCard) bool { return a.ID == stored }) {
		a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=? AND tenant_id=? AND ends_at<=?`, stored, tenant, now), now)
		switch {
		case err == nil:
			cards = append(cards, &a)
		case !errors.Is(err, ErrNotFound):
			return exclusiveChoice{}, err
		default:
			moved, err := movedCardTx(tx, tenant, stored)
			if err != nil {
				return exclusiveChoice{}, err
			}
			if moved != nil {
				cards = append(cards, moved)
			}
		}
	}
	choice := effectiveExclusive(cards, stored, auto, now)
	for _, a := range cards {
		if a.Status == "update_required" || a.Status == "assigned" && !a.delivers() {
			choice.locked = append(choice.locked, a.ID)
		}
	}
	return choice, nil
}

func requireExclusiveTx(tx *sql.Tx, id string) error {
	var kind string
	err := tx.QueryRow(`SELECT user_kind FROM tenants WHERE id=?`, id).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if kind != UserKindExclusive {
		return errNotExclusive
	}
	return nil
}

func requireExclusiveActor(tx *sql.Tx, tenant, actor string) error {
	if err := requireExclusiveTx(tx, tenant); err != nil {
		return err
	}
	if device, ok := strings.CutPrefix(actor, "device:"); ok {
		var valid bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE t.id=? AND t.status='active' AND d.id=? AND d.status='active')`, tenant, device).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return fmt.Errorf("%w: 账号已停用或设备已失效，请联系管理员", ErrForbidden)
		}
	}
	return nil
}

// SetExclusiveCurrent selects the card one computer uses. The owner's other
// computers keep theirs.
func (s *Store) SetExclusiveCurrent(tenant, device, id, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if err = requireExclusiveActor(tx, tenant, actor); err != nil {
		return err
	}
	var name string
	err = tx.QueryRow(`SELECT name FROM devices WHERE id=? AND tenant_id=? AND status='active'`, device, tenant).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 设备不存在或已失效，请刷新后重试", ErrNotFound)
	}
	if err != nil {
		return err
	}
	a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=? AND tenant_id=?`, id, tenant), now)
	if err != nil {
		return err
	}
	if err = reachTx(tx, device, &a); err != nil {
		return err
	}
	if err = a.usable(); err != nil {
		return err
	}
	if !a.delivers() {
		return conflict("login_required", "这台电脑还没有登录这个账号，请在这台电脑的 Oliver ACCTS 里点「一键上号」")
	}
	// Keep the current card when the target cannot be delivered right now.
	if a.Login == LoginServer && a.ATExpiresAt <= now {
		return fmt.Errorf("%w: 该账号授权正在续签，请稍后再试", ErrConflict)
	}
	reason := "手动选择"
	if !strings.HasPrefix(actor, "tenant") && !strings.HasPrefix(actor, "device:") {
		reason = "由管理员选择"
	}
	if _, err = tx.Exec(`UPDATE devices SET exclusive_current_id=?1,exclusive_switch_reason=?2,exclusive_switch_at=?3
 WHERE id=?4 AND exclusive_current_id<>?1`, id, reason, now, device); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "exclusive.current_set", "exclusive", id, "已设为「"+name+"」的当前账号", now); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", true)
}

func (s *Store) SetExclusiveAutoSwitch(tenant string, enabled bool, actor string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = requireExclusiveActor(tx, tenant, actor); err != nil {
		return err
	}
	if err = s.setExclusiveAutoTx(tx, tenant, enabled, actor, s.Now().Unix()); err != nil {
		return err
	}
	return s.commitExclusive(tx, tenant, "", true)
}

func (s *Store) setExclusiveAutoTx(tx *sql.Tx, tenant string, enabled bool, actor string, now int64) error {
	// Only a change is a choice. The form for a new user always sends a value.
	if _, err := tx.Exec(`UPDATE tenants SET exclusive_auto_chosen=(exclusive_auto_chosen=1 OR exclusive_auto_switch<>?1),exclusive_auto_switch=?1 WHERE id=?2`, enabled, tenant); err != nil {
		return err
	}
	detail := "已关闭独享自动换号"
	if enabled {
		detail = "已开启独享自动换号"
	}
	// The caller commits through commitExclusive, which evaluates at once.
	return s.recordAuditTx(tx, tenant, actor, "exclusive.auto_switch_set", "tenant", tenant, detail, now)
}

// defaultExclusiveAutoTx turns automatic switching on once an owner has a
// second card, unless somebody has set the switch before. Cards that were
// replaced, wait in after-sales or have a successor do not count.
func (s *Store) defaultExclusiveAutoTx(tx *sql.Tx, tenant string, now int64) error {
	res, err := tx.Exec(`UPDATE tenants SET exclusive_auto_switch=1 WHERE id=? AND user_kind='exclusive' AND exclusive_auto_switch=0 AND exclusive_auto_chosen=0
 AND (SELECT count(*) FROM exclusive_accounts x WHERE x.tenant_id=tenants.id AND x.ends_at>? AND x.fault=''
  AND `+cardStandsSQL+`)>1`, tenant, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return s.recordAuditTx(tx, tenant, "system", "exclusive.auto_switch_set", "tenant", tenant, "有多个独享账号，自动换号已默认开启", now)
}

// migrateExclusiveAuto recognizes the choices made before there was a column
// for them, and applies the default to owners who already have two cards.
// Switched off now, but switched on before, means that somebody turned it off.
func (s *Store) migrateExclusiveAuto(tx *sql.Tx, now int64) error {
	if _, err := tx.Exec(`UPDATE tenants SET exclusive_auto_chosen=1 WHERE exclusive_auto_switch=1
 OR id IN (SELECT tenant_id FROM audit_logs WHERE action='exclusive.auto_switch_set' AND detail='已开启独享自动换号')`); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id FROM tenants WHERE user_kind='exclusive' AND exclusive_auto_chosen=0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err = s.defaultExclusiveAutoTx(tx, id, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ExclusiveAutoTenants() ([]string, error) {
	return s.queryIDs(`SELECT id FROM tenants WHERE user_kind='exclusive' AND exclusive_auto_switch=1 AND status='active'
 AND EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.tenant_id=tenants.id AND x.ends_at>?)`, s.Now().Unix())
}

func (s *Store) EvaluateExclusive(tenant string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Notify devices only about an actual switch or delivery change.
	return s.commitExclusive(tx, tenant, "", false)
}

// BEGIN IMMEDIATE serializes evaluation with manual changes and quota writes.
// Read the switch, owner, current ID and candidate set inside that transaction.
// Each computer is evaluated on its own selection.
// The result reports whether the stored selection changed.
func (s *Store) evaluateExclusiveTx(tx *sql.Tx, tenant, device string, now int64) (bool, error) {
	var stored string
	err := tx.QueryRow(`SELECT d.exclusive_current_id FROM devices d JOIN tenants t ON t.id=d.tenant_id
 WHERE d.id=? AND t.id=? AND d.status='active' AND t.user_kind='exclusive' AND t.exclusive_auto_switch=1 AND t.status='active'`, device, tenant).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cards, err := ownerCardsTx(tx, tenant, device, stored, now)
	if err != nil {
		return false, err
	}
	c := chooseExclusive(cards, stored, true, now)
	// Remember the initial fallback so the next scan can detect its expiry.
	next := cmp.Or(c.next, c.current)
	if next == stored || next == "" {
		return false, nil
	}
	if err = requireOne(tx.Exec(`UPDATE devices SET exclusive_current_id=? WHERE id=? AND exclusive_current_id=?`, next, device, stored)); err != nil {
		return false, err
	}
	from, reason := c.current, c.reason
	switch {
	case c.next == "" && stored == "":
		return true, nil // a first selection is not a switch
	case c.next == "":
		from, reason = stored, lostReason(cards, stored)
	case c.reason == "账号到期":
		from = stored
	}
	if _, err = tx.Exec(`UPDATE devices SET exclusive_switch_reason=?,exclusive_switch_at=? WHERE id=?`, "自动切换，"+reason, now, device); err != nil {
		return false, err
	}
	return true, s.recordAuditTx(tx, tenant, "scheduler", "exclusive.auto_switch", "exclusive", next, fmt.Sprintf("device=%s from=%s to=%s 原因=%s", device, from, next, reason), now)
}
