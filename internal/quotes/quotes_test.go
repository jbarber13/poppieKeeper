package quotes

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAlpacaSnapshots(t *testing.T) {
	var calls []string
	feed := "iex"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v2/stocks/snapshots", r.URL.Path)
		require.Equal(t, feed, r.URL.Query().Get("feed"))
		require.Equal(t, "KEYID", r.Header.Get("APCA-API-KEY-ID"))
		require.Equal(t, "SECRET", r.Header.Get("APCA-API-SECRET-KEY"))
		require.NotContains(t, r.URL.RawQuery, "KEYID")
		require.NotContains(t, r.URL.RawQuery, "SECRET")
		syms := r.URL.Query().Get("symbols")
		calls = append(calls, syms)
		var body []string
		for _, s := range strings.Split(syms, ",") {
			switch s {
			case "NOTRADE":
				body = append(body, `"NOTRADE":{"latestQuote":{"ap":10,"bp":9,"t":"2026-12-21T18:11:00Z"}}`)
			case "NULL":
				body = append(body, `"NULL":null`)
			case "ZERO":
				body = append(body, `"ZERO":{"latestTrade":{"p":0,"t":"2026-12-21T18:11:00Z"}}`)
			case "GONE":
			default:
				body = append(body, fmt.Sprintf(`%q:{"latestTrade":{"p":101.25,"t":"2026-12-21T18:11:02.123456789Z","x":"V","c":["@"]}}`, s))
			}
		}
		_, _ = w.Write([]byte("{" + strings.Join(body, ",") + "}"))
	}))
	defer srv.Close()

	tickers := []string{"aapl", "NOTRADE", "NULL", "ZERO", "GONE"}
	for i := range 145 {
		tickers = append(tickers, fmt.Sprintf("T%d", i))
	}
	got, err := NewAlpacaAt(srv.URL, "KEYID", "SECRET", feed).Quotes(context.Background(), tickers)
	require.NoError(t, err)
	require.Len(t, calls, 2, "150 symbols in batches of 100")
	require.Len(t, strings.Split(calls[0], ","), 100)
	require.Len(t, strings.Split(calls[1], ","), 50)
	require.Equal(t, Quote{Price: 101.25, Time: time.Date(2026, 12, 21, 18, 11, 2, 123456789, time.UTC)}, got["AAPL"])
	require.Len(t, got, 146, "no trade, null, zero price and absent symbols are missing")
	for _, s := range []string{"NOTRADE", "NULL", "ZERO", "GONE"} {
		require.NotContains(t, got, s)
	}

	feed = "sip"
	got, err = NewAlpacaAt(srv.URL, "KEYID", "SECRET", feed).Quotes(context.Background(), []string{"AAPL"})
	require.NoError(t, err)
	require.Len(t, got, 1)
}

// A failed request fails the whole source, and credentials never reach the error.
func TestAlpacaFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"forbidden KEYID"}`, http.StatusForbidden)
	}))
	url := srv.URL
	_, err := NewAlpacaAt(url, "KEYID", "SECRET", "iex").Quotes(context.Background(), []string{"A"})
	require.EqualError(t, err, "alpaca: HTTP 403")
	srv.Close()
	_, err = NewAlpacaAt(url, "KEYID", "SECRET", "iex").Quotes(context.Background(), []string{"A"})
	require.EqualError(t, err, "alpaca: connection refused")
}
