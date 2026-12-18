package keeperstate

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFileRoundTrip(t *testing.T) {
	f := File{Path: filepath.Join(t.TempDir(), "sub", "state-arbitrum.json")}

	// Missing file: empty state (the bootstrap path, KEEP-7).
	s, err := f.Load()
	require.NoError(t, err)
	require.Empty(t, s.Names)

	at := time.Date(2026, 11, 12, 1, 30, 0, 0, time.UTC)
	n := s.Get("AAPLx")
	n.LastMultiplier, n.LastPushTime, n.SkipStreak = "1003802300000000000", at, 1
	require.True(t, n.RecordSeen(SeenSchedule{New: "1003802300000000000", Activation: at, Reason: "Dividend"}))
	require.False(t, n.RecordSeen(SeenSchedule{New: "1003802300000000000", Activation: at, Reason: "Dividend"}), "recorded once")
	require.NoError(t, f.Save(s))

	got, err := f.Load()
	require.NoError(t, err)
	g := got.Get("AAPLx")
	require.Equal(t, "1003802300000000000", g.LastMultiplier)
	require.True(t, g.LastPushTime.Equal(at))
	require.Equal(t, 1, g.SkipStreak)
	require.Len(t, g.Seen, 1)
	require.Equal(t, "Dividend", g.Seen[0].Reason)
}

func TestRecordSeenKeepsLastTen(t *testing.T) {
	var n Name
	for i := 0; i < 12; i++ {
		n.RecordSeen(SeenSchedule{New: string(rune('a' + i)), Activation: time.Unix(int64(i), 0)})
	}
	require.Len(t, n.Seen, 10)
	require.Equal(t, "c", n.Seen[0].New)
}

func TestCorruptFileFailsLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(p, []byte("{not json"), 0o644))
	_, err := File{Path: p}.Load()
	require.Error(t, err, "a corrupt file fails the run rather than silently bootstrapping every name")
}
