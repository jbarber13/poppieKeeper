package reality

import (
	"fmt"
	"sort"
	"strings"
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
// (executions before the effective time, trips, unknown executions, updates
// that change a tracked action). Every event is journalled with what it
// changed, for a reorg rewind (state.Rewind).
func (b *Book) Apply(evs []Event) []Notice {
	b.init()
	var out []Notice
	for _, ev := range evs {
		u := state.RealityUndo{Block: ev.Block, Tx: ev.Tx, Index: ev.Index}
		// touch journals the action's value before this event changes it.
		touch := func(id common.Hash) {
			u.Action = id
			if old, ok := b.Actions[id]; ok {
				prev := *old
				u.Prev = &prev
			}
		}
		trip := func(t Trip) {
			b.Trips = append(b.Trips, t)
			u.Trip = true
			out = append(out, Notice{Kind: NoticeTrip, Trip: &t, Detail: t.Detail})
		}
		switch ev.Type {
		case EventActionCreated:
			a := ev.Action
			old, known := b.Actions[a.ID]
			if a.Kind != KindRebase {
				// A tracked rebase updated into another kind explains no
				// multiplier step any more: cancel it, and page.
				if known && !old.Cancelled() {
					touch(a.ID)
					out = append(out, changed(*old, a, ev))
					old.CancelledBlock = ev.Block
				}
				break
			}
			touch(a.ID)
			if known {
				// An update (or the creation seen after the execution):
				// keep the execution and cancellation, refresh the rest.
				if d := diff(*old, a); d != "" {
					out = append(out, changed(*old, a, ev))
				}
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
				break
			}
			a := ev.Action
			touch(a.ID)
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
				touch(a.ID)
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
				break
			}
			trip(Trip{Kind: string(EventRegistryReplaced), Token: ev.Emitter, Block: ev.Block, Tx: ev.Tx,
				Detail: fmt.Sprintf("action registry %s -> %s", ev.Old.Hex(), ev.New.Hex())})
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
			trip(Trip{Kind: string(EventBeaconUpgraded), Block: ev.Block, Tx: ev.Tx, Detail: fmt.Sprintf("beacon upgraded to %s", ev.New.Hex())})
		}
		b.Journal = append(b.Journal, u)
	}
	return out
}

// diff describes what an update changes in a known action ("" for
// nothing): the token, kind, type, ratio or effective time. A status change
// is a cancellation (or the execution), not a parameter change.
func diff(old, a Action) string {
	var d []string
	if old.Token != a.Token {
		d = append(d, fmt.Sprintf("token %s => %s", old.Token.Hex(), a.Token.Hex()))
	}
	if old.Kind != a.Kind || old.TypeName != a.TypeName {
		d = append(d, fmt.Sprintf("type %d %q => %d %q", old.Kind, old.TypeName, a.Kind, a.TypeName))
	}
	if old.FromBps != a.FromBps || old.ToBps != a.ToBps {
		d = append(d, fmt.Sprintf("ratio %d->%d => %d->%d", old.FromBps, old.ToBps, a.FromBps, a.ToBps))
	}
	if !old.EffectiveAt.Equal(a.EffectiveAt) {
		d = append(d, fmt.Sprintf("effective %s => %s", old.EffectiveAt.UTC().Format(time.RFC3339), a.EffectiveAt.UTC().Format(time.RFC3339)))
	}
	return strings.Join(d, "; ")
}

// changed is the notice for an update that changes a tracked action.
func changed(old, a Action, ev Event) Notice {
	d := diff(old, a)
	if d == "" {
		d = fmt.Sprintf("kind %d => %d", old.Kind, a.Kind)
	}
	when := "open"
	switch {
	case old.Executed():
		when = fmt.Sprintf("executed at block %d", old.ExecutedBlock)
	case old.Cancelled():
		when = fmt.Sprintf("cancelled at block %d", old.CancelledBlock)
	}
	return Notice{Kind: NoticeActionChanged, Action: a, Token: old.Token,
		Detail: fmt.Sprintf("action %s (%s) updated at block %d (tx %s): %s", a.ID.Hex(), when, ev.Block, ev.Tx.Hex(), d)}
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
	NoticeActionChanged       NoticeKind = "reality_action_changed"
)

// Notice is something Apply saw that should be alerted on.
type Notice struct {
	Kind   NoticeKind
	Action Action
	Trip   *Trip
	// Token: the emitting token (NoticeRegistryInitialised), the action's
	// token before the update (NoticeActionChanged).
	Token  common.Address
	Detail string
}
