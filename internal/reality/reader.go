package reality

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gfx-labs/ghost/abi"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/issuer"
)

var (
	sigUIMultiplier   = abi.SIG("uiMultiplier")
	sigPaused         = abi.SIG("paused")
	sigRebaseIndex    = abi.SIG("rebaseIndex")
	sigImplementation = abi.SIG("implementation")
	// actionOracle() (0x7b377df0) and isDelisted() (0x4ad09aa5): verified RWAToken, RE-20.
	selActionRegistry = []byte{0x7b, 0x37, 0x7d, 0xf0}
	selIsDelisted     = []byte{0x4a, 0xd0, 0x9a, 0xa5}
	// supportsInterface(0xa60bf13d): ERC-8056 IScaledUIAmount.
	callSupportsScaledUI = append([]byte{0x01, 0xff, 0xc9, 0xa7, 0xa6, 0x0b, 0xf1, 0x3d}, make([]byte, 28)...)
	// One is 1e18 (uiMultiplier and rebaseIndex scale).
	One = uint256.NewInt(1_000_000_000_000_000_000)
)

// TokenState is one rToken at a block.
type TokenState struct {
	UIMultiplier *uint256.Int
	Paused       bool
	// RebaseIndex is 1e18 since the 2026-10-17 upgrade (RE-3).
	RebaseIndex *uint256.Int
	// ScaledUI: ERC-165 reports IScaledUIAmount.
	ScaledUI bool
	Registry common.Address
	// Delisted: isDelisted() (RE-18, RE-20).
	Delisted bool
}

// Snapshot is one cycle's reads at the pinned block.
type Snapshot struct {
	// Implementation is beacon.implementation(); ImplErr is set if it failed.
	Implementation common.Address
	ImplErr        error
	States         map[common.Address]TokenState
	Errs           map[common.Address]error
}

const callsPerToken = 6

// read reads the beacon and tokens at the pinned block. A failed or
// undecodable call fails only that token; only an RPC failure is an error.
func read(ctx context.Context, c issuer.Caller, beacon common.Address, tokens []common.Address, at issuer.Block) (Snapshot, error) {
	calls := []multicall.Call3{call(beacon, sigImplementation.Fn())}
	for _, t := range tokens {
		calls = append(calls,
			call(t, sigUIMultiplier.Fn()),
			call(t, sigPaused.Fn()),
			call(t, sigRebaseIndex.Fn()),
			call(t, callSupportsScaledUI),
			call(t, selActionRegistry),
			call(t, selIsDelisted),
		)
	}
	res, err := c.Aggregate(ctx, calls, at)
	if err != nil {
		return Snapshot{}, fmt.Errorf("reality multicall: %w", err)
	}
	if len(res) != len(calls) {
		return Snapshot{}, fmt.Errorf("reality multicall: %d results for %d calls", len(res), len(calls))
	}
	snap := Snapshot{States: map[common.Address]TokenState{}, Errs: map[common.Address]error{}}
	if w, err := word(res[0], "beacon.implementation"); err != nil {
		snap.ImplErr = err
	} else {
		snap.Implementation = common.BytesToAddress(w.Bytes())
	}
	for i, t := range tokens {
		st, err := decodeState(res[1+i*callsPerToken : 1+(i+1)*callsPerToken])
		if err != nil {
			snap.Errs[t] = err
			continue
		}
		snap.States[t] = st
	}
	return snap, nil
}

func decodeState(rs []*multicall.CallResult) (TokenState, error) {
	var st TokenState
	var err error
	if st.UIMultiplier, err = word(rs[0], "uiMultiplier"); err != nil {
		return st, err
	}
	p, err := word(rs[1], "paused")
	if err != nil {
		return st, err
	}
	st.Paused = !p.IsZero()
	if st.RebaseIndex, err = word(rs[2], "rebaseIndex"); err != nil {
		return st, err
	}
	// A revert reads as "not supported", which the gate rejects.
	if rs[3].Success {
		if v, err := word(rs[3], "supportsInterface"); err == nil {
			st.ScaledUI = !v.IsZero()
		}
	}
	reg, err := word(rs[4], "actionRegistry")
	if err != nil {
		return st, err
	}
	st.Registry = common.BytesToAddress(reg.Bytes())
	// The reviewed implementation has isDelisted(); a revert fails the token.
	d, err := word(rs[5], "isDelisted")
	if err != nil {
		return st, err
	}
	st.Delisted = !d.IsZero()
	if st.UIMultiplier.IsZero() {
		return st, fmt.Errorf("zero uiMultiplier")
	}
	return st, nil
}

func call(target common.Address, data []byte) multicall.Call3 {
	return multicall.Call3{Target: target, AllowFailure: true, Data: data}
}

func word(r *multicall.CallResult, name string) (*uint256.Int, error) {
	if r == nil || !r.Success {
		return nil, fmt.Errorf("%s reverted", name)
	}
	v, err := abi.NewDecoder(r.Data).Uint256()
	if err != nil {
		return nil, fmt.Errorf("%s: decode: %w", name, err)
	}
	return v, nil
}
