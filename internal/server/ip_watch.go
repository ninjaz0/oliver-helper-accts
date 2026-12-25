package server

import (
	"cmp"
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/cleanip"
	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/ipwatch"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Watching the exit addresses, see docs/ip-quality. Every few seconds this
// looks at what each computer reported lately, and pauses it or lets it go on.
// It never decides without a fresh sample, and never while the server cannot
// tell whether the samples are right.

// IPSource answers questions about addresses.
type IPSource interface {
	// Ready reports whether it can be asked at all.
	Ready() bool
	Check(ctx context.Context, addr netip.Addr) (egressstore.Lookup, error)
}

// IPConfig connects the rules about addresses.
type IPConfig struct {
	// Source is nil without a lookup service. The region rule works without it.
	Source IPSource
	// Quota is how many addresses the plan covers within 30 days.
	Quota  int
	Timing ipwatch.Timing
}

const (
	ipTick = 5 * time.Second
	// ipSpan is how much of the past each look covers.
	ipSpan = 2*time.Hour + 10*time.Minute
	// ipCheckFresh is how long a passed self-check of the entry counts. It
	// runs every five minutes.
	ipCheckFresh = 15 * time.Minute
	// ipHoldBackWait is how long a login waits for the first sample and for
	// the computer to say whether it has one already.
	ipHoldBackWait = 5 * time.Second
	ipCrowd        = 3 // users that got the same address at the same time
	ipCrowdSpan    = 10 * time.Minute
	ipGeoSettle    = 24 * time.Hour
	ipSilent       = time.Hour

	ipStarting = time.Minute // how long the first check of the entry may take

	// Lookups.
	ipSettled     = 2 * time.Minute  // how long an address is in use before it is looked up
	ipChanging    = 4                // addresses within ipSpan, more have to settle anyway
	ipRecheck     = 24 * time.Hour   // an address in use
	ipRecheckHeld = 6 * time.Hour    // the address of a paused computer
	ipConfirmAge  = 10 * time.Minute // the answer that a pause rests on
	ipQuotaRest   = time.Hour
)

type ipServer struct {
	cfg  IPConfig
	wake chan struct{}
	ask  chan struct{} // a login waits for a lookup

	mu sync.Mutex
	// now is what the last look found, by device.
	now map[string]*ipComputer
	// want is what to look up next, the most urgent first.
	want []ipWant
	// back are the computers whose login waits for a good address.
	back map[string]ipBack
	// short are the computers whose latest confirmation is only for seconds.
	short map[string]ipShort
	// signing are the computers whose sign-in to a card waits for a score, asked
	// those that were refused for one, see ip_signin.go.
	signing map[string]bool
	asked   map[string]ipSigninAsk
	hits    map[[2]string]bool
	// problems say why a rule rests, by rule.
	problems map[string]string
	started  time.Time // the first look
	looked   time.Time
	switches map[string]int
	counted  time.Time
	banned   time.Time
	geo      string    // version of the region file
	geoSince time.Time // when it replaced another one
	used     int       // addresses that count against the quota

	lookupProblem string
	lookupFails   int
	nextLookup    time.Time
	quotaOut      time.Time // new addresses rest until then

	// hosting is since when a computer has been seen on line. Only the loop
	// uses this, hits, counted and banned.
	hosting map[string]time.Time
}

// ipComputer is what is known about one computer.
type ipComputer struct {
	store.IPDevice
	Hosting bool
	session hub.Session
	Addr    netip.Addr
	Place   egressstore.Stretch
	Record  int64
	Since   time.Time // since when it has this address
	Seen    time.Time
	Fresh   bool
	Lookup  *egressstore.Lookup
	Asking  bool // nothing is known about the address yet, but it will be looked up
	Soon    bool // within seconds
	recent  int  // how many addresses it had within ipSpan
	ISO     string
	Region  ipwatch.Verdict
	Score   ipwatch.Verdict
	// How long it has been fine by each rule, for the end of a pause.
	RegionGood, ScoreGood time.Duration
	Unsure                string // why the region rule does not act
	Holds                 []store.IPHold
	Pass                  *store.IPPass
	Would                 []string // rules that would pause it, or have
	Limited               bool     // too many at once, waits for the administrator
	Switches              int
	Moved                 bool      // another country within two hours
	Shares                []string  // names of other users with the same address
	Silent                bool      // hosting, but no samples
	crowded               bool      // several users came to the address at the same time
	useFrom               time.Time // uninterrupted evidence for this card after the choice
}

type ipWant struct {
	addr  netip.Addr
	free  bool // it already counts against the quota
	rank  int
	limit int   // quota threshold to enforce when the request actually runs
	last  int64 // the latest answer when this was listed
}

type ipShort struct {
	conn  uint64
	until int64
}

type ipBack struct {
	conn  uint64
	since time.Time
}

func newIPServer(cfg *IPConfig) *ipServer {
	i := &ipServer{wake: make(chan struct{}, 1), ask: make(chan struct{}, 1), now: map[string]*ipComputer{}, back: map[string]ipBack{}, short: map[string]ipShort{}, signing: map[string]bool{}, asked: map[string]ipSigninAsk{}, problems: map[string]string{}, switches: map[string]int{}}
	if cfg != nil {
		i.cfg = *cfg
	}
	if i.cfg.Timing == (ipwatch.Timing{}) {
		i.cfg.Timing = ipwatch.Default
	}
	// Older configurations only set the pause and resume times.
	if i.cfg.Timing.Use <= 0 {
		i.cfg.Timing.Use = ipwatch.Default.Use
	}
	if i.cfg.Quota <= 0 {
		i.cfg.Quota = 500
	}
	return i
}

func (i *ipServer) nudge() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}

// RunIPWatch looks after the addresses until ctx ends.
func (s *Server) RunIPWatch(ctx context.Context) {
	if !s.egress.collecting() {
		// Nothing can be judged. Whoever is paused goes on, now or in an hour.
		s.eachIPTick(ctx, time.Minute, func() { s.freeIP(s.store.ResumeUnjudgedIP()) })
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() { s.runIPLookups(ctx) })
	failing := false
	s.eachIPTick(ctx, ipTick, func() {
		err := s.watchIP(ctx)
		if err != nil && ctx.Err() == nil && !failing {
			s.errors.Record(ctx, "error", "ip_watch", "IP 判断失败: "+oauth.SanitizeError(err), nil)
			log.Printf("IP 判断失败: %s", oauth.SanitizeError(err))
		}
		failing = err != nil
	})
	wg.Wait()
}

