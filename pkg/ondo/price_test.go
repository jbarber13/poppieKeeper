package ondo

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/hermes"
)

func u(s string) *uint256.Int { return uint256.MustFromDecimal(s) }

func TestComputePrice(t *testing.T) {
	tests := []struct {
		name       string
		price      *uint256.Int
		expo       int32
		multiplier *uint256.Int
		want       *uint256.Int
		wantErr    bool
	}{
		{
			// NVDA at $184.12345678 (expo -8), 1.05 shares per token:
			// 184.12345678 * 1.05 = 193.329629619
			name:       "typical equity with GM multiplier",
			price:      u("18412345678"),
			expo:       -8,
			multiplier: u("1050000000000000000"),
			want:       u("193329629619000000000"),
		},
		{
			// $175.23 with multiplier 1.0 — matches the contract's doc
			// example: 175_230000000000000000.
			name:       "identity multiplier",
			price:      u("17523000000"),
			expo:       -8,
			multiplier: u("1000000000000000000"),
			want:       u("175230000000000000000"),
		},
		{
			name:       "positive exponent",
			price:      u("5"),
			expo:       2, // 500 dollars
			multiplier: u("1000000000000000000"),
			want:       u("500000000000000000000"),
		},
		{
			name:       "exponent below -18 divides",
			price:      u("123456789000000000000000000"), // 1.23456789e8 at expo -20
			expo:       -20,
			multiplier: u("1000000000000000000"),
			want:       u("1234567890000000000000000"),
		},
		{
			name:       "zero price rejected",
			price:      uint256.NewInt(0),
			expo:       -8,
			multiplier: u("1000000000000000000"),
			wantErr:    true,
		},
		{
			name:       "zero multiplier rejected",
			price:      u("18412345678"),
			expo:       -8,
			multiplier: uint256.NewInt(0),
			wantErr:    true,
		},
		{
			name:       "overflow rejected",
			price:      new(uint256.Int).Lsh(uint256.NewInt(1), 250),
			expo:       0,
			multiplier: u("1000000000000000000"),
			wantErr:    true,
		},
		{
			name:       "rounds to zero rejected",
			price:      u("1"),
			expo:       -30,
			multiplier: u("1000000000000000000"),
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ComputePrice(hermes.PriceUpdate{
				FeedID: "test",
				Price:  tt.price,
				Expo:   tt.expo,
			}, tt.multiplier)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want.Dec(), got.Dec())
		})
	}
}

func TestComputePriceFitsInt256(t *testing.T) {
	// A price that fits uint256 but not int256 must be rejected: the
	// contract stores int256.
	huge := new(uint256.Int).Lsh(uint256.NewInt(1), 255)
	_, err := ComputePrice(hermes.PriceUpdate{
		FeedID: "test",
		Price:  huge,
		Expo:   -18,
	}, u("1000000000000000000"))
	require.Error(t, err)
}
