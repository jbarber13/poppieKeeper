package ondo

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/perrors"
)

func TestParseDecimal18(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"184.1234", "184123400000000000000", false},
		{"1", "1000000000000000000", false},
		{"0.5", "500000000000000000", false},
		{"193.329629619", "193329629619000000000", false},
		{"0.123456789012345678999", "123456789012345678", false}, // truncates past 18
		{".5", "500000000000000000", false},
		{"0", "0", false},
		{"-1", "", true},
		{"", "", true},
		{"abc", "", true},
		{"1.2.3", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDecimal18(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Dec())
		})
	}
}

func nvdaAsset() chains.Asset {
	return chains.Asset{
		Label:      "NVDAon",
		Address:    common.HexToAddress("0x1111111111111111111111111111111111111111"),
		Multiplier: chains.Multiplier{Type: chains.MultiplierOndoGM},
	}
}

func newAPIServer(t *testing.T, handler http.HandlerFunc) Fetcher {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewAPIFetcher(slog.Default(), srv.URL, "test-key")
}

func TestAPIFetcherComputesMultiplier(t *testing.T) {
	var calls atomic.Int32
	api := newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "test-key", r.Header.Get("x-api-key"))
		assert.Equal(t, "/v1/assets/all/prices/latest", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"primaryMarket":    map[string]any{"symbol": "NVDAon", "price": "193.329629619"},
				"underlyingMarket": map[string]any{"ticker": "NVDA", "price": "184.12345678"},
			},
			{
				"primaryMarket":    map[string]any{"symbol": "NFLXon", "price": "1210.50"},
				"underlyingMarket": map[string]any{"ticker": "NFLX", "price": "121.05"},
			},
		})
	})

	v, err := api.GetMultiplier(context.Background(), nvdaAsset())
	require.NoError(t, err)
	// 193.329629619 / 184.12345678 = 1.05 (exactly, by construction)
	assert.Equal(t, "1050000000000000000", v.Dec())

	// Second asset hits the cache: still one HTTP call.
	nflx := nvdaAsset()
	nflx.Label = "NFLXon"
	v, err = api.GetMultiplier(context.Background(), nflx)
	require.NoError(t, err)
	assert.Equal(t, "10000000000000000000", v.Dec()) // the 10x split
	assert.Equal(t, int32(1), calls.Load(), "snapshot must be cached across assets")
}

func TestAPIFetcherMissingSymbol(t *testing.T) {
	api := newAPIServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	})
	_, err := api.GetMultiplier(context.Background(), nvdaAsset())
	require.Error(t, err)
	assert.Equal(t, perrors.KindMultiplier, perrors.KindOf(err))
}

func TestAPIFetcherServerError(t *testing.T) {
	api := newAPIServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := api.GetMultiplier(context.Background(), nvdaAsset())
	require.Error(t, err)
	assert.True(t, perrors.IsRetryable(err))
}

func TestAPIFetcherSkipsBadEntries(t *testing.T) {
	api := newAPIServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"primaryMarket":    map[string]any{"symbol": "NVDAon", "price": "0"},
				"underlyingMarket": map[string]any{"ticker": "NVDA", "price": "184.12"},
			},
		})
	})
	_, err := api.GetMultiplier(context.Background(), nvdaAsset())
	require.Error(t, err, "zero-priced entries are dropped, asset becomes missing")
}

// failingFetcher always errors; for fallback-chain tests.
type failingFetcher struct{}

func (failingFetcher) GetMultiplier(context.Context, chains.Asset) (*uint256.Int, error) {
	return nil, perrors.Newf(perrors.KindMultiplier, true, "api down")
}

// staticFetcher returns a fixed value; for fallback-chain tests.
type staticFetcher struct{ v *uint256.Int }

func (s staticFetcher) GetMultiplier(context.Context, chains.Asset) (*uint256.Int, error) {
	return s.v, nil
}

func TestFallbackChain(t *testing.T) {
	sso := staticFetcher{v: uint256.NewInt(42)}

	// Primary fails -> fallback serves.
	chained := NewFallback(slog.Default(), failingFetcher{}, sso)
	v, err := chained.GetMultiplier(context.Background(), nvdaAsset())
	require.NoError(t, err)
	assert.Equal(t, uint64(42), v.Uint64())

	// Primary succeeds -> fallback not consulted.
	chained = NewFallback(slog.Default(), staticFetcher{v: uint256.NewInt(7)}, sso)
	v, err = chained.GetMultiplier(context.Background(), nvdaAsset())
	require.NoError(t, err)
	assert.Equal(t, uint64(7), v.Uint64())
}