func (s *Server) eachIPTick(ctx context.Context, every time.Duration, look func()) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		func() {
			defer s.errors.RecoverGo("ip_watch")
			look()
		}()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.ip.wake:
		}
	}
}

// freeIP hands the login back to computers that are not paused any more.
func (s *Server) freeIP(devices []string, err error) {
	if err != nil {
		log.Printf("恢复电脑失败: %s", oauth.SanitizeError(err))
		return
	}
	for _, id := range devices {
		s.pushIP(id)
	}
}

// confirms notes what a computer is told about its grant, and returns whether
// that is only for seconds.
func (i *ipServer) confirms(device string, conn uint64, v store.Verdict) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if v.IPShort {
		i.short[device] = ipShort{conn, v.VerifyBy}
	} else {
		delete(i.short, device)
	}
	return v.IPShort
}

// shortUntil is when the seconds of a paused computer end. They count from the
// first confirmation: a connection that breaks again and again must not keep the
// login in place. Once they are over the computer has begun to take it back, or
// it was asleep or off and gets the time to do so.
func (i *ipServer) shortUntil(device string) int64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.short[device].until
}

// ipShortLeast is what has to be left of them to begin with. An answer that
// arrives after its own end would cost the client the account to go back to, so
// it gets none, and what it was told before runs out meanwhile.
const ipShortLeast = 4 * time.Second

// pushIP hands the login back to a computer after a pause. A client that has
// been confirmed for seconds only would install it, and take it away again when
// they are over: nothing but an answer to a question of its own is longer. So
// that one has to connect again, and gets the login with the new confirmation.
func (s *Server) pushIP(device string) {
	if s.coord == nil || s.hub == nil {
		return
	}
	i := s.ip
	i.mu.Lock()
	last, short := i.short[device]
	delete(i.short, device)
	i.mu.Unlock()
	if short && s.hub.Current(device).ID == last.conn {
		s.hub.DisconnectWithCode(device, websocket.StatusTryAgainLater, "the pause is over", nil)
		return
	}
	s.coord.SyncGrantTerms([]string{device})
}

// ipBlocked says why a rule cannot be judged at all right now.
func (s *Server) ipBlocked(now time.Time) map[string]string {
	out := map[string]string{}
	if why := s.egress.health.untrusted(egress.V4, now); why != "" {
		out[store.IPRegion], out[store.IPScore] = why, why
	}
	if st := s.egress.cfg.Geo.Status(); out[store.IPRegion] == "" && (!st.Loaded || st.Stale || st.Problem != "") {
		out[store.IPRegion] = "地区库" + map[bool]string{true: "超过 70 天没有更新", false: "不可用"}[st.Loaded && st.Problem == ""]
	}
	return out
}

// ipUnchecked is said before the first self-check, and after too long without.
const ipUnchecked = "观测入口还没有通过自检"

// untrusted says why the samples of a family may be wrong. Unlike state it does
// not take samples as proof that the entry works: a wrong entry delivers some.
func (h *egressHealth) untrusted(fam egress.Family, now time.Time) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.of(fam)
	switch {
	case !f.faulty.IsZero() && now.Sub(f.faulty) < ipCheckFresh:
		return "观测入口异常"
	case f.checked.IsZero() || now.Sub(f.checked) > ipCheckFresh:
		return ipUnchecked
	case f.problem != "":
		return "观测入口自检没有通过"
	}
	return ""
}

// watchIP is one look at everything.
func (s *Server) watchIP(ctx context.Context) error {
	i := s.ip
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	now := s.store.Now()
	// Expire unjudged holds before a newly healthy check can renew them.
	s.freeIP(s.store.ResumeUnjudgedIP())
	rules, err := s.store.IPRules()
	if err != nil {
		return err
	}
	seen, err := s.gatherIP(ctx, now)
	if err != nil {
		return err
	}
	if now.Sub(i.counted) >= time.Minute {
		if counts, err := s.egress.store.Switches(ctx, now.Add(-7*24*time.Hour)); err == nil {
			i.mu.Lock()
			i.switches, i.counted = counts, now
			i.mu.Unlock()
		}
	}
	if now.Sub(i.banned) >= time.Minute {
		i.banned = now
		if err := s.store.RecordIPBans(); err != nil {
			log.Printf("记录被封账号失败: %s", oauth.SanitizeError(err))
		}
	}
	if i.hits == nil {
		if i.hits, err = s.store.OpenIPHits(); err != nil {
			i.hits = nil
			return err
		}
	}
	if version := s.egress.cfg.Geo.Status().Version; version != i.geo {
		since, err := s.store.IPGeoSince(version)
		if err != nil {
			return err
		}
		i.mu.Lock()
		i.geo, i.geoSince = version, since
		i.mu.Unlock()
	}
	blocked := s.ipBlocked(now)
	j, computers := s.judgeIP(seen, now, rules)
	if err := s.applyIP(j, computers, blocked); err != nil {
		return err
	}
	i.mu.Lock()
	if i.started.IsZero() {
		i.started = now
	}
	if now.Sub(i.started) < ipStarting {
		// The first check comes a few seconds after the start. Nothing is judged
		// before it, but nothing is wrong either.
		blocked = maps.Clone(blocked)
		maps.DeleteFunc(blocked, func(_, why string) bool { return why == ipUnchecked })
	}
	i.now, i.looked, i.problems, i.used = computers, now, blocked, len(seen.charged)
	i.want = i.wanted(now, rules, computers, seen.charged)
	urgent := len(i.want) > 0 && i.want[0].rank < 0
	i.mu.Unlock()
	if urgent {
		select {
		case i.ask <- struct{}{}:
		default:
		}
	}
	s.releaseIP()
	return nil
}

// ipSeen is everything that a look needs, read at one time.
type ipSeen struct {
	devices []store.IPDevice
	holds   map[string][]store.IPHold
	passes  map[string]store.IPPass
	reports map[string]egressstore.Watched
	answers map[netip.Addr]egressstore.Lookup
	charged map[netip.Addr]bool
}

