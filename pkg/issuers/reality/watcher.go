package reality

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// Scanner returns the watched events in [from, to], in chain order. On
// error it returns the events of the chunks that completed and the last
// block they cover (from-1 if none).
type Scanner interface {
	Scan(ctx context.Context, from, to uint64) ([]Event, uint64, error)
}

// LogClient is the RPC subset the log scanner needs.
type LogClient interface {
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
}

// LogScanner reads the registry's action events, registry-replacement
// events on the tokens and Upgraded on the beacon, Chunk blocks per
// eth_getLogs call.
type LogScanner struct {
	Client   LogClient
	Registry common.Address
	Beacon   common.Address
	Tokens   []common.Address
	Chunk    uint64 // blocks per eth_getLogs (default 10,000)
}

func (s *LogScanner) Scan(ctx context.Context, from, to uint64) ([]Event, uint64, error) {
	chunk := s.Chunk
	if chunk == 0 {
		chunk = 10_000
	}
	tokens := map[common.Address]bool{}
	addrs := []common.Address{s.Registry, s.Beacon}
	for _, t := range s.Tokens {
		tokens[t] = true
		addrs = append(addrs, t)
	}
	topics := [][]common.Hash{{TopicActionUpdated, TopicActionExecuted, TopicActionCancelled, TopicRegistryReplaced, TopicUpgraded,
		TopicDelisted, TopicRelisted, TopicExpirationDurationUpdated}}
	times := map[uint64]time.Time{}
	var out []Event
	done := from - 1
	for start := from; start <= to; start += chunk {
		end := min(start+chunk-1, to)
		logs, err := s.Client.FilterLogs(ctx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(start), ToBlock: new(big.Int).SetUint64(end),
			Addresses: addrs, Topics: topics,
		})
		if err != nil {
			return out, done, perrors.New(perrors.KindRPC, true, fmt.Errorf("reality logs %d-%d: %w", start, end, err))
		}
		sort.Slice(logs, func(i, j int) bool {
			if logs[i].BlockNumber != logs[j].BlockNumber {
				return logs[i].BlockNumber < logs[j].BlockNumber
			}
			return logs[i].Index < logs[j].Index
		})
		var evs []Event
		for _, l := range logs {
			if l.Removed {
				continue
			}
			ev, ok, err := Decode(l)
			if !ok {
				continue
			}
			if err != nil {
				return out, done, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode reality log: %w", err))
			}
			// Each event counts only from the contract that emits it.
			switch ev.Type {
			case EventActionCreated, EventActionExecuted, EventActionCancelled, EventWindowChanged:
				if l.Address != s.Registry {
					continue
				}
			case EventRegistryReplaced, EventDelisted, EventRelisted:
				if !tokens[l.Address] {
					continue
				}
			case EventBeaconUpgraded:
				if l.Address != s.Beacon {
					continue
				}
			}
			if ev.Type == EventActionExecuted {
				t, ok := times[l.BlockNumber]
				if !ok {
					h, err := s.Client.HeaderByNumber(ctx, new(big.Int).SetUint64(l.BlockNumber))
					if err != nil {
						return out, done, perrors.New(perrors.KindRPC, true, fmt.Errorf("reality execution block %d: %w", l.BlockNumber, err))
					}
					t = time.Unix(int64(h.Time), 0).UTC()
					times[l.BlockNumber] = t
				}
				ev.Time = t
				ev.Action.ExecutedAt = t
			}
			evs = append(evs, ev)
		}
		out = append(out, evs...)
		done = end
	}
	return out, done, nil
}

// Trip is a control change that halts Reality names until a human clears
// it (deletes it from the keeper state, issuers.reality.trips).
type Trip struct {
	Kind   EventType      `json:"kind"`            // registry_replaced or beacon_upgraded
	Token  common.Address `json:"token,omitempty"` // zero: every Reality name
	Block  uint64         `json:"block"`
	Tx     common.Hash    `json:"tx"`
	Detail string         `json:"detail"`
}

// Book is the persisted registry view (keeper state).
type Book struct {
	// ScannedTo is the last block scanned (inclusive).
	ScannedTo uint64                  `json:"scanned_to"`
	Actions   map[common.Hash]*Action `json:"actions,omitempty"` // Rebase actions only
	Trips     []Trip                  `json:"trips,omitempty"`
	// Consumed: executed actions already used to explain an accepted
	// multiplier step (each explains one step only).
	Consumed map[common.Hash]time.Time `json:"consumed,omitempty"`
	// CalendarUsed: calendar entries already used, keyed by
	// corporate-action key, with the action they explained.
	CalendarUsed map[string]common.Hash `json:"calendar_used,omitempty"`
	// Alerted: one-shot alerts already sent (kind:actionID).
	Alerted map[string]time.Time `json:"alerted,omitempty"`
	// Delisted: tokens seen with isDelisted() true, and when. Sticky: a
	// relisted token stays held until a human deletes its entry here
	// after review (a relist never resumes pricing on its own, RE-20).
	Delisted map[common.Address]time.Time `json:"delisted,omitempty"`
}

