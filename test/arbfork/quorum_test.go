package arbfork

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// TestReadQuorum (K-71): three read endpoints. One that lies about every
// eth_call is outvoted (the push lands, rpc_dissent pages once); with two
// lying differently the cycle fails rpc_no_quorum and nothing is pushed.
func TestReadQuorum(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL", "rSPY"), harnessOpts{quorum: true})
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)
	require.Equal(t, []string{decide.CodeBootstrapped}, h.logs.pages(), h.logs.String())

	h.replicas[1].mu.Lock()
	h.replicas[1].lie = 1
	h.replicas[1].mu.Unlock()
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)
	require.Equal(t, []string{decide.CodeRPCDissent}, h.logs.pages(), h.logs.String())

	h.replicas[0].mu.Lock()
	h.replicas[0].lie = 2
	h.replicas[0].mu.Unlock()
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, []string{decide.CodeRPCNoQuorum}, h.logs.pages(), h.logs.String())
}
