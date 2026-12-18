package reality

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/oku-trade/poppie/internal/state"
)

// Event topics. First decoded from real Arbitrum logs (testdata/reality);
// confirmed 2026-12-10 against the verified token source (RWAToken,
// src/interfaces/ICorporateActionOracle.sol, RE-20). The registry itself is
// still unverified.
var (
	// ActionUpdated / ActionExecuted, emitted by the action registry:
	//   topics: [sig, bytes32 id, address token]
	//   data:   (bytes32 ticker, uint256 date, bytes32 category,
	//            string report, uint8 actionType, uint8 status, bytes payload)
	// actionType: 0 Rebase, 1 NewNameAndSymbol, 2 Dividend. status: 0 Valid,
	// 1 Invalid, 2 Executed. Rebase payload is abi.encode(uint32 from,
	// uint32 to) padded to words, in bps (10000 -> 30000 is a 3:1 split).
	// ActionUpdated is emitted on creation AND on every updateAction(id, ...),
	// which can change the date, payload or status of a Valid action in place:
	// the latest event per id is the action's state. Status Invalid in an
	// update is a cancellation that emits no ActionCanceled.
	// The registry only executes inside [date - 1 d, date + 120 d]
	// (ExpirationDurationUpdated, set at block 474,385,827; RE-20).
	TopicActionUpdated  = common.HexToHash("0x47f9e26c91a2cc80890dfdc5f40e1c4107c018f4bb7714957e6667af2ac01b32") // ActionUpdated (was named ActionCreated)
	TopicActionExecuted = common.HexToHash("0x591982a42277a644d20517748e4d15b93fc9dae32684391ac214efe113ebf56b")
	// ActionCancelled: topics [sig, bytes32 id], no data.
	TopicActionCancelled = common.HexToHash("0xe14001e6dc073dcec454ff94a41c0948803bb0696b542ee2890934fc9180417c")
	// Registry replaced on a token (setActionRegistry, 0x79c36a7f):
	// topics [sig, address old, address new], no data.
	TopicRegistryReplaced = common.HexToHash("0xb363a1a680b3bcf3be45111bae8b7d00ea20dc42bf3fa9e7221b83e0e89e16a6")
	// Beacon Upgraded(address indexed implementation) (OpenZeppelin).
	TopicUpgraded = common.HexToHash("0xbc7cd75a20ee27fd9adebab32041f755214dbc6bffa90cc0225b39da2e5c2d3b")
	// UIMultiplierUpdated(uint256 old, uint256 new, uint256 timestamp) on
	// the token. Not watched (the keeper reads uiMultiplier at the pinned
	// block); decoded for fixtures and tools.
	TopicUIMultiplierUpdated = common.HexToHash("0x2205df4534432b2f60654a3fdb48737ffdaf3e9edb1a498bd985bc026b15b055")
	// Delisted() and Relisted() on the token (verified RWAToken, RE-20):
	// no topics beyond the signature, no data. The keeper prices from
	// isDelisted() at the pinned block; the events only alert.
	TopicDelisted = common.HexToHash("0x6023d0e329f777e73a0993e4465e95af019b772f6b22c14a016c0ef822bbf6a8")
	TopicRelisted = common.HexToHash("0xe2dbbdd619b6b0136b32a045ceb8d5315e24c323f6f4a0edc3b5e262d97ffc15")
	// ExpirationDurationUpdated(before, after) on the registry: the
	// execution window changed (RE-20). Control change: pages, no halt.
	TopicExpirationDurationUpdated = common.HexToHash("0x0a4412876b8dc706bffee949706fae9dc41d9dedd16615b77894b94ede68fa93")
)

// Action is one registry action.
type Action = state.RealityAction

// Kind is a registry action type.
type Kind = state.RealityKind

const (
	KindRebase       = state.KindRebase
	KindNameChange   = state.KindNameChange
	KindDistribution = state.KindDistribution
)