func (s *Server) gatherIP(ctx context.Context, now time.Time) (ipSeen, error) {
	out := ipSeen{holds: map[string][]store.IPHold{}, reports: map[string]egressstore.Watched{}}
	var err error
	if out.devices, err = s.store.IPDevices(ctx); err != nil {
		return out, err
	}
	holds, err := s.store.IPHolds()
	if err != nil {
		return out, err
	}
	for _, h := range holds {
		out.holds[h.DeviceID] = append(out.holds[h.DeviceID], h)
	}
	if out.passes, err = s.store.IPPasses(); err != nil {
		return out, err
	}
	watched, err := s.egress.store.Watch(ctx, now.Add(-ipSpan), "")
	if err != nil {
		return out, err
	}
	var addrs []netip.Addr
	for _, w := range watched {
		out.reports[w.DeviceID] = w
		for _, st := range w.Stretches {
			addrs = append(addrs, st.Addr)
		}
	}
	if out.answers, err = s.egress.store.LatestLookups(ctx, addrs); err != nil {
		return out, err
	}
	out.charged, err = s.egress.store.Charged(ctx)
	return out, err
}

func (s *Server) judgeIP(seen ipSeen, now time.Time, rules store.IPRules) (ipJudge, map[string]*ipComputer) {
	s.ip.mu.Lock()
	defer s.ip.mu.Unlock()
	j := ipJudge{Server: s, now: now, rules: rules, answers: seen.answers}
	j.scoreUnavailable = !s.ip.canScore(now, len(seen.charged))
	computers := make(map[string]*ipComputer, len(seen.devices))
	for _, d := range seen.devices {
		c := &ipComputer{IPDevice: d, Holds: seen.holds[d.ID], Switches: s.ip.switches[d.ID]}
		if s.hub != nil {
			c.session = s.hub.Current(d.ID)
			c.Hosting = c.session.Activated
		}
		if p, ok := seen.passes[d.TenantID]; ok {
			c.Pass = &p
		}
		j.judge(c, seen.reports[d.ID].Stretches)
		computers[d.ID] = c
	}
	j.crowds(computers, seen.reports)
	return j, computers
}

// ipJudge applies the rules to one computer after another.
type ipJudge struct {
	*Server
	now              time.Time
	rules            store.IPRules
	answers          map[netip.Addr]egressstore.Lookup
	scoreUnavailable bool
}

// canScore is called with mu held. Even a recent cached answer cannot
// justify a pause or a warranty decision if lookups are unavailable.
func (i *ipServer) canScore(now time.Time, used int) bool {
	return used < i.cfg.Quota && !now.Before(i.quotaOut) && i.lookupProblem == "" && i.cfg.Source != nil && i.cfg.Source.Ready()
}

// region is what the region rule makes of an address, and why it does not act
// although the offline file names a listed country.
func (j ipJudge) region(st egressstore.Stretch) (iso string, kind ipwatch.Kind, why string) {
	geo := j.egress.cfg.Geo
	iso = geo.Country(st.Addr)
	other := ""
	if l, ok := j.answers[st.Addr]; ok {
		other = l.ISO
	}
	kind = ipwatch.Region(j.rules.Listed, iso, other)
	switch {
	case iso == "":
		why = "unknown"
	case kind == ipwatch.Unsure:
		why = "sources"
	case kind == ipwatch.Hit && st.Place.Version != "" && (j.ip.geoSince.IsZero() || j.now.Sub(j.ip.geoSince) < ipGeoSettle || geo.Status().Version != j.ip.geo):
		// The address is the same as before, only the file says something else.
		if was := geo.Lookup(st.Addr); was.Version != st.Place.Version && (was.Country != st.Place.Country || was.Country == "中国" && specialRegion(was.Region) != specialRegion(st.Place.Region)) {
			kind, why = ipwatch.Unsure, "file"
		}
	}
	return iso, kind, why
}

func specialRegion(region string) string {
	if region == "香港" || region == "澳门" || region == "台湾" {
		return region
	}
	return ""
}

func (j ipJudge) judge(c *ipComputer, reports []egressstore.Stretch) {
	if len(reports) == 0 {
		return
	}
	last := reports[0]
	c.Addr, c.Place, c.Record, c.Seen = last.Addr, last, last.Record, last.End
	if l, ok := j.answers[last.Addr]; ok {
		c.Lookup = &l
	}
	addrs := map[netip.Addr]bool{}
	for _, st := range reports {
		addrs[st.Addr] = true
	}
	c.recent = len(addrs)
	region, score := make([]ipwatch.Stretch, len(reports)), make([]ipwatch.Stretch, len(reports))
	for n, st := range reports {
		iso, kind, why := j.region(st)
		if n == 0 {
			c.ISO, c.Unsure = iso, why
		} else if iso != "" && c.ISO != "" && iso != c.ISO {
			c.Moved = true
		}
		region[n] = ipwatch.Stretch{Addr: st.Addr, Start: st.Start, End: st.End, Kind: kind}
		s := region[n]
		s.Kind = ipwatch.Unsure
		if l, ok := j.answers[st.Addr]; ok {
			s.Kind = ipwatch.Score(l.Score, l.DataAt, j.now, j.rules.Line)
		}
		score[n] = s
	}
	c.Region, c.Score = ipwatch.Judge(region, j.now, false), ipwatch.Judge(score, j.now, true)
	c.RegionGood, c.ScoreGood = ipwatch.Recovered(region), ipwatch.Recovered(score)
	same := make([]ipwatch.Stretch, len(region))
	for n := range region {
		same[n] = region[n]
		same[n].Kind = ipwatch.Clear
	}
	run := ipwatch.Judge(same, j.now, true)
	c.Fresh, c.Since = run.Fresh, run.Since
	// A computer that is paused by its score goes on with any other address
	// that is not known to be bad, so the series may span several.
	if c.Score.Now != ipwatch.Hit {
		c.Score = ipwatch.Judge(score, j.now, false)
	}
}

