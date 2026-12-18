package decide

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/profile"
)

const (
	fR = "0x000b000000000000000000000000000000000000000000000000000000000b01"
	fE = "0x000b000000000000000000000000000000000000000000000000000000000b02"
	fO = "0x000b000000000000000000000000000000000000000000000000000000000b03"
	fA = "0x0008000000000000000000000000000000000000000000000000000000000801"
)

var testFeeds = profile.Feeds{Reg: fR, Ext: fE, On: fO, Alt: fA}

// et returns a time on Wednesday 2026-12-09, New York.
func et(hh, mm int) time.Time { return time.Date(2026, 12, 9, hh, mm, 0, 0, datastreams.NewYork) }

func testProfile(t *testing.T) *profile.Profile {
	t.Helper()
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	return p
}

// gatedStock is a stock gate on for the regular and extended sessions.
func gatedStock() profile.StockGate {
	return profile.StockGate{Sessions: map[string]profile.StockSession{
		"regular":  {Tolerance: 0.02, MaxQuoteAge: profile.Duration{Duration: 5 * time.Minute}},
		"extended": {Tolerance: 0.03, MaxQuoteAge: profile.Duration{Duration: 15 * time.Minute}},
	}}
}

func testPolicy(t *testing.T) Policy { return PolicyFrom(testProfile(t)) }

// rep is an ok result: mid in dollars, session, report and mid times, and a
// spread in bps around the mid.
func rep(id string, mid float64, s datastreams.Session, obs, seen time.Time, spreadBps float64) datastreams.Result {
	m := uint256.NewInt(uint64(mid * 1e6))
	m.Mul(m, uint256.NewInt(1e12))
	r := datastreams.Report{FeedID: id, Mid: m, Session: s, Observed: obs, LastSeen: seen, Schema: "v11"}
	if id == fA {
		r.Schema = "v8"
		return datastreams.Result{Status: datastreams.StatusOK, Report: r}
	}
	half := uint256.NewInt(uint64(mid * spreadBps / 2 * 1e2))
	half.Mul(half, uint256.NewInt(1e12))
	r.Bid = new(uint256.Int).Sub(m, half)
	r.Ask = new(uint256.Int).Add(m, half)
	return datastreams.Result{Status: datastreams.StatusOK, Report: r}
}

func failedRes(s datastreams.Status) datastreams.Result {
	return datastreams.Result{Status: s, Detail: string(s)}
}

type feedRes struct {
	id string
	r  datastreams.Result
}

// results is exactly rs.
func results(rs ...feedRes) map[string]datastreams.Result {
	out := map[string]datastreams.Result{}
	for _, r := range rs {
		out[r.id] = r.r
	}
	return out
}

// only is rs, with every other test feed unreadable (not entitled).
func only(rs ...feedRes) map[string]datastreams.Result {
	out := results(rs...)
	for _, id := range testFeeds.All() {
		if _, ok := out[id]; !ok {
			out[id] = datastreams.Result{Status: datastreams.StatusNotEntitled}
		}
	}
	return out
}

func ok(id string, mid float64, s datastreams.Session, obs, seen time.Time, spread float64) feedRes {
	return feedRes{id, rep(id, mid, s, obs, seen, spread)}
}

func TestSessionFeedServes(t *testing.T) {
	got := map[string]bool{}
	all := []datastreams.Session{datastreams.SessionUnknown, datastreams.SessionPremarket, datastreams.SessionRegular,
		datastreams.SessionPost, datastreams.SessionOvernight, datastreams.SessionClosed}
	for _, sf := range SessionFeeds(testFeeds) {
		for _, s := range all {
			if sf.Serves(s) {
				got[sf.Role+"/"+string(s)] = true
			}
		}
	}
	require.Equal(t, map[string]bool{
		"reg/regular": true, "ext/premarket": true, "ext/post": true, "on/overnight": true,
		"alt/premarket": true, "alt/regular": true, "alt/post": true, "alt/overnight": true,
	}, got)
	require.Len(t, SessionFeeds(profile.Feeds{On: "o"}), 1)
}

