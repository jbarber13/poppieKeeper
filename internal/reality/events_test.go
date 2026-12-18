package reality

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

var (
	registry = common.HexToAddress("0xd01f8AA971A3f4d13d52299bDD30225B1D7F40F1")
	beacon   = common.HexToAddress("0x9a570740FaF9C77255e389a7BcCB7D460A5f4948")
	rSOXX    = common.HexToAddress("0x8E4Ad4Ee23d909AEfcC50A93fF367C36881C6fc0")
	rHON     = common.HexToAddress("0x57336a3faa727ba1de52efd80b1f628342397b0f")
	soxxID   = common.HexToHash("0x077fabc3608719f0def5393d21fac276c60f762fca6cfc2b34283213f56c3a96")
)

// fixture loads eth_getLogs-shaped logs from testdata/reality.
func fixture(t *testing.T, name string) []types.Log {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/reality/" + name)
	require.NoError(t, err)
	var f struct {
		Logs []struct {
			Address     common.Address `json:"address"`
			Topics      []common.Hash  `json:"topics"`
			Data        hexutil.Bytes  `json:"data"`
			BlockNumber hexutil.Uint64 `json:"blockNumber"`
			TxHash      common.Hash    `json:"transactionHash"`
			LogIndex    hexutil.Uint   `json:"logIndex"`
		} `json:"logs"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	out := make([]types.Log, len(f.Logs))
	for i, l := range f.Logs {
		// The recorded logs carry no blockTimestamp; the follower fills it
		// from the block header, so give each a stand-in.
		out[i] = types.Log{Address: l.Address, Topics: l.Topics, Data: l.Data, BlockNumber: uint64(l.BlockNumber), TxHash: l.TxHash, Index: uint(l.LogIndex),
			BlockTimestamp: fixtureTime}
	}
	return out
}

const fixtureTime = 1_790_000_000

func decodeAll(t *testing.T, logs []types.Log) []Event {
	t.Helper()
	var out []Event
	for _, l := range logs {
		ev, ok, err := Decode(l)
		require.True(t, ok, "topic %s", l.Topics[0])
		require.NoError(t, err)
		out = append(out, ev)
	}
	return out
}

func TestDecodeRegistryFixture(t *testing.T) {
	evs := decodeAll(t, fixture(t, "registry_logs.json"))
	require.Len(t, evs, 10)
	byID := map[common.Hash][]Event{}
	kinds := map[Kind]int{}
	for _, e := range evs {
		require.Equal(t, registry, e.Emitter)
		byID[e.Action.ID] = append(byID[e.Action.ID], e)
		if e.Type == EventActionCreated {
			kinds[e.Action.Kind]++
		}
	}
	require.Equal(t, map[Kind]int{KindRebase: 4, KindDistribution: 1, KindNameChange: 1}, kinds)

	// rSOXX 3:1 (RE-5): created 2026-11-02, effective 11-05 07:00 UTC,
	// executed 08:30 UTC.
	soxx := byID[soxxID]
	require.Len(t, soxx, 2)
	c, x := soxx[0], soxx[1]
	require.Equal(t, EventActionCreated, c.Type)
	require.Equal(t, EventActionExecuted, x.Type)
	for _, e := range soxx {
		require.Equal(t, rSOXX, e.Action.Token)
		require.Equal(t, KindRebase, e.Action.Kind)
		require.Equal(t, "Rebase", e.Action.TypeName)
		require.Equal(t, uint64(10000), e.Action.FromBps)
		require.Equal(t, uint64(30000), e.Action.ToBps)
		require.Equal(t, 3.0, e.Action.Ratio())
		require.Equal(t, time.Date(2026, 11, 5, 7, 0, 0, 0, time.UTC), e.Action.EffectiveAt)
	}
	require.Equal(t, uint64(520497143), c.Action.CreatedBlock)
	require.Equal(t, StatusValid, c.Action.Status)
	require.Equal(t, StatusExecuted, x.Action.Status)
	require.Equal(t, uint64(521423727), x.Action.ExecutedBlock)
	require.Equal(t, common.HexToHash("0xa966a8559d39134d83130612886c9b5c4302fa8d970248dbfa4252b8ca24def2"), x.Action.ExecutedTx)
	require.Equal(t, time.Unix(fixtureTime, 0).UTC(), x.Action.ExecutedAt)

	// Without a block timestamp an execution does not decode; a creation does.
	for _, l := range fixture(t, "registry_logs.json") {
		l.BlockTimestamp = 0
		ev, ok, err := Decode(l)
		require.True(t, ok)
		if ev.Type == EventActionExecuted {
			require.ErrorContains(t, err, "without a block timestamp")
		} else {
			require.NoError(t, err)
		}
	}

	// rHON 2->1 executed twice under two action IDs (RE-4).
	var hon []Action
	for _, e := range evs {
		if e.Type == EventActionExecuted && e.Action.Token == rHON {
			hon = append(hon, e.Action)
		}
	}
	require.Len(t, hon, 2)
	require.NotEqual(t, hon[0].ID, hon[1].ID)
	for _, a := range hon {
		require.Equal(t, 0.5, a.Ratio())
	}

	// Cancelled: ID only.
	last := evs[len(evs)-1]
	require.Equal(t, EventActionCancelled, last.Type)
	require.Equal(t, common.HexToHash("0xcf3717135a40fc8d1e7ca3acb9e89a33a9bb4a32a935bf5ea9f2dc0bcd863cfc"), last.Action.ID)
}

func TestDecodeTokenFixture(t *testing.T) {
	evs := decodeAll(t, fixture(t, "token_logs.json"))
	require.Equal(t, EventUIMultiplier, evs[0].Type)
	require.Equal(t, "1000000000000000000", evs[0].OldValue.String())
	require.Equal(t, "3000000000000000000", evs[0].NewValue.String())
	require.Equal(t, EventRegistryReplaced, evs[1].Type)
	require.Equal(t, rSOXX, evs[1].Emitter)
	require.Equal(t, registry, evs[1].Old)
	require.Equal(t, common.HexToAddress("0xd0d0"), evs[1].New)
	require.Equal(t, EventBeaconUpgraded, evs[2].Type)
	require.Equal(t, beacon, evs[2].Emitter)
	require.Equal(t, common.HexToAddress("0x129Ea4DDb91C836f89Dfa9EF8102F9E505DFC4ba"), evs[2].New)
}

func TestDecodeRejectsMalformed(t *testing.T) {
	l := fixture(t, "registry_logs.json")[7] // rSOXX created
	_, ok, err := Decode(types.Log{Topics: []common.Hash{common.HexToHash("0x01")}})
	require.False(t, ok)
	require.NoError(t, err)

	short := l
	short.Data = l.Data[:100]
	_, ok, err = Decode(short)
	require.True(t, ok)
	require.Error(t, err)

	badOff := l
	badOff.Data = append([]byte{}, l.Data...)
	badOff.Data[6*32+31] = 0xff // bytes offset out of range
	_, _, err = Decode(badOff)
	require.Error(t, err)

	topics := l
	topics.Topics = l.Topics[:2]
	_, _, err = Decode(topics)
	require.Error(t, err)
}

// updateAction() re-emits ActionUpdated for the same id; status Invalid
// cancels it without an ActionCanceled event (RE-20).
func TestBookApplyUpdateInvalidCancels(t *testing.T) {
	id := common.Hash{7}
	created := Event{Type: EventActionCreated, Block: 100, Action: Action{ID: id, Token: rSOXX, Kind: KindRebase,
		FromBps: 10000, ToBps: 30000, EffectiveAt: time.Unix(1000, 0), CreatedBlock: 100}}
	var b Book
	b.Apply([]Event{created})
	require.False(t, b.Actions[id].Cancelled())

	updated := created
	updated.Block = 200
	updated.Action.CreatedBlock = 200
	updated.Action.ToBps = 40000
	b.Apply([]Event{updated})
	require.Equal(t, uint64(40000), b.Actions[id].ToBps, "latest update wins")
	require.Equal(t, uint64(100), b.Actions[id].CreatedBlock, "creation block kept across updates")
	require.False(t, b.Actions[id].Cancelled())

	invalid := updated
	invalid.Block = 300
	invalid.Action.Status = StatusInvalid
	b.Apply([]Event{invalid})
	require.True(t, b.Actions[id].Cancelled())
	require.Equal(t, uint64(300), b.Actions[id].CancelledBlock)
}

func TestBookApplyFixture(t *testing.T) {
	evs := decodeAll(t, fixture(t, "registry_logs.json"))
	for i := range evs {
		if evs[i].Type == EventActionExecuted {
			evs[i].Action.ExecutedAt = time.Unix(1, 0) // set by the scanner in production
		}
	}
	// Give rSOXX its real execution time (08:30:18 UTC, after effective).
	for i := range evs {
		if evs[i].Type == EventActionExecuted && evs[i].Action.ID == soxxID {
			evs[i].Action.ExecutedAt = time.Unix(1793867418, 0).UTC()
		}
	}
	var b Book
	notices := b.Apply(evs)
	require.Len(t, b.Actions, 4, "only Rebase actions are kept")
	require.True(t, b.Actions[soxxID].Executed())
	require.Equal(t, uint64(520497143), b.Actions[soxxID].CreatedBlock, "created block kept across execution")
	require.True(t, b.Actions[common.HexToHash("0xcf3717135a40fc8d1e7ca3acb9e89a33a9bb4a32a935bf5ea9f2dc0bcd863cfc")].Cancelled())
	require.Len(t, b.TokenActions(rHON), 2)
	// rHON executions are stamped at t=1 here, before their effective
	// time: both flag as early. rSOXX does not.
	early := 0
	for _, n := range notices {
		if n.Kind == NoticeExecutedEarly {
			early++
			require.Equal(t, rHON, n.Action.Token)
		}
	}
	require.Equal(t, 2, early)

	// Trips.
	tn := b.Apply(decodeAll(t, fixture(t, "token_logs.json")))
	require.Len(t, b.Trips, 2)
	require.Equal(t, rSOXX, b.Trips[0].Token)
	require.Equal(t, common.Address{}, b.Trips[1].Token, "beacon upgrade trips every token")
	require.Len(t, tn, 2)

	// Executed again under the same ID: flagged.
	again := evs[8]
	require.Equal(t, EventActionExecuted, again.Type)
	n := b.Apply([]Event{again})
	require.Equal(t, NoticeDuplicateExecution, n[0].Kind)

	// Prune drops settled, old actions.
	b.Prune(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC), 90*24*time.Hour)
	require.Empty(t, b.Actions)
}

// TestBookRegistryInitialisedIsNotATrip: createToken emits
// RegistryReplaced(0 -> registry) for a new rToken (seen creating rMOCK
// through Reality's factory, 2026-12-01). That is initialisation, not a
// control change; a later replacement still trips.
func TestBookRegistryInitialisedIsNotATrip(t *testing.T) {
	tok, reg := common.HexToAddress("0x3b63"), common.HexToAddress("0xd01f")
	var b Book
	n := b.Apply([]Event{{Type: EventRegistryReplaced, Emitter: tok, Block: 10, New: reg}})
	require.Len(t, n, 1)
	require.Equal(t, NoticeRegistryInitialised, n[0].Kind)
	require.Equal(t, tok, n[0].Token)
	require.Empty(t, b.Trips)

	n = b.Apply([]Event{{Type: EventRegistryReplaced, Emitter: tok, Block: 11, Old: reg, New: common.HexToAddress("0xbad")}})
	require.Len(t, n, 1)
	require.Equal(t, NoticeTrip, n[0].Kind)
	require.Len(t, b.Trips, 1)
}

func TestDecodeDelistRelistAndWindow(t *testing.T) {
	tok := common.HexToAddress("0x01")
	for topic, want := range map[common.Hash]EventType{TopicDelisted: EventDelisted, TopicRelisted: EventRelisted} {
		ev, ok, err := Decode(types.Log{Address: tok, Topics: []common.Hash{topic}, BlockNumber: 7})
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want, ev.Type)
	}
	data := append(common.LeftPadBytes(big.NewInt(100).Bytes(), 32), common.LeftPadBytes(big.NewInt(200).Bytes(), 32)...)
	ev, ok, err := Decode(types.Log{Address: registry, Topics: []common.Hash{TopicExpirationDurationUpdated}, Data: data})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, EventWindowChanged, ev.Type)
	require.Equal(t, int64(200), ev.NewValue.Int64())

	var b Book
	n := b.Apply([]Event{{Type: EventDelisted, Emitter: tok}, {Type: EventWindowChanged, Emitter: registry}})
	require.Equal(t, NoticeDelisted, n[0].Kind)
	require.Equal(t, NoticeWindowChanged, n[1].Kind)
}