func (b *Book) init() {
	if b.Actions == nil {
		b.Actions = map[common.Hash]*Action{}
	}
	if b.Consumed == nil {
		b.Consumed = map[common.Hash]time.Time{}
	}
	if b.CalendarUsed == nil {
		b.CalendarUsed = map[string]common.Hash{}
	}
	if b.Alerted == nil {
		b.Alerted = map[string]time.Time{}
	}
	if b.Delisted == nil {
		b.Delisted = map[common.Address]time.Time{}
	}
}

// Apply folds events into the book and returns notices worth alerting on
// (executions before the effective time, trips, unknown executions).
func (b *Book) Apply(evs []Event) []Notice {
	b.init()
	var out []Notice
	for _, ev := range evs {
		switch ev.Type {
		case EventActionCreated:
			if ev.Action.Kind != KindRebase {
				continue
			}
			a := ev.Action
			if old, ok := b.Actions[a.ID]; ok {
				// Already known (for example seen executed first): keep the
				// execution and cancellation, refresh the rest.
				a.ExecutedBlock, a.ExecutedAt, a.ExecutedTx, a.CancelledBlock = old.ExecutedBlock, old.ExecutedAt, old.ExecutedTx, old.CancelledBlock
				a.CreatedBlock = old.CreatedBlock
			}
			// updateAction() with status Invalid cancels without an
			// ActionCanceled event (verified source, RE-20).
			if a.Status == StatusInvalid && a.CancelledBlock == 0 {
				a.CancelledBlock = ev.Block
			}
			b.Actions[a.ID] = &a
		case EventActionExecuted:
			if ev.Action.Kind != KindRebase {
				continue
			}
			a := ev.Action
			if old, ok := b.Actions[a.ID]; ok {
				if old.Executed() {
					out = append(out, Notice{Kind: NoticeDuplicateExecution, Action: *old,
						Detail: fmt.Sprintf("action %s executed again at block %d (first at %d)", a.ID.Hex(), a.ExecutedBlock, old.ExecutedBlock)})
				}
				a.CreatedBlock, a.CancelledBlock = old.CreatedBlock, old.CancelledBlock
			} else {
				out = append(out, Notice{Kind: NoticeExecutedUnseen, Action: a,
					Detail: fmt.Sprintf("action %s executed with no ActionCreated seen", a.ID.Hex())})
			}
			b.Actions[a.ID] = &a
			if !a.ExecutedAt.IsZero() && a.ExecutedAt.Before(a.EffectiveAt) {
				out = append(out, Notice{Kind: NoticeExecutedEarly, Action: a,
					Detail: fmt.Sprintf("executed %s before its effective time %s", a.EffectiveAt.Sub(a.ExecutedAt).Round(time.Second), a.EffectiveAt.Format(time.RFC3339))})
			}
		case EventActionCancelled:
			if a, ok := b.Actions[ev.Action.ID]; ok {
				a.CancelledBlock = ev.Block
			}
		case EventRegistryReplaced:
			if ev.Old == (common.Address{}) {
				// Initialisation: a new rToken sets its first registry
				// inside the factory's createToken (rehearsal, 2026-12-01).
				// Not a control change; the gate still checks the token's
				// registry against the configured one on every run.
				out = append(out, Notice{Kind: NoticeRegistryInitialised, Token: ev.Emitter,
					Detail: fmt.Sprintf("token %s initialised with action registry %s at block %d", ev.Emitter.Hex(), ev.New.Hex(), ev.Block)})
				continue
			}
			t := Trip{Kind: EventRegistryReplaced, Token: ev.Emitter, Block: ev.Block, Tx: ev.Tx,
				Detail: fmt.Sprintf("action registry %s -> %s", ev.Old.Hex(), ev.New.Hex())}
			b.Trips = append(b.Trips, t)
			out = append(out, Notice{Kind: NoticeTrip, Trip: &t, Detail: t.Detail})
		case EventDelisted:
			out = append(out, Notice{Kind: NoticeDelisted, Token: ev.Emitter,
				Detail: fmt.Sprintf("token %s delisted at block %d (tx %s)", ev.Emitter.Hex(), ev.Block, ev.Tx.Hex())})
		case EventRelisted:
			out = append(out, Notice{Kind: NoticeRelisted, Token: ev.Emitter,
				Detail: fmt.Sprintf("token %s relisted at block %d (tx %s); stays held until cleared from issuers.reality.delisted", ev.Emitter.Hex(), ev.Block, ev.Tx.Hex())})
		case EventWindowChanged:
			out = append(out, Notice{Kind: NoticeWindowChanged, Token: ev.Emitter,
				Detail: fmt.Sprintf("registry execution window changed %v -> %v at block %d (tx %s)", ev.OldValue, ev.NewValue, ev.Block, ev.Tx.Hex())})
		case EventBeaconUpgraded:
			t := Trip{Kind: EventBeaconUpgraded, Block: ev.Block, Tx: ev.Tx,
				Detail: fmt.Sprintf("beacon upgraded to %s", ev.New.Hex())}
			b.Trips = append(b.Trips, t)
			out = append(out, Notice{Kind: NoticeTrip, Trip: &t, Detail: t.Detail})
		}
	}
	return out
}