// crowds finds computers that share an address. Several users that change to
// the same one at the same time mean that the entry is wrong, not the users.
func (j ipJudge) crowds(computers map[string]*ipComputer, reports map[string]egressstore.Watched) {
	type group struct {
		names   map[string]string // by user
		arrived map[string]bool
	}
	by := map[netip.Addr]*group{}
	for _, c := range computers {
		if !c.Fresh {
			continue
		}
		g := by[c.Addr]
		if g == nil {
			g = &group{names: map[string]string{}, arrived: map[string]bool{}}
			by[c.Addr] = g
		}
		g.names[c.TenantID] = c.TenantName
	}
	// A user who has moved on still arrived within the ten-minute window.
	for _, w := range reports {
		for _, st := range w.Stretches {
			if j.now.Sub(st.Start) >= ipCrowdSpan {
				break
			}
			if g := by[st.Addr]; g != nil && st.Changed {
				g.arrived[w.TenantID] = true
			}
		}
	}
	for _, c := range computers {
		g := by[c.Addr]
		if !c.Fresh || g == nil {
			continue
		}
		for tenant, name := range g.names {
			if tenant != c.TenantID {
				c.Shares = append(c.Shares, name)
			}
		}
		slices.Sort(c.Shares)
		if c.crowded = len(g.arrived) >= ipCrowd; !c.crowded {
			continue
		}
		if c.Region.Now == ipwatch.Hit {
			c.Region.Now, c.Unsure = ipwatch.Unsure, "crowd"
		}
		if c.Score.Now == ipwatch.Hit {
			c.Score.Now = ipwatch.Unsure
		}
	}
}

// doubt keeps both rules from acting on a crowded address. A look at a single
// computer cannot tell, so the latest round does. Called with mu held.
func (i *ipServer) doubt(c *ipComputer) {
	for _, other := range i.now {
		if other.crowded && other.Addr == c.Addr {
			c.Region.Now, c.Score.Now = ipwatch.Unsure, ipwatch.Unsure
			return
		}
	}
}

// eligible says whether the rules apply to a computer at all.
func (c *ipComputer) eligible() bool { return c.Hosting && c.Pass == nil }

func (c *ipComputer) heldFor(rule string) *store.IPHold {
	for n := range c.Holds {
		if c.Holds[n].Rule == rule {
			return &c.Holds[n]
		}
	}
	return nil
}

// ready reports whether a rule has applied long enough.
func (c *ipComputer) ready(rule string, t ipwatch.Timing) bool {
	if rule == store.IPScore {
		return c.Score.Fresh && c.Score.Now == ipwatch.Hit && c.Score.For >= t.Score
	}
	return c.Region.Fresh && c.Region.Now == ipwatch.Hit && c.Region.For >= t.Region
}

// confirmedScore reports whether the answer behind a score is recent enough to
// act on it.
func (c *ipComputer) confirmedScore(now time.Time) bool {
	return c.Lookup != nil && now.Sub(c.Lookup.At) <= ipConfirmAge
}

func (s *Server) applyIP(j ipJudge, computers map[string]*ipComputer, blocked map[string]string) error {
	i, t := s.ip, s.ip.cfg.Timing
	pauses, err := s.store.IPPausesToday()
	if err != nil {
		return err
	}
	hosting := 0
	since := map[string]time.Time{}
	for id, c := range computers {
		if c.Hosting {
			hosting++
			if since[id] = i.hosting[id]; since[id].IsZero() {
				since[id] = j.now
			}
		}
	}
	i.hosting = since
	limit := ipwatch.Limit(hosting)
	for _, id := range slices.Sorted(maps.Keys(computers)) {
		c := computers[id]
		c.Silent = c.Hosting && j.now.Sub(c.Seen) > ipSilent && j.now.Sub(since[id]) > ipSilent
		for _, rule := range []string{store.IPRegion, store.IPScore} {
			hold := c.heldFor(rule)
			if blocked[rule] != "" {
				if hold != nil {
					c.Would = append(c.Would, rule)
				}
				continue
			}
			if hold != nil {
				again := t.Resume
				if pauses[id] >= 3 {
					again = t.ResumeAgain
				}
				if !s.mayResumeIP(c, *hold, again) {
					known := c.Region.Fresh && c.Region.Now != ipwatch.Unsure
					if rule == store.IPScore {
						known = !j.scoreUnavailable && c.Score.Fresh && c.Score.Now != ipwatch.Unsure
					}
					if known && j.now.Unix()-hold.CheckedAt > 30 {
						if err := s.store.JudgedIP(id, rule); err != nil {
							return err
						}
					}
					c.Would = append(c.Would, rule)
					continue
				}
				free, err := s.store.ResumeIP(id, rule, "IP 已合格")
				if err != nil {
					return err
				}
				c.Holds = slices.DeleteFunc(c.Holds, func(h store.IPHold) bool { return h.Rule == rule })
				if free {
					s.pushIP(id)
				}
				continue
			}
			if rule == store.IPScore && j.scoreUnavailable {
				continue
			}
			ready := c.eligible() && j.rules.Stage(rule) != store.IPOff && c.ready(rule, t)
			waived := rule == store.IPScore && c.WaivedAt > 0
			if err := s.noteIPHit(c, rule, ready); err != nil {
				return err
			}
			if waived && c.Seen.Unix() > c.WaivedAt && c.eligible() && c.Score.Fresh && c.Score.Now == ipwatch.Hit && j.rules.Score == store.IPPause &&
				c.CardID != "" && c.Local == "installed" && !c.OwnLogin && len(c.Holds) == 0 {
				// An address alone says nothing about which card was in use.
				// Any break in the evidence, including a restart, starts over.
				c.useFrom = c.Seen
				prev := i.now[id]
				if prev != nil && !prev.useFrom.IsZero() && prev.TenantID == c.TenantID && prev.CardID == c.CardID && prev.session == c.session &&
					prev.WaivedAt == c.WaivedAt && prev.Addr == c.Addr && c.Seen.Sub(prev.Seen) <= ipwatch.Gap && !prev.Seen.Before(c.Score.Since) {
					c.useFrom = prev.useFrom
				}
			}
			if !ready {
				continue
			}
			if waived {
				if err := s.useIP(j, c); err != nil {
					return err
				}
				continue
			}
			c.Would = append(c.Would, rule)
			if j.rules.Stage(rule) != store.IPPause || c.OwnLogin || rule == store.IPScore && !c.confirmedScore(j.now) {
				continue
			}
			if err := s.pauseIP(j, c, rule, limit); err != nil {
				return err
			}
		}
	}
	return nil
}

