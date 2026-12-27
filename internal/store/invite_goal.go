package store

import (
	"cmp"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
)

//go:embed invite_goal.sql
var inviteGoalSchema string

// goalSteps is how many rewards there are at most.
const goalSteps = 4

const (
	goalKey        = "invite_goal" // in shop_settings, as levelsKey
	goalVersionKey = "invite_goal_version"
	goalMinKey     = "invite_goal_min"

	goalMinDefault = 5000
)

// InviteStep is a reward, paid once, for so many friends. Both are 0 if it is not used.
type InviteStep struct {
	Need   int64 `json:"need"`
	Amount int64 `json:"amount"`
}

type goalSettings struct {
	open, version, min int64
	steps              [goalSteps]InviteStep
}

func goalSettingsTx(q reader) (v goalSettings, err error) {
	v.min = goalMinDefault
	if err = eachRow(q, `SELECT key,value FROM shop_settings WHERE key IN (?,?,?)`, func(rows *sql.Rows) error {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		*map[string]*int64{goalKey: &v.open, goalVersionKey: &v.version, goalMinKey: &v.min}[key] = n
		return nil
	}, goalKey, goalVersionKey, goalMinKey); err != nil {
		return v, err
	}
	n := 0
	err = eachRow(q, `SELECT step,need,amount FROM invite_steps ORDER BY step`, func(rows *sql.Rows) error {
		var step int
		var s InviteStep
		if err := rows.Scan(&step, &s.Need, &s.Amount); err != nil {
			return err
		}
		v.steps[step-1], n = s, n+1
		return nil
	})
	if err == nil && n != goalSteps {
		err = errors.New("邀请奖励数据不完整")
	}
	return v, err
}

// ---------- who counts ----------

// What is known of an invited friend. The first that fits is shown.
const (
	FriendCounted  = "counted"
	FriendSoon     = "soon"     // counts once the rebate is paid
	FriendSmall    = "small"    // paid less than what counts
	FriendOther    = "other"    // bought something that never counts
	FriendQueued   = "queued"   // has paid and waits for the delivery
	FriendRefunded = "refunded" // got the money back
	FriendGift     = "gift"     // has only bought gift codes
	FriendNone     = "none"     // has not bought anything
)

var friendStates = []string{FriendCounted, FriendSoon, FriendSmall, FriendOther, FriendQueued, FriendRefunded, FriendGift, FriendNone}

type friend struct {
	id, name, inviter    string
	state                string
	due                  int64  // of the first rebate that is to come, for FriendSoon
	order                string // makes the friend count now, not yet noted
	pending, paid, spent int64  // rebates to come and paid, and what the friend has paid
}

