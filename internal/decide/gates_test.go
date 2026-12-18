package decide

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/reality"
)

func TestStockGate(t *testing.T) {
	cfg := testProfile(t).StockGate
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	srcs := []string{"a", "b"}
	q := func(p float64, age time.Duration) quotes.Quote { return quotes.Quote{Price: p, Time: now.Add(-age)} }
	cases := []struct {
		name   string
		quotes map[string]quotes.Quote
		code   string
	}{
		{"both agree", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(99.8, time.Minute)}, ""},
		{"one agrees one missing", map[string]quotes.Quote{"a": q(100.5, time.Minute)}, ""},
		{"one agrees one stale-disagreeing", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(50, time.Hour)}, ""},
		{"one disagrees blocks", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(90, time.Minute)}, CodeSecondSourceDisagree},
		{"all stale fails closed", map[string]quotes.Quote{"a": q(100, time.Hour), "b": q(100, time.Hour)}, CodeNoFreshSecondSource},
		{"none fails closed", nil, CodeNoFreshSecondSource},
		{"future-dated quote is no data", map[string]quotes.Quote{"a": q(100, -time.Minute)}, CodeNoFreshSecondSource},
		{"within the future skew counts", map[string]quotes.Quote{"a": q(100, -20*time.Second)}, ""},
	}
	for _, c := range cases {
		code, why := Stock(cfg, StockInput{Ticker: "X", Primary: 100, Session: "regular", Now: now, MaxSkew: 30 * time.Second, Quotes: c.quotes, Sources: srcs})
		require.Equal(t, c.code, code, c.name+": "+why)
	}
	// Extended tolerance is 3%, regular 2%.
	code, _ := Stock(cfg, StockInput{Primary: 100, Session: "extended", Now: now, Quotes: map[string]quotes.Quote{"a": q(102.5, time.Minute)}, Sources: srcs})
	require.Empty(t, code)
	code, _ = Stock(cfg, StockInput{Primary: 100, Session: "regular", Now: now, Quotes: map[string]quotes.Quote{"a": q(102.5, time.Minute)}, Sources: srcs})
	require.Equal(t, CodeSecondSourceDisagree, code)
	// Overnight is not priced: no configured source quotes it.
	code, _ = Stock(cfg, StockInput{Primary: 100, Session: "overnight", Now: now, Sources: srcs})
	require.Equal(t, CodeNoSecondSourceConfig, code)
	// No sources configured at all.
	code, _ = Stock(cfg, StockInput{Primary: 100, Session: "regular", Now: now})
	require.Equal(t, CodeNoSecondSourceConfig, code)
	// A zero primary never reaches the division.
	code, _ = Stock(cfg, StockInput{Ticker: "X", Primary: 0, Session: "regular", Now: now, Quotes: map[string]quotes.Quote{"a": q(100, time.Minute)}, Sources: srcs})
	require.Equal(t, CodeInvalidPrimary, code)
}

func mkState(last uint64, cb, cum uint64) OracleAsset {
	return OracleAsset{Configured: true, BreakerBps: cb, CumulativeCapBps: cum, LastPrice: uint256.NewInt(last), AnchorPrice: uint256.NewInt(last)}
}

func TestCheckGuardsPerPush(t *testing.T) {
	tests := []struct {
		name   string
		state  OracleAsset
		new    uint64
		wantOK bool
		wantPP uint64
	}{
		{"uninitialized price always passes", mkState(0, 500, 0), 1000, true, 0},
		{"within threshold passes", mkState(10000, 500, 0), 10400, true, 400},
		{"exactly at threshold passes", mkState(10000, 500, 0), 10500, true, 500},
		{"over threshold blocked", mkState(10000, 500, 0), 10501, false, 501},
		{"downward move over threshold blocked", mkState(10000, 500, 0), 9400, false, 600},
		{"zero threshold disables breaker", mkState(10000, 0, 0), 99999999, true, 0},
		{"truncation matches solidity integer division", mkState(30000, 500, 0), 30100, true, 33},
	}
	for _, tt := range tests {
		g := CheckGuards(tt.state, uint256.NewInt(tt.new))
		require.Equal(t, tt.wantOK, g.OK, tt.name)
		require.Equal(t, tt.wantPP, g.PerPushBps, tt.name)
	}
}

