package chainlink

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
)

var testFeeds = chains.ChainlinkSessionFeeds{Reg: "0x0b01", Ext: "0x0b02", On: "0x0b03", Alt: "0x0801"}

// et returns a time on Wednesday 2026-12-09, New York.
func et(hh, mm int) time.Time { return time.Date(2026, 12, 9, hh, mm, 0, 0, newYork) }

func testPolicy() Policy {
	c := config.DefaultConfig()
	return PolicyFrom(c.DataStreamsPolicy())
}

// rep is a report for a feed: mid in dollars, status, report and mid
// update times, and a spread in bps around the mid (0 = bid = ask = mid).
func rep(id string, mid float64, s SessionStatus, obs, seen time.Time, spreadBps float64) PriceUpdate {
	m := uint256.NewInt(uint64(mid * 1e6))
	m.Mul(m, uint256.NewInt(1e12))
	u := PriceUpdate{FeedID: NormalizeFeedID(id), MidPrice: m, Session: s, ObservationsTimestamp: obs.Unix(), LastSeen: seen, Schema: "v11"}
	if id == testFeeds.Alt {
		u.Schema = "v8"
		return u
	}
	half := uint256.NewInt(uint64(mid * spreadBps / 2 * 1e2))
	half.Mul(half, uint256.NewInt(1e12))
	u.Bid = new(uint256.Int).Sub(m, half)
	u.Ask = new(uint256.Int).Add(m, half)
	return u
}

func reports(us ...PriceUpdate) map[string]PriceUpdate {
	out := map[string]PriceUpdate{}
	for _, u := range us {
		out[u.FeedID] = u
	}
	return out
}

func TestSessionFeedServes(t *testing.T) {
	got := map[string]bool{}
	for _, sf := range SessionFeeds(testFeeds) {
		for _, s := range []SessionStatus{SessionUnknown, SessionPremarket, SessionRegular, SessionPost, SessionOvernight, SessionClosed} {
			if sf.Serves(s) {
				got[sf.Role+"/"+string(s)] = true
			}
		}
	}
	require.Equal(t, map[string]bool{
		"reg/regular": true, "ext/premarket": true, "ext/post": true, "on/overnight": true,
		"alt/premarket": true, "alt/regular": true, "alt/post": true, "alt/overnight": true,
	}, got)
	require.Len(t, SessionFeeds(chains.ChainlinkSessionFeeds{On: "o"}), 1)
}

