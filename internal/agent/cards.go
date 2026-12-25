package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/codexlogin"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Exclusive cards that this computer signed in to itself, see card_signin.go.
// It renews those logins and reads their quota. The refresh tokens stay in
// files of their own. Codex gets the access token and a placeholder, as for
// every hosted login, so neither Codex nor a switch of cards can use one up.

// signsInHere says that this program can show OpenAI's sign-in page.
var signsInHere = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

const (
	cardRenewLead  = 3 * 24 * time.Hour // OpenAI's access tokens live for 10 days
	cardRenewRetry = 5 * time.Minute    // after OpenAI could not be reached
	cardRenewAgain = time.Hour          // after a renewal that did not help
	cardWordAge    = time.Minute        // how long the server's last word counts
	cardTellAgain  = time.Second        // after the server refused a report, twice as long each time
	cardTellRetry  = 5 * time.Minute    // but no longer than this
	cardTellSoon   = 30 * time.Second   // nor than this if the server only has trouble

	cardQuotaUsual = 10 * time.Minute // the current card
	cardQuotaIdle  = 30 * time.Minute // the others
	cardQuotaClick = 15 * time.Second // on request
	cardQuotaRetry = 2 * time.Minute  // after a reading that failed
)

// announce tells the server what this program can do. Every request for the
// state needs it: without it the server takes the program for an older one.
func announce(r *http.Request) {
	// ip-pause: while this computer is paused for its address, it leaves its own
	// logins alone and keeps them.
	can := "ip-pause"
	if signsInHere {
		can = "client-login," + can
	}
	r.Header.Set("X-ACCTS-Features", can)
	announceBuild(r)
}

// cardLogin is one login of this computer.
type cardLogin struct {
	CardID   string          `json:"cardId"`
	DeviceID string          `json:"deviceId"`
	Version  int64           `json:"version"` // counts the renewals, from 1
	Tokens   CodexAuthTokens `json:"tokens"`
	// Owed is what the server does not know yet.
	Owed            string `json:"owed,omitempty"`
	PasswordRefused bool   `json:"passwordRefused,omitempty"`
	Flow            string `json:"flow,omitempty"` // the server's name for the sign-in
	// AgreedAt is when the server last accepted it, or at first when OpenAI gave
	// it. What the server said about the card before that is outdated.
	AgreedAt time.Time `json:"agreedAt"`
}

// Each is also the last part of the address that takes it.
const (
	owedSignIn  = "result"
	owedRenewal = "tokens"
	owedEnd     = "lost" // OpenAI does not accept the login any more
)

func (cardLogin) String() string   { return "[REDACTED cardLogin]" }
func (cardLogin) GoString() string { return "[REDACTED cardLogin]" }

func (l cardLogin) expires() time.Time {
	return time.Unix(oauth.ExtractUserInfo("", l.Tokens.AccessToken).Exp, 0)
}

// cardFiles keeps each login in a file of its own.
type cardFiles struct{ dir string }

var cardName = regexp.MustCompile(`^exc_[A-Za-z0-9]{1,64}$`)

func (f cardFiles) path(card string) string { return filepath.Join(f.dir, card+".json") }

func (f cardFiles) get(card string) (l cardLogin, ok bool) {
	if !cardName.MatchString(card) {
		return l, false
	}
	raw, err := readOptionalFile(f.path(card))
	if err != nil || json.Unmarshal(raw, &l) != nil || l.CardID != card || l.Version < 1 {
		return cardLogin{}, false
	}
	return l, true
}