// friendsOf looks at everybody whom a user has invited, or whom anybody has, the
// last to sign up first. It is the only place that knows which orders count: one
// that brought its inviter a rebate, that was not cancelled or refunded, and for
// which at least min was paid in. Later the friend counts for good.
//
// Gift codes never count, neither for who paid nor for who got it, even if min is 0.
// Their orders are listed with the buyer, who has paid for them and whose inviter
// gets the rebate, and not at all with whoever got the code.
func friendsOf(q reader, inviter string, min int64) (out []friend, err error) {
	err = eachRow(q, `SELECT t.id,t.name,t.invited_by,c.friend_id IS NOT NULL,COALESCE(o.id,''),COALESCE(o.status,''),COALESCE(o.cash-o.refunded_cash,0),
 COALESCE(r.status,''),COALESCE(r.amount,0),COALESCE(r.due_at,0),COALESCE(o.gift,0)
 FROM tenants t LEFT JOIN invite_counts c ON c.friend_id=t.id LEFT JOIN (SELECT p.tenant_id,p.id,p.status,p.cash,p.refunded_cash,p.seq,0 AS gift FROM shop_orders p WHERE NOT `+fromGiftSQL("p")+`
 UNION ALL SELECT g.buyer_id,COALESCE(p.id,''),COALESCE(p.status,'gift'),g.cash,g.refunded_cash,COALESCE(p.seq,0),1 FROM gift_codes g LEFT JOIN shop_orders p ON p.id=g.order_id WHERE g.buyer_id IS NOT NULL AND g.status<>'returned') o ON o.tenant_id=t.id
 LEFT JOIN rebates r ON r.order_id=o.id AND r.tenant_id=t.invited_by
 WHERE t.invited_by<>'' AND (?1='' OR t.invited_by=?1) ORDER BY t.created_at DESC,t.id,o.seq`, func(rows *sql.Rows) error {
		var id, name, by, order, status, rebate string
		var counted, gift bool
		var cash, amount, due int64
		if err := rows.Scan(&id, &name, &by, &counted, &order, &status, &cash, &rebate, &amount, &due, &gift); err != nil {
			return err
		}
		if len(out) == 0 || out[len(out)-1].id != id {
			out = append(out, friend{id: id, name: name, inviter: by, state: FriendNone})
		}
		f := &out[len(out)-1]
		is := func(state string) {
			if slices.Index(friendStates, state) < slices.Index(friendStates, f.state) {
				f.state = state
			}
		}
		if counted {
			is(FriendCounted)
		}
		switch rebate {
		case "pending":
			f.pending += amount
		case "paid":
			f.paid += amount
		}
		if gift {
			switch status {
			case OrderCancelled, OrderRefunded:
			case OrderQueued, "gift": // paid, and not delivered or not even redeemed
				is(FriendGift)
				return nil
			default:
				is(FriendGift)
			}
			if status != OrderCancelled {
				f.spent += cash
			}
			return nil
		}
		switch status {
		case "", OrderCancelled:
			return nil
		case OrderQueued:
			is(FriendQueued)
			return nil
		}
		f.spent += cash
		switch {
		case status == OrderRefunded:
			is(FriendRefunded)
		case rebate != "pending" && rebate != "paid":
			is(FriendOther)
		case cash < min:
			is(FriendSmall)
		default:
			is(FriendSoon)
			if f.due == 0 || due < f.due {
				f.due = due
			}
			if rebate == "paid" && !counted && f.order == "" {
				f.order = order
			}
		}
		return nil
	}, inviter)
	return out, err
}

// ---------- paying ----------

// InviteDue is what is paid at once.
type InviteDue struct {
	People int64 `json:"people"`
	Amount int64 `json:"amount"`
}

