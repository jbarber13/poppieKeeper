package decide

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/profile"
)

// Selection skip codes.
const (
	CodeMarketClosed        = "market_closed"         // every readable feed closed (planned)
	CodeNoSessionFeed       = "no_session_feed"       // open, no readable feed for the session (planned)
	CodeMarketStatusUnknown = "market_status_unknown" // status 0 and no feed serves the session
	CodeNoFreshPrimary      = "no_fresh_primary"      // report older than the report age limit
	CodeMidStale            = "mid_stale"             // mid unchanged beyond the session limit
	CodeRegularOpenPending  = "regular_open_pending"  // regular mid predates 09:30 ET, within the grace (planned)
	CodeWideSpread          = "wide_spread"
	CodeZeroMid             = "zero_mid"
	// CodePrimaryUnavailable: a feed that could serve the name failed to fetch.
	CodePrimaryUnavailable = "primary_unavailable"
	// CodeReportUnverified: as primary_unavailable, and a feed's report
	// failed DON signature verification (tampered, or its DON unreadable).
	CodeReportUnverified = "report_unverified"
)

// SessionLimits are one session's checks; zero disables a check.
type SessionLimits struct {
	MidMaxAge time.Duration
	MaxSpread float64
}

// Policy configures Select.
type Policy struct {
	ReportMaxAge                 time.Duration
	Regular, Extended, Overnight SessionLimits
	// OpenGrace: after 09:30 ET a regular mid that predates the open is
	// regular_open_pending rather than mid_stale for this long.
	OpenGrace time.Duration
	// MaxFutureSkew: a report dated further ahead of now is rejected.
	MaxFutureSkew time.Duration
}

// PolicyFrom builds the Policy from the profile.
func PolicyFrom(p *profile.Profile) Policy {
	d := p.DataStreams
	return Policy{
		MaxFutureSkew: p.Keeper.MaxFutureSkew.Duration,
		ReportMaxAge:  d.ReportMaxAge.Duration,
		Regular:       SessionLimits{d.MidMaxAge.Regular.Duration, d.MaxSpread.Regular},
		Extended:      SessionLimits{d.MidMaxAge.Extended.Duration, d.MaxSpread.Extended},
		Overnight:     SessionLimits{d.MidMaxAge.Overnight.Duration, d.MaxSpread.Overnight},
		OpenGrace:     d.RegularOpenGrace.Duration,
	}
}

// Limits returns the checks for a session.
func (p Policy) Limits(s datastreams.Session) SessionLimits {
	switch s {
	case datastreams.SessionPremarket, datastreams.SessionPost:
		return p.Extended
	case datastreams.SessionOvernight:
		return p.Overnight
	}
	return p.Regular
}

// SelectSkip is why Select chose no feed. Session is set when a session was open.
type SelectSkip struct {
	Code    string
	Reason  string
	Session datastreams.Session
}