func (f cardFiles) put(l cardLogin) error {
	if !cardName.MatchString(l.CardID) {
		return errors.New("账号编号无效")
	}
	if err := os.MkdirAll(f.dir, 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicWriteFile(f.path(l.CardID), raw, 0600)
}

func (f cardFiles) drop(card string) {
	if cardName.MatchString(card) {
		_ = removeFile(f.path(card))
	}
}

func (f cardFiles) list() (out []cardLogin) {
	found, _ := os.ReadDir(f.dir)
	for _, e := range found {
		if l, ok := f.get(strings.TrimSuffix(e.Name(), ".json")); ok {
			out = append(out, l)
		}
	}
	return out
}

// cardKeeper looks after the logins of this computer.
type cardKeeper struct {
	c     *Core
	files cardFiles
	begin func(context.Context, *oauth.Client, codexlogin.Command) (*codexlogin.Attempt, error)
	wake  chan struct{}
	// work lets one change of a login happen at a time. It is held during
	// requests, and never taken while one of Core's own locks is held.
	work sync.Mutex
	// renewals counts the renewals that OpenAI may have carried out, but whose
	// result is not saved yet. It is lost if the program ends then.
	renewals atomic.Int32

	mu     sync.Mutex
	signin *cardSignin
	read   map[string]cardReading // the latest of each card's quota
	pause  map[string]time.Time   // no renewal before this
	refuse map[string]cardRefusal // what the server did not take
	// reported is when the last report was over, with or without an answer.
	reported map[string]time.Time
}

// cardRefusal is when a refused report goes out again.
type cardRefusal struct {
	next time.Time
	wait time.Duration
}

type cardReading struct {
	at     time.Time
	failed bool // or did not reach the server
}

func newCardKeeper(c *Core) *cardKeeper {
	return &cardKeeper{c: c, files: cardFiles{filepath.Join(c.stateDir, "logins")}, begin: codexlogin.Start,
		wake: make(chan struct{}, 1), read: map[string]cardReading{}, pause: map[string]time.Time{}, refuse: map[string]cardRefusal{}, reported: map[string]time.Time{}}
}

// newOpenAI reaches OpenAI the way this computer reaches the web, and names the
// system it runs on, like Codex does.
func newOpenAI() *oauth.Client {
	oa := oauth.NewClient()
	oa.HTTPTransport = newTransport(nil)
	if system := osRelease(); system != "" {
		arch := runtime.GOARCH
		if arch == "amd64" {
			arch = "x86_64"
		}
		program, _, _ := strings.Cut(oauth.DefaultUserAgent, " ")
		oa.UserAgent = program + " (" + system + "; " + arch + ")"
	}
	return oa
}

// cardView is what the server last said about the cards of this computer.
type cardView struct {
	device  string
	asked   time.Time
	state   *store.ExclusiveState // nil if its user has none
	wanted  []string
	hosting bool
	paused  *AddressPause // the logins must not be used from here now
}

func (c *Core) cardView() (cardView, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := cardView{device: c.cfg.DeviceID, asked: c.cardsAsked, state: c.exclusive, wanted: c.quotaWanted, hosting: c.connectionState == "online", paused: c.pauseLocked()}
	age := c.Now().Sub(v.asked)
	return v, c.canAuthenticateUploadLocked() && c.isEnrolledLocked() && v.device != "" && age >= 0 && age < cardWordAge
}

// serverClock is the server's time, as far as this computer knows it.
func (c *Core) serverClock() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.serverSkew)
}

// forgetCardsLocked drops what the server said about the cards and the address.
// Called with mu held.
func (c *Core) forgetCardsLocked() {
	c.exclusive, c.quotaWanted, c.cardsAsked = nil, nil, time.Time{}
	c.shopOpen, c.renewOrders = false, nil
	c.secretEpoch++
	c.address, c.pause, c.pauseOver = nil, nil, false
}

func (v cardView) card(id string) *store.ExclusiveCard {
	if v.state == nil {
		return nil
	}
	i := slices.IndexFunc(v.state.ExclusiveAccounts, func(a store.ExclusiveCard) bool { return a.ID == id })
	if i < 0 {
		return nil
	}
	return &v.state.ExclusiveAccounts[i]
}

// A pass over several cards can outlive the state that started it. Recheck
// each login just before contacting the provider, including on a retry.
func (k *cardKeeper) mayUse(l cardLogin) bool {
	v, fresh := k.c.cardView()
	a := v.card(l.CardID)
	return fresh && v.paused == nil && v.device == l.DeviceID && a != nil &&
		a.Login == store.LoginDevice && a.LoginVersion <= l.Version && l.Owed == ""
}

