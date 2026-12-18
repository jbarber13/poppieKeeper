// Package reality reads Reality (Bitget) rTokens for the v2 keeper:
// token state at a pinned block, the shared beacon's implementation, and
// the on-chain action registry's events (poppieOracle
// docs/issuerResearch/Reality.md, RE-1 to RE-12).
//
// The token itself is the oracle base: ERC-8056 with static raw balances,
// so price per token = equity price x uiMultiplier() / 1e18. uiMultiplier
// carries splits only and changes in one step when the admin Safe
// executes a registry action (newUIMultiplier == uiMultiplier and
// effectiveAt == 0 always). Dividends never touch it.
//
// Only the token implementation is verified (RWAToken, RE-20); the beacon,
// registry, manager and RFQ contracts are not (rechecked 2026-12-11, RE-21).
// Registry selectors and event layouts come from simulation on a fork and
// from real logs (testdata/reality), cross-checked against the token source.
package reality

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gfx-labs/ghost/abi"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// InterfaceScaledUI is ERC-8056 IScaledUIAmount (ERC-165 id).
const InterfaceScaledUI = 0xa60bf13d

var (
	sigUIMultiplier   = abi.SIG("uiMultiplier")
	sigPaused         = abi.SIG("paused")
	sigRebaseIndex    = abi.SIG("rebaseIndex")
	sigImplementation = abi.SIG("implementation")
	// actionOracle() (0x7b377df0): verified RWAToken source, RE-20.
	selActionRegistry = []byte{0x7b, 0x37, 0x7d, 0xf0}
	// isDelisted() (0x4ad09aa5): verified RWAToken source, RE-20.
	selIsDelisted = []byte{0x4a, 0xd0, 0x9a, 0xa5}
	// supportsInterface(bytes4)
	selSupportsInterface = []byte{0x01, 0xff, 0xc9, 0xa7}
	// One is 1e18 (uiMultiplier and rebaseIndex scale).
	One = uint256.NewInt(1_000_000_000_000_000_000)
)

// State is one rToken at a block.
type State struct {
	UIMultiplier *uint256.Int
	Paused       bool
	// RebaseIndex is the legacy rebasing index; 1e18 since the 2026-10-17
	// upgrade (RE-3). Any other value means balances are no longer static.
	RebaseIndex *uint256.Int
	// ScaledUI: ERC-165 reports IScaledUIAmount (0xa60bf13d).
	ScaledUI bool
	// Registry is the token's action registry (actionRegistry()).
	Registry common.Address
	// Delisted: isDelisted() (RE-18, RE-20). A delisted token keeps its
	// balances but is worthless; the flag is reversible (relist()) and
	// blocks no transfers.
	Delisted bool
}

// Snapshot is one run's reads at a pinned block.
type Snapshot struct {
	// Implementation is beacon.implementation(); zero with ImplErr set if
	// the call failed.
	Implementation common.Address
	ImplErr        error
	States         map[common.Address]State
	Errs           map[common.Address]error
}

// SnapshotReader reads the beacon and tokens at a block (Reader; fakes in
// tests).
type SnapshotReader interface {
	Read(ctx context.Context, beacon common.Address, tokens []common.Address, block *big.Int) (Snapshot, error)
}

// Reader batch-reads rTokens and the beacon through Multicall3.
type Reader struct {
	client    evm.Client
	multicall common.Address
	MaxCalls  int // per multicall (default 400)
}

func NewReader(client evm.Client, multicallAddr common.Address) *Reader {
	return &Reader{client: client, multicall: multicallAddr, MaxCalls: 400}
}

const callsPerToken = 6

// Read reads the beacon and every token at block. A failed or undecodable
// call fails only that token; only an RPC failure returns an error.
func (r *Reader) Read(ctx context.Context, beacon common.Address, tokens []common.Address, block *big.Int) (Snapshot, error) {
	iface := make([]byte, 0, 36)
	iface = append(iface, selSupportsInterface...)
	iface = append(iface, 0xa6, 0x0b, 0xf1, 0x3d)
	iface = append(iface, make([]byte, 28)...)
	calls := []multicall.Call3{call(beacon, sigImplementation.Fn())}
	for _, t := range tokens {
		calls = append(calls,
			call(t, sigUIMultiplier.Fn()),
			call(t, sigPaused.Fn()),
			call(t, sigRebaseIndex.Fn()),
			call(t, iface),
			call(t, selActionRegistry),
			call(t, selIsDelisted),
		)
	}
	res, err := r.aggregate(ctx, calls, block)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{States: map[common.Address]State{}, Errs: map[common.Address]error{}}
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

func decodeState(rs []*multicall.CallResult) (State, error) {
	var st State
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
	// supportsInterface may revert on a non-ERC-165 implementation: that
	// reads as "not supported", which the gate rejects.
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
	// The reviewed implementation has isDelisted(); a revert fails the
	// token (issuer_read_failed pages) rather than reading as listed.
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
	if !r.Success {
		return nil, fmt.Errorf("%s reverted", name)
	}
	v, err := abi.NewDecoder(r.Data).Uint256()
	if err != nil {
		return nil, fmt.Errorf("%s: decode: %w", name, err)
	}
	return v, nil
}

// aggregate mirrors pkg/xstocks: chunked Multicall3 aggregate3 at block.
func (r *Reader) aggregate(ctx context.Context, calls []multicall.Call3, block *big.Int) ([]*multicall.CallResult, error) {
	max := r.MaxCalls
	if max <= 0 {
		max = 400
	}
	out := make([]*multicall.CallResult, 0, len(calls))
	for start := 0; start < len(calls); start += max {
		end := min(start+max, len(calls))
		raw, err := r.client.CallContract(ctx, ethereum.CallMsg{To: &r.multicall, Data: multicall.EncodeAggregate3(calls[start:end])}, block)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("reality multicall: %w", err))
		}
		res, err := multicall.DecodeResult(raw)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, false, fmt.Errorf("reality multicall decode: %w", err))
		}
		if len(res) != end-start {
			return nil, perrors.Newf(perrors.KindRPC, false, "reality multicall: %d results for %d calls", len(res), end-start)
		}
		out = append(out, res...)
	}
	return out, nil
}
