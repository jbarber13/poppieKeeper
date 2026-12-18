package halt

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestManager(t *testing.T, streakAt int) *Manager {
	t.Helper()
	return NewFileManager(slog.Default(), filepath.Join(t.TempDir(), "halt.json"), streakAt)
}

var ctx = context.Background()

func TestCleanStateIsNotHalted(t *testing.T) {
	m := newTestManager(t, 3)
	s, err := m.Status(ctx)
	require.NoError(t, err)
	assert.Nil(t, s.Halt)
	assert.Zero(t, s.FailureStreak)
}

func TestManualTripAndClear(t *testing.T) {
	m := newTestManager(t, 3)
	require.NoError(t, m.Trip(ctx, "cmd/halt", "ops drill"))

	s, err := m.Status(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.Halt)
	assert.Equal(t, "ops drill", s.Halt.Reason)
	assert.Equal(t, "cmd/halt", s.Halt.Source)

	// Trip is idempotent: the first reason survives.
	require.NoError(t, m.Trip(ctx, "push/bsc", "later reason"))
	s, _ = m.Status(ctx)
	assert.Equal(t, "ops drill", s.Halt.Reason)

	require.NoError(t, m.Clear(ctx))
	s, _ = m.Status(ctx)
	assert.Nil(t, s.Halt)
}

func TestStreakTripsAtThreshold(t *testing.T) {
	m := newTestManager(t, 3)
	for i := 1; i <= 2; i++ {
		tripped, err := m.RecordFailure(ctx, "push/test", "boom", false)
		require.NoError(t, err)
		assert.False(t, tripped, "failure %d must not trip yet", i)
	}
	tripped, err := m.RecordFailure(ctx, "push/test", "boom", false)
	require.NoError(t, err)
	assert.True(t, tripped, "third consecutive failure trips")

	s, _ := m.Status(ctx)
	require.NotNil(t, s.Halt)
	assert.Contains(t, s.Halt.Reason, "3 consecutive failed runs")
}

func TestSuccessResetsStreak(t *testing.T) {
	m := newTestManager(t, 3)
	_, _ = m.RecordFailure(ctx, "push/test", "boom", false)
	_, _ = m.RecordFailure(ctx, "push/test", "boom", false)
	require.NoError(t, m.RecordSuccess(ctx))

	for i := 0; i < 2; i++ {
		tripped, err := m.RecordFailure(ctx, "push/test", "boom", false)
		require.NoError(t, err)
		assert.False(t, tripped, "streak must have been reset")
	}
}

func TestSuccessWhenCleanDoesNotWrite(t *testing.T) {
	b := &raceBackend{}
	m := NewManager(slog.Default(), b, 3)
	require.NoError(t, m.RecordSuccess(ctx))
	assert.Zero(t, b.storeCount())
}

func TestImmediateTrip(t *testing.T) {
	m := newTestManager(t, 0) // streak tripping disabled
	tripped, err := m.RecordFailure(ctx, "push/test", "tx reverted on-chain", true)
	require.NoError(t, err)
	assert.True(t, tripped)
}

func TestSuccessCannotUnlatch(t *testing.T) {
	m := newTestManager(t, 1)
	_, _ = m.RecordFailure(ctx, "push/test", "boom", false)
	s, _ := m.Status(ctx)
	require.NotNil(t, s.Halt)

	require.NoError(t, m.RecordSuccess(ctx))
	s, _ = m.Status(ctx)
	assert.NotNil(t, s.Halt, "only a human clear may unlatch")
}

func TestCorruptStateFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "halt.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))
	m := NewFileManager(slog.Default(), path, 3)

	s, err := m.Status(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.Halt, "corrupt state must be treated as halted")
	assert.Contains(t, s.Halt.Reason, "corrupt")
}

func TestRecordFailureRetriesAfterConcurrentTrip(t *testing.T) {
	b := &raceBackend{
		onFirstStore: func(b *raceBackend) {
			b.inject(State{Halt: &Halt{Reason: "manual stop", Source: "cmd/halt"}})
		},
	}
	m := NewManager(slog.Default(), b, 3)

	tripped, err := m.RecordFailure(ctx, "push/test", "boom", false)
	require.NoError(t, err)
	assert.True(t, tripped)

	s, err := m.Status(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.Halt)
	assert.Equal(t, "manual stop", s.Halt.Reason, "concurrent manual trip must survive failure recording")
}

type raceBackend struct {
	mu           sync.Mutex
	data         []byte
	generation   int64
	onFirstStore func(*raceBackend)
	stores       int
}

func (b *raceBackend) Name() string { return "race" }

func (b *raceBackend) Load(context.Context) (Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.generation == 0 {
		return Snapshot{}, nil
	}
	return Snapshot{Data: append([]byte(nil), b.data...), Generation: b.generation, Exists: true}, nil
}

func (b *raceBackend) Store(_ context.Context, snap Snapshot, data []byte) error {
	b.mu.Lock()
	if b.onFirstStore != nil && b.stores == 0 {
		b.stores++
		fn := b.onFirstStore
		b.mu.Unlock()
		fn(b)
		return ErrConflict
	}
	b.stores++
	if (snap.Exists && snap.Generation != b.generation) || (!snap.Exists && b.generation != 0) {
		b.mu.Unlock()
		return ErrConflict
	}
	b.data = append([]byte(nil), data...)
	b.generation++
	b.mu.Unlock()
	return nil
}

func (b *raceBackend) inject(s State) {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	b.mu.Lock()
	b.data = raw
	b.generation++
	b.mu.Unlock()
}

func (b *raceBackend) storeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stores
}