func (k *cardKeeper) nudge() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// run works after every word from the server. That comes at least every quarter
// of a minute. Without it nothing is renewed, because the administrator may
// have done so meanwhile.
func (k *cardKeeper) run(ctx context.Context) {
	tidy := time.NewTicker(30 * time.Minute)
	defer tidy.Stop()
	codexlogin.Sweep()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tidy.C:
			codexlogin.Sweep()
		case <-k.wake:
			k.pass(ctx)
		}
	}
}

func (k *cardKeeper) pass(ctx context.Context) {
	if before := k.waiting(); before != nil {
		defer func() {
			if !slices.Equal(before, k.waiting()) {
				k.c.publishSnapshot() // the pages say that it waits
			}
		}()
	}
	v, ok := k.c.cardView()
	if !ok {
		k.dropRevoked(ctx)
		return
	}
	for _, l := range k.files.list() {
		if ctx.Err() != nil {
			return
		}
		card := v.card(l.CardID)
		switch {
		case l.DeviceID != v.device:
			// The view itself can be older than the file list.
			_ = k.change(l, func(l cardLogin) error {
				if current, fresh := k.c.cardView(); fresh && current.device == v.device {
					k.end(ctx, []cardLogin{l}, true)
				}
				return nil
			})
		case l.Owed == owedRenewal && !v.asked.Before(l.AgreedAt) && (card == nil || card.Login != store.LoginDevice && card.Status != "fault"):
			// The server has ended the login that this is a newer version of. It
			// does not know the new tokens, so nobody else would revoke them. A card
			// that waits for the administrator is listed without its login, but the
			// server still takes the renewal.
			_ = k.change(l, func(l cardLogin) error { k.discard(ctx, l); return nil })
		case l.Owed == owedSignIn && !v.asked.Before(l.AgreedAt) && card == nil:
			// The account is somebody else's by now, or gone. Only this computer knows
			// of the login.
			_ = k.change(l, func(l cardLogin) error { k.discard(ctx, l); return nil })
		case l.Owed != "" && k.refused(l.CardID):
		case l.Owed != "":
			_ = k.change(l, func(l cardLogin) error { _, err := k.settle(ctx, l); return err })
		case v.asked.Before(l.AgreedAt):
		case card == nil || card.Login != store.LoginDevice:
			// The server has ended it and revokes it.
			_ = k.change(l, func(l cardLogin) error { k.drop(l.CardID); return nil })
		case card.LoginVersion > l.Version:
			_ = k.change(l, func(l cardLogin) error { return k.fetch(ctx, l.CardID, l.Version) })
		case v.paused == nil && l.expires().Sub(k.c.Now()) < cardRenewLead:
			_, _ = k.renew(ctx, l)
		}
	}
	if v.state == nil {
		return
	}
	for _, a := range v.state.ExclusiveAccounts {
		if _, ok := k.files.get(a.ID); !ok && a.Login == store.LoginDevice && ctx.Err() == nil {
			_ = k.change(cardLogin{CardID: a.ID}, func(l cardLogin) error { return k.fetch(ctx, a.ID, 0) })
		}
	}
	if v.paused == nil {
		k.readQuotas(ctx, v)
	}
}

// change runs do for a login, unless it is not the same any more once the work
// that is under way has finished.
func (k *cardKeeper) change(seen cardLogin, do func(cardLogin) error) error {
	k.work.Lock()
	defer k.work.Unlock()
	now, _ := k.files.get(seen.CardID)
	if now.Version != seen.Version || now.Owed != seen.Owed || now.DeviceID != seen.DeviceID || !now.AgreedAt.Equal(seen.AgreedAt) {
		return errCardChanged
	}
	return do(now)
}

var (
	errCardChanged = errors.New("账号状态已变化，请稍后重试")
	// errCardTokens stops an installation that can be tried again.
	errCardTokens = errors.New("暂时取不到这个账号的登录，稍后自动重试")
)

// cardAnswer is what the server makes of a sign-in.
type cardAnswer struct {
	OK      bool   `json:"ok"`
	Fault   string `json:"fault"`
	Outcome string `json:"outcome"`
	NewID   string `json:"newId"`
}