// A choice is stored to the second. A query started in that same second
// might predate the choice, so it cannot be used against the customer.
func (c *ipComputer) proven(now time.Time) bool {
	return !c.useFrom.IsZero() && c.confirmedScore(now) && c.Lookup.At.Unix() > c.WaivedAt &&
		!c.Lookup.At.Before(c.useFrom) && !c.Lookup.At.After(now)
}

// useIP writes down that a computer goes on with a bad address by the choice of
// its user. The time before that choice does not count, and neither does a
// computer that has not said that it has the login.
func (s *Server) useIP(j ipJudge, c *ipComputer) error {
	from, to := c.useFrom, c.Seen
	if !c.proven(j.now) || to.Sub(from) < s.ip.cfg.Timing.Use {
		return nil
	}
	defer s.lockDevice(c.ID)()
	if ok, err := s.currentIPEvidence(c, store.IPScore); err != nil || !ok {
		return err
	}
	return s.store.RecordIPUse(store.IPUse{DeviceID: c.ID, TenantID: c.TenantID, CardID: c.CardID, Addr: c.Addr, Score: *c.Lookup.Score, From: from, To: to})
}

// noteIPHit keeps the history of what a rule would have done.
func (s *Server) noteIPHit(c *ipComputer, rule string, hit bool) error {
	k := [2]string{c.ID, rule}
	if s.ip.hits[k] == hit {
		return nil
	}
	if !hit && !c.Fresh {
		return nil // it is only switched off
	}
	change := store.IPChange{DeviceID: c.ID, TenantID: c.TenantID, Rule: rule, Country: c.ISO, Place: ipCustomerLabel(c.Place.Place.Country)}
	if c.Lookup != nil && c.Lookup.Score != nil {
		change.Score = *c.Lookup.Score
	}
	if err := s.store.RecordIPHit(change, hit); err != nil {
		return err
	}
	if hit {
		s.ip.hits[k] = true
	} else {
		delete(s.ip.hits, k)
	}
	return nil
}

func (s *Server) mayResumeIP(c *ipComputer, h store.IPHold, wait time.Duration) bool {
	if h.Rule == store.IPRegion {
		return c.Region.Fresh && c.Region.Now != ipwatch.Hit && c.RegionGood >= wait
	}
	if c.WaivedAt > 0 {
		return true // its user has another card on now, and went on with that
	}
	if !c.Fresh {
		return false
	}
	if s.store.IPMark(c.Addr) == h.Mark {
		// Only a positive answer starts recovery on the same address.
		// Time spent with a low or missing score cannot count towards it.
		return c.Lookup != nil && c.Score.Now == ipwatch.Clear && c.Lookup.At.Unix() >= h.HeldAt &&
			c.Seen.Sub(c.Lookup.At) >= wait && c.ScoreGood >= wait
	}
	return c.Score.Fresh && c.Score.Now != ipwatch.Hit && c.ScoreGood >= wait
}

// Recheck the inputs that can change between gathering observations and
// committing a pause or a warranty decision. A newer answer needs a new round.
func (s *Server) currentIPEvidence(c *ipComputer, rule string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), egressControlDeadline)
	defer cancel()
	answers, err := s.egress.store.LatestLookups(ctx, []netip.Addr{c.Addr})
	if err != nil {
		return false, err
	}
	if l, ok := answers[c.Addr]; ok != (c.Lookup != nil) || ok && l.ID != c.Lookup.ID {
		return false, nil
	}
	if rule == store.IPScore {
		charged, err := s.egress.store.Charged(ctx)
		if err != nil {
			return false, err
		}
		s.ip.mu.Lock()
		available := s.ip.canScore(s.store.Now(), len(charged))
		s.ip.mu.Unlock()
		if !available || !c.confirmedScore(s.store.Now()) {
			return false, nil
		}
	}
	latest, err := s.egress.store.Watch(ctx, s.store.Now().Add(-time.Minute), c.ID)
	if err != nil || len(latest) == 0 {
		return false, err
	}
	now := s.store.Now()
	last := latest[0].Stretches[0]
	return last.Record == c.Record && now.Sub(last.End) <= ipwatch.Gap && s.ipBlocked(now)[rule] == "" &&
		s.hub != nil && c.session.Activated && s.hub.Current(c.ID) == c.session, nil
}

func (s *Server) pauseIP(j ipJudge, c *ipComputer, rule string, limit int) error {
	defer s.lockDevice(c.ID)()
	return s.pauseLockedIP(j, c, rule, limit)
}

// pauseLockedIP is pauseIP for somebody who has locked the device.
func (s *Server) pauseLockedIP(j ipJudge, c *ipComputer, rule string, limit int) error {
	if ok, err := s.currentIPEvidence(c, rule); err != nil || !ok {
		return err
	}
	if current := ipwatch.Limit(len(s.hub.Hosting())); current >= 0 && (limit < 0 || current < limit) {
		limit = current
	}
	in := store.IPPauseRequest{DeviceID: c.ID, TenantID: c.TenantID, Rule: rule, Country: c.ISO, Place: ipCustomerLabel(c.Place.Place.Country),
		Mark: s.store.IPMark(c.Addr), Version: j.rules.Version, Limit: limit}
	if rule == store.IPScore {
		in.Country, in.Place, in.Score = "", "", *c.Lookup.Score
	}
	got, err := s.store.PauseIP(in)
	if err != nil {
		return err
	}
	switch got {
	case store.IPLimited:
		c.Limited = true
	case store.IPPaused:
		held, err := s.store.IPHoldsOf(c.ID)
		if err != nil {
			return err
		}
		c.Holds = held
		log.Printf("电脑 %s 已因 IP 暂停使用账号（%s）", c.ID, rule)
	}
	return nil
}

// ---------- a login that waits for a good address ----------

