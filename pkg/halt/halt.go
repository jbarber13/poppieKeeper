// Package halt is the keeper's kill switch: a small per-chain state
// object that persists across one-shot invocations. When a halt is
// latched — by a trip condition or a human — every future push run
// fast-fails loudly and the monitor emits an ERROR finding every cycle,
// so alerting continues until a human clears the latch (cmd/halt clear).
//
// The latch deliberately does NOT pause Cloud Scheduler: a paused
// schedule is silent, and silence is the opposite of "alert until
// intervention".
package halt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Halt is the latched stop state.
type Halt struct {
	// Reason is the human-readable cause.
	Reason string `json:"reason"`
	// At is when the latch was set.
	At time.Time `json:"at"`
	// Source identifies what tripped it (e.g. "push/bsc", "cmd/halt").
	Source string `json:"source"`
}

// State is the persisted ops state for one chain.
type State struct {
	// FailureStreak counts consecutive failed push runs. Reset on
	// success; reaching the configured threshold trips the halt.
	FailureStreak int `json:"failure_streak"`
	// Halt is non-nil while pushes are latched off.
	Halt *Halt `json:"halt,omitempty"`
}

// ErrConflict means the stored state changed between Load and Store.
var ErrConflict = errors.New("halt state changed concurrently")

// Snapshot is one loaded version of the state blob.
type Snapshot struct {
	Data       []byte
	Generation int64
	Exists     bool
}

// Backend persists the state blob. Load returns Snapshot{Exists:false}
// when no state exists yet. Store must fail with ErrConflict if the
// snapshot is stale; production GCS uses generation preconditions for this.
type Backend interface {
	Load(ctx context.Context) (Snapshot, error)
	Store(ctx context.Context, snap Snapshot, data []byte) error
	// Name describes the backend for logs.
	Name() string
}

// Manager wraps a Backend with the latch logic.
type Manager struct {
	backend         Backend
	log             *slog.Logger
	failureStreakAt int // trips when FailureStreak reaches this; <=0 disables streak tripping
}

// NewManager constructs a Manager. failureStreakAt is the consecutive-
// failure count that trips the latch (<=0 disables streak tripping;
// manual and immediate trips still work).
func NewManager(log *slog.Logger, backend Backend, failureStreakAt int) *Manager {
	return &Manager{
		backend:         backend,
		log:             log.With(slog.String("component", "halt")),
		failureStreakAt: failureStreakAt,
	}
}

// Status returns the current state.
func (m *Manager) Status(ctx context.Context) (State, error) {
	snap, err := m.backend.Load(ctx)
	if err != nil {
		return State{}, fmt.Errorf("load halt state: %w", err)
	}
	if !snap.Exists || len(snap.Data) == 0 {
		return State{}, nil
	}
	var s State
	if err := json.Unmarshal(snap.Data, &s); err != nil {
		// Corrupt state is treated as halted: fail closed.
		return State{Halt: &Halt{
			Reason: fmt.Sprintf("halt state is corrupt (%v): failing closed", err),
			At:     time.Now().UTC(),
			Source: "halt/corrupt-state",
		}}, nil
	}
	return s, nil
}

// Trip latches the halt. Idempotent: an existing halt is preserved (the
// first reason is the interesting one).
func (m *Manager) Trip(ctx context.Context, source, reason string) error {
	latched := false
	return m.update(ctx, func(s State) (State, bool) {
		if s.Halt == nil {
			s.Halt = &Halt{Reason: reason, At: time.Now().UTC(), Source: source}
			latched = true
			return s, true
		}
		return s, false
	}, func(s State) {
		if latched {
			m.log.ErrorContext(ctx, "halt latched: pushes disabled until a human clears it",
				slog.String("op", "halt_trip"),
				slog.String("error_kind", "halt_tripped"),
				slog.String("reason", reason),
				slog.String("source", source),
			)
		}
	})
}

