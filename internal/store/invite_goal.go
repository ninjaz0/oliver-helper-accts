package store

import (
	"cmp"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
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
	goalMaxNeed    = 1000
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
	FriendNone     = "none"     // has not bought anything
)

var friendStates = []string{FriendCounted, FriendSoon, FriendSmall, FriendOther, FriendQueued, FriendRefunded, FriendNone}

// giftOrderSQL says that an order (o) was redeemed from a gift code. Those never count,
// neither for who paid nor for who got it, even if the least payment is 0. There are no
// gift codes yet. Whoever adds them puts
// EXISTS(SELECT 1 FROM gift_codes g WHERE g.order_id=o.id) here and nowhere else, and
// the skipped TestGiftOrdersDoNotCount says what has to hold.
const giftOrderSQL = `0`

// countsSQL is the only place that knows which orders (o) make their buyer a friend who
// counts, once the rebate for them is paid: delivered, neither cancelled nor refunded,
// and enough was paid in. Later the friend counts for good.
func (set goalSettings) countsSQL() string {
	return fmt.Sprintf(`(o.status IN ('active','aftersale','ended') AND o.cash-o.refunded_cash>=%d AND NOT %s)`, set.min, giftOrderSQL)
}

type friend struct {
	id, name      string
	state         string
	due           int64 // of the first rebate that is to come, for FriendSoon
	pending, paid int64 // rebates to come and paid
}

