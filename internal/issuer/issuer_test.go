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