// Registry action status (ICorporateActionOracle.Status).
const (
	StatusValid    uint8 = 0
	StatusInvalid  uint8 = 1
	StatusExecuted uint8 = 2
)

// EventType names a watched event.
type EventType string

const (
	EventActionCreated    EventType = "action_created"
	EventActionExecuted   EventType = "action_executed"
	EventActionCancelled  EventType = "action_cancelled"
	EventRegistryReplaced EventType = "registry_replaced"
	EventBeaconUpgraded   EventType = "beacon_upgraded"
	EventUIMultiplier     EventType = "ui_multiplier_updated"
	EventDelisted         EventType = "delisted"
	EventRelisted         EventType = "relisted"
	EventWindowChanged    EventType = "expiration_duration_updated"
)

// Event is one decoded log.
type Event struct {
	Type    EventType
	Emitter common.Address
	Block   uint64
	Tx      common.Hash
	Index   uint
	// Time is the block time (the log's blockTimestamp; zero if absent, which
	// an executed action never is: Decode rejects it).
	Time time.Time
	// Action: created and executed carry the full action; cancelled only
	// the ID.
	Action Action
	// Old and New: registry_replaced (old and new registry),
	// beacon_upgraded (New = implementation), ui_multiplier_updated
	// (multipliers in OldValue/NewValue).
	Old, New           common.Address
	OldValue, NewValue *big.Int
}

// Decode decodes a watched log. ok is false for an unrelated topic.
func Decode(l types.Log) (ev Event, ok bool, err error) {
	if len(l.Topics) == 0 {
		return ev, false, nil
	}
	ev = Event{Emitter: l.Address, Block: l.BlockNumber, Tx: l.TxHash, Index: l.Index}
	if l.BlockTimestamp != 0 {
		ev.Time = time.Unix(int64(l.BlockTimestamp), 0).UTC()
	}
	need := func(n int) error {
		if len(l.Topics) != n {
			return fmt.Errorf("log %s/%d: %d topics, want %d", l.TxHash.Hex(), l.Index, len(l.Topics), n)
		}
		return nil
	}
	switch l.Topics[0] {
	case TopicActionUpdated, TopicActionExecuted:
		ev.Type = EventActionCreated
		if l.Topics[0] == TopicActionExecuted {
			ev.Type = EventActionExecuted
		}
		if err := need(3); err != nil {
			return ev, true, err
		}
		a, err := decodeAction(l.Data)
		if err != nil {
			return ev, true, fmt.Errorf("log %s/%d: %w", l.TxHash.Hex(), l.Index, err)
		}
		a.ID = l.Topics[1]
		a.Token = common.BytesToAddress(l.Topics[2].Bytes())
		if ev.Type == EventActionCreated {
			a.CreatedBlock = l.BlockNumber
		} else {
			// The gate times the split from the execution; never from time zero.
			if ev.Time.IsZero() {
				return ev, true, fmt.Errorf("log %s/%d: executed action without a block timestamp", l.TxHash.Hex(), l.Index)
			}
			a.ExecutedBlock, a.ExecutedTx, a.ExecutedAt = l.BlockNumber, l.TxHash, ev.Time
		}
		ev.Action = a
	case TopicActionCancelled:
		ev.Type = EventActionCancelled
		if err := need(2); err != nil {
			return ev, true, err
		}
		ev.Action = Action{ID: l.Topics[1], CancelledBlock: l.BlockNumber}
	case TopicRegistryReplaced:
		ev.Type = EventRegistryReplaced
		if err := need(3); err != nil {
			return ev, true, err
		}
		ev.Old = common.BytesToAddress(l.Topics[1].Bytes())
		ev.New = common.BytesToAddress(l.Topics[2].Bytes())
	case TopicUpgraded:
		ev.Type = EventBeaconUpgraded
		if err := need(2); err != nil {
			return ev, true, err
		}
		ev.New = common.BytesToAddress(l.Topics[1].Bytes())
	case TopicDelisted, TopicRelisted:
		ev.Type = EventDelisted
		if l.Topics[0] == TopicRelisted {
			ev.Type = EventRelisted
		}
	case TopicExpirationDurationUpdated:
		// Values are informational; decode them when the layout is the
		// expected two words, never fail on it (unverified registry).
		ev.Type = EventWindowChanged
		if len(l.Data) >= 64 {
			ev.OldValue = new(big.Int).SetBytes(l.Data[:32])
			ev.NewValue = new(big.Int).SetBytes(l.Data[32:64])
		}
	case TopicUIMultiplierUpdated:
		ev.Type = EventUIMultiplier
		if len(l.Data) < 64 {
			return ev, true, fmt.Errorf("UIMultiplierUpdated: %d data bytes", len(l.Data))
		}
		ev.OldValue = new(big.Int).SetBytes(l.Data[:32])
		ev.NewValue = new(big.Int).SetBytes(l.Data[32:64])
	default:
		return ev, false, nil
	}
	return ev, true, nil
}