// holdBackIP reports whether a login must wait. A computer without one that
// comes on line from a listed country gets it as soon as it has another
// address, for example once its proxy is up. That spares its user a restart of
// ChatGPT two minutes later. For the same reason a login waits for the score of
// an address, but only for seconds.
func (s *Server) holdBackIP(device string, conn uint64) bool {
	i := s.ip
	i.mu.Lock()
	b, waiting := i.back[device]
	if !waiting || b.conn != conn {
		b = ipBack{conn: conn, since: time.Now()}
	}
	i.mu.Unlock()
	back := s.waitsForIP(device, b)
	i.mu.Lock()
	defer i.mu.Unlock()
	if back {
		i.back[device] = b
		i.nudge()
	} else {
		delete(i.back, device)
	}
	return back
}

func (s *Server) waitsForIP(device string, b ipBack) bool {
	if !s.egress.collecting() {
		return false
	}
	now := s.store.Now()
	rules, err := s.store.IPRules()
	if err != nil {
		return false
	}
	blocked := s.ipBlocked(now)
	region := rules.Region == store.IPPause && blocked[store.IPRegion] == ""
	score := rules.Score == store.IPPause && blocked[store.IPScore] == ""
	if !region && !score {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), egressControlDeadline)
	defer cancel()
	d, err := s.store.IPDevice(ctx, device)
	if err != nil || d.OwnLogin {
		return false
	}
	passes, err := s.store.IPPasses()
	if _, exempt := passes[d.TenantID]; err != nil || exempt {
		return false
	}
	c, err := s.lookAtIP(ctx, d, rules, now)
	if err != nil {
		return false
	}
	s.ip.mu.Lock()
	s.ip.doubt(c)
	s.ip.mu.Unlock()
	// What the client says about the login may be from before this connection.
	waited := time.Since(b.since)
	reported := !time.Unix(d.LocalAt, 0).Before(now.Add(-waited).Truncate(time.Second))
	if waited < ipHoldBackWait && (!reported || !c.Fresh) {
		return true
	}
	if !reported || d.Local != "clean" || !c.Fresh {
		return false
	}
	return region && c.Region.Now == ipwatch.Hit || score && s.waitsForScore(ctx, c, rules, now, waited)
}

// waitsForScore reports whether a login waits for the score of an address, or is
// not handed out at all because that is low. What cannot be found out in time
// keeps nothing from somebody who has paid: the rule decides later.
func (s *Server) waitsForScore(ctx context.Context, c *ipComputer, rules store.IPRules, now time.Time, waited time.Duration) bool {
	i := s.ip
	if c.WaivedAt > 0 || c.Lookup != nil && c.Score.Now != ipwatch.Hit {
		return false
	}
	charged, err := s.egress.store.Charged(ctx)
	if err != nil {
		return false
	}
	i.mu.Lock()
	known, may, seen := i.canScore(now, len(charged)), i.atOnce(c, charged), i.now[c.ID]
	i.mu.Unlock()
	switch {
	case !known:
		return false
	case c.confirmedScore(now):
		return s.pauseFirst(c, rules, now, waited)
	case !may || waited >= ipHoldBackWait:
		return false
	}
	// Once a round has seen the address, another one changes nothing. Each ends
	// here, so they would follow one another without a break.
	if seen == nil || !seen.Fresh || seen.Addr != c.Addr {
		i.nudge()
	}
	return true
}

// pauseFirst pauses a computer before it has the login, so that nothing has to
// be taken back, and its user learns at once why and what to do. All waiting
// logins pass through here one by one, so none may stop the others.
func (s *Server) pauseFirst(c *ipComputer, rules store.IPRules, now time.Time, waited time.Duration) bool {
	if s.hub == nil {
		return false
	}
	unlock, ok := s.tryLockDevice(c.ID)
	if !ok {
		return waited < ipHoldBackWait
	}
	defer unlock()
	c.session = s.hub.Current(c.ID)
	if c.Hosting = c.session.Activated; !c.Hosting {
		return false
	}
	if err := s.pauseLockedIP(ipJudge{Server: s, now: now, rules: rules}, c, store.IPScore, ipwatch.Limit(len(s.hub.Hosting()))); err != nil {
		log.Printf("上号前停用失败，照常下发: %s", oauth.SanitizeError(err))
		return false
	}
	if c.heldFor(store.IPScore) == nil {
		return false
	}
	s.hub.Send(c.ID, hub.ServerMessage{Type: "grants_updated"})
	return true
}

// atOnce reports whether an address may be looked up before it has settled. Not
// so for a computer that keeps changing it, and not when the quota runs short.
// Called with mu held.
func (i *ipServer) atOnce(c *ipComputer, charged map[netip.Addr]bool) bool {
	return charged[c.Addr] || c.recent < ipChanging && len(charged)*100 < i.cfg.Quota*80
}

// heldBackIP lists the computers that are connected and get no login because of
// where they are, like pauses. They are none: nothing has to end for them.
func (s *Server) heldBackIP() []store.IPHold {
	i := s.ip
	i.mu.Lock()
	defer i.mu.Unlock()
	var out []store.IPHold
	for id, b := range i.back {
		if c := i.now[id]; c != nil && c.Region.Now == ipwatch.Hit && len(c.Holds) == 0 && time.Since(b.since) >= ipHoldBackWait {
			out = append(out, store.IPHold{DeviceID: id, TenantID: c.TenantID, Rule: store.IPRegion, Country: c.ISO, Place: ipCustomerLabel(c.Place.Place.Country), HeldAt: b.since.Unix()})
		}
	}
	return out
}

// lookAtIP judges one computer right now.
func (s *Server) lookAtIP(ctx context.Context, d store.IPDevice, rules store.IPRules, now time.Time) (*ipComputer, error) {
	c := &ipComputer{IPDevice: d}
	found, err := s.egress.store.Watch(ctx, now.Add(-ipSpan), d.ID)
	if err != nil || len(found) == 0 {
		return c, err
	}
	answers, err := s.egress.store.LatestLookups(ctx, []netip.Addr{found[0].Stretches[0].Addr})
	if err != nil {
		return c, err
	}
	s.ip.mu.Lock()
	defer s.ip.mu.Unlock()
	ipJudge{Server: s, now: now, rules: rules, answers: answers}.judge(c, found[0].Stretches)
	return c, nil
}

