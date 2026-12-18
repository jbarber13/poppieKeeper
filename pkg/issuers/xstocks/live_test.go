package xstocks

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
)

// TestLiveArbitrum reads every generated Arbitrum asset on-chain and
// compares with Backed's API. Needs ARB_RPC_URL; run with -run Live -v.
func TestLiveArbitrum(t *testing.T) {
	url := os.Getenv("ARB_RPC_URL")
	if url == "" || testing.Short() {
		t.Skip("ARB_RPC_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := ethclient.DialContext(ctx, url)
	require.NoError(t, err)
	head, err := c.HeaderByNumber(ctx, nil)
	require.NoError(t, err)

	assets := ArbitrumAssets
	r := NewReader(c, chains.Dev["arbitrum"].MulticallAddress)
	start := time.Now()
	states, errs, err := r.Read(ctx, assets, head.Number)
	require.NoError(t, err)
	t.Logf("read %d assets at block %d in %s; %d errors", len(states), head.Number, time.Since(start), len(errs))
	for a, e := range errs {
		t.Logf("  error %s: %v", a.Hex(), e)
	}

	api := NewAPI(os.Getenv("XSTOCKS_API_URL"), "Arbitrum")
	statuses, err := api.Statuses(ctx)
	require.NoError(t, err)
	t.Logf("statuses: %d symbols", len(statuses))

	var maxRel float64
	for _, a := range assets {
		st, ok := states[a.Address]
		if !ok {
			continue
		}
		if st.WrapperRate.Cmp(st.Current) != 0 {
			t.Errorf("%s: wrapper rate %s != token current %s", a.Symbol, st.WrapperRate, st.Current)
		}
		m, err := api.Multiplier(ctx, a.Symbol)
		if err != nil {
			t.Logf("%s: api error: %v", a.Symbol, err)
			continue
		}
		onchain := float64(st.Current.Uint64()) / 1e18
		rel := math.Abs(onchain-m.Current) / onchain
		maxRel = math.Max(maxRel, rel)
		pend := ""
		if st.HasPending(head.Time) || m.New != 0 {
			pend = "PENDING"
		}
		s := statuses[a.Symbol]
		t.Logf("%-7s onchain=%.12f api=%.12f rel=%.1e fee=%s paused(t/w)=%v/%v history=%v %s api(new=%v at=%s reason=%q) period=%s winddown=%v",
			a.Symbol, onchain, m.Current, rel, st.FeePerPeriod, st.TokenPaused, st.WrapperPaused, st.HasHistory, pend,
			m.New, m.Activation.Format(time.RFC3339), m.Reason, s.CurrentPeriod, s.WindDown())
	}
	t.Logf("max relative on-chain vs API difference: %.2e", maxRel)
}