// decodeAction decodes the non-indexed action fields (see the topic
// comment). Offsets are bounds-checked: the log comes from an unverified
// contract.
func decodeAction(data []byte) (Action, error) {
	var a Action
	word := func(i int) ([]byte, error) {
		if len(data) < (i+1)*32 {
			return nil, fmt.Errorf("action data too short (%d bytes) for word %d", len(data), i)
		}
		return data[i*32 : (i+1)*32], nil
	}
	u64 := func(w []byte) (uint64, error) {
		for _, b := range w[:24] {
			if b != 0 {
				return 0, fmt.Errorf("value does not fit in uint64")
			}
		}
		return binary.BigEndian.Uint64(w[24:]), nil
	}
	dyn := func(head int) ([]byte, error) {
		w, err := word(head)
		if err != nil {
			return nil, err
		}
		off, err := u64(w)
		if err != nil || off%32 != 0 {
			return nil, fmt.Errorf("bad offset in word %d", head)
		}
		lw, err := word(int(off / 32))
		if err != nil {
			return nil, err
		}
		n, err := u64(lw)
		if err != nil || off+32+n > uint64(len(data)) {
			return nil, fmt.Errorf("bad length at offset %d", off)
		}
		return data[off+32 : off+32+n], nil
	}
	w, err := word(1)
	if err != nil {
		return a, err
	}
	eff, err := u64(w)
	if err != nil {
		return a, fmt.Errorf("effectiveAt: %w", err)
	}
	a.EffectiveAt = time.Unix(int64(eff), 0).UTC()
	name, err := dyn(3)
	if err != nil {
		return a, fmt.Errorf("typeName: %w", err)
	}
	a.TypeName = string(name)
	if w, err = word(4); err != nil {
		return a, err
	}
	k, err := u64(w)
	if err != nil || k > 255 {
		return a, fmt.Errorf("kind out of range")
	}
	a.Kind = Kind(k)
	if w, err = word(5); err != nil {
		return a, err
	}
	st, err := u64(w)
	if err != nil || st > 2 {
		return a, fmt.Errorf("status out of range")
	}
	a.Status = uint8(st)
	body, err := dyn(6)
	if err != nil {
		return a, fmt.Errorf("data: %w", err)
	}
	if a.Kind == KindRebase {
		if len(body) != 64 {
			return a, fmt.Errorf("rebase data is %d bytes, want 64", len(body))
		}
		if a.FromBps, err = u64(body[:32]); err != nil {
			return a, fmt.Errorf("fromShares: %w", err)
		}
		if a.ToBps, err = u64(body[32:]); err != nil {
			return a, fmt.Errorf("toShares: %w", err)
		}
		if a.FromBps == 0 || a.ToBps == 0 {
			return a, fmt.Errorf("zero rebase ratio %d->%d", a.FromBps, a.ToBps)
		}
	}
	return a, nil
}
