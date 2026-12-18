package chainlink

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // the regular-open check needs America/New_York in any container

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
)

// Skip codes returned by Select, emitted as error_kind in logs.
const (
	// CodeMarketClosed: every readable feed reports closed (weekend,
	// holiday). Planned.
	CodeMarketClosed = "market_closed"
	// CodeNoSessionFeed: the market is open, but the name has no readable
	// feed for the current session (e.g. only its overnight feed is
	// entitled, during regular hours). Planned.
	CodeNoSessionFeed = "no_session_feed"
	// CodeMarketStatusUnknown: no feed serves the session and at least one
	// reports status 0 (unknown). Chainlink asks for a defined behaviour;
	// ours is to skip and warn.
	CodeMarketStatusUnknown = "market_status_unknown"
	// CodeNoFreshPrimary: the in-session feed's report itself is older
	// than the report age limit (observationsTimestamp).
	CodeNoFreshPrimary = "no_fresh_primary"
	// CodeMidStale: fresh reports, but the mid has not changed within the
	// session's limit (lastSeenTimestampNs): a frozen price.
	CodeMidStale = "mid_stale"
	// CodeRegularOpenPending: just after the 09:30 ET open, the regular
	// feed still carries the previous close. Planned, within the grace.
	CodeRegularOpenPending = "regular_open_pending"
	// CodeWideSpread: (ask - bid) / mid above the session's limit; a
	// single outlier quote can move the mid (Chainlink's overnight risk).
	CodeWideSpread = "wide_spread"
	// CodeZeroMid: the in-session feed reports a zero mid.
	CodeZeroMid = "zero_mid"
)

// SessionLimits are the per-session input checks. A zero value disables
// that check.
type SessionLimits struct {
	MidMaxAge time.Duration // max now - LastSeen
	MaxSpread float64       // max (ask - bid) / mid, e.g. 0.01 = 1%
}

// Policy configures Select.
type Policy struct {
	// ReportMaxAge is the max age of a report (observationsTimestamp);
	// zero disables the check.
	ReportMaxAge time.Duration
	// Limits for the regular, extended (pre + post) and overnight sessions.
	Regular, Extended, Overnight SessionLimits
	// OpenGrace is how long after 09:30 ET a regular feed whose mid
	// predates the open is a planned skip (regular_open_pending) rather
	// than mid_stale. Zero disables it.
	OpenGrace time.Duration
}

// PolicyFrom builds the Policy from the keeper config.
func PolicyFrom(c config.DataStreamsPolicy) Policy {
	return Policy{
		ReportMaxAge: c.ReportMaxAge,
		Regular:      SessionLimits{c.MidMaxAge[0], c.MaxSpread[0]},
		Extended:     SessionLimits{c.MidMaxAge[1], c.MaxSpread[1]},
		Overnight:    SessionLimits{c.MidMaxAge[2], c.MaxSpread[2]},
		OpenGrace:    c.OpenGrace,
	}
}

// Limits returns the checks for a session status.
func (p Policy) Limits(s SessionStatus) SessionLimits {
	switch s {
	case SessionPremarket, SessionPost:
		return p.Extended
	case SessionOvernight:
		return p.Overnight
	default:
		return p.Regular
	}
}

// Skip is why Select chose no feed. Session is the market session when
// one was open (for the caller's session-specific handling).
type Skip struct {
	Code    string
	Reason  string
	Session SessionStatus
}

// Planned reports skips that are expected behaviour, not failures.
func (s Skip) Planned() bool {
	switch s.Code {
	case CodeMarketClosed, CodeNoSessionFeed, CodeRegularOpenPending:
		return true
	}
	return false
}

// InSession reports skips where a feed served the open session but its
// price failed a check.
func (s Skip) InSession() bool {
	switch s.Code {
	case CodeNoFreshPrimary, CodeMidStale, CodeRegularOpenPending, CodeWideSpread, CodeZeroMid:
		return true
	}
	return false
}

// Feed roles.
const (
	RoleRegular   = "reg"
	RoleExtended  = "ext"
	RoleOvernight = "on"
	RoleAllHours  = "alt"
)

// SessionFeed is one of an asset's feeds and the sessions it prices.
type SessionFeed struct {
	ID   string
	Role string
}

// Serves reports whether the feed may price the given session. A v11
// session feed is valid only in its own session: outside it, its reports
// carry the current market status with the feed's stale last price (seen
// 2026-12-07: AMD overnight +3.5% vs regular during post-market). The
// all-hours (v8) feed counts whenever it reports open; v8 reports open
// only in regular hours.
func (f SessionFeed) Serves(s SessionStatus) bool {
	switch f.Role {
	case RoleRegular:
		return s == SessionRegular
	case RoleExtended:
		return s == SessionPremarket || s == SessionPost
	case RoleOvernight:
		return s == SessionOvernight
	default:
		return s.IsOpen()
	}
}

