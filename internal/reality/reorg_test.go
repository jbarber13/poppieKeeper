package reality

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/state"
)

// A reorg rewind (state.Rewind) undoes exactly the book changes of the
// logs after the rewind point; the rescan re-applies the canonical ones,
// and a log already applied is never applied twice.
func TestRewindUndoesAndRescanReapplies(t *testing.T) {
	e := newEnv(t)
	at := func(n uint64) issuer.Block { return issuer.Block{Number: n, Hash: common.Hash{byte(n)}, Time: eff} }
	create := created(950)
	update := actionLog(TopicActionUpdated, common.Hash{1}, 960, eff, eff, StatusValid)
	update.Data = actionData(eff, 0, StatusValid, 10000, 20000)
	replaced := types.Log{Address: soxxTok, BlockNumber: 965, TxHash: common.Hash{0x65},
		Topics: []common.Hash{TopicRegistryReplaced, common.BytesToHash(registry.Bytes()), common.BytesToHash(common.Address{9}.Bytes())}}
	unseen := actionLog(TopicActionUpdated, common.Hash{2}, 966, eff, eff, StatusValid)

	e.reg.Apply(e.st, []types.Log{create}, at(955))
	e.st.Checkpoint(1000)
	before := e.st.Clone().Reality
	al := e.reg.Apply(e.st, []types.Log{update, replaced, unseen}, at(970))
	require.Equal(t, []string{string(NoticeActionChanged), string(NoticeTrip)}, codes(al))
	require.Equal(t, uint64(20000), e.st.Reality.Actions[common.Hash{1}].ToBps)
	require.Len(t, e.st.Reality.Trips, 1)

	// Replaying a batch already applied (cursor moved back by hand) is a
	// no-op: deduped by (tx hash, log index).
	e.st.Follower = state.Cursor{Number: 955, Hash: common.Hash{955 % 256}}
	require.Empty(t, e.reg.Apply(e.st, []types.Log{update, replaced, unseen}, at(970)))
	require.Len(t, e.st.Reality.Trips, 1)

	// Rewind to 955: the update, the trip and the new action are undone.
	e.st.Follower = state.Cursor{Number: 970, Hash: at(970).Hash}
	require.Equal(t, 3, e.st.Rewind(state.Cursor{Number: 955, Hash: at(955).Hash}))
	require.Equal(t, before.Actions, e.st.Reality.Actions)
	require.Empty(t, e.st.Reality.Trips)
	require.Empty(t, e.st.Reality.Journal, "the creation is at the checkpoint: trimmed, not undone")
	require.Equal(t, uint64(955), e.st.Follower.Number)

	// The rescan on the new chain has only the update: applied again.
	al = e.reg.Apply(e.st, []types.Log{update}, at(972))
	require.Equal(t, []string{string(NoticeActionChanged)}, codes(al))
	require.Equal(t, uint64(20000), e.st.Reality.Actions[common.Hash{1}].ToBps)
	require.NotContains(t, e.st.Reality.Actions, common.Hash{2})
	require.Empty(t, e.st.Reality.Trips)
}

// Checkpoints are spaced depth/16 apart and reach at least depth behind the
// cursor; the journal keeps what a rewind to the oldest one needs.
func TestCheckpointsAndJournalWindow(t *testing.T) {
	st := state.New("arbitrum-c", state.Init{})
	for n := uint64(100); n <= 1000; n += 5 {
		st.Reality.Journal = append(st.Reality.Journal, state.RealityUndo{Block: n, Tx: common.Hash{byte(n)}})
		st.Follower = state.Cursor{Number: n, Hash: common.Hash{1}}
		st.Checkpoint(160)
	}
	cps := st.Checkpoints
	require.LessOrEqual(t, cps[0].Number+160, uint64(1000), "the oldest is at least depth behind")
	require.Greater(t, cps[1].Number+160, uint64(1000), "and the only one that is")
	for i := 1; i < len(cps); i++ {
		require.GreaterOrEqual(t, cps[i].Number-cps[i-1].Number, uint64(10))
	}
	require.Greater(t, st.Reality.Journal[0].Block, cps[0].Number)
	require.Equal(t, cps[0].Number+5, st.Reality.Journal[0].Block)

	// Rewinding drops the newer checkpoints; no hash: nothing recorded.
	st.Rewind(cps[1])
	require.Equal(t, cps[:2], st.Checkpoints)
	empty := state.New("arbitrum-c", state.Init{})
	empty.Checkpoint(160)
	require.Empty(t, empty.Checkpoints)
}