// Prune drops actions whose effective time is older than keep, and their
// consumption marks. keep must exceed the registry's execution window
// (120 days, RE-20) so an open action is never dropped while it can still
// be executed; settled ones are kept as long, for the same reason.
func (b *Book) Prune(now time.Time, keep time.Duration) {
	b.init()
	for id, a := range b.Actions {
		if now.Sub(a.EffectiveAt) > keep {
			delete(b.Actions, id)
			delete(b.Consumed, id)
		}
	}
	for k, id := range b.CalendarUsed {
		if _, ok := b.Actions[id]; !ok {
			delete(b.CalendarUsed, k)
		}
	}
	for k, at := range b.Alerted {
		if now.Sub(at) > keep {
			delete(b.Alerted, k)
		}
	}
}

// TokenActions returns the book's actions for a token, by effective time.
func (b *Book) TokenActions(token common.Address) []Action {
	var out []Action
	for _, a := range b.Actions {
		if a.Token == token {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].EffectiveAt.Equal(out[j].EffectiveAt) {
			return out[i].EffectiveAt.Before(out[j].EffectiveAt)
		}
		return out[i].ExecutedBlock < out[j].ExecutedBlock
	})
	return out
}

// AlertOnce reports whether key has not been alerted yet, and marks it.
func (b *Book) AlertOnce(key string, now time.Time) bool {
	b.init()
	if _, ok := b.Alerted[key]; ok {
		return false
	}
	b.Alerted[key] = now
	return true
}

// NoticeKind classifies Apply output.
type NoticeKind string

const (
	NoticeExecutedEarly       NoticeKind = "registry_action_executed_early"
	NoticeExecutedUnseen      NoticeKind = "registry_action_executed_unseen"
	NoticeDuplicateExecution  NoticeKind = "registry_action_executed_twice"
	NoticeTrip                NoticeKind = "reality_control_changed"
	NoticeRegistryInitialised NoticeKind = "reality_registry_initialised"
	NoticeDelisted            NoticeKind = "reality_delisted"
	NoticeRelisted            NoticeKind = "reality_relisted"
	NoticeWindowChanged       NoticeKind = "reality_execution_window_changed"
)

// Notice is something Apply saw that should be alerted on.
type Notice struct {
	Kind   NoticeKind
	Action Action
	Trip   *Trip
	// Token: the emitting token (NoticeRegistryInitialised).
	Token  common.Address
	Detail string
}

// ScanConfig bounds the registry scan.
type ScanConfig struct {
	// StartBlock is where an empty book starts (0: head - InitialLookback).
	StartBlock uint64
	// InitialLookback (blocks) for an empty book with no StartBlock. Must
	// cover action creation (about 3 days ahead) plus the lookahead.
	InitialLookback uint64
	// MaxBlocksPerRun caps one run's scan; a book further behind than this
	// stays incomplete and the names are skipped until it catches up.
	MaxBlocksPerRun uint64
}

// BlocksPerDay on Arbitrum One (about 4 blocks a second).
const BlocksPerDay = 345_600

// DefaultScanConfig: an empty book looks back 125 days, which covers the
// registry's execution window (from 1 day before to 120 days after an
// action's date, RE-20) plus margin, so actions created long ago that can
// still be executed are known after a fresh start or a state loss. The
// catch-up takes several runs (names are held, not paged, meanwhile);
// raise POPPIE_REALITY_SCAN_CHUNK on an RPC that allows wide log ranges.
func DefaultScanConfig() ScanConfig {
	return ScanConfig{InitialLookback: 125 * BlocksPerDay, MaxBlocksPerRun: 2_000_000}
}

// Sync scans from the book's cursor towards head (bounded per run), applies
// the events and advances the cursor. complete reports the book covers
// head. A scan error keeps the progress made before it.
func Sync(ctx context.Context, sc Scanner, b *Book, head uint64, cfg ScanConfig) (complete bool, notices []Notice, err error) {
	b.init()
	from := b.ScannedTo + 1
	if b.ScannedTo == 0 {
		switch {
		case cfg.StartBlock != 0:
			from = cfg.StartBlock
		case head > cfg.InitialLookback:
			from = head - cfg.InitialLookback
		default:
			from = 1
		}
	}
	if from > head {
		return true, nil, nil
	}
	to := head
	if cfg.MaxBlocksPerRun > 0 && to-from+1 > cfg.MaxBlocksPerRun {
		to = from + cfg.MaxBlocksPerRun - 1
	}
	evs, done, err := sc.Scan(ctx, from, to)
	notices = b.Apply(evs)
	if done >= from {
		b.ScannedTo = done
	}
	if err != nil {
		return false, notices, err
	}
	return b.ScannedTo >= head, notices, nil
}
