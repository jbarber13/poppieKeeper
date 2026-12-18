package ondo

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/hermes"
)

var (
	feedReg  = "aa00000000000000000000000000000000000000000000000000000000000001"
	feedPre  = "aa00000000000000000000000000000000000000000000000000000000000002"
	feedPost = "aa00000000000000000000000000000000000000000000000000000000000003"
	feedOn   = "aa00000000000000000000000000000000000000000000000000000000000004"

	allFeeds = chains.SessionFeeds{Reg: "0x" + feedReg, Pre: "0x" + feedPre, Post: "0x" + feedPost, On: "0x" + feedOn}
	regOnly  = chains.SessionFeeds{Reg: "0x" + feedReg}

	now       = time.Unix(1_770_000_000, 0)
	freshness = 10 * time.Minute
)

func update(feedID string, price uint64, age time.Duration) hermes.PriceUpdate {
	return hermes.PriceUpdate{
		FeedID:      feedID,
		Price:       uint256.NewInt(price),
		Expo:        -8,
		PublishTime: now.Add(-age).Unix(),
	}
}

func TestSelectFreshestPicksLatestLiveSession(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: update(feedReg, 100, 8*time.Hour),   // closed market, stale
		feedOn:  update(feedOn, 105, 30*time.Second), // overnight, live
		feedPre: update(feedPre, 104, 9*time.Minute), // older but fresh
	}
	sp, ok := SelectFreshest(allFeeds, config.AllSessions, prices, now, freshness)
	require.True(t, ok)
	assert.Equal(t, config.SessionOn, sp.Session)
	assert.Equal(t, uint64(105), sp.Update.Price.Uint64())
}

func TestSelectFreshestRegOnlyAssetGoesStaleOffHours(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: update(feedReg, 100, 7*time.Hour),
		feedOn:  update(feedOn, 105, 30*time.Second), // exists but asset has no on feed
	}
	_, ok := SelectFreshest(regOnly, config.AllSessions, prices, now, freshness)
	assert.False(t, ok, "reg-only asset must be skipped off-hours")
}

func TestSelectFreshestRespectsEnabledSessions(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: update(feedReg, 100, 8*time.Hour),
		feedOn:  update(feedOn, 105, 30*time.Second),
	}
	// Only reg enabled: the live overnight price must be ignored.
	_, ok := SelectFreshest(allFeeds, []config.Session{config.SessionReg}, prices, now, freshness)
	assert.False(t, ok)
}

func TestSelectFreshestDuringRegularHours(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: update(feedReg, 101, 5*time.Second),
		feedOn:  update(feedOn, 99, 6*time.Hour),
	}
	sp, ok := SelectFreshest(allFeeds, config.AllSessions, prices, now, freshness)
	require.True(t, ok)
	assert.Equal(t, config.SessionReg, sp.Session)
}

func TestSelectFreshestRejectsZeroPrice(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: {FeedID: feedReg, Price: uint256.NewInt(0), PublishTime: now.Unix()},
	}
	_, ok := SelectFreshest(allFeeds, config.AllSessions, prices, now, freshness)
	assert.False(t, ok)
}

func TestSelectFreshestExactCutoff(t *testing.T) {
	prices := map[string]hermes.PriceUpdate{
		feedReg: update(feedReg, 100, freshness), // exactly at the cutoff
	}
	_, ok := SelectFreshest(allFeeds, config.AllSessions, prices, now, freshness)
	assert.True(t, ok, "publish time exactly at the cutoff is still live")
}