// InSession reports skips where a feed served the open session but failed a check.
func (s SelectSkip) InSession() bool {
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

// SessionFeed is one of an asset's feeds and its role.
type SessionFeed struct {
	ID   string
	Role string
}

// Serves reports whether the feed may price the session. A v11 session feed
// is valid only in its own session (outside it, it reports the current
// status with its own stale price); the v8 all-hours feed whenever open.
func (f SessionFeed) Serves(s datastreams.Session) bool {
	switch f.Role {
	case RoleRegular:
		return s == datastreams.SessionRegular
	case RoleExtended:
		return s == datastreams.SessionPremarket || s == datastreams.SessionPost
	case RoleOvernight:
		return s == datastreams.SessionOvernight
	}
	return s.IsOpen()
}

// SessionFeeds lists the asset's feeds with their roles.
func SessionFeeds(f profile.Feeds) []SessionFeed {
	var out []SessionFeed
	for _, sf := range []SessionFeed{{f.Reg, RoleRegular}, {f.Ext, RoleExtended}, {f.On, RoleOvernight}, {f.Alt, RoleAllHours}} {
		if sf.ID != "" {
			out = append(out, sf)
		}
	}
	return out
}

// rank orders in-session rejections; the most serious is reported.
var rank = map[string]int{CodeZeroMid: 5, CodeWideSpread: 4, CodeMidStale: 3, CodeNoFreshPrimary: 2, CodeRegularOpenPending: 1}

// failed reports a fetch failure: anything but a report or an unentitled
// feed (unreadable, not failed), including no status at all.
func failed(s datastreams.Status) bool {
	return s != datastreams.StatusOK && s != datastreams.StatusNotEntitled
}

// Select picks the report to price a name from (Chainlink's 24/5 guide):
// only feeds serving the current session count; each must have a fresh
// report, a non-zero mid that changed within the session limit and a
// spread within limit. The passing feed whose mid changed last wins. A
// fetch failure never reads as a closed market: when no feed passes or
// fails a check, a failed feed makes the skip primary_unavailable
// (report_unverified when a report failed DON verification). A feed
// missing from results is a failed fetch, and so is a report dated more
// than MaxFutureSkew ahead of now (now is taken after every read).
func Select(feeds profile.Feeds, results map[string]datastreams.Result, now time.Time, p Policy) (datastreams.Report, SelectSkip) {
	var best *datastreams.Report
	var rejected, broken []string
	worst := SelectSkip{}
	unknown, unverified, open := false, false, datastreams.Session("")
	for _, sf := range SessionFeeds(feeds) {
		res, ok := results[datastreams.Normalize(sf.ID)]
		if !ok {
			broken = append(broken, fmt.Sprintf("%s: no result", sf.Role))
			continue
		}
		if failed(res.Status) {
			unverified = unverified || res.Status == datastreams.StatusUnverified
			broken = append(broken, fmt.Sprintf("%s: %s (%s)", sf.Role, res.Status, res.Detail))
			continue
		}
		if res.Status != datastreams.StatusOK {
			continue
		}
		u := res.Report
		if limit := now.Add(p.MaxFutureSkew); u.Observed.After(limit) || u.LastSeen.After(limit) {
			broken = append(broken, fmt.Sprintf("%s: rejected (report dated in the future: observed %s, mid %s, now %s)", sf.Role,
				u.Observed.UTC().Format(time.RFC3339), u.LastSeen.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339)))
			continue
		}
		if u.Session == datastreams.SessionUnknown {
			unknown = true
			continue
		}
		if u.Session.IsOpen() && open == "" {
			open = u.Session
		}
		if !u.Session.IsOpen() || !sf.Serves(u.Session) {
			continue
		}
		code, why := check(sf, u, now, p)
		if code != "" {
			rejected = append(rejected, fmt.Sprintf("%s: %s", sf.Role, why))
			if rank[code] > rank[worst.Code] {
				worst = SelectSkip{Code: code, Session: u.Session}
			}
			continue
		}
		if best == nil || u.LastSeen.After(best.LastSeen) || (u.LastSeen.Equal(best.LastSeen) && u.Observed.After(best.Observed)) {
			uu := u
			best = &uu
		}
	}
	switch {
	case best != nil:
		return *best, SelectSkip{}
	case worst.Code != "":
		sort.Strings(rejected)
		worst.Reason = strings.Join(append(rejected, broken...), "; ")
		return datastreams.Report{}, worst
	case len(broken) > 0:
		code := CodePrimaryUnavailable
		if unverified {
			code = CodeReportUnverified
		}
		return datastreams.Report{}, SelectSkip{Code: code, Session: open, Reason: strings.Join(broken, "; ")}
	case unknown:
		return datastreams.Report{}, SelectSkip{Code: CodeMarketStatusUnknown, Reason: "Data Streams market status unknown (0) and no feed serves an open session"}
	case open != "":
		return datastreams.Report{}, SelectSkip{Code: CodeNoSessionFeed, Session: open, Reason: fmt.Sprintf("market %s, but no readable feed for that session", open)}
	}
	return datastreams.Report{}, SelectSkip{Code: CodeMarketClosed, Reason: "no Data Streams session open"}
}

func check(sf SessionFeed, u datastreams.Report, now time.Time, p Policy) (code, why string) {
	lim := p.Limits(u.Session)
	if p.ReportMaxAge > 0 {
		if age := now.Sub(u.Observed); age > p.ReportMaxAge {
			return CodeNoFreshPrimary, fmt.Sprintf("report %s old (limit %s)", age.Round(time.Second), p.ReportMaxAge)
		}
	}
	if u.Mid == nil || u.Mid.IsZero() {
		return CodeZeroMid, "mid is zero"
	}
	if lim.MidMaxAge > 0 {
		if u.LastSeen.IsZero() {
			return CodeMidStale, "no mid update time in report"
		}
		ny := datastreams.NewYork
		t := now.In(ny)
		open := time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, ny)
		if p.OpenGrace > 0 && u.Session == datastreams.SessionRegular && (sf.Role == RoleRegular || sf.Role == RoleAllHours) &&
			u.LastSeen.Before(open) && !now.Before(open) && now.Before(open.Add(p.OpenGrace)) {
			return CodeRegularOpenPending, fmt.Sprintf("mid unchanged since %s, before the 09:30 ET open", u.LastSeen.In(ny).Format("Jan 2 15:04:05 MST"))
		}
		if age := now.Sub(u.LastSeen); age > lim.MidMaxAge {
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