// friendsOf looks at those whom a user has invited, the last to sign up first, and at
// no more than limit of them.
func friendsOf(q reader, inviter string, set goalSettings, limit int) (out []friend, err error) {
	err = eachRow(q, `SELECT t.id,t.name,c.friend_id IS NOT NULL,COALESCE(o.status,''),COALESCE(`+set.countsSQL()+`,0),
 COALESCE(r.status,''),COALESCE(r.amount,0),COALESCE(r.due_at,0),`+giftOrderSQL+`
 FROM (SELECT id,name,invited_by,created_at FROM tenants WHERE invited_by=?1 AND invited_by<>'' ORDER BY created_at DESC,id LIMIT ?2) t
 LEFT JOIN invite_counts c ON c.friend_id=t.id LEFT JOIN shop_orders o ON o.tenant_id=t.id LEFT JOIN rebates r ON r.order_id=o.id AND r.tenant_id=t.invited_by
 ORDER BY t.created_at DESC,t.id,o.seq`, func(rows *sql.Rows) error {
		var id, name, status, rebate string
		var counted, counts, gift bool
		var amount, due int64
		if err := rows.Scan(&id, &name, &counted, &status, &counts, &rebate, &amount, &due, &gift); err != nil {
			return err
		}
		if len(out) == 0 || out[len(out)-1].id != id {
			out = append(out, friend{id: id, name: name, state: FriendNone})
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
		switch {
		case status == "" || status == OrderCancelled:
		case status == OrderQueued:
			is(FriendQueued)
		case status == OrderRefunded:
			is(FriendRefunded)
		case gift || rebate != "pending" && rebate != "paid":
			is(FriendOther)
		case counts:
			is(FriendSoon)
			if f.due == 0 || due < f.due {
				f.due = due
			}
		default:
			is(FriendSmall)
		}
		return nil
	}, inviter, limit)
	return out, err
}

// tally is how many friends count, and when the next ones are expected to. It looks at
// the rebates that are to come alone, there are never many of them.
func tally(q reader, inviter string, set goalSettings) (counted int64, soon []int64, err error) {
	if err = q.QueryRow(`SELECT count(*) FROM invite_counts WHERE tenant_id=?`, inviter).Scan(&counted); err != nil {
		return 0, nil, err
	}
	err = eachRow(q, `SELECT min(r.due_at) FROM rebates r JOIN shop_orders o ON o.id=r.order_id WHERE r.status='pending' AND r.due_at>0 AND +r.tenant_id=? AND `+set.countsSQL()+`
 AND NOT EXISTS(SELECT 1 FROM invite_counts c WHERE c.friend_id=o.tenant_id) GROUP BY o.tenant_id ORDER BY 1 LIMIT ?`, func(rows *sql.Rows) error {
		var due int64
		err := rows.Scan(&due)
		soon = append(soon, due)
		return err
	}, inviter, goalMaxNeed)
	return counted, soon, err
}

// ---------- paying ----------

// InviteDue is what is paid at once.
type InviteDue struct {
	People int64 `json:"people"`
	Amount int64 `json:"amount"`
}

// goalSeen is what payInvites has looked at already. A server that has just started
// has seen nothing and looks at everything once.
type goalSeen struct {
	sync.Mutex
	version int64
	entry   int64           // the last entry of any balance
	open    map[string]bool // those who had invited somebody and could get a reward
}

// payInvites counts the friends who have come and pays what was reached. Everything
// follows from what is stored, so it does not matter how often it runs or what an
// older server has done meanwhile. A friend can only begin to count when a rebate is
// paid, which leaves an entry, when the settings change, or when the inviter becomes
// somebody who gets rewards. So nothing else is looked at.
func (s *Store) payInvites() error {
	seen := &s.goalSeen
	seen.Lock()
	defer seen.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := goalSettingsTx(tx)
	if err != nil {
		return err
	}
	if set.open == FeatureOff {
		seen.open = nil
		return nil
	}
	open, err := openInviters(tx, set)
	if err != nil {
		return err
	}
	var entry int64
	if err = tx.QueryRow(`SELECT COALESCE(max(id),0) FROM wallet_entries`).Scan(&entry); err != nil {
		return err
	}
	now := s.Now().Unix()
	if seen.open == nil || seen.version != set.version {
		_, err = payInvitesTx(tx, set, open, "", now)
	} else {
		if entry > seen.entry {
			_, err = payInvitesTx(tx, set, open, `t.id IN (SELECT o.tenant_id FROM wallet_entries e JOIN shop_orders o ON o.id=e.ref WHERE e.id>? AND e.kind='rebate')`, now, seen.entry)
		}
		for id := range open {
			if err == nil && !seen.open[id] {
				_, err = payInvitesTx(tx, set, open, `t.invited_by=?`, now, id)
			}
		}
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	seen.version, seen.entry, seen.open = set.version, entry, open
	return nil
}

// openInviters are those who have invited somebody and get rewards.
func openInviters(q reader, set goalSettings) (map[string]bool, error) {
	open := map[string]bool{}
	return open, eachRow(q, `SELECT t.id FROM tenants t WHERE t.is_admin=0 AND t.status='active' AND (?1=2 OR ?1=1 AND t.insider=1)
 AND EXISTS(SELECT 1 FROM tenants f WHERE f.invited_by=t.id AND f.invited_by<>'')`, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		open[id] = true
		return err
	}, set.open)
}

// payInvitesTx looks at the friends (t) of whom only is true, or at all of them, and
// then at the rewards of their inviters.
func payInvitesTx(tx *sql.Tx, set goalSettings, open map[string]bool, only string, now int64, args ...any) (due InviteDue, err error) {
	type come struct {
		friend, inviter string
		order           sql.NullString
	}
	var friends []come
	if err = eachRow(tx, `SELECT t.id,t.invited_by,CASE WHEN NOT EXISTS(SELECT 1 FROM invite_counts c WHERE c.friend_id=t.id) THEN
 (SELECT o.id FROM shop_orders o JOIN rebates r ON r.order_id=o.id WHERE o.tenant_id=t.id AND r.tenant_id=t.invited_by AND r.status='paid' AND `+set.countsSQL()+` ORDER BY o.seq LIMIT 1) END
 FROM tenants t WHERE t.invited_by<>'' AND `+cmp.Or(only, `1`), func(rows *sql.Rows) error {
		var v come
		err := rows.Scan(&v.friend, &v.inviter, &v.order)
		friends = append(friends, v)
		return err
	}, args...); err != nil {
		return due, err
	}
	inviters := map[string]bool{}
	for _, f := range friends {
		if !open[f.inviter] {
			continue
		}
		inviters[f.inviter] = true
		if !f.order.Valid {
			continue
		}
		if _, err = tx.Exec(`INSERT INTO invite_counts(friend_id,tenant_id,order_id,at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, f.friend, f.inviter, f.order.String, now); err != nil {
			return due, err
		}
	}
	type reward struct {
		tenant string
		step   int
	}
	var reached []reward
	for _, id := range slices.Sorted(maps.Keys(inviters)) {
		if err = eachRow(tx, `SELECT s.step FROM invite_steps s WHERE s.need>0 AND s.need<=(SELECT count(*) FROM invite_counts WHERE tenant_id=?1)
 AND NOT EXISTS(SELECT 1 FROM invite_rewards r WHERE r.tenant_id=?1 AND r.step=s.step) ORDER BY s.need`, func(rows *sql.Rows) error {
			v := reward{tenant: id}
			err := rows.Scan(&v.step)
			reached = append(reached, v)
			return err
		}, id); err != nil {
			return due, err
		}
	}
	last := ""
	for _, r := range reached {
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
	// Fresh is there until the user has seen that steps were reached.
	Fresh   *InviteFresh   `json:"fresh,omitempty"`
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

// InviteFresh are steps by their numbers, with the most friends that one of them needs
// and what they pay together.
type InviteFresh struct {
	InviteStep
	Steps []int `json:"steps"`
}

// InviteNews is said once on the first page: that steps were reached, or that one
// friend is missing to the next.
type InviteNews struct {
	InviteFresh
	Kind string `json:"kind"`
}

const (
	InviteGot  = "got"
	InviteNear = "near"
)

// marksOf lists the steps of a user. A step that was paid is shown as it was then.
func marksOf(q reader, tenant string, set goalSettings) (marks []InviteMark, fresh *InviteFresh, err error) {
	got := map[int]InviteStep{}
	if err = eachRow(q, `SELECT step,need,amount,told FROM invite_rewards WHERE tenant_id=? ORDER BY need,step`, func(rows *sql.Rows) error {
		var step int
		var r InviteStep
		var told bool
		if err := rows.Scan(&step, &r.Need, &r.Amount, &told); err != nil {
			return err
		}
		if got[step] = r; !told {
			if fresh == nil {
				fresh = &InviteFresh{}
			}
			fresh.Need, fresh.Amount, fresh.Steps = r.Need, fresh.Amount+r.Amount, append(fresh.Steps, step)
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
	friends, err := friendsOf(tx, tenant, set, friendPage)
	if err != nil {
		return nil, err
	}
	now := s.Now().Unix()
	v := &InviteGoal{Steps: append([]InviteMark{}, marks...), Soon: []string{}, Min: set.min, Friends: []InviteFriend{}, Fresh: fresh}
	for _, m := range marks {
		if m.Got {
			v.Rewards += m.Amount
		}
	}
	var soon []int64
	if v.Counted, soon, err = tally(tx, tenant, set); err != nil {
		return nil, err
	}
	for _, at := range soon {
		v.Soon = append(v.Soon, FormatTime(at))
	}
	for _, f := range friends {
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
	if err != nil {
		return nil, err
	}
	if fresh != nil {
		return &InviteNews{*fresh, InviteGot}, nil
	}
	i := slices.IndexFunc(marks, func(m InviteMark) bool { return !m.Got })
	if i < 0 {
		return nil, nil
	}
	next := marks[i]
	if counted, soon, err := tally(q, tenant, set); err != nil || counted == 0 || next.Need-counted-int64(len(soon)) != 1 {
		return nil, err
	}
	if code, err := shareCodeTx(q, tenant, now); err != nil || code == "" {
		return nil, err
	}
	var quiet bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM invite_quiet WHERE tenant_id=? AND step=?)`, tenant, next.step).Scan(&quiet); err != nil || quiet {
		return nil, err
	}
	return &InviteNews{InviteFresh{next.InviteStep, []int{next.step}}, InviteNear}, nil
}

// SeenInvite remembers that the user knows about these steps, and about no others:
// what was reached since the page was made is still news.
func (s *Store) SeenInvite(tenant, kind string, steps []int) error {
	query := map[string]string{
		InviteGot: `UPDATE invite_rewards SET told=1 WHERE tenant_id=? AND step=?`,
		InviteNear: `INSERT INTO invite_quiet(tenant_id,step) SELECT ?1,step FROM invite_steps WHERE step=?2 AND need>0
 AND NOT EXISTS(SELECT 1 FROM invite_rewards r WHERE r.tenant_id=?1 AND r.step=?2) ON CONFLICT DO NOTHING`,
	}[kind]
	if query == "" || len(steps) == 0 || len(steps) > goalSteps {
		return fmt.Errorf("%w: 请刷新页面", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if open, err := goalOpen(tx, tenant); err != nil || !open {
		return err
	}
	for _, step := range steps {
		if _, err = tx.Exec(query, tenant, step); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---------- for the administrator ----------

// InviteAdmin is everything about the rewards.
type InviteAdmin struct {
	Open    int64                 `json:"open"`
	Version int64                 `json:"version"`
	Steps   [goalSteps]InviteStep `json:"steps"`
	Min     int64                 `json:"min"`
	Sum     InviteStats           `json:"sum"`
	Users   []Inviter             `json:"users"` // the first inviterPage of them
}

// InviteStats are about the friends of one user, or of all. What was paid is added up
// from the rewards and rebates themselves, whoever got them and whatever they are now.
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

// The console lists so many inviters. The sums are those of all.
const inviterPage = 200

// InviteGoals lists who has invited somebody, the most friends first. Nobody else can
// use the database while a query runs, so each of them is on its own and short.
func (s *Store) InviteGoals() (v InviteAdmin, err error) {
	set, err := s.goalSettings()
	if err != nil {
		return v, err
	}
	v = InviteAdmin{Open: set.open, Version: set.version, Steps: set.steps, Min: set.min, Users: []Inviter{}}
	users, admins := map[string]*Inviter{}, map[string]bool{}
	if err = eachRow(s.db, `SELECT t.id,t.name,t.is_admin FROM tenants t WHERE EXISTS(SELECT 1 FROM tenants f WHERE f.invited_by=t.id AND f.invited_by<>'')`, func(rows *sql.Rows) error {
		u, admin := &Inviter{}, false
		err := rows.Scan(&u.ID, &u.Name, &admin)
		users[u.ID], admins[u.ID] = u, admin
		return err
	}); err != nil {
		return v, err
	}
	// The first order that fits is enough for each friend.
	fits := `EXISTS(SELECT 1 FROM shop_orders o JOIN rebates r ON r.order_id=o.id WHERE o.tenant_id=t.id AND r.tenant_id=t.invited_by AND ` + set.countsSQL() + ` AND r.status=`
	if err = eachRow(s.db, `SELECT by_id,count(*),sum(state=3),sum(state=2),sum(state=1) FROM (SELECT t.invited_by AS by_id,CASE WHEN EXISTS(SELECT 1 FROM invite_counts c WHERE c.friend_id=t.id) THEN 3
 WHEN `+fits+`'paid') THEN 2 WHEN `+fits+`'pending') THEN 1 ELSE 0 END AS state FROM tenants t WHERE t.invited_by<>'') GROUP BY by_id`, func(rows *sql.Rows) error {
		var id string
		var joined, counted, ready, waiting int64
		if err := rows.Scan(&id, &joined, &counted, &ready, &waiting); err != nil {
			return err
		}
		if u := users[id]; u != nil {
			if u.Joined, u.Counted, u.Waiting = joined, counted, waiting; !admins[id] {
				u.Counted += ready
			}
		}
		return nil
	}); err != nil {
		return v, err
	}
	// Everything is added up, so going through a table once and sorting (that is what the
	// + is for) takes a third of the time of looking every row up by an index.
	sums := func(query string, add func(u *InviteStats, n int64)) error {
		return eachRow(s.db, query, func(rows *sql.Rows) error {
			var id string
			var n int64
			if err := rows.Scan(&id, &n); err != nil {
				return err
			}
			add(&v.Sum, n)
			if u := users[id]; u != nil {
				add(&u.InviteStats, n)
			}
			return nil
		})
	}
	if err = sums(`SELECT t.invited_by,sum(b.spent) FROM (SELECT tenant_id,sum(cash-refunded_cash) AS spent FROM shop_orders WHERE status NOT IN ('queued','cancelled') GROUP BY +tenant_id) b
 CROSS JOIN tenants t ON t.id=b.tenant_id WHERE t.invited_by<>'' GROUP BY t.invited_by`,
		func(u *InviteStats, n int64) { u.Spent += n }); err != nil {
		return v, err
	}
	if err = sums(`SELECT tenant_id,sum(amount) FROM rebates WHERE status='paid' GROUP BY +tenant_id`, func(u *InviteStats, n int64) { u.Rebates += n }); err != nil {
		return v, err
	}
	if err = sums(`SELECT tenant_id,sum(amount) FROM invite_rewards GROUP BY tenant_id`, func(u *InviteStats, n int64) { u.Rewards, u.Paid = u.Rewards+n, u.Paid+1 }); err != nil {
		return v, err
	}
	got := map[string]bool{} // user and step
	if err = eachRow(s.db, `SELECT tenant_id||step FROM invite_rewards`, func(rows *sql.Rows) error {
		var key string
		err := rows.Scan(&key)
		got[key] = true
		return err
	}); err != nil {
		return v, err
	}
	for id, u := range users {
		v.Sum.Joined, v.Sum.Counted, v.Sum.Waiting = v.Sum.Joined+u.Joined, v.Sum.Counted+u.Counted, v.Sum.Waiting+u.Waiting
		for i, step := range set.steps {
			if step.Need > u.Counted && !got[fmt.Sprint(id, i+1)] && !admins[id] {
				u.Next = &step
				break
			}
		}
		v.Users = append(v.Users, *u)
	}
	slices.SortFunc(v.Users, func(a, b Inviter) int {
		return cmp.Or(cmp.Compare(b.Counted, a.Counted), cmp.Compare(b.Waiting, a.Waiting), cmp.Compare(b.Joined, a.Joined), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	v.Users = v.Users[:min(len(v.Users), inviterPage)]
	return v, nil
}

func (s *Store) goalSettings() (goalSettings, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return goalSettings{}, err
	}
	defer tx.Rollback()
	return goalSettingsTx(tx)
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
		return bad("请检查好友单笔最低实付")
	}
	last := InviteStep{}
	for _, s := range in.Steps {
		switch {
		case s == InviteStep{}:
			continue
		case s.Need < 1 || s.Need > goalMaxNeed:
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
	set = goalSettings{in.Open, version + 1, in.Min, in.Steps}
	open, err := openInviters(tx, set)
	if err != nil {
		return due, err
	}
	return payInvitesTx(tx, set, open, "", now)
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