func TestCheckGuardsCumulative(t *testing.T) {
	s := mkState(10000, 10000, 500)
	g := CheckGuards(s, uint256.NewInt(10400))
	require.True(t, g.OK)
	require.Equal(t, uint64(400), g.CumulativeBps)
	g = CheckGuards(s, uint256.NewInt(10600))
	require.False(t, g.OK)
	require.Equal(t, "cumulative deviation", g.Reason)
	require.Equal(t, uint64(600), g.CumulativeBps)
	require.True(t, CheckGuards(OracleAsset{}, uint256.NewInt(100)).OK)
}

// Once the anchor is older than anchorWindow, the contract first rotates
// the anchor to the new price, so only the per-push breaker applies.
func TestCheckGuardsAtAnchorRotation(t *testing.T) {
	p := func(n uint64) *uint256.Int { return new(uint256.Int).Mul(uint256.NewInt(n), uint256.NewInt(1e18)) }
	st := OracleAsset{Configured: true, BreakerBps: 2000, CumulativeCapBps: 3000,
		LastPrice: p(120), LastPriceTime: 90_000, AnchorPrice: p(100), AnchorTime: 1_000}
	newPrice := p(140) // +16.7% per push, +40% vs the anchor
	require.False(t, CheckGuards(st, newPrice).OK, "without rotation the cumulative cap rejects")
	require.False(t, CheckGuardsAt(st, newPrice, 86_400, 86_000).OK, "anchor still inside the window")
	require.True(t, CheckGuardsAt(st, newPrice, 86_400, 90_000).OK, "anchor expired: the contract rotates first")
	require.False(t, CheckGuardsAt(st, p(160), 86_400, 90_000).OK, "rotation never bypasses the breaker")
	require.False(t, CheckGuardsAt(st, newPrice, 0, 90_000).OK, "window 0 disables rotation")
	require.Equal(t, p(100), st.AnchorPrice, "the input is not modified")
}

// Every code the issuer and the core emit has a class.
func TestCodeTableCoversEmittedCodes(t *testing.T) {
	emitted := []string{
		reality.CodeSplitPending, reality.CodeUnexplainedChange, reality.CodeIssuerPaused, reality.CodeIssuerReadFailed,
		reality.CodeSplitRegimePending, reality.CodeSplitRegimeOverdue, reality.CodeSplitNotExecuted, reality.CodeRebaseIndexSet,
		reality.CodeNotScaledUI, reality.CodeRegistryReplaced, reality.CodeBeaconChanged, reality.CodeRegistryIncomplete,
		reality.CodeLogUndecodable, reality.CodeDelisted, reality.CodeRelisted, reality.AlertBootstrap, reality.AlertActionUnexecuted,
		reality.AlertActionsNetZero, reality.AlertDividendOverBreak, reality.AlertActionExecutedEarly, reality.AlertDuplicateOpen,
		string(reality.NoticeExecutedUnseen), string(reality.NoticeDuplicateExecution), string(reality.NoticeTrip),
		string(reality.NoticeRegistryInitialised), string(reality.NoticeDelisted), string(reality.NoticeRelisted), string(reality.NoticeWindowChanged),
		CodeMarketClosed, CodeNoSessionFeed, CodeMarketStatusUnknown, CodeNoFreshPrimary, CodeMidStale, CodeRegularOpenPending,
		CodeWideSpread, CodeZeroMid, CodePrimaryUnavailable, CodeSecondSourceDisagree, CodeNoFreshSecondSource,
		CodeNoSecondSourceConfig, CodeInvalidPrimary, CodeNotConfigured, CodeUnseeded, CodePausedUnseeded, CodeOperatorHold,
		CodeOperatorHoldSet, CodeNoIssuer, CodeZeroPrice, CodeGuardSkip, CodeBatchRevert, CodeChunkFailed, CodeSequencerGate,
		CodeSequencerGrace, CodeBootstrapped, CodeChangeAccepted, CodeBalanceLow, CodeInsufficientFund, CodeKeeperMismatch,
		CodeStaleHead, CodeHalted, CodeHaltTripped, CodeSourcesDown, CodeSourceFailed, CodeFeedNotEntitled,
		"state_conflict", "reorg_detected", "emergency_pause_sent", "emergency_pause_failed", "emergency_pause_rate_limited",
	}
	for _, c := range emitted {
		require.True(t, Known(c), c)
	}
	require.False(t, Known("manifest_drift"), "removed with the drift check")
	require.Equal(t, Page, ClassOf("something_new"), "an unknown code pages")
	require.Equal(t, Page, ClassOf(StreakPrefix+CodeMidStale))
}