func (m *Manager) loadSnapshot(ctx context.Context) (Snapshot, State, error) {
	snap, err := m.backend.Load(ctx)
	if err != nil {
		return Snapshot{}, State{}, fmt.Errorf("load halt state: %w", err)
	}
	if !snap.Exists || len(snap.Data) == 0 {
		return snap, State{}, nil
	}
	var s State
	if err := json.Unmarshal(snap.Data, &s); err != nil {
		return snap, State{Halt: &Halt{
			Reason: fmt.Sprintf("halt state is corrupt (%v): failing closed", err),
			At:     time.Now().UTC(),
			Source: "halt/corrupt-state",
		}}, nil
	}
	return snap, s, nil
}

// Clear removes the latch and resets the failure streak. Human-only:
// nothing in the keeper calls this.
func (m *Manager) Clear(ctx context.Context) error {
	return m.update(ctx, func(s State) (State, bool) {
		if s.FailureStreak == 0 && s.Halt == nil {
			return s, false
		}
		return State{}, true
	}, nil)
}

// RecordFailure records a failed push run. immediate trips the latch
// regardless of streak (e.g. an on-chain revert). Returns whether the
// halt is now latched.
func (m *Manager) RecordFailure(ctx context.Context, source, reason string, immediate bool) (bool, error) {
	var final State
	err := m.update(ctx, func(s State) (State, bool) {
		if s.Halt != nil {
			final = s
			return s, false
		}
		s.FailureStreak++
		switch {
		case immediate:
			s.Halt = &Halt{Reason: reason, At: time.Now().UTC(), Source: source}
		case m.failureStreakAt > 0 && s.FailureStreak >= m.failureStreakAt:
			s.Halt = &Halt{
				Reason: fmt.Sprintf("%d consecutive failed runs (last: %s)", s.FailureStreak, reason),
				At:     time.Now().UTC(),
				Source: source,
			}
		}
		final = s
		return s, true
	}, nil)
	if err != nil {
		return false, err
	}
	s := final
	if s.Halt != nil {
		m.log.ErrorContext(ctx, "halt latched: pushes disabled until a human clears it",
			slog.String("op", "halt_trip"),
			slog.String("error_kind", "halt_tripped"),
			slog.String("reason", s.Halt.Reason),
			slog.String("source", source),
		)
		return true, nil
	}
	m.log.WarnContext(ctx, "push run failed, failure streak incremented",
		slog.String("op", "halt_record"),
		slog.Int("failure_streak", s.FailureStreak),
		slog.Int("trips_at", m.failureStreakAt),
	)
	return false, nil
}

// RecordSuccess resets the failure streak (no write when already clean).
func (m *Manager) RecordSuccess(ctx context.Context) error {
	return m.update(ctx, func(s State) (State, bool) {
		if s.Halt != nil {
			// A success cannot un-latch: only a human clears.
			return s, false
		}
		if s.FailureStreak == 0 {
			return s, false
		}
		return State{}, true
	}, nil)
}

func (m *Manager) update(ctx context.Context, mutate func(State) (State, bool), after func(State)) error {
	const maxAttempts = 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		snap, s, err := m.loadSnapshot(ctx)
		if err != nil {
			return err
		}
		next, changed := mutate(s)
		if !changed {
			return nil
		}
		if err := m.save(ctx, snap, next); err != nil {
			if errors.Is(err, ErrConflict) {
				m.log.WarnContext(ctx, "halt state changed concurrently, retrying",
					slog.String("op", "halt_update"),
					slog.Int("attempt", attempt),
				)
				continue
			}
			return err
		}
		if after != nil {
			after(next)
		}
		return nil
	}
	return fmt.Errorf("update halt state: %w", ErrConflict)
}

func (m *Manager) save(ctx context.Context, snap Snapshot, s State) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := m.backend.Store(ctx, snap, raw); err != nil {
		return fmt.Errorf("store halt state (%s): %w", m.backend.Name(), err)
	}
	return nil
}
