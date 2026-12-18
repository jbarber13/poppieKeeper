// Package xstocks reads xStocks (Backed) multiplier state on-chain and from
// Backed's public API, for the v2 keeper's multiplier gate.
//
// The priced asset is the V2 wrapper. One wrapper share is one token share
// unit, so price per wrapper share = stock price x wrapper.convertToAssets(1e18)
// / 1e18, which equals the token's getCurrentMultiplier() (fee accrual
// included, no transfer needed). Both are read at one pinned block.
package xstocks

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gfx-labs/ghost/abi"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
)

var (
	sigConvertToAssets   = abi.SIG("convertToAssets", abi.UINT256)
	sigIsPaused          = abi.SIG("isPaused")
	sigGetCurrentMult    = abi.SIG("getCurrentMultiplier")
	sigNewMultiplier     = abi.SIG("newMultiplier")
	sigNewActivationTime = abi.SIG("newMultiplierActivationTime")
	sigFeePerPeriod      = abi.SIG("feePerPeriod")
	sigUpdatesLength     = abi.SIG("multiplierUpdatesLength")
)

// State is one asset's multiplier state at a block.
type State struct {
	// WrapperRate is wrapper.convertToAssets(1e18): token units per
	// wrapper share, 18 dp. This is the multiplier the keeper prices with.
	WrapperRate *uint256.Int
	// Current is token.getCurrentMultiplier() (fee accrual included).
	Current *uint256.Int
	// Pending is newMultiplier when ActivationTime is in the future.
	Pending        *uint256.Int
	ActivationTime uint64 // newMultiplierActivationTime; 0 = none
	FeePerPeriod   *uint256.Int
	TokenPaused    bool
	WrapperPaused  bool
	// HasHistory is false on the older token implementation
	// (0xd865…e22e on Arbitrum), which has no multiplierUpdates array and
	// emits no MultiplierScheduled events (KEEP-5). The gates do not use
	// it: schedules are polled through newMultiplierActivationTime, which
	// both implementations expose.
	HasHistory bool
}

// HasPending reports a scheduled change not yet active at blockTime.
func (s State) HasPending(blockTime uint64) bool {
	return s.ActivationTime > blockTime
}

// Reader batch-reads xStocks state through Multicall3 at a pinned block.
type Reader struct {
	client    evm.Client
	multicall common.Address
	// MaxCalls caps calls per multicall (default 400).
	MaxCalls int
}

func NewReader(client evm.Client, multicallAddr common.Address) *Reader {
	return &Reader{client: client, multicall: multicallAddr, MaxCalls: 400}
}

const callsPerAsset = 8

var oneE18 = uint256.NewInt(1_000_000_000_000_000_000)

// Read returns state for every asset it could read. A failed or
// undecodable call fails only that asset (errs), never the batch; only an
// RPC failure of the multicall itself returns an error.
func (r *Reader) Read(ctx context.Context, assets []chains.Asset, block *big.Int) (map[common.Address]State, map[common.Address]error, error) {
	calls := make([]multicall.Call3, 0, len(assets)*callsPerAsset)
	for _, a := range assets {
		conv := new(abi.Builder)
		conv.Uint256(oneE18)
		calls = append(calls,
			call(a.Address, conv.Finish(sigConvertToAssets.Fn())),
			call(a.Address, sigIsPaused.Fn()),
			call(a.Token, sigGetCurrentMult.Fn()),
			call(a.Token, sigNewMultiplier.Fn()),
			call(a.Token, sigNewActivationTime.Fn()),
			call(a.Token, sigFeePerPeriod.Fn()),
			call(a.Token, sigIsPaused.Fn()),
			call(a.Token, sigUpdatesLength.Fn()),
		)
	}
	res, err := r.aggregate(ctx, calls, block)
	if err != nil {
		return nil, nil, err
	}

	states := make(map[common.Address]State, len(assets))
	errs := map[common.Address]error{}
	for i, a := range assets {
		st, err := decodeState(res[i*callsPerAsset : (i+1)*callsPerAsset])
		if err != nil {
			errs[a.Address] = fmt.Errorf("%s: %w", a.Label, err)
			continue
		}
		states[a.Address] = st
	}
	return states, errs, nil
}

func call(target common.Address, data []byte) multicall.Call3 {
	return multicall.Call3{Target: target, AllowFailure: true, Data: data}
}

func (r *Reader) aggregate(ctx context.Context, calls []multicall.Call3, block *big.Int) ([]*multicall.CallResult, error) {
	max := r.MaxCalls
	if max <= 0 {
		max = 400
	}
	out := make([]*multicall.CallResult, 0, len(calls))
	for start := 0; start < len(calls); start += max {
		end := min(start+max, len(calls))
		raw, err := r.client.CallContract(ctx, ethereum.CallMsg{
			To:   &r.multicall,
			Data: multicall.EncodeAggregate3(calls[start:end]),
		}, block)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("xstocks multicall: %w", err))
		}
		res, err := multicall.DecodeResult(raw)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, false, fmt.Errorf("xstocks multicall decode: %w", err))
		}
		if len(res) != end-start {
			return nil, perrors.Newf(perrors.KindRPC, false, "xstocks multicall: %d results for %d calls", len(res), end-start)
		}
		out = append(out, res...)
	}
	return out, nil
}

func word(r *multicall.CallResult, name string) (*uint256.Int, error) {
	if !r.Success {
		return nil, fmt.Errorf("%s reverted", name)
	}
	v, err := abi.NewDecoder(r.Data).Uint256()
	if err != nil {
		return nil, fmt.Errorf("%s: decode: %w", name, err)
	}
	return v, nil
}

func decodeState(rs []*multicall.CallResult) (State, error) {
	var st State
	var err error
	if st.WrapperRate, err = word(rs[0], "wrapper.convertToAssets"); err != nil {
		return st, err
	}
	wp, err := word(rs[1], "wrapper.isPaused")
	if err != nil {
		return st, err
	}
	st.WrapperPaused = !wp.IsZero()
	if st.Current, err = word(rs[2], "token.getCurrentMultiplier"); err != nil {
		return st, err
	}
	nm, err := word(rs[3], "token.newMultiplier")
	if err != nil {
		return st, err
	}
	at, err := word(rs[4], "token.newMultiplierActivationTime")
	if err != nil {
		return st, err
	}
	st.ActivationTime = at.Uint64()
	st.Pending = nm
	if st.FeePerPeriod, err = word(rs[5], "token.feePerPeriod"); err != nil {
		return st, err
	}
	tp, err := word(rs[6], "token.isPaused")
	if err != nil {
		return st, err
	}
	st.TokenPaused = !tp.IsZero()
	st.HasHistory = rs[7].Success // multiplierUpdatesLength exists only on the newer implementation
	if st.WrapperRate.IsZero() || st.Current.IsZero() {
		return st, fmt.Errorf("zero multiplier (wrapper %s, token %s)", st.WrapperRate, st.Current)
	}
	return st, nil
}
