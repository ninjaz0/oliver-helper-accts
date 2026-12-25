// Package ipwatch decides from the addresses that a computer reported whether
// it may go on using an account. It only computes, see docs/ip-quality.
package ipwatch

import (
	"net/netip"
	"time"
)

// Gap is how much time may be missing between two samples before what came
// before does not count any more. Samples come every five seconds.
const Gap = 15 * time.Second

// Timing says how long an address has to be in use.
type Timing struct {
	// Region and Score are how long before a computer is paused.
	Region, Score time.Duration
	// Use is how long somebody has to go on with a low score, after choosing to,
	// for that to count.
	Use time.Duration
	// Resume is how long a good address has to last. A computer that is paused
	// for the third time within a day waits for ResumeAgain.
	Resume, ResumeAgain time.Duration
}

// Default is used unless the server is told otherwise.
var Default = Timing{Region: 2 * time.Minute, Score: time.Minute, Use: 5 * time.Minute, Resume: time.Minute, ResumeAgain: 10 * time.Minute}

// Kind is what a rule makes of an address.
type Kind int

const (
	// Clear: the rule does not apply.
	Clear Kind = iota
	// Hit: the rule applies.
	Hit
	// Unsure: there is a reason not to act. It ends a series of hits, and
	// counts as clear for a computer that is paused.
	Unsure
)

// Stretch is a time with one address and what a rule makes of it.
type Stretch struct {
	Addr       netip.Addr
	Start, End time.Time
	Kind       Kind
}

// Verdict is what a rule makes of a computer.
type Verdict struct {
	// Fresh: a sample has arrived just now. Without one nothing is decided.
	Fresh bool
	// Now is what the rule makes of the latest address.
	Now Kind
	// Since is when the present series began, For how long it lasts. A series
	// has the same answer to "hit or not" throughout.
	Since time.Time
	For   time.Duration
}

// Judge looks at the stretches of one computer, the latest first. With sameAddr
// a series also ends where the address changes.
func Judge(stretches []Stretch, now time.Time, sameAddr bool) Verdict {
	if len(stretches) == 0 {
		return Verdict{}
	}
	last := stretches[0]
	v := Verdict{Fresh: now.Sub(last.End) <= Gap, Now: last.Kind, Since: last.Start}
	for _, s := range stretches[1:] {
		if v.Since.Sub(s.End) > Gap || (s.Kind == Hit) != (last.Kind == Hit) || sameAddr && s.Addr != last.Addr {
			break
		}
		v.Since = s.Start
	}
	// Up to the latest sample, not up to now: what follows is not known yet.
	v.For = max(0, last.End.Sub(v.Since))
	return v
}

// LongGap is how long nothing may be known before a recovery starts over: by
// then the computer may be somewhere else.
const LongGap = 2 * time.Minute

// Recovered is for how long a paused computer has had addresses that a rule does
// not apply to, the latest stretch first. Unlike in Judge a gap does not end
// this, or a network that loses samples would keep a computer paused for ever. It
// only counts for no more than Gap. An address that the rule applies to does.
func Recovered(stretches []Stretch) (d time.Duration) {
	for n, s := range stretches {
		if s.Kind == Hit {
			break
		}
		if n > 0 {
			gap := stretches[n-1].Start.Sub(s.End)
			if gap > LongGap {
				break
			}
			d += min(max(gap, 0), Gap)
		}
		d += max(0, s.End.Sub(s.Start))
	}
	return d
}

// Region says what the region rule makes of an address. local is the country
// that the offline file names, other the one from a lookup. Either may be "".
func Region(listed func(string) bool, local, other string) Kind {
	switch {
	case local == "":
		return Unsure
	case other != "" && other != local:
		return Unsure
	case listed(local):
		return Hit
	}
	return Clear
}

// Score says what the score rule makes of an answer. examined is when the
// service last looked at the address itself.
func Score(score *int, examined, now time.Time, line int) Kind {
	switch {
	case score == nil, examined.IsZero(), now.Sub(examined) > MaxAge:
		return Unsure
	case *score < line:
		return Hit
	}
	return Clear
}

// MaxAge is how old the data behind a score may be.
const MaxAge = 30 * 24 * time.Hour

// Limit returns how many computers may be paused within an hour when hosting
// computers are in use, or -1 for any number. Below ten there is no limit: with
// a few customers it would make the rules useless.
func Limit(hosting int) int {
	if hosting < 10 {
		return -1
	}
	return max(5, hosting/5)
}