// settle tells the server what it does not know yet. Called with work held.
func (k *cardKeeper) settle(ctx context.Context, l cardLogin) (cardAnswer, error) {
	var out cardAnswer
	// The computer may have been off since it renewed the login. The server takes
	// no access token that has ended, and its refusal would throw the login away.
	// Only this computer has the refresh token, and that still works.
	ended := l.expires().Sub(k.c.serverClock()) < time.Minute
	if l.Owed == owedSignIn && ended {
		v, heard := k.c.cardView()
		if !heard || !v.asked.After(k.reportedAt(l.CardID)) {
			// Its answer to the last report may have got lost. Only a newer list says
			// whether it has the login, and renewing it on a guess would use it up.
			k.c.triggerGrantsRefresh()
			return out, errCardTokens
		}
		if a := v.card(l.CardID); a != nil && a.Login == store.LoginDevice {
			if a.LoginVersion > l.Version {
				// The administrator has renewed it since. The refresh token here has
				// been used, and must not go to OpenAI again.
				err := k.fetch(ctx, l.CardID, l.Version)
				if now, _ := k.files.get(l.CardID); err == nil && now.Owed != "" {
					err = errCardTokens
				}
				return out, err
			}
			l.Owed = owedRenewal
		}
	}
	if l.Owed == owedRenewal && ended {
		v, heard := k.c.cardView()
		if a := v.card(l.CardID); a != nil && a.Login == store.LoginDevice {
			if !heard || v.paused != nil || k.paused(l.CardID) {
				return out, errCardTokens
			}
			return out, k.renewNow(ctx, l)
		}
	}
	if l.Owed == owedSignIn && ended {
		renewed, saved, err := k.renewUnreported(ctx, l)
		switch {
		case err != nil:
			return out, err
		case !saved:
			return k.tellUnsaved(ctx, renewed)
		case ctx.Err() != nil:
			return out, errCardTokens // The program ends. The report is on the disk.
		}
		l = renewed
	}
	return k.tell(ctx, l)
}

// tellUnsaved reports a renewed login that the disk did not take, so only the
// server can still save it. Called with work held.
func (k *cardKeeper) tellUnsaved(ctx context.Context, l cardLogin) (cardAnswer, error) {
	out, err := k.tell(context.WithoutCancel(ctx), l)
	if now, kept := k.files.get(l.CardID); kept && now.Version < l.Version && !out.OK {
		k.discard(ctx, l) // Neither this computer nor the server has it.
		return out, errors.New(notSaved)
	}
	return out, err
}

// tell is the report itself, with tokens that still work. Called with work held.
func (k *cardKeeper) tell(ctx context.Context, l cardLogin) (cardAnswer, error) {
	var out cardAnswer
	body := map[string]any{"id": l.CardID, "version": l.Version}
	if l.Owed != owedEnd {
		body["accessToken"], body["refreshToken"], body["idToken"] = l.Tokens.AccessToken, l.Tokens.RefreshToken, l.Tokens.IDToken
	}
	if l.Owed == owedSignIn {
		body["flow"], body["passwordRefused"] = l.Flow, l.PasswordRefused
	}
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	begun := k.c.clock().wall
	err := k.c.exclusiveRequest(rctx, http.MethodPost, "login/"+l.Owed, body, &out)
	k.mu.Lock()
	k.reported[l.CardID] = k.c.Now()
	k.mu.Unlock()
	var no *refusal
	switch {
	case errors.As(err, &no) && k.c.clock().wall.Sub(begun) > time.Minute:
		// The computer slept on the way. The server judged tokens by a time that
		// had not come when they were sent, so ask again.
		return out, err
	case err == nil && l.Owed == owedEnd:
		k.drop(l.CardID)
	case err == nil && out.OK:
		l.Owed, l.PasswordRefused, l.AgreedAt = "", false, k.c.Now()
		err = k.files.put(l)
	case err == nil: // signed in, but not to what was sold
		k.discard(ctx, l)
	case errors.As(err, &no) && no.code == "login_outdated":
		err = k.fetch(ctx, l.CardID, 0)
	case errors.As(err, &no) && no.final() && (l.Owed == owedEnd || l.Owed == owedRenewal && no.endsLogin() || l.Owed == owedSignIn && no.endsSignin()):
		k.discard(ctx, l)
	default:
		if no != nil {
			k.tellLater(l.CardID, err)
		}
		return out, err // again with the server's next word
	}
	if now, ok := k.files.get(l.CardID); ok && now.Owed != "" {
		k.tellLater(l.CardID, err) // its newer version did not arrive, or the disk is full
		return out, err
	}
	k.forgetRefusal(l.CardID)
	k.c.triggerGrantsRefresh()
	return out, err
}

