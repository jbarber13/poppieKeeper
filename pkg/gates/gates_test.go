package gates

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/quotes"
)

var now = time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)

func TestStockGate(t *testing.T) {
	cfg := DefaultStockConfig()
	srcs := []string{"a", "b"}
	q := func(p float64, age time.Duration) quotes.Quote { return quotes.Quote{Price: p, Time: now.Add(-age)} }
	cases := []struct {
		name   string
		quotes map[string]quotes.Quote
		code   string
	}{
		{"both agree", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(99.8, time.Minute)}, CodeOK},
		{"one agrees one missing", map[string]quotes.Quote{"a": q(100.5, time.Minute)}, CodeOK},
		{"one agrees one stale-disagreeing", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(50, time.Hour)}, CodeOK},
		{"one disagrees blocks", map[string]quotes.Quote{"a": q(100.5, time.Minute), "b": q(90, time.Minute)}, CodeSecondSourceDisagree},
		{"all stale fails closed", map[string]quotes.Quote{"a": q(100, time.Hour), "b": q(100, time.Hour)}, CodeNoFreshSecondSource},
		{"none fails closed", nil, CodeNoFreshSecondSource},
	}
	for _, c := range cases {
		v := Stock(cfg, StockInput{Ticker: "X", Primary: 100, Session: SessionRegular, Now: now, Quotes: c.quotes, Sources: srcs})
		require.Equal(t, c.code, v.Code, c.name+": "+v.Detail)
		require.Equal(t, c.code == CodeOK, v.Pass)
	}
	// Overnight is not priced by default: no configured source quotes it.
	v := Stock(cfg, StockInput{Primary: 100, Session: SessionOvernight, Now: now, Sources: srcs})
	require.Equal(t, CodeNoSecondSourceConfig, v.Code)
	_, hasOvernight := DefaultStockConfig().Tolerance[SessionOvernight]
	require.False(t, hasOvernight, "add an overnight tolerance only with a source that covers it")
	require.True(t, cfg.Covers(SessionRegular))
	require.True(t, cfg.Covers(SessionExtended))
	require.False(t, cfg.Covers(SessionOvernight))

	// A zero primary never reaches the division (it used to report +Inf
	// as second_source_disagrees).
	v = Stock(cfg, StockInput{Ticker: "X", Primary: 0, Session: SessionRegular, Now: now,
		Quotes: map[string]quotes.Quote{"a": q(100, time.Minute)}, Sources: srcs})
	require.Equal(t, CodeInvalidPrimary, v.Code)
	require.False(t, v.Pass)
}
