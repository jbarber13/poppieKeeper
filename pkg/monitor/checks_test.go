package monitor

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/oracle"
)

type fixedMultiplier struct {
	value *uint256.Int
}

func (f fixedMultiplier) GetMultiplier(context.Context, chains.Asset) (*uint256.Int, error) {
	return f.value, nil
}

func TestFreshestChainlinkUpdate(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	asset := chains.Asset{ChainlinkFeeds: chains.ChainlinkSessionFeeds{
		Reg: "reg",
		Ext: "ext",
		On:  "on",
	}}
	prices := map[string]chainlink.PriceUpdate{
		chainlink.NormalizeFeedID("reg"): {FeedID: "reg", Session: chainlink.SessionRegular, ObservationsTimestamp: now.Add(-20 * time.Minute).Unix()},
		chainlink.NormalizeFeedID("ext"): {FeedID: "ext", Session: chainlink.SessionClosed, ObservationsTimestamp: now.Unix()},
		chainlink.NormalizeFeedID("on"):  {FeedID: "on", Session: chainlink.SessionOvernight, ObservationsTimestamp: now.Add(-time.Minute).Unix()},
	}

	update, found := freshestChainlinkUpdate(asset, prices, now, 10*time.Minute)
	require.True(t, found)
	require.NotNil(t, update)
	assert.Equal(t, "on", update.FeedID)

	update, found = freshestChainlinkUpdate(asset, nil, now, 10*time.Minute)
	assert.False(t, found)
	assert.Nil(t, update)
}

func TestChainlinkBreakerProximity(t *testing.T) {
	runner := &Runner{
		cfg:  &config.Config{BreakerWarnFraction: 0.7},
		mult: fixedMultiplier{value: uint256.MustFromDecimal("1000000000000000000")},
	}
	state := oracle.AssetState{
		CircuitBreakerThreshold: 500,
		CumulativeDeviationCap:  5000,
		LastPrice:               uint256.MustFromDecimal("100000000000000000000"),
		AnchorPrice:             uint256.MustFromDecimal("100000000000000000000"),
	}
	update := &chainlink.PriceUpdate{MidPrice: uint256.MustFromDecimal("120000000000000000000")}

	finding := runner.checkBreakerProximity(context.Background(), chains.Asset{Label: "TESTon"}, state, update)
	require.NotNil(t, finding)
	assert.Equal(t, "guard_proximity", finding.Check)
	assert.Equal(t, SeverityError, finding.Severity)
}

// The monitor SA's IAM condition in infra/main.go scopes object admin to
// the "monitor/event-cursor/" prefix. If this constant changes without
// updating that CEL expression, cursor writes start failing with 403 and
// the monitor silently falls back to a full 1200-block rescan.
func TestCursorPrefixMatchesIAMCondition(t *testing.T) {
	const iamConditionPrefix = "monitor/event-cursor/"
	if cursorPrefix != iamConditionPrefix {
		t.Fatalf("cursorPrefix = %q, but infra/main.go grants only %q; "+
			"update the IAM condition in deployChain before changing this",
			cursorPrefix, iamConditionPrefix)
	}
}

// A paused asset must not escalate to ERROR when a session is live.
// Ondo halt gates pause assets mid-session and the keeper correctly skips
// them, so "session live + no price" on a paused asset is expected. This
// previously fired "keeper may be failing" while the keeper was healthy.
func TestKeeperShouldBePushing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sessionLive bool
		paused      bool
		want        bool
	}{
		{"live and active: keeper must push", true, false, true},
		{"live but paused by ondo halt gate", true, true, false},
		{"no session, active", false, false, false},
		{"no session, paused", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, keeperShouldBePushing(tc.sessionLive, tc.paused))
		})
	}
}