// drop removes a login. What the server refused about it says nothing about the
// next one for the same card. Called with work held.
func (k *cardKeeper) drop(card string) {
	k.files.drop(card)
	k.forgetRefusal(card)
}

func (k *cardKeeper) forgetRefusal(card string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.refuse, card)
}

// discard ends a login that the server does not want. Called with work held.
func (k *cardKeeper) discard(ctx context.Context, l cardLogin) {
	k.drop(l.CardID)
	if l.Owed != owedEnd {
		k.revoke(ctx, l)
	}
}

// reportedAt is zero if the clock was set back since.
func (k *cardKeeper) reportedAt(card string) time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	at := k.reported[card]
	if at.After(k.c.Now()) {
		return time.Time{}
	}
	return at
}

// waiting lists the cards whose sign-in the server has not heard of yet.
func (k *cardKeeper) waiting() (cards []string) {
	for _, l := range k.files.list() {
		if l.Owed == owedSignIn {
			cards = append(cards, l.CardID)
		}
	}
	return cards
}

func (k *cardKeeper) revoke(ctx context.Context, l cardLogin) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = k.c.OpenAI.Revoke(ctx, l.Tokens.RefreshToken, "")
}

// fetch takes over a version that the server has and this computer has not:
// the administrator renewed it, or the file is gone. Called with work held.
func (k *cardKeeper) fetch(ctx context.Context, card string, have int64) error {
	k.c.mu.Lock()
	device := k.c.cfg.DeviceID
	k.c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var got struct {
		Version                            int64
		AccessToken, RefreshToken, IDToken string
	}
	err := k.c.exclusiveRequest(ctx, http.MethodPost, "login/fetch", map[string]any{"id": card, "have": have}, &got)
	if err != nil || got.AccessToken == "" {
		return err
	}
	return k.files.put(cardLogin{CardID: card, DeviceID: device, Version: got.Version, AgreedAt: k.c.Now(),
		Tokens: CodexAuthTokens{IDToken: got.IDToken, AccessToken: got.AccessToken, RefreshToken: got.RefreshToken,
			AccountID: oauth.ExtractUserInfo(got.IDToken, got.AccessToken).ChatGPTAccountID}})
}

// renew gets new tokens from OpenAI. It returns the login to go on with.
func (k *cardKeeper) renew(ctx context.Context, l cardLogin) (cardLogin, error) {
	err := k.change(l, func(l cardLogin) error {
		// The computer may have slept for days since somebody decided this. The
		// administrator can have renewed the login meanwhile.
		if !k.mayUse(l) || k.paused(l.CardID) {
			return errCardTokens
		}
		return k.renewNow(ctx, l)
	})
	if now, ok := k.files.get(l.CardID); ok && now.Version > l.Version && now.Owed != owedEnd {
		return now, nil
	}
	if err == nil {
		err = errCardTokens
	}
	return l, err
}

func (k *cardKeeper) paused(card string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.c.Now().Before(k.pause[card])
}

// refused reports whether it is too early to tell the server again what it has
// refused. Every refusal asks for the state, and that leads back here.
func (k *cardKeeper) refused(card string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	r := k.refuse[card]
	left := r.next.Sub(k.c.Now())
	return left > 0 && left <= r.wait // not after the clock was set back
}