// payInvites counts the friends who have come and pays what was reached. Everything
// follows from what is stored, so it does not matter how often it runs or what an
// older server has done meanwhile.
func (s *Store) payInvites() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := goalSettingsTx(tx)
	if err != nil || set.open == FeatureOff {
		return err
	}
	if _, err = payInvitesTx(tx, set, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func payInvitesTx(tx *sql.Tx, set goalSettings, now int64) (due InviteDue, err error) {
	open := map[string]bool{}
	if err = eachRow(tx, `SELECT id FROM tenants WHERE is_admin=0 AND status='active' AND (?1=2 OR ?1=1 AND insider=1)`, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		open[id] = true
		return err
	}, set.open); err != nil {
		return due, err
	}
	friends, err := friendsOf(tx, "", set.min)
	if err != nil {
		return due, err
	}
	for _, f := range friends {
		if f.order == "" || !open[f.inviter] {
			continue
		}
		if _, err = tx.Exec(`INSERT INTO invite_counts(friend_id,tenant_id,order_id,at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, f.id, f.inviter, f.order, now); err != nil {
			return due, err
		}
	}
	type reward struct {
		tenant string
		step   int
	}
	var reached []reward
	if err = eachRow(tx, `SELECT c.tenant_id,s.step FROM (SELECT tenant_id,count(*) AS n FROM invite_counts GROUP BY tenant_id) c JOIN invite_steps s ON s.need>0 AND s.need<=c.n
 WHERE NOT EXISTS(SELECT 1 FROM invite_rewards r WHERE r.tenant_id=c.tenant_id AND r.step=s.step) ORDER BY c.tenant_id,s.need`, func(rows *sql.Rows) error {
		var r reward
		err := rows.Scan(&r.tenant, &r.step)
		reached = append(reached, r)
		return err
	}); err != nil {
		return due, err
	}
	last := ""
	for _, r := range reached {
		if !open[r.tenant] {
			continue
		}
		step := set.steps[r.step-1]
		// The key of this row and that of the entry both keep it from being paid twice.
		if _, err = tx.Exec(`INSERT INTO invite_rewards(tenant_id,step,need,amount,at) VALUES(?,?,?,?,?)`, r.tenant, r.step, step.Need, step.Amount, now); err != nil {
			return due, err
		}
		if err = giveRebateTx(tx, r.tenant, fmt.Sprintf("invite:%s:%d", r.tenant, r.step), fmt.Sprintf("邀请满 %d 位好友", step.Need), step.Amount, now); err != nil {
			return due, err
		}
		if due.Amount += step.Amount; r.tenant != last {
			due.People++
		}
		last = r.tenant
	}
	return due, nil
}

// ---------- for the user ----------

// InviteGoal is what a user sees of the rewards. It is only there while they are
// open to this user.
type InviteGoal struct {
	Steps   []InviteMark `json:"steps"` // by the number of friends
	Counted int64        `json:"counted"`
	Soon    []string     `json:"soon"` // when the next friends are expected to count
	Rewards int64        `json:"rewards"`
	Min     int64        `json:"min"`
	// Fresh is there until the user has seen that a step was reached.
	Fresh   *InviteStep    `json:"fresh,omitempty"`
	Friends []InviteFriend `json:"friends"`
	// Code is only there while somebody can sign up with it.
	Code string `json:"code,omitempty"`
	// Served says that somebody without a code has an account already, so that
	// buying one is not what they need to be told.
	Served bool `json:"served,omitempty"`
}

// InviteMark is a step on the way. What was paid stays as it was then.
type InviteMark struct {
	InviteStep
	Got bool `json:"got,omitempty"`

	step int
}

type InviteFriend struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	At      string `json:"at,omitempty"` // for FriendSoon
	Pending int64  `json:"pending"`
	Paid    int64  `json:"paid"`
}

// InviteNews is said once on the first page: that a step was reached, or that one
// friend is missing to it.
type InviteNews struct {
	InviteStep
	Kind string `json:"kind"`
	Step int    `json:"step"`
}

const (
	InviteGot  = "got"
	InviteNear = "near"
)

// marksOf lists the steps of a user. A step that was paid is shown as it was then.
func marksOf(q reader, tenant string, set goalSettings) (marks []InviteMark, fresh *InviteNews, err error) {
	got := map[int]InviteStep{}
	if err = eachRow(q, `SELECT step,need,amount,told FROM invite_rewards WHERE tenant_id=? ORDER BY need,step`, func(rows *sql.Rows) error {
		var step int
		var r InviteStep
		var told bool
		if err := rows.Scan(&step, &r.Need, &r.Amount, &told); err != nil {
			return err
		}
		if got[step] = r; !told {
			sum := r.Amount
			if fresh != nil {
				sum += fresh.Amount
			}
			fresh = &InviteNews{InviteStep{r.Need, sum}, InviteGot, step}
		}
		return nil
	}, tenant); err != nil {
		return nil, nil, err
	}
	for i, s := range set.steps {
		if r, there := got[i+1]; there {
			marks = append(marks, InviteMark{r, true, i + 1})
		} else if s.Need > 0 {
			marks = append(marks, InviteMark{s, false, i + 1})
		}
	}
	slices.SortStableFunc(marks, func(a, b InviteMark) int { return cmp.Compare(a.Need, b.Need) })
	return marks, fresh, nil
}

func tally(friends []friend) (counted int64, soon []int64) {
	for _, f := range friends {
		switch f.state {
		case FriendCounted:
			counted++
		case FriendSoon:
			soon = append(soon, f.due)
		}
	}
	slices.Sort(soon)
	return counted, soon
}

// shareCodeTx is the code of a user as long as somebody can sign up with it.
func shareCodeTx(q queryRower, tenant string, now int64) (code string, err error) {
	err = q.QueryRow(`SELECT c.code FROM invite_codes c JOIN tenants t ON t.id=c.tenant_id WHERE c.tenant_id=? AND c.status='active' AND t.status='active'
 AND (c.max_uses=0 OR c.used<c.max_uses) AND (c.expires_at=0 OR c.expires_at>?)`, tenant, now).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return code, err
}

// inviteGoal is nil while the rewards are not open to this user.
func (s *Store) inviteGoal(tenant string) (*InviteGoal, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if open, err := goalOpen(tx, tenant); err != nil || !open {
		return nil, err
	}
	set, err := goalSettingsTx(tx)
	if err != nil {
		return nil, err
	}
	marks, fresh, err := marksOf(tx, tenant, set)
	if err != nil {
		return nil, err
	}
	friends, err := friendsOf(tx, tenant, set.min)
	if err != nil {
		return nil, err
	}
	now := s.Now().Unix()
	v := &InviteGoal{Steps: append([]InviteMark{}, marks...), Soon: []string{}, Min: set.min, Friends: []InviteFriend{}}
	if fresh != nil {
		v.Fresh = &fresh.InviteStep
	}
	for _, m := range marks {
		if m.Got {
			v.Rewards += m.Amount
		}
	}
	var soon []int64
	v.Counted, soon = tally(friends)
	for _, at := range soon {
		v.Soon = append(v.Soon, FormatTime(at))
	}
	for _, f := range friends[:min(len(friends), friendPage)] {
		o := InviteFriend{Name: maskName(f.name), State: f.state, Pending: f.pending, Paid: f.paid}
		if f.state == FriendSoon {
			o.At = FormatTime(f.due)
		}
		v.Friends = append(v.Friends, o)
	}
	if v.Code, err = shareCodeTx(tx, tenant, now); err != nil {
		return nil, err
	}
	if v.Code == "" {
		err = tx.QueryRow(`SELECT (EXISTS(SELECT 1 FROM exclusive_accounts WHERE tenant_id=?1 AND ends_at>?2) OR EXISTS(SELECT 1 FROM tenant_pools WHERE tenant_id=?1 AND (expires_at=0 OR expires_at>?2)))
 AND NOT EXISTS(SELECT 1 FROM shop_orders WHERE tenant_id=?1 AND status='queued' AND cash>0)`, tenant, now).Scan(&v.Served)
	}
	return v, err
}

// A page shows so many friends. All of them count.
const friendPage = 200

// goalOpen leaves out administrators, who get no reward.
func goalOpen(q queryRower, tenant string) (open bool, err error) {
	if open, err = featureOpen(q, goalKey, tenant); err != nil || !open {
		return false, err
	}
	err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenants WHERE id=? AND is_admin=0)`, tenant).Scan(&open)
	return open, err
}

// inviteNews is nil if there is nothing to say, or while rewards are not open.
func inviteNews(q reader, tenant string, now int64) (*InviteNews, error) {
	if open, err := goalOpen(q, tenant); err != nil || !open {
		return nil, err
	}
	set, err := goalSettingsTx(q)
	if err != nil {
		return nil, err
	}
	marks, fresh, err := marksOf(q, tenant, set)
	if err != nil || fresh != nil {
		return fresh, err
	}
	i := slices.IndexFunc(marks, func(m InviteMark) bool { return !m.Got })
	if i < 0 {
		return nil, nil
	}
	friends, err := friendsOf(q, tenant, set.min)
	if err != nil {
		return nil, err
	}
	next := marks[i]
	if counted, soon := tally(friends); counted == 0 || next.Need-counted-int64(len(soon)) != 1 {
		return nil, nil
	}
	if code, err := shareCodeTx(q, tenant, now); err != nil || code == "" {
		return nil, err
	}
	var quiet bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM invite_quiet WHERE tenant_id=? AND step=?)`, tenant, next.step).Scan(&quiet); err != nil || quiet {
		return nil, err
	}
	return &InviteNews{next.InviteStep, InviteNear, next.step}, nil
}

// SeenInvite remembers that the user knows it. For a step that was reached, need is
// how many friends the page spoke of: what was reached since then is still news.
func (s *Store) SeenInvite(tenant, kind string, need int64) error {
	open, err := goalOpen(s.db, tenant)
	if err != nil || !open {
		return err
	}
	switch kind {
	case InviteGot:
		_, err = s.db.Exec(`UPDATE invite_rewards SET told=1 WHERE tenant_id=? AND need<=? AND told=0`, tenant, need)
	case InviteNear:
		_, err = s.db.Exec(`INSERT INTO invite_quiet(tenant_id,step) SELECT ?1,step FROM invite_steps WHERE need=?2 AND need>0
 AND NOT EXISTS(SELECT 1 FROM invite_rewards r WHERE r.tenant_id=?1 AND r.step=invite_steps.step) ON CONFLICT DO NOTHING`, tenant, need)
	default:
		err = fmt.Errorf("%w: 请刷新页面", ErrInvalid)
	}
	return err
}

// ---------- for the administrator ----------

// InviteAdmin is everything about the rewards.
type InviteAdmin struct {
	Open    int64                 `json:"open"`
	Version int64                 `json:"version"`
	Steps   [goalSteps]InviteStep `json:"steps"`
	Min     int64                 `json:"min"`
	Sum     InviteStats           `json:"sum"`
	Users   []Inviter             `json:"users"`
}

// InviteStats are about the friends of one user, or of all.
type InviteStats struct {
	Joined  int64 `json:"joined"`
	Counted int64 `json:"counted"` // also those who will be once rewards are open
	Waiting int64 `json:"waiting"`
	Rewards int64 `json:"rewards"`
	Rebates int64 `json:"rebates"`
	Spent   int64 `json:"spent"` // by the friends, less what was refunded
	Paid    int64 `json:"paid"`  // how many have got a reward
}

type Inviter struct {
	InviteStats
	ID   string      `json:"id"`
	Name string      `json:"name"`
	Next *InviteStep `json:"next,omitempty"`
}

// InviteGoals lists who has invited somebody, the most friends first.
func (s *Store) InviteGoals() (v InviteAdmin, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	set, err := goalSettingsTx(tx)
	if err != nil {
		return v, err
	}
	v = InviteAdmin{Open: set.open, Version: set.version, Steps: set.steps, Min: set.min, Users: []Inviter{}}
	users := map[string]*Inviter{}
	if err = eachRow(tx, `SELECT t.id,t.name,COALESCE((SELECT sum(amount) FROM rebates r WHERE r.tenant_id=t.id AND r.status='paid'),0),COALESCE((SELECT sum(amount) FROM invite_rewards w WHERE w.tenant_id=t.id),0)
 FROM tenants t WHERE t.is_admin=0 AND EXISTS(SELECT 1 FROM tenants f WHERE f.invited_by=t.id)`, func(rows *sql.Rows) error {
		u := &Inviter{}
		err := rows.Scan(&u.ID, &u.Name, &u.Rebates, &u.Rewards)
		if u.Rewards > 0 {
			u.Paid = 1
		}
		users[u.ID] = u
		return err
	}); err != nil {
		return v, err
	}
	friends, err := friendsOf(tx, "", set.min)
	if err != nil {
		return v, err
	}
	for _, f := range friends {
		u := users[f.inviter]
		if u == nil {
			continue
		}
		u.Joined++
		u.Spent += f.spent
		switch {
		case f.state == FriendCounted || f.order != "":
			u.Counted++
		case f.state == FriendSoon:
			u.Waiting++
		}
	}
	for _, u := range users {
		marks, _, err := marksOf(tx, u.ID, set)
		if err != nil {
			return v, err
		}
		if i := slices.IndexFunc(marks, func(m InviteMark) bool { return !m.Got && m.Need > u.Counted }); i >= 0 {
			u.Next = &marks[i].InviteStep
		}
		v.Users = append(v.Users, *u)
		for to, n := range map[*int64]int64{&v.Sum.Joined: u.Joined, &v.Sum.Counted: u.Counted, &v.Sum.Waiting: u.Waiting, &v.Sum.Rewards: u.Rewards, &v.Sum.Rebates: u.Rebates, &v.Sum.Spent: u.Spent, &v.Sum.Paid: u.Paid} {
			*to += n
		}
	}
	slices.SortFunc(v.Users, func(a, b Inviter) int {
		return cmp.Or(cmp.Compare(b.Counted, a.Counted), cmp.Compare(b.Waiting, a.Waiting), cmp.Compare(b.Joined, a.Joined), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return v, nil
}

// InviteGoalInput is what the administrator decides, all at once.
type InviteGoalInput struct {
	Open  int64
	Min   int64
	Steps [goalSteps]InviteStep
}

func (in InviteGoalInput) check() error {
	bad := func(text string) error { return fmt.Errorf("%w: %s", ErrInvalid, text) }
	if in.Open < FeatureOff || in.Open > FeatureOn {
		return bad("请选择对谁开放")
	}
	if in.Min < 0 || in.Min > 10_000_000 {
		return bad("请检查好友首单至少实付")
	}
	last := InviteStep{}
	for _, s := range in.Steps {
		switch {
		case s == InviteStep{}:
			continue
		case s.Need < 1 || s.Need > 1000:
			return bad("邀请人数须为 1-1000")
		case s.Amount < 1 || s.Amount > 100_000:
			return bad("奖励须为 0.01-1000 元")
		case s.Need <= last.Need:
			return bad("每一档的人数须比上一档多")
		}
		last = s
	}
	if last.Need == 0 && in.Open != FeatureOff {
		return bad("请至少填写一档")
	}
	return nil
}

func (s *Store) changeGoalTx(tx *sql.Tx, in InviteGoalInput, version, now int64) (due InviteDue, err error) {
	if err = in.check(); err != nil {
		return due, err
	}
	set, err := goalSettingsTx(tx)
	if err != nil {
		return due, err
	}
	if set.version != version {
		return due, conflict("goal_changed", "邀请奖励已被修改，请刷新后重试")
	}
	for key, n := range map[string]int64{goalKey: in.Open, goalMinKey: in.Min, goalVersionKey: version + 1} {
		if err = setShopTx(tx, key, n); err != nil {
			return due, err
		}
	}
	for i, step := range in.Steps {
		if err = requireOne(tx.Exec(`UPDATE invite_steps SET need=?,amount=? WHERE step=?`, step.Need, step.Amount, i+1)); err != nil {
			return due, err
		}
	}
	if in.Open == FeatureOff {
		return due, nil
	}
	return payInvitesTx(tx, goalSettings{in.Open, version + 1, in.Min, in.Steps}, now)
}

// TryInviteGoal says what a change would pay at once. It does all of it and takes it
// back, so it cannot differ from what SaveInviteGoal does.
func (s *Store) TryInviteGoal(in InviteGoalInput, version int64) (due InviteDue, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return due, err
	}
	defer tx.Rollback()
	return s.changeGoalTx(tx, in, version, s.Now().Unix())
}

// SaveInviteGoal changes the rewards and pays what that makes due. due is what the
// administrator has agreed to pay: if it has changed since, nothing happens.
func (s *Store) SaveInviteGoal(in InviteGoalInput, version int64, due InviteDue, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	got, err := s.changeGoalTx(tx, in, version, now)
	if err != nil {
		return err
	}
	if got != due {
		return conflict("goal_due", fmt.Sprintf("现在保存会发给 %d 人，共 %s 元，请确认后再保存", got.People, Yuan(got.Amount)))
	}
	detail := []string{[]string{"不开放", "只给内测用户", "所有人"}[in.Open]}
	for _, step := range in.Steps {
		if step.Need > 0 {
			detail = append(detail, fmt.Sprintf("满 %d 位 %s 元", step.Need, Yuan(step.Amount)))
		}
	}
	detail = append(detail, fmt.Sprintf("实付满 %s 元", Yuan(in.Min)))
	if got.People > 0 {
		detail = append(detail, fmt.Sprintf("发给 %d 人，共 %s 元", got.People, Yuan(got.Amount)))
	}
	if err = s.recordAuditTx(tx, "", actor, "invite.goal", "shop", "", strings.Join(detail, " · "), now); err != nil {
		return err
	}
	return tx.Commit()
}
