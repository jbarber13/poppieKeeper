package hermes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const feedNVDA = "0xb1073854ed24cbc755dc527418f52b7d271f6cc967bbf8d8129112b18860a593"

func newTestServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewWithBaseURL(srv.URL)
}

func TestGetLatestPrices(t *testing.T) {
	client := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v2/updates/price/latest", r.URL.Path)
		ids := r.URL.Query()["ids[]"]
		require.Len(t, ids, 1)
		assert.Equal(t, feedNVDA, ids[0])

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parsed": []map[string]any{{
				"id": NormalizeFeedID(feedNVDA),
				"price": map[string]any{
					"price":        "18412345678",
					"conf":         "17716632",
					"expo":         -8,
					"publish_time": 1770000000,
				},
			}},
		})
	})

	prices, err := client.GetLatestPrices(context.Background(), []string{feedNVDA})
	require.NoError(t, err)
	p := prices[NormalizeFeedID(feedNVDA)]
	assert.Equal(t, "18412345678", p.Price.Dec())
	assert.Equal(t, int32(-8), p.Expo)
	assert.Equal(t, int64(1770000000), p.PublishTime)
}

func TestGetLatestPricesMissingFeedIsNotFatal(t *testing.T) {
	client := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"parsed": []any{}})
	})
	prices, err := client.GetLatestPrices(context.Background(), []string{feedNVDA})
	require.NoError(t, err, "a missing feed degrades one session, not the run")
	assert.Empty(t, prices)
}

func TestGetLatestPricesServerError(t *testing.T) {
	client := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := client.GetLatestPrices(context.Background(), []string{feedNVDA})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "429")
}

func TestGetLatestPricesRejectsNegativePrice(t *testing.T) {
	client := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parsed": []map[string]any{{
				"id": NormalizeFeedID(feedNVDA),
				"price": map[string]any{
					"price": "-100", "conf": "1", "expo": -8, "publish_time": 1,
				},
			}},
		})
	})
	_, err := client.GetLatestPrices(context.Background(), []string{feedNVDA})
	require.Error(t, err)
}

func TestNormalizeFeedID(t *testing.T) {
	assert.Equal(t, "abcdef", NormalizeFeedID("0xABCdef"))
	assert.Equal(t, "abcdef", NormalizeFeedID("abcdef"))
}
