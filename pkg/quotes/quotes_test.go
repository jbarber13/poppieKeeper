package quotes

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Outside regular hours Alpha Vantage's close is the previous regular
// close. Without an extended-hours quote the ticker has no data; it must
// never be returned under a fresh timestamp (KEEP-3).
func TestAlphaVantageSessionFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"symbol":"REG","timestamp":"2026-11-10 11:00:00.000","close":"100","extended_hours_quote":"99"},
			{"symbol":"EXT","timestamp":"2026-11-10 18:00:00.000","close":"100","extended_hours_quote":"101"},
			{"symbol":"NOEXT","timestamp":"2026-11-10 18:00:00.000","close":"100","extended_hours_quote":""}
		]}`))
	}))
	defer srv.Close()
	got, err := NewAlphaVantage(slog.Default(), srv.URL, "k").Quotes(context.Background(), []string{"REG", "EXT", "NOEXT"})
	require.NoError(t, err)
	require.Equal(t, 100.0, got["REG"].Price)
	require.Equal(t, "close", got["REG"].Field)
	require.Equal(t, 101.0, got["EXT"].Price)
	require.Equal(t, "extended_hours_quote", got["EXT"].Field)
	_, ok := got["NOEXT"]
	require.False(t, ok, "previous close must not count as an extended-hours quote")
}

func TestPolygonConcurrentAndPartial(t *testing.T) {
	var inflight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if r.URL.Path == "/v2/snapshot/locale/us/markets/stocks/tickers/BAD" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"OK","ticker":{"lastTrade":{"p":50,"t":1762790400000000000}}}`))
	}))
	defer srv.Close()
	p := NewPolygon(srv.URL, "k")
	tickers := []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "BAD"}
	got, err := p.Quotes(context.Background(), tickers)
	require.NoError(t, err, "one failing ticker does not fail the source")
	require.Len(t, got, 10)
	require.LessOrEqual(t, peak.Load(), int32(8))
}
