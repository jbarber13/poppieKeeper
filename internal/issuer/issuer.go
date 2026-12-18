// Package issuer is the per-issuer multiplier source. An issuer declares the
// logs it needs, folds them into its slice of state, reads its snapshot at a
// pinned block, and gates one name purely from snapshot, state and time.
package issuer

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// Block is a pinned block.
type Block struct {
	Number uint64
	Hash   common.Hash
	Time   time.Time
}

// Caller runs Multicall3 aggregate3 at a pinned block (by hash). An error is
// an RPC failure; a reverted call is a result with Success false.
type Caller interface {
	Aggregate(ctx context.Context, calls []multicall.Call3, at Block) ([]*multicall.CallResult, error)
}

// Filter is the logs an issuer needs: any of Topics emitted by any of Addresses.
type Filter struct {
	Addresses []common.Address
	Topics    []common.Hash
}

// Alert is a non-blocking alert. Its class comes from the code table.
type Alert struct {
	Code   string
	Asset  string // label, or a contract address when no name applies
	Detail string
}

// GateInput is one name at gate time.
type GateInput struct {
	Asset    profile.Asset
	Snapshot any          // this issuer's Read result
	State    *state.State // read only
	// Oracle values for the name.
	LastPrice  *uint256.Int
	BreakerBps uint64
	// Equity is the primary stock price (18 dp).
	Equity *uint256.Int
	Block  Block
	Now    time.Time
}

// Verdict is a multiplier-gate result.
type Verdict struct {
	Pass       bool
	Code       string
	Detail     string
	Multiplier *uint256.Int // on Pass
	Explained  string       // an accepted multiplier change
	Alerts     []Alert
	// Change applies to state whatever happens to the push.
	Change func(*state.State)
	// OnPush applies to state once the push lands.
	OnPush func(*state.State)
}

// Issuer is one token issuer.
type Issuer interface {
	Name() string
	Filter() Filter
	// Apply folds logs after st.Follower up to and including block to into
	// st. It does not move st.Follower.
	Apply(st *state.State, logs []types.Log, to Block) []Alert
	// Read reads the issuer's snapshot for assets at a pinned block.
	Read(ctx context.Context, c Caller, assets []profile.Asset, at Block) (any, error)
	Gate(in GateInput) Verdict
}

// Registry maps profile issuer names to issuers.
type Registry struct {
	byName map[string]Issuer
	order  []Issuer
}

// NewRegistry builds a registry; duplicate names are an error.
func NewRegistry(issuers ...Issuer) (*Registry, error) {
	r := &Registry{byName: map[string]Issuer{}}
	for _, is := range issuers {
		if _, dup := r.byName[is.Name()]; dup {
			return nil, fmt.Errorf("issuer %q registered twice", is.Name())
		}
		r.byName[is.Name()] = is
		r.order = append(r.order, is)
	}
	return r, nil
}

// For returns the issuer that prices a.
func (r *Registry) For(a profile.Asset) (Issuer, bool) {
	is, ok := r.byName[a.Issuer]
	return is, ok
}

// All returns the issuers in registration order.
func (r *Registry) All() []Issuer { return append([]Issuer(nil), r.order...) }

// Apply folds one follower batch into every issuer, then advances the
// follower cursor to to.
func (r *Registry) Apply(st *state.State, logs []types.Log, to Block) []Alert {
	var out []Alert
	for _, is := range r.order {
		out = append(out, is.Apply(st, logs, to)...)
	}
	if to.Number > st.Follower.Number {
		st.Follower = state.Cursor{Number: to.Number, Hash: to.Hash}
	}
	return out
}

// Check fails if any asset has no registered issuer.
func (r *Registry) Check(assets []profile.Asset) error {
	for _, a := range assets {
		if _, ok := r.byName[a.Issuer]; !ok {
			return fmt.Errorf("asset %s: issuer %q not registered", a.Label, a.Issuer)
		}
	}
	return nil
}
