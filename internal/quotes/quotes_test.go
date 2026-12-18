package quotes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Outside regular hours Alpha Vantage's close is the previous regular
// close. Without an extended-hours quote the ticker has no data (KEEP-3).
func TestAlphaVantageSessionFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "k", r.URL.Query().Get("apikey"))
		require.Equal(t, "REG,EXT,NOEXT", r.URL.Query().Get("symbol"))
		_, _ = w.Write([]byte(`{"data":[
			{"symbol":"REG","timestamp":"2026-11-10 11:00:00.000","close":"100","extended_hours_quote":"99"},
			{"symbol":"EXT","timestamp":"2026-11-10 18:00:00.000","close":"100","extended_hours_quote":"101"},
			{"symbol":"NOEXT","timestamp":"2026-11-10 18:00:00.000","close":"100","extended_hours_quote":""}
		]}`))
	}))
	defer srv.Close()
	got, err := NewAlphaVantageAt(srv.URL, "k").Quotes(context.Background(), []string{"reg", "ext", "noext"})
	require.NoError(t, err)
	require.Equal(t, 100.0, got["REG"].Price)
	require.Equal(t, "close", got["REG"].Field)
	require.Equal(t, 101.0, got["EXT"].Price)
	require.Equal(t, "extended_hours_quote", got["EXT"].Field)
	_, ok := got["NOEXT"]
	require.False(t, ok, "previous close must not count as an extended-hours quote")
}

// The query-string key never reaches an error.
func TestAlphaVantageErrorsHideKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":"invalid key SECRETKEY"}`))
	}))
	url := srv.URL
	_, err := NewAlphaVantageAt(url, "SECRETKEY").Quotes(context.Background(), []string{"A"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "SECRETKEY")
	srv.Close()
	_, err = NewAlphaVantageAt(url, "SECRETKEY").Quotes(context.Background(), []string{"A"})
	require.EqualError(t, err, "alphavantage: connection refused")
}

func TestPolygonHeaderKeyConcurrentAndPartial(t *testing.T) {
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
		require.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		require.Empty(t, r.URL.RawQuery, "no key in the URL")
		if r.URL.Path == "/v2/snapshot/locale/us/markets/stocks/tickers/BAD" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"status":"OK","ticker":{"lastTrade":{"p":50,"t":1762790400000000000}}}`))
	}))
	defer srv.Close()
	got, err := NewPolygonAt(srv.URL, "k").Quotes(context.Background(), []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "BAD"})
	require.NoError(t, err, "one failing ticker does not fail the source")
	require.Len(t, got, 10)
	require.Equal(t, "lastTrade", got["A"].Field)
	require.LessOrEqual(t, peak.Load(), int32(8))

	_, err = NewPolygonAt(srv.URL, "k").Quotes(context.Background(), []string{"BAD"})
	require.EqualError(t, err, "polygon BAD: HTTP 404")
}
