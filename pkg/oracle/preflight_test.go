package oracle

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
)

func mkState(lastPrice int64, cbBps, cumBps uint64) AssetState {
	return AssetState{
		Configured:              true,
		CircuitBreakerThreshold: cbBps,
		CumulativeDeviationCap:  cumBps,
		LastPrice:               uint256.NewInt(uint64(lastPrice)),
		AnchorPrice:             uint256.NewInt(uint64(lastPrice)), // anchor == last for simple tests
	}
}

func TestCheckGuards_PerPush(t *testing.T) {
	tests := []struct {
		name   string
		state  AssetState
		new    *uint256.Int
		wantOK bool
		wantPP uint64 // per-push deviation bps
	}{
		{
			name:   "uninitialized price always passes",
			state:  mkState(0, 500, 0),
			new:    uint256.NewInt(1000),
			wantOK: true,
		},
		{
			name:   "within threshold passes",
			state:  mkState(10000, 500, 0),
			new:    uint256.NewInt(10400),
			wantOK: true,
			wantPP: 400,
		},
		{
			name:   "exactly at threshold passes",
			state:  mkState(10000, 500, 0),
			new:    uint256.NewInt(10500),
			wantOK: true,
			wantPP: 500,
		},
		{
			name:   "over threshold blocked",
			state:  mkState(10000, 500, 0),
			new:    uint256.NewInt(10501),
			wantOK: false,
			wantPP: 501,
		},
		{
			name:   "downward move over threshold blocked",
			state:  mkState(10000, 500, 0),
			new:    uint256.NewInt(9400),
			wantOK: false,
			wantPP: 600,
		},
		{
			name:   "zero threshold disables breaker",
			state:  mkState(10000, 0, 0),
			new:    uint256.NewInt(99999999),
			wantOK: true,
		},
		{
			name:   "truncation matches solidity integer division",
			state:  mkState(30000, 500, 0),
			new:    uint256.NewInt(30100),
			wantOK: true,
			wantPP: 33,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pf := CheckGuards(tt.state, tt.new)
			assert.Equal(t, tt.wantOK, pf.OK, "ok")
			assert.Equal(t, tt.wantPP, pf.PerPushDeviationBps, "per-push deviation")
		})
	}
}

func TestCheckGuards_Cumulative(t *testing.T) {
	// anchor at 10000, last also 10000, cumulative cap 500 bps
	s := AssetState{
		Configured:              true,
		CircuitBreakerThreshold: 10000, // wide per-push (100%)
		CumulativeDeviationCap:  500,   // tight cumulative (5%)
		LastPrice:               uint256.NewInt(10000),
		AnchorPrice:             uint256.NewInt(10000),
	}

	// within cumulative cap
	pf := CheckGuards(s, uint256.NewInt(10400))
	assert.True(t, pf.OK)
	assert.Equal(t, uint64(400), pf.CumulativeDeviationBps)

	// over cumulative cap
	pf = CheckGuards(s, uint256.NewInt(10600))
	assert.False(t, pf.OK)
	assert.Equal(t, "cumulative deviation", pf.Reason)
	assert.Equal(t, uint64(600), pf.CumulativeDeviationBps)
}

func TestCheckGuards_NilFields(t *testing.T) {
	pf := CheckGuards(AssetState{}, uint256.NewInt(100))
	assert.True(t, pf.OK)
}
