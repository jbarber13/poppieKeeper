package ondo

import (
	"time"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/hermes"
)

// SessionPrice is the price selected for an asset and the session it came
// from.
type SessionPrice struct {
	Update  hermes.PriceUpdate
	Session config.Session
}

// SelectFreshest picks, among the enabled sessions for which the asset has
// a feed, the price with the most recent publish time that is live: its
// publish_time is within the freshness window of now and its price is
// positive (mirrors the previous keeper's session selection).
//
// ok is false when no session has a live price — the caller skips the
// asset and the on-chain price intentionally goes stale (off-hours marks
// are weak signal; the oracle's maxPriceAge freeze is the designed
// behavior).
func SelectFreshest(
	feeds chains.SessionFeeds,
	enabled []config.Session,
	prices map[string]hermes.PriceUpdate,
	now time.Time,
	freshness time.Duration,
) (SessionPrice, bool) {
	var best SessionPrice
	var found bool
	cutoff := now.Add(-freshness).Unix()

	for _, s := range enabled {
		id := feeds.Feed(s)
		if id == "" {
			continue
		}
		update, ok := prices[hermes.NormalizeFeedID(id)]
		if !ok {
			continue
		}
		if update.Price == nil || update.Price.IsZero() {
			continue
		}
		if update.PublishTime < cutoff {
			continue
		}
		if !found || update.PublishTime > best.Update.PublishTime {
			best = SessionPrice{Update: update, Session: s}
			found = true
		}
	}
	return best, found
}