// releaseIP hands out the logins that need not wait any more.
func (s *Server) releaseIP() {
	i := s.ip
	i.mu.Lock()
	back := maps.Clone(i.back)
	i.mu.Unlock()
	for device, b := range back {
		// The end of a pause hands out the login by itself.
		held, err := s.store.IPHoldsOf(device)
		if s.hub == nil || s.hub.Current(device).ID != b.conn || err == nil && len(held) > 0 {
			i.mu.Lock()
			if i.back[device] == b {
				delete(i.back, device)
			}
			i.mu.Unlock()
			continue
		}
		if !s.waitsForIP(device, b) {
			s.coord.PushCurrentStateToDevice(device)
		}
	}
}

// RunIPRelease looks after waiting logins more often than after the rules.
func (s *Server) RunIPRelease(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			func() {
				defer s.errors.RecoverGo("ip_release")
				s.releaseIP()
			}()
		}
	}
}

// refuseIP answers for a computer that may not use its account now. It tells
// the reason, which clients up to 0.7.1 have no other way to learn.
func (s *Server) refuseIP(w http.ResponseWriter, r *http.Request, d store.Device) bool {
	hold, line, err := s.ipRefusal(r.Context(), d)
	return tellIPRefusal(w, hold, line, err)
}

func tellIPRefusal(w http.ResponseWriter, hold *store.IPHold, line int, err error) bool {
	if err != nil {
		writeStoreErr(w, err)
		return true
	}
	if hold == nil {
		return false
	}
	v := ipRefused(hold, line)
	writeIPRefusal(w, v.Text, v)
	return true
}

// ipBlink is how long a sign-in that is under way waits for a good address. A
// proxy that changes its node goes without for a moment.
const ipBlink = 30 * time.Second

// refuseSigninSecret is refuseIP for what a sign-in under way needs. At first it
// only puts the client off: that asks again every few seconds, and goes on by
// itself. Nothing is handed out meanwhile. The address is judged only once: it
// may change at any moment, and the first one must not end the sign-in.
func (s *Server) refuseSigninSecret(w http.ResponseWriter, r *http.Request, d store.Device) bool {
	hold, line, err := s.ipRefusal(r.Context(), d)
	if err == nil && hold != nil && hold.Mark == "" && s.store.Now().Sub(time.Unix(hold.HeldAt, 0)) < ipBlink {
		writeCodedErr(w, http.StatusConflict, "ip_wait", hold.Reason(line)+"，"+hold.GoesOn(), nil)
		return true
	}
	return tellIPRefusal(w, hold, line, err)
}

// ipRefused tells a client the same in the form of a pause.
func ipRefused(h *store.IPHold, line int) ipPauseView {
	return ipPauseView{Rule: h.Rule, Text: h.Reason(line) + "，" + h.Again(), Signin: true}
}

func writeIPRefusal(w http.ResponseWriter, text string, v ipPauseView) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": text, "code": "ip_paused", "ipPause": v})
}

// ipRefusal says why a computer may not use its account now, nil if it may. One
// that is not paused has no Mark, and HeldAt is since when its address is bad.
func (s *Server) ipRefusal(ctx context.Context, d store.Device) (hold *store.IPHold, line int, err error) {
	held, err := s.store.IPHoldsOf(d.ID)
	if err != nil {
		return nil, 0, err
	}
	rules, err := s.store.IPRules()
	if err != nil {
		log.Printf("读取 IP 规则失败，只看已有的停用: %s", oauth.SanitizeError(err))
		rules = store.IPRules{} // Decoding may have filled in a line before validation failed.
	}
	if err == nil && len(held) == 0 && rules.Region == store.IPPause && s.egress.collecting() && s.ipBlocked(s.store.Now())[store.IPRegion] == "" {
		// Not paused, because nothing was in use. It must not start here.
		if info, err := s.store.IPDevice(ctx, d.ID); err == nil && !info.OwnLogin && info.Local != "installed" {
			passes, err := s.store.IPPasses()
			if _, exempt := passes[d.TenantID]; err == nil && !exempt {
				if c, err := s.lookAtIP(ctx, info, rules, s.store.Now()); err == nil && c.Fresh && c.Region.Now == ipwatch.Hit {
					held = []store.IPHold{{Rule: store.IPRegion, Country: c.ISO, Place: ipCustomerLabel(c.Place.Place.Country), HeldAt: c.Region.Since.Unix()}}
				}
			}
		}
	}
	if len(held) == 0 {
		return nil, 0, nil
	}
	return &held[0], rules.Line, nil
}

// ---------- lookups ----------