func (k *cardKeeper) tellLater(card string, err error) {
	limit := cardTellRetry
	if no := (*refusal)(nil); errors.As(err, &no) && no.status >= 500 {
		limit = cardTellSoon
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	wait := min(max(2*k.refuse[card].wait, cardTellAgain), limit)
	k.refuse[card] = cardRefusal{k.c.Now().Add(wait), wait}
}

func (k *cardKeeper) hold(card string, d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pause[card] = k.c.Now().Add(d)
}

// renewNow is called with work held.
func (k *cardKeeper) renewNow(ctx context.Context, l cardLogin) error {
	// OpenAI replaces the refresh token. Leaving now would lose the new one.
	k.renewals.Add(1)
	saved := sync.OnceFunc(func() { k.renewals.Add(-1) })
	defer saved()
	if ctx.Err() != nil || k.c.handoff.Load() {
		return errCardTokens // The program is about to end. The next one does it.
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	res, err := k.c.OpenAI.Refresh(rctx, l.Tokens.RefreshToken, "")
	if errors.Is(err, oauth.ErrTerminalAuth) {
		l.Owed = owedEnd
		if err = k.files.put(l); err == nil {
			_, err = k.settle(ctx, l)
		}
		return err
	}
	if err != nil {
		k.hold(l.CardID, cardRenewRetry)
		return errCardTokens
	}
	k.hold(l.CardID, cardRenewAgain)
	l.Version++
	l.Owed = owedRenewal
	l.Tokens.AccessToken, l.Tokens.RefreshToken = res.Bundle.AccessToken, res.Bundle.RefreshToken
	if res.Bundle.IDToken != "" {
		l.Tokens.IDToken = res.Bundle.IDToken
	}
	// Without the network it goes out later. With a full disk, the server's
	// copy saves the login.
	err = k.files.put(l)
	saved()
	if err == nil && ctx.Err() != nil {
		return nil // The program ends. The report is on the disk.
	}
	if answer, _ := k.settle(rctx, l); err != nil && !answer.OK {
		k.revoke(ctx, l) // Neither this computer nor the server has it.
	}
	return err
}

// fill adds the tokens to a push for a card that this computer signed in to.
// The server only says which version of the login it means.
func (k *cardKeeper) fill(ctx context.Context, m *hub.ServerMessage) error {
	usable := func() (cardLogin, bool) {
		l, ok := k.files.get(m.AccountID)
		return l, ok && l.Version >= m.Generation && l.Owed != owedEnd && l.expires().After(k.c.Now())
	}
	l, ok := usable()
	for try := 0; !ok && try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		k.work.Lock()
		if l, ok = usable(); !ok {
			if l.Version < m.Generation || l.Owed == owedEnd {
				_ = k.fetch(ctx, m.AccountID, 0)
			} else if v, _ := k.c.cardView(); l.Owed == "" && v.paused == nil && ctx.Err() == nil {
				_ = k.renewNow(ctx, l)
			}
			l, ok = usable()
		}
		k.work.Unlock()
	}
	if !ok {
		return errCardTokens
	}
	m.AccessToken, m.IDToken, m.RefreshToken = l.Tokens.AccessToken, l.Tokens.IDToken, vault.PlaceholderRefreshToken
	m.ATExpiresAt = l.expires().UTC().Format(time.RFC3339)
	return nil
}

// ---------- quota ----------

// due reports whether it is time to read a card's quota, and takes note of it.
// A reading that failed is due again after retry.
func (k *cardKeeper) due(card string, every, retry time.Duration) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now, last := k.c.Now(), k.read[card]
	if last.failed {
		every = retry
	}
	if !last.at.IsZero() && !now.Before(last.at) && now.Sub(last.at) < every {
		return false
	}
	k.read[card] = cardReading{at: now}
	return true
}

