package quotes_test

import (
	"context"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
)

// TestAlpacaLive fetches every arbitrum-c ticker from the real IEX feed
// (`make smoke-alpaca`). It needs ALPACA_KEY and ALPACA_SECRET, so CI skips it.
// Every ticker must return a dated trade; names older than the profile's
// regular max_quote_age and than 15 min are logged.
func TestAlpacaLive(t *testing.T) {
	key, secret := os.Getenv("ALPACA_KEY"), os.Getenv("ALPACA_SECRET")
	if key == "" || secret == "" {
		t.Skip("ALPACA_KEY and ALPACA_SECRET not set")
	}
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	var tickers []string
	for _, a := range p.Assets {
		if t := strings.ToUpper(a.Ticker); !slices.Contains(tickers, t) {
			tickers = append(tickers, t)
		}
	}
	got, err := quotes.NewAlpaca(key, secret, p.StockGate.Feed).Quotes(context.Background(), tickers)
	require.NoError(t, err)
	now := time.Now()
	var missing []string
	for _, tk := range tickers {
		if _, ok := got[tk]; !ok {
			missing = append(missing, tk)
		}
	}
	t.Logf("at %s: %d tickers, %d returned, missing %v", now.UTC().Format(time.RFC3339), len(tickers), len(got), missing)
	for _, limit := range []time.Duration{p.StockGate.Sessions["regular"].MaxQuoteAge.Duration, 15 * time.Minute} {
		var stale []string
		for tk, q := range got {
			if age := now.Sub(q.Time); age > limit {
				stale = append(stale, tk+"="+age.Round(time.Second).String())
			}
		}
		sort.Strings(stale)
		t.Logf("last trade older than %s: %d %v", limit, len(stale), stale)
	}
	require.Empty(t, missing)
}