// wanted lists the addresses to look up, the most urgent first, and marks the
// computers that wait for a first answer. Called with mu held.
func (i *ipServer) wanted(now time.Time, rules store.IPRules, computers map[string]*ipComputer, charged map[netip.Addr]bool) []ipWant {
	if i.cfg.Source == nil {
		return nil
	}
	best := map[netip.Addr]ipWant{}
	for _, c := range computers {
		if !c.Fresh {
			continue
		}
		w := ipWant{addr: c.Addr, free: charged[c.Addr], rank: 9}
		age := time.Duration(1<<62 - 1)
		if c.Lookup != nil {
			w.last, age = c.Lookup.ID, now.Sub(c.Lookup.At)
		}
		// What a pause rests on has to be recent. A use that goes on is proven
		// again a few times a day, or its answers would pile up.
		stale := !c.confirmedScore(now)
		if c.WaivedAt > 0 {
			stale = !c.useFrom.IsZero() && (age > ipRecheckHeld || c.Lookup.At.Before(c.useFrom) || c.Lookup.At.Unix() <= c.WaivedAt)
		}
		_, waiting := i.back[c.ID]
		waiting = waiting || i.signing[c.ID]
		urgent := rules.Score == store.IPPause && (waiting || c.Hosting && c.Local == "installed") && i.atOnce(c, charged)
		switch {
		case waiting && urgent && (c.Lookup == nil || c.Score.Now == ipwatch.Hit && !c.confirmedScore(now)):
			w.rank = -1 // a login waits for it
		case stale && !c.OwnLogin && c.Score.Now == ipwatch.Hit && c.eligible() && c.Score.For >= i.cfg.Timing.Score && rules.Score == store.IPPause && c.heldFor(store.IPScore) == nil:
			w.rank = 0 // a pause, or what counts as one, waits for it
		case c.heldFor(store.IPScore) != nil && (age > ipRecheckHeld || i.lookupProblem != ""):
			// Also tells whether a failure is over when nothing else is asked.
			w.rank = 1
		case c.Lookup == nil && c.Hosting:
			w.rank = 2
		case c.Lookup == nil:
			w.rank = 3
		case age > ipRecheck:
			w.rank = 4
		default:
			continue
		}
		w.limit = i.cfg.Quota
		switch {
		case !c.Hosting:
			w.limit -= i.cfg.Quota / 5 // ceil(80%)
		case now.Sub(c.Since) < 10*time.Minute:
			w.limit -= i.cfg.Quota / 20 // ceil(95%)
		}
		if !w.free && len(charged) >= w.limit {
			continue
		}
		used := now.Sub(c.Since)
		c.Asking = c.Lookup == nil && i.canScore(now, len(charged))
		c.Soon = c.Asking && (urgent || used >= ipSettled-2*ipTick)
		if used < ipSettled && !urgent {
			continue
		}
		if was, ok := best[c.Addr]; ok {
			w.rank, w.limit = min(w.rank, was.rank), max(w.limit, was.limit)
		}
		best[c.Addr] = w
	}
	out := slices.Collect(maps.Values(best))
	slices.SortFunc(out, func(a, b ipWant) int { return cmp.Or(a.rank-b.rank, a.addr.Compare(b.addr)) })
	return out
}

func (s *Server) runIPLookups(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.ip.ask:
		}
		func() {
			defer s.errors.RecoverGo("ip_lookup")
			s.nextIPLookup(ctx)
		}()
	}
}

func (s *Server) nextIPLookup(ctx context.Context) {
	i, now := s.ip, s.store.Now()
	if i.cfg.Source == nil {
		return
	}
	if !i.cfg.Source.Ready() {
		i.mu.Lock()
		i.lookupProblem = "没有可用的 CleanIP 密钥"
		i.mu.Unlock()
		return
	}
	for {
		next, ok := i.takeWant(now)
		if !ok {
			return
		}
		// A round during the previous lookup did not know its answer yet.
		if known, err := s.egress.store.LatestLookups(ctx, []netip.Addr{next.addr}); err == nil && known[next.addr].ID != next.last {
			continue
		}
		_, _ = s.lookUpIPWithin(ctx, next.addr, next.limit)
		return
	}
}

// takeWant takes the most urgent address that may be asked about now.
func (i *ipServer) takeWant(now time.Time) (ipWant, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if now.Before(i.nextLookup) {
		return ipWant{}, false
	}
	for n, w := range i.want {
		if w.free || !now.Before(i.quotaOut) {
			i.want = slices.Delete(slices.Clone(i.want), n, n+1)
			return w, true
		}
	}
	return ipWant{}, false
}

// lookUpIP asks about one address and keeps the answer.
func (s *Server) lookUpIP(ctx context.Context, addr netip.Addr) (egressstore.Lookup, error) {
	return s.lookUpIPWithin(ctx, addr, s.ip.cfg.Quota)
}

func (s *Server) lookUpIPWithin(ctx context.Context, addr netip.Addr, limit int) (egressstore.Lookup, error) {
	i := s.ip
	if i.cfg.Source == nil || !i.cfg.Source.Ready() {
		return egressstore.Lookup{}, cleanip.ErrKey
	}
	// Whether an attempt that fails counts is not known, so it does.
	ok, err := s.egress.store.Charge(ctx, addr, limit)
	if err != nil {
		return egressstore.Lookup{}, err
	}
	if !ok {
		return egressstore.Lookup{}, cleanip.ErrQuota
	}
	started := s.egress.store.Now()
	l, err := i.cfg.Source.Check(ctx, addr)
	now := s.store.Now()
	if err == nil {
		l.At = started
		err = s.egress.store.SaveLookup(ctx, l)
	}
	if ctx.Err() != nil {
		return l, ctx.Err()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if err == nil {
		i.lookupProblem, i.lookupFails, i.nextLookup = "", 0, time.Time{}
		i.nudge()
		return l, nil
	}
	var later *cleanip.RetryError
	first := i.lookupProblem == ""
	i.lookupProblem = "CleanIP 查询失败"
	if errors.As(err, &later) {
		i.nextLookup = now.Add(later.After)
	} else {
		i.nextLookup = now.Add([]time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}[min(i.lookupFails, 2)])
		i.lookupFails++
	}
	switch {
	case errors.Is(err, cleanip.ErrQuota):
		// Known addresses may be asked about again, but not without a break.
		i.lookupProblem, i.quotaOut = "CleanIP 额度已用完", now.Add(ipQuotaRest)
	case errors.Is(err, cleanip.ErrKey):
		i.lookupProblem = "CleanIP 不接受这个密钥"
	}
	if first {
		log.Printf("IP 评分查询失败: %s", oauth.SanitizeError(err))
		s.errors.Record(ctx, "error", "ip_lookup", i.lookupProblem, nil)
	}
	return l, err
}

// problem says what an administrator should know about the lookups.
func (i *ipServer) lookupState(now time.Time) string {
	switch {
	case i.cfg.Source == nil:
		return "没有可用的 CleanIP 密钥"
	case i.lookupProblem != "":
		return i.lookupProblem
	case i.used >= i.cfg.Quota || now.Before(i.quotaOut):
		return "CleanIP 额度已用完"
	case i.used*100 >= i.cfg.Quota*80:
		return "CleanIP 额度快用完"
	}
	return ""
}

// typeNames are the kinds of address in everyday words. Others stay as they are.
var ipTypeNames = map[string]string{"residential": "住宅", "isp": "住宅", "mobile": "移动网络", "idc": "机房", "datacenter": "机房", "hosting": "机房",
	"business": "企业", "education": "教育", "government": "政府", "cdn": "CDN"}

func ipTypeName(raw string) string {
	if name := ipTypeNames[strings.ToLower(raw)]; name != "" {
		return name
	}
	return raw
}
