// Package egress holds what the ACCTS server and the agent share about exit
// address observation: the wire format, the timing rules, which addresses are
// public and which entries an agent may talk to.
//
// The observed value is the source address the ACCTS entry received. It says
// nothing about the route other programs on the same computer take.
package egress

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// SessionPath and EndPath use the device credentials on the main site.
	SessionPath = "/api/agent/egress/session"
	EndPath     = "/api/agent/egress/session/end"
	// ObservePath is served on the entries and accepts only a ticket.
	ObservePath = "/api/agent/egress/observe"
	// CheckPath lets the server verify its own entries.
	CheckPath = "/api/agent/egress/check"

	// Interval separates two rounds. A round is one request per family.
	Interval = 5 * time.Second
	// Budget bounds one request from the name lookup to the response.
	Budget = 3 * time.Second
	// TicketTTL and RenewLead: tickets are renewed ahead of their expiry.
	TicketTTL = 10 * time.Minute
	RenewLead = 2 * time.Minute
)

// Family is an IP address family, 4 or 6.
type Family int

const (
	V4 Family = 4
	V6 Family = 6
)

// Families lists both families in display order.
var Families = [...]Family{V4, V6}

func (f Family) Valid() bool    { return f == V4 || f == V6 }
func (f Family) String() string { return "IPv" + strconv.Itoa(int(f)) }

// Network names this family for package net: Network("tcp") is "tcp4" or "tcp6".
func (f Family) Network(base string) string { return base + strconv.Itoa(int(f)) }

// SessionRequest asks for write-only tickets.
type SessionRequest struct {
	// Session renews the tickets of a running session without restarting its
	// rounds. When it is empty or no longer current the server starts a new
	// session and answers with a different id.
	Session string `json:"session,omitempty"`
}

// Entry is where one family reports, and the ticket that is valid there.
type Entry struct {
	Family Family `json:"family"`
	Origin string `json:"origin"`
	Ticket string `json:"ticket"`
}

type SessionResponse struct {
	// Enabled is false while the server does not collect exit addresses.
	Enabled bool   `json:"enabled"`
	Session string `json:"session,omitempty"`
	// Durations are relative, so a wrong client clock does not matter.
	RenewAfterMs int64   `json:"renewAfterMs,omitempty"`
	RetryAfterMs int64   `json:"retryAfterMs,omitempty"`
	Entries      []Entry `json:"entries,omitempty"`
}

type EndRequest struct {
	Session string `json:"session"`
}

// ObserveRequest carries no address, region, time, user or device.
type ObserveRequest struct {
	RoundSeq int64 `json:"round_seq"`
}

// Refusal is the body of a rejected observation.
type Refusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

const (
	// CodeTicket: the ticket is unknown, expired or not valid at this entry.
	CodeTicket = "ticket"
	// CodeResync: the round does not fit the server's schedule, for example
	// after the computer slept. Continue with a new session.
	CodeResync = "resync"
	// CodeLate: the round is already settled. Nothing to do.
	CodeLate = "late"
	// CodeSource: the connection has no usable public address of this family.
	CodeSource = "source"
	// CodeUnavailable: the entry or its storage cannot record right now.
	CodeUnavailable = "unavailable"
)

// special lists the IANA special-purpose registries as of 2026-12-21, plus
// multicast. Anycast service blocks such as AS112 are included: they are
// globally reachable, yet never the source of a user's connection.
// https://www.iana.org/assignments/iana-ipv4-special-registry/
// https://www.iana.org/assignments/iana-ipv6-special-registry/
var special = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24",
		"192.168.0.0/16", "192.175.48.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4",
		// Everything outside 2000::/3 is refused before this list is used.
		"2001::/23", "2001:db8::/32", "2002::/16", "2620:4f:8000::/48", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

var globalUnicast6 = netip.MustParsePrefix("2000::/3")

// Public normalises addr and reports its family. ok is false unless addr can
// be the public source of a connection. An IPv4-mapped IPv6 address counts as
// the IPv4 address it carries.
func Public(addr netip.Addr) (_ netip.Addr, _ Family, ok bool) {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return netip.Addr{}, 0, false
	}
	fam := V4
	if addr.Is6() {
		fam = V6
		if !globalUnicast6.Contains(addr) {
			return netip.Addr{}, 0, false
		}
	}
	for _, p := range special {
		if p.Contains(addr) {
			return netip.Addr{}, 0, false
		}
	}
	return addr, fam, true
}

// TrustedEntry reports whether an agent that belongs to server may report to
// origin. The server's answer only selects between names derived from the
// configured server: the same host, or "v4." / "v6." in front of it. It can
// never point the agent somewhere else.
func TrustedEntry(server, origin string, fam Family) bool {
	main, err := url.Parse(server)
	if err != nil || main.Hostname() == "" || !fam.Valid() {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(origin, "#") {
		return false
	}
	mainHost, host := foldHost(main.Hostname()), foldHost(u.Hostname())
	if loopback(mainHost) {
		// Local testing: both families of this computer, on any port.
		return loopback(host) && (u.Scheme == "https" || u.Scheme == "http" && main.Scheme == "http")
	}
	if u.Scheme != "https" || main.Scheme != "https" || port(u) != port(main) {
		return false
	}
	if host == mainHost {
		return true
	}
	if _, err := netip.ParseAddr(mainHost); err == nil {
		return false
	}
	return host == fam.Network("v")+"."+mainHost
}

func foldHost(h string) string { return strings.ToLower(strings.TrimSuffix(h, ".")) }

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "http" {
		return "80"
	}
	return "443"
}
