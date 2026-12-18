package issuer

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

type named string

func (n named) Name() string                                                    { return string(n) }
func (named) Filter() Filter                                                    { return Filter{} }
func (named) Apply(*state.State, []types.Log, Block) []Alert                    { return nil }
func (named) Read(context.Context, Caller, []profile.Asset, Block) (any, error) { return nil, nil }
func (named) Gate(GateInput) Verdict                                            { return Verdict{} }

func TestRegistry(t *testing.T) {
	_, err := NewRegistry(named("reality"), named("reality"))
	require.ErrorContains(t, err, "twice")
	r, err := NewRegistry(named("reality"))
	require.NoError(t, err)
	is, ok := r.For(profile.Asset{Issuer: "reality"})
	require.True(t, ok)
	require.Equal(t, "reality", is.Name())
	_, ok = r.For(profile.Asset{Issuer: "backed"})
	require.False(t, ok)
	require.NoError(t, r.Check([]profile.Asset{{Label: "a", Issuer: "reality"}}))
	require.ErrorContains(t, r.Check([]profile.Asset{{Label: "b", Issuer: "backed"}}), "asset b")
	require.Len(t, r.All(), 1)
}

// seen records the follower cursor each Apply saw.
type seen struct {
	named
	at *[]uint64
}

func (s seen) Apply(st *state.State, _ []types.Log, _ Block) []Alert {
	*s.at = append(*s.at, st.Follower.Number)
	return []Alert{{Code: string(s.named)}}
}

// One cursor: every issuer applies a batch against the same cursor, which
// advances once after all of them, and never backwards.
func TestRegistryApplyAdvancesTheOneCursor(t *testing.T) {
	var at []uint64
	r, err := NewRegistry(seen{"a", &at}, seen{"b", &at})
	require.NoError(t, err)
	st := state.New("p", state.Init{})
	st.Follower = state.Cursor{Number: 10}
	al := r.Apply(st, nil, Block{Number: 20, Hash: [32]byte{2}})
	require.Equal(t, []uint64{10, 10}, at)
	require.Len(t, al, 2)
	require.Equal(t, state.Cursor{Number: 20, Hash: [32]byte{2}}, st.Follower)
	r.Apply(st, nil, Block{Number: 15})
	require.Equal(t, uint64(20), st.Follower.Number)
}
