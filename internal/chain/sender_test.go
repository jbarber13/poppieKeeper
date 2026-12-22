package chain

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFeesWithinCaps(t *testing.T) {
	gwei := func(v int64) *big.Int { return big.NewInt(v * 1e9) }
	for _, tc := range []struct {
		name           string
		base, tip, max *big.Int
		wantCap        *big.Int
		wantErr        string
	}{
		{"2x base plus tip", big.NewInt(10_000_000), big.NewInt(1000), gwei(1), big.NewInt(20_001_000), ""},
		{"zero tip (Arbitrum)", big.NewInt(10_000_000), big.NewInt(0), gwei(1), big.NewInt(20_000_000), ""},
		{"clamped to the cap", gwei(3), gwei(1), gwei(5), gwei(5), ""},
		{"base plus tip equal to the cap", gwei(4), gwei(1), gwei(5), gwei(5), ""},
		{"base plus tip above the cap", gwei(5), gwei(1), gwei(5), nil, "above max fee per gas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			feeCap, err := Fees(tc.base, tc.tip, tc.max)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCap, feeCap)

		})
	}
}

func TestGasLimitBufferAndCap(t *testing.T) {
	g, err := GasLimit(100_000, 5000, 10_000_000)
	require.NoError(t, err)
	require.EqualValues(t, 150_000, g)
	g, err = GasLimit(8_000_000, 5000, 10_000_000)
	require.NoError(t, err)
	require.EqualValues(t, 10_000_000, g, "buffer clamped to the cap")
	_, err = GasLimit(10_000_001, 5000, 10_000_000)
	require.ErrorContains(t, err, "above cap")
}
