package runlock

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileLockBlocksOverlap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")
	m1 := NewFileManager(slog.Default(), path, time.Minute)
	m2 := NewFileManager(slog.Default(), path, time.Minute)

	h, err := m1.Acquire(context.Background())
	require.NoError(t, err)

	_, err = m2.Acquire(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrHeld))

	h.Release(context.Background())
	_, err = m2.Acquire(context.Background())
	require.NoError(t, err)
}

func TestFileLockExpiredLeaseCanBeTakenOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")
	m1 := NewFileManager(slog.Default(), path, -time.Second)
	m2 := NewFileManager(slog.Default(), path, time.Minute)

	_, err := m1.Acquire(context.Background())
	require.NoError(t, err)
	_, err = m2.Acquire(context.Background())
	require.NoError(t, err)
}

func TestReleaseDoesNotRemoveAnotherLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")
	m1 := NewFileManager(slog.Default(), path, -time.Second)
	m2 := NewFileManager(slog.Default(), path, time.Minute)
	m3 := NewFileManager(slog.Default(), path, time.Minute)

	h1, err := m1.Acquire(context.Background())
	require.NoError(t, err)
	_, err = m2.Acquire(context.Background())
	require.NoError(t, err)

	h1.Release(context.Background())
	_, err = m3.Acquire(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrHeld))
}
