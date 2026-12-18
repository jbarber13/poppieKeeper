package reality

import (
	"fmt"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/state"
)

// Trip is a control change that halts names until an operator clears it.
type Trip = state.RealityTrip

// Book is the registry view kept in state (state.RealityBook).
type Book state.RealityBook

// BookOf returns st's book.
func BookOf(st *state.State) *Book { return (*Book)(&st.Reality) }

func (b *Book) init() { (*state.RealityBook)(b).Init() }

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
			t := Trip{Kind: string(EventRegistryReplaced), Token: ev.Emitter, Block: ev.Block, Tx: ev.Tx,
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
			t := Trip{Kind: string(EventBeaconUpgraded), Block: ev.Block, Tx: ev.Tx,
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