func TestSelect(t *testing.T) {
	p := testPolicy()
	R, E, O, A := testFeeds.Reg, testFeeds.Ext, testFeeds.On, testFeeds.Alt
	noon := et(12, 0)
	post := et(19, 41)
	tests := []struct {
		name     string
		now      time.Time
		reps     map[string]PriceUpdate
		wantFeed string
		wantCode string
		planned  bool
	}{
		{
			name: "regular hours: freshest mid wins (v8 all-hours newer)",
			now:  noon,
			reps: reports(
				rep(R, 100, SessionRegular, noon, noon.Add(-time.Minute), 5),
				rep(A, 100.1, SessionRegular, noon, noon.Add(-10*time.Second), 0),
				rep(E, 99, SessionRegular, noon, noon, 5), // carries the current status: not its session
			),
			wantFeed: A,
		},
		{
			// The AMD case: post-market, the frozen overnight feed reports
			// "post" too; only the extended feed may price.
			name: "post-market: session matching ignores other feeds",
			now:  post,
			reps: reports(
				rep(R, 349.57, SessionPost, post, post.Add(-30*time.Second), 5),
				rep(E, 349.57, SessionPost, post, post.Add(-4*time.Second), 4),
				rep(O, 351.5, SessionPost, post, et(4, 0), 102),
				rep(A, 352.3, SessionClosed, post, et(15, 59), 0),
			),
			wantFeed: E,
		},
		{
			name:     "fresh report, frozen mid",
			now:      post,
			reps:     reports(rep(E, 50, SessionPost, post, post.Add(-16*time.Minute), 5)),
			wantCode: CodeMidStale,
		},
		{
			name:     "regular mid limit is tighter (5m)",
			now:      noon,
			reps:     reports(rep(R, 50, SessionRegular, noon, noon.Add(-6*time.Minute), 5)),
			wantCode: CodeMidStale,
		},
		{
			name:     "stale report",
			now:      noon,
			reps:     reports(rep(R, 50, SessionRegular, noon.Add(-11*time.Minute), noon.Add(-11*time.Minute), 5)),
			wantCode: CodeNoFreshPrimary,
		},
		{
			name:     "zero mid",
			now:      noon,
			reps:     reports(rep(R, 0, SessionRegular, noon, noon, 0)),
			wantCode: CodeZeroMid,
		},
		{
			name:     "zero mid outranks a stale sibling",
			now:      noon,
			reps:     reports(rep(R, 0, SessionRegular, noon, noon, 0), rep(A, 50, SessionRegular, noon, noon.Add(-time.Hour), 0)),
			wantCode: CodeZeroMid,
		},
		{
			name:     "wide spread (regular 1%)",
			now:      noon,
			reps:     reports(rep(R, 50, SessionRegular, noon, noon, 150)),
			wantCode: CodeWideSpread,
		},
		{
			name:     "extended allows 3%",
			now:      post,
			reps:     reports(rep(E, 50, SessionPost, post, post, 250)),
			wantFeed: E,
		},
		{
			name:     "one bad feed, one good: the good one prices",
			now:      noon,
			reps:     reports(rep(R, 50, SessionRegular, noon, noon, 300), rep(A, 50, SessionRegular, noon, noon, 0)),
			wantFeed: A,
		},
		{
			name: "zero bid: spread not applied",
			now:  noon,
			reps: func() map[string]PriceUpdate {
				u := rep(R, 50, SessionRegular, noon, noon, 0)
				u.Bid = uint256.NewInt(0)
				u.Ask = uint256.NewInt(1e18)
				return reports(u)
			}(),
			wantFeed: R,
		},
		{
			name: "every feed unknown",
			now:  noon,
			reps: reports(rep(R, 50, SessionUnknown, noon, noon, 0), rep(E, 50, SessionUnknown, noon, noon, 0),
				rep(A, 50, SessionUnknown, noon, noon, 0)),
			wantCode: CodeMarketStatusUnknown,
		},
		{
			// v8 reports closed overnight; the v11 status is unknown: unknown wins.
			name:     "unknown beats a closed sibling",
			now:      et(22, 0),
			reps:     reports(rep(O, 50, SessionUnknown, et(22, 0), et(22, 0), 0), rep(A, 50, SessionClosed, et(22, 0), et(16, 0), 0)),
			wantCode: CodeMarketStatusUnknown,
		},
		{
			name:     "every feed closed",
			now:      et(12, 0).AddDate(0, 0, 3), // Saturday
			reps:     reports(rep(R, 50, SessionClosed, noon, noon, 0), rep(A, 50, SessionClosed, noon, noon, 0)),
			wantCode: CodeMarketClosed,
			planned:  true,
		},
		{
			// CSCO/MAGS/QCOM today: only the overnight feed is entitled.
			name:     "open, but only another session's feed is readable",
			now:      noon,
			reps:     reports(rep(O, 50, SessionRegular, noon, et(4, 0), 0)),
			wantCode: CodeNoSessionFeed,
			planned:  true,
		},
		{
			name:     "no reports at all",
			now:      noon,
			reps:     reports(),
			wantCode: CodeMarketClosed,
			planned:  true,
		},
		{
			name:     "regular open: previous close inside the grace",
			now:      et(9, 33),
			reps:     reports(rep(R, 50, SessionRegular, et(9, 33), et(16, 0).AddDate(0, 0, -1), 0)),
			wantCode: CodeRegularOpenPending,
			planned:  true,
		},
		{
			name:     "regular open: still the previous close after the grace",
			now:      et(9, 41),
			reps:     reports(rep(R, 50, SessionRegular, et(9, 41), et(16, 0).AddDate(0, 0, -1), 0)),
			wantCode: CodeMidStale,
		},
		{
			name:     "regular open: a live quote prices",
			now:      et(9, 31),
			reps:     reports(rep(R, 50, SessionRegular, et(9, 31), et(9, 30).Add(20*time.Second), 0)),
			wantFeed: R,
		},
		{
			// 2026-12-06: exchanges pause 20:00-21:00 ET; Chainlink still
			// reports overnight. A frozen overnight mid is mid_stale (the
			// keeper turns it into its planned overnight skip).
			name:     "overnight during the 20:00-21:00 exchange pause",
			now:      et(20, 30),
			reps:     reports(rep(O, 50, SessionOvernight, et(20, 30), et(4, 0), 0), rep(E, 50, SessionOvernight, et(20, 30), et(19, 59), 0)),
			wantCode: CodeMidStale,
		},
		{
			name:     "overnight live",
			now:      et(22, 0),
			reps:     reports(rep(O, 50, SessionOvernight, et(22, 0), et(21, 59), 400)),
			wantFeed: O,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, sk := Select(testFeeds, tt.reps, tt.now, p)
			if tt.wantFeed != "" {
				require.Empty(t, sk.Code, sk.Reason)
				require.Equal(t, NormalizeFeedID(tt.wantFeed), u.FeedID)
				return
			}
			require.Equal(t, tt.wantCode, sk.Code, sk.Reason)
			require.Equal(t, tt.planned, sk.Planned())
			require.NotEmpty(t, sk.Reason)
		})
	}
}

func TestSelectInSessionCarriesSession(t *testing.T) {
	now := et(20, 30)
	_, sk := Select(testFeeds, reports(rep(testFeeds.On, 50, SessionOvernight, now, et(4, 0), 0)), now, testPolicy())
	require.True(t, sk.InSession())
	require.Equal(t, SessionOvernight, sk.Session)
}

// A zero Policy disables every check but session matching.
func TestSelectZeroPolicy(t *testing.T) {
	now := et(12, 0)
	u, sk := Select(testFeeds, reports(rep(testFeeds.Reg, 50, SessionRegular, now.Add(-time.Hour), now.Add(-time.Hour), 900)), now, Policy{})
	require.Empty(t, sk.Code)
	require.Equal(t, NormalizeFeedID(testFeeds.Reg), u.FeedID)
}