func TestSelect(t *testing.T) {
	p := testPolicy(t)
	R, E, O, A := fR, fE, fO, fA
	sReg, sPost, sOn, sClosed, sUnk := datastreams.SessionRegular, datastreams.SessionPost, datastreams.SessionOvernight, datastreams.SessionClosed, datastreams.SessionUnknown
	noon := et(12, 0)
	post := et(19, 41)
	tests := []struct {
		name     string
		now      time.Time
		reps     map[string]datastreams.Result
		wantFeed string
		wantCode string
	}{
		{"regular hours: freshest mid wins (v8 all-hours newer)", noon, only(
			ok(R, 100, sReg, noon, noon.Add(-time.Minute), 5),
			ok(A, 100.1, sReg, noon, noon.Add(-10*time.Second), 0),
			ok(E, 99, sReg, noon, noon, 5),
		), A, ""},
		// The AMD case: post-market, the frozen overnight feed reports post too.
		{"post-market: session matching ignores other feeds", post, only(
			ok(R, 349.57, sPost, post, post.Add(-30*time.Second), 5),
			ok(E, 349.57, sPost, post, post.Add(-4*time.Second), 4),
			ok(O, 351.5, sPost, post, et(4, 0), 102),
			ok(A, 352.3, sClosed, post, et(15, 59), 0),
		), E, ""},
		{"fresh report, frozen mid", post, only(ok(E, 50, sPost, post, post.Add(-16*time.Minute), 5)), "", CodeMidStale},
		{"regular mid limit is tighter (5m)", noon, only(ok(R, 50, sReg, noon, noon.Add(-6*time.Minute), 5)), "", CodeMidStale},
		{"stale report", noon, only(ok(R, 50, sReg, noon.Add(-11*time.Minute), noon.Add(-11*time.Minute), 5)), "", CodeNoFreshPrimary},
		{"zero mid", noon, only(ok(R, 0, sReg, noon, noon, 0)), "", CodeZeroMid},
		{"zero mid outranks a stale sibling", noon, only(ok(R, 0, sReg, noon, noon, 0), ok(A, 50, sReg, noon, noon.Add(-time.Hour), 0)), "", CodeZeroMid},
		{"wide spread (regular 1%)", noon, only(ok(R, 50, sReg, noon, noon, 150)), "", CodeWideSpread},
		{"extended allows 3%", post, only(ok(E, 50, sPost, post, post, 250)), E, ""},
		{"one bad feed, one good: the good one prices", noon, only(ok(R, 50, sReg, noon, noon, 300), ok(A, 50, sReg, noon, noon, 0)), A, ""},
		{"zero bid: spread not applied", noon, func() map[string]datastreams.Result {
			r := rep(R, 50, sReg, noon, noon, 0)
			r.Report.Bid, r.Report.Ask = uint256.NewInt(0), uint256.NewInt(1e18)
			return map[string]datastreams.Result{R: r}
		}(), R, ""},
		{"every feed unknown", noon, only(ok(R, 50, sUnk, noon, noon, 0), ok(E, 50, sUnk, noon, noon, 0), ok(A, 50, sUnk, noon, noon, 0)), "", CodeMarketStatusUnknown},
		{"unknown beats a closed sibling", et(22, 0), only(ok(O, 50, sUnk, et(22, 0), et(22, 0), 0), ok(A, 50, sClosed, et(22, 0), et(16, 0), 0)), "", CodeMarketStatusUnknown},
		{"every feed closed", et(12, 0).AddDate(0, 0, 3), only(ok(R, 50, sClosed, noon, noon, 0), ok(A, 50, sClosed, noon, noon, 0)), "", CodeMarketClosed},
		{"open, but only another session's feed is readable", noon, only(ok(O, 50, sReg, noon, et(4, 0), 0)), "", CodeNoSessionFeed},
		// A missing result is a failed fetch, never a closed market.
		{"no reports at all", noon, results(), "", CodePrimaryUnavailable},
		{"missing result beside closed siblings", noon, results(ok(A, 50, sClosed, noon, noon, 0), ok(E, 50, sClosed, noon, noon, 0), ok(O, 50, sClosed, noon, noon, 0)), "", CodePrimaryUnavailable},
		{"zero-value result", noon, results(feedRes{R, datastreams.Result{}}, ok(A, 50, sClosed, noon, noon, 0), ok(E, 50, sClosed, noon, noon, 0), ok(O, 50, sClosed, noon, noon, 0)), "", CodePrimaryUnavailable},
		// Future-dated reports (more than 30 s ahead of now) are rejected fetches.
		{"report observed in the future", noon, only(ok(R, 50, sReg, noon.Add(31*time.Second), noon, 0)), "", CodePrimaryUnavailable},
		{"mid dated in the future", noon, only(ok(R, 50, sReg, noon, noon.Add(time.Minute), 0)), "", CodePrimaryUnavailable},
		{"within the future skew prices", noon, only(ok(R, 50, sReg, noon.Add(30*time.Second), noon.Add(30*time.Second), 0)), R, ""},
		{"future-dated feed beside a good one: the good one prices", noon, only(ok(R, 50, sReg, noon.Add(time.Hour), noon, 0), ok(A, 50, sReg, noon, noon, 0)), A, ""},
		{"regular open: previous close inside the grace", et(9, 33), only(ok(R, 50, sReg, et(9, 33), et(16, 0).AddDate(0, 0, -1), 0)), "", CodeRegularOpenPending},
		{"regular open: still the previous close after the grace", et(9, 41), only(ok(R, 50, sReg, et(9, 41), et(16, 0).AddDate(0, 0, -1), 0)), "", CodeMidStale},
		{"regular open: a live quote prices", et(9, 31), only(ok(R, 50, sReg, et(9, 31), et(9, 30).Add(20*time.Second), 0)), R, ""},
		{"overnight during the 20:00-21:00 exchange pause", et(20, 30), only(ok(O, 50, sOn, et(20, 30), et(4, 0), 0), ok(E, 50, sOn, et(20, 30), et(19, 59), 0)), "", CodeMidStale},
		{"overnight live", et(22, 0), only(ok(O, 50, sOn, et(22, 0), et(21, 59), 400)), O, ""},

		// F1: a fetch failure never reads as a closed market.
		{"failed feed and closed siblings: unavailable, not closed", noon, only(
			feedRes{R, failedRes(datastreams.StatusHTTPError)}, ok(A, 50, sClosed, noon, noon, 0)), "", CodePrimaryUnavailable},
		{"every feed failed", noon, only(feedRes{R, failedRes(datastreams.StatusDecodeError)}, feedRes{E, failedRes(datastreams.StatusNoReport)},
			feedRes{A, failedRes(datastreams.StatusRejected)}), "", CodePrimaryUnavailable},
		{"failed feed beside a good in-session feed: prices", noon, only(
			feedRes{R, failedRes(datastreams.StatusHTTPError)}, ok(A, 50, sReg, noon, noon, 0)), A, ""},
		{"a real check failure outranks a fetch failure", noon, only(
			feedRes{E, failedRes(datastreams.StatusHTTPError)}, ok(R, 0, sReg, noon, noon, 0)), "", CodeZeroMid},
		{"unentitled feeds are unreadable, not failed", noon, only(
			feedRes{R, failedRes(datastreams.StatusNotEntitled)}, ok(A, 50, sClosed, noon, noon, 0)), "", CodeMarketClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, sk := Select(testFeeds, tt.reps, tt.now, p)
			if tt.wantFeed != "" {
				require.Empty(t, sk.Code, sk.Reason)
				require.Equal(t, tt.wantFeed, u.FeedID)
				return
			}
			require.Equal(t, tt.wantCode, sk.Code, sk.Reason)
			require.NotEmpty(t, sk.Reason)
		})
	}
}

func TestSelectInSessionCarriesSession(t *testing.T) {
	now := et(20, 30)
	_, sk := Select(testFeeds, only(ok(fO, 50, datastreams.SessionOvernight, now, et(4, 0), 0)), now, testPolicy(t))
	require.True(t, sk.InSession())
	require.Equal(t, datastreams.SessionOvernight, sk.Session)
}

// A zero Policy disables every check but session matching and the
// future-date check.
func TestSelectZeroPolicy(t *testing.T) {
	now := et(12, 0)
	u, sk := Select(testFeeds, only(ok(fR, 50, datastreams.SessionRegular, now.Add(-time.Hour), now.Add(-time.Hour), 900)), now, Policy{})
	require.Empty(t, sk.Code)
	require.Equal(t, fR, u.FeedID)
}