// readQuotas reads the cards whose time has come. The server knows when a card
// is running out and which one could take over. It names those that cannot
// wait, one after the other.
func (k *cardKeeper) readQuotas(ctx context.Context, v cardView) {
	read := func(id string, every time.Duration) {
		l, ok := k.files.get(id)
		if a := v.card(id); !ok || l.Owed != "" || a == nil || a.Login != store.LoginDevice || ctx.Err() != nil {
			return
		}
		if k.due(id, every, cardQuotaRetry) {
			_ = k.readQuota(ctx, l)
		}
	}
	for _, id := range v.wanted {
		read(id, k.c.Now().Sub(v.asked)) // unless it was read since the server said so
	}
	for _, a := range v.state.ExclusiveAccounts {
		if a.ID == v.state.ExclusiveCurrentID && v.hosting {
			read(a.ID, cardQuotaUsual)
		} else if at, err := time.Parse(time.RFC3339, a.QuotaUpdatedAt); err != nil || k.c.serverClock().Sub(at) >= cardQuotaIdle {
			read(a.ID, cardQuotaIdle) // unless another computer has done it
		}
	}
}

// readQuota asks OpenAI and tells the server.
func (k *cardKeeper) readQuota(ctx context.Context, l cardLogin) (err error) {
	// What the server asked for before it had the answer is done with it.
	defer func() {
		k.mu.Lock()
		k.read[l.CardID] = cardReading{k.c.Now(), err != nil}
		k.mu.Unlock()
	}()
	ask := func() (oauth.UsageResult, error) {
		if !k.mayUse(l) {
			return oauth.UsageResult{}, errCardChanged
		}
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return k.c.OpenAI.FetchUsageResult(rctx, l.Tokens.AccessToken, l.Tokens.AccountID, "")
	}
	readAt := k.c.serverClock()
	res, err := ask()
	var up *oauth.UpstreamError
	if errors.As(err, &up) && up.Status == http.StatusUnauthorized {
		// Perhaps only the access token has ended.
		if l, err = k.renew(ctx, l); err == nil {
			readAt = k.c.serverClock()
			res, err = ask()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errCardChanged) {
		return err
	}
	body := map[string]any{"id": l.CardID, "plan": res.PlanType, "quota": res.Quota, "readAt": readAt.UnixMilli()}
	if err != nil {
		body["problem"] = "额度暂时读取失败，请稍后重试"
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return errors.Join(err, k.c.exclusiveRequest(rctx, http.MethodPost, "quota", body, nil))
}

// refresh reads a card's quota for somebody who asked. It reports false for a
// card that this computer has no login to.
func (k *cardKeeper) refresh(ctx context.Context, id string) (bool, error) {
	l, ok := k.files.get(id)
	if !ok || l.Owed != "" {
		return false, nil
	}
	if v, _ := k.c.cardView(); v.paused != nil {
		return true, errors.New(v.paused.Text)
	}
	if !k.due(id, cardQuotaClick, cardQuotaClick) {
		return true, nil
	}
	return true, k.readQuota(ctx, l)
}

// settled reports whether an update may end the program. No renewal begins during
// a handoff. An update that cannot wait any longer still gives one under way a
// moment.
func (k *cardKeeper) settled(force bool) bool {
	for until := time.Now().Add(updateRenewal); k.renewals.Load() > 0; time.Sleep(50 * time.Millisecond) {
		if !force {
			return false
		}
		if time.Now().After(until) {
			break
		}
	}
	return true
}

// Renewing reports that ending the program now would lose a login.
func (c *Core) Renewing() bool { return c.cards.renewals.Load() > 0 }

// forget ends every login of this computer when its user signs out.
func (k *cardKeeper) forget(ctx context.Context, told bool) {
	k.cancelSignin()
	k.work.Lock()
	defer k.work.Unlock()
	k.end(ctx, k.files.list(), told)
}

// end removes logins of a computer that is signed out. told says that the server
// knows, then it revokes what it has. Nobody else would revoke the others: all
// if it does not know, and those that it has not been told of yet. The files go
// last, so that an interruption leaves something to go on with. Called with work
// held.
func (k *cardKeeper) end(ctx context.Context, list []cardLogin, told bool) {
	var wg sync.WaitGroup
	for _, l := range list {
		if l.Owed != owedEnd && (!told || l.Owed != "") {
			wg.Go(func() { k.revoke(ctx, l) })
		}
	}
	wg.Wait()
	for _, l := range list {
		k.drop(l.CardID)
	}
}