// SessionFeeds lists the asset's configured feeds with their roles.
func SessionFeeds(f chains.ChainlinkSessionFeeds) []SessionFeed {
	var out []SessionFeed
	for _, sf := range []SessionFeed{{f.Reg, RoleRegular}, {f.Ext, RoleExtended}, {f.On, RoleOvernight}, {f.Alt, RoleAllHours}} {
		if sf.ID != "" {
			out = append(out, sf)
		}
	}
	return out
}

var newYork = mustNewYork()

func mustNewYork() *time.Location {
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return l
}

// regularOpen returns 09:30 ET on now's New York date.
func regularOpen(now time.Time) time.Time {
	t := now.In(newYork)
	return time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, newYork)
}

// rejection severity: the most serious one across feeds is reported.
var rank = map[string]int{CodeZeroMid: 5, CodeWideSpread: 4, CodeMidStale: 3, CodeNoFreshPrimary: 2, CodeRegularOpenPending: 1}

// Select picks the report to price a name from, per Chainlink's 24/5 US
// Equities guide: only feeds serving the current session (by their
// marketStatus) count; each must have a fresh report, a non-zero mid
// that changed within the session's limit, and (v11) a spread within the
// session's limit. The passing feed whose mid changed most recently wins.
// reports is keyed by NormalizeFeedID; missing feeds (not entitled,
// fetch failed) are ignored.
func Select(feeds chains.ChainlinkSessionFeeds, reports map[string]PriceUpdate, now time.Time, p Policy) (PriceUpdate, Skip) {
	var best *PriceUpdate
	var rejected []string
	worst := Skip{}
	unknown, open := false, SessionStatus("")
	for _, sf := range SessionFeeds(feeds) {
		u, ok := reports[NormalizeFeedID(sf.ID)]
		if !ok {
			continue
		}
		if u.Session == SessionUnknown {
			unknown = true
			continue
		}
		if u.MarketOpen() && open == "" {
			open = u.Session
		}
		if !u.MarketOpen() || !sf.Serves(u.Session) {
			continue
		}
		code, why := check(sf, u, now, p)
		if code != "" {
			rejected = append(rejected, fmt.Sprintf("%s: %s", sf.Role, why))
			if rank[code] > rank[worst.Code] {
				worst = Skip{Code: code, Session: u.Session}
			}
			continue
		}
		if best == nil || u.LastSeen.After(best.LastSeen) ||
			(u.LastSeen.Equal(best.LastSeen) && u.ObservationsTimestamp > best.ObservationsTimestamp) {
			uu := u
			best = &uu
		}
	}
	switch {
	case best != nil:
		return *best, Skip{}
	case worst.Code != "":
		sort.Strings(rejected)
		worst.Reason = strings.Join(rejected, "; ")
		return PriceUpdate{}, worst
	case unknown:
		return PriceUpdate{}, Skip{Code: CodeMarketStatusUnknown, Reason: "Data Streams market status unknown (0) and no feed serves an open session"}
	case open != "":
		return PriceUpdate{}, Skip{Code: CodeNoSessionFeed, Session: open,
			Reason: fmt.Sprintf("market %s, but no readable feed for that session", open)}
	default:
		return PriceUpdate{}, Skip{Code: CodeMarketClosed, Reason: "no Data Streams session open"}
	}
}

// check applies the input checks to one in-session report.
func check(sf SessionFeed, u PriceUpdate, now time.Time, p Policy) (code, why string) {
	lim := p.Limits(u.Session)
	if p.ReportMaxAge > 0 {
		if age := now.Sub(time.Unix(u.ObservationsTimestamp, 0)); age > p.ReportMaxAge {
			return CodeNoFreshPrimary, fmt.Sprintf("report %s old (limit %s)", age.Round(time.Second), p.ReportMaxAge)
		}
	}
	if u.MidPrice == nil || u.MidPrice.IsZero() {
		return CodeZeroMid, "mid is zero"
	}
	if lim.MidMaxAge > 0 {
		if u.LastSeen.IsZero() {
			return CodeMidStale, "no mid update time in report"
		}
		age := now.Sub(u.LastSeen)
		open := regularOpen(now)
		if p.OpenGrace > 0 && u.Session == SessionRegular && slices.Contains([]string{RoleRegular, RoleAllHours}, sf.Role) &&
			u.LastSeen.Before(open) && !now.Before(open) && now.Before(open.Add(p.OpenGrace)) {
			return CodeRegularOpenPending, fmt.Sprintf("mid unchanged since %s, before the 09:30 ET open", u.LastSeen.In(newYork).Format("Jan 2 15:04:05 MST"))
		}
		if age > lim.MidMaxAge {
			return CodeMidStale, fmt.Sprintf("mid unchanged for %s (limit %s)", age.Round(time.Second), lim.MidMaxAge)
		}
	}
	if lim.MaxSpread > 0 {
		if s, ok := u.Spread(); ok && s > lim.MaxSpread {
			return CodeWideSpread, fmt.Sprintf("spread %.3f%% (limit %.3f%%)", s*100, lim.MaxSpread*100)
		}
	}
	return "", ""
}
