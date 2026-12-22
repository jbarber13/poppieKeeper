package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func initStore(t *testing.T) (*Store, *State) {
	t.Helper()
	s := Open(t.TempDir(), "arbitrum-c")
	st, err := s.Init(true, "alice", "first start", t0)
	require.NoError(t, err)
	return s, st
}

func TestRoundTrip(t *testing.T) {
	s, st := initStore(t)
	require.Equal(t, uint64(1), st.Generation)

	n := st.Name("rAAPL")
	n.LastMultiplier, n.LastPushTime, n.LastPushBlock, n.SkipStreak = "1000000000000000000", t0, 77, 1
	n.Hold = &Hold{Code: "oracle_paused", Since: t0}
	st.Halt = Halt{Tripped: true, Reason: "x", At: t0, FailureStreak: 3}
	st.D21.Frozen["rAAPL"] = Frozen{Asset: common.HexToAddress("0xaa"), At: t0, Tx: common.Hash{1}}
	st.D21.Pauses = []time.Time{t0}
	st.D21.Pending = []PendingPause{{Asset: common.HexToAddress("0xab"), Trigger: common.Hash{4}, Index: 2, Block: 499, Attempts: 1}}
	st.Reality.Actions[common.Hash{2}] = &RealityAction{ID: common.Hash{2}, Token: common.HexToAddress("0xbb"), FromBps: 10000, ToBps: 30000, EffectiveAt: t0}
	st.Reality.Trips = []RealityTrip{{Kind: "beacon_upgraded", Block: 9}}
	st.Reality.Consumed[common.Hash{2}] = t0
	st.Reality.CalendarUsed["K"] = common.Hash{2}
	st.Reality.Delisted[common.HexToAddress("0xcc")] = t0
	st.Calendar = []CalendarEvent{{Ticker: "SOXX", Type: Split, ExDate: t0, Ratio: 3}}
	st.Follower = Cursor{Number: 500, Hash: common.Hash{3}}
	st.Alerts["zero_mid|rAAPL"] = t0
	st.AddRun(Run{ID: "r1", At: t0, Pushed: []string{"rAAPL"}})
	require.NoError(t, s.Save(st, t0.Add(time.Minute)))
	require.Equal(t, uint64(2), st.Generation)

	got, err := s.Load()
	require.NoError(t, err)
	want, _ := json.Marshal(st)
	have, _ := json.Marshal(got)
	require.JSONEq(t, string(want), string(have))
	require.Equal(t, "alice", got.Init.Operator)
}

func TestConflictOnStaleGeneration(t *testing.T) {
	s, a := initStore(t)
	b, err := s.Load()
	require.NoError(t, err)
	require.NoError(t, s.Save(a, t0))
	b.Name("rAAPL").SkipStreak = 9
	err = s.Save(b, t0)
	require.ErrorIs(t, err, ErrConflict)
	got, err := s.Load()
	require.NoError(t, err)
	require.Nil(t, got.Names["rAAPL"], "the stale write did not land")
	require.Equal(t, uint64(2), got.Generation)
	require.Equal(t, uint64(1), b.Generation, "a failed save leaves the generation")
}

func TestLoadFailsClosed(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, "arbitrum-c")
	_, err := s.Load()
	require.ErrorIs(t, err, ErrMissing)

	write := func(body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "state.json"), []byte(body), 0o600))
	}
	for name, body := range map[string]string{
		"not json":      `{"schema":1,`,
		"unknown field": `{"schema":1,"generation":1,"profile":"arbitrum-c","halted":false}`,
		"generation 0":  `{"schema":1,"generation":0,"profile":"arbitrum-c"}`,
		"truncated":     "",
		"multiplier":    `{"schema":1,"generation":1,"profile":"arbitrum-c","names":{"rAAPL":{"last_multiplier":"1.0e18","skip_streak":0}}}`,
		"push price":    `{"schema":1,"generation":1,"profile":"arbitrum-c","names":{"rAAPL":{"last_push_price":"junk","skip_streak":0}}}`,
		"null name":     `{"schema":1,"generation":1,"profile":"arbitrum-c","names":{"rAAPL":null}}`,
	} {
		write(body)
		_, err = s.Load()
		require.ErrorIs(t, err, ErrCorrupt, name)
	}
	write(`{"schema":2,"generation":1,"profile":"arbitrum-c"}`)
	_, err = s.Load()
	require.ErrorIs(t, err, ErrSchema)
	write(`{"generation":1,"profile":"arbitrum-c"}`)
	_, err = s.Load()
	require.ErrorIs(t, err, ErrSchema, "no schema field")
	write(`{"schema":1,"generation":1,"profile":"other"}`)
	_, err = s.Load()
	require.ErrorIs(t, err, ErrProfile)
	for _, e := range []error{ErrCorrupt, ErrSchema, ErrProfile} {
		require.False(t, errors.Is(e, ErrMissing))
	}
}

func TestInitRefuses(t *testing.T) {
	s := Open(t.TempDir(), "arbitrum-c")
	_, err := s.Init(false, "alice", "why", t0)
	require.ErrorContains(t, err, "--ack-bootstrap")
	_, err = s.Init(true, "", "why", t0)
	require.ErrorContains(t, err, "operator")
	_, err = s.Load()
	require.ErrorIs(t, err, ErrMissing, "refused inits write nothing")
	_, err = s.Init(true, "alice", "why", t0)
	require.NoError(t, err)
	_, err = s.Init(true, "alice", "again", t0)
	require.ErrorIs(t, err, ErrExists)
}

var labels = []string{"rAAPL", "rMSFT"}

func TestOperatorLogAppliedOnceInOrder(t *testing.T) {
	s, st := initStore(t)
	op := func(name string, args map[string]string) Op {
		return Op{Op: name, Args: args, Operator: "bob", Reason: "review", At: t0}
	}
	require.ErrorContains(t, s.AppendOp(Op{Op: OpHalt}, labels), "--operator and --reason")
	require.ErrorContains(t, s.AppendOp(op("nuke", nil), labels), "unknown operator command")
	require.ErrorContains(t, s.AppendOp(op(OpHold, nil), labels), "missing label")
	require.ErrorContains(t, s.AppendOp(op(OpCalendarAdd, map[string]string{"ticker": "X", "type": "split", "ex_date": "2026-12-01"}), labels), "positive ratio")

	require.NoError(t, s.AppendOp(op(OpHold, map[string]string{"label": "rAAPL"}), labels))
	require.NoError(t, s.AppendOp(op(OpRelease, map[string]string{"label": "rAAPL"}), labels))
	require.NoError(t, s.AppendOp(op(OpRelease, map[string]string{"label": "rMSFT"}), labels)) // not held: recorded, skipped
	require.NoError(t, s.AppendOp(op(OpHalt, nil), labels))
	require.NoError(t, s.AppendOp(op(OpCalendarAdd, map[string]string{"ticker": "soxx", "type": "split", "ex_date": "2026-11-05", "ratio": "3"}), labels))

	entries, err := s.ReadOps(st.Operator.Offset)
	require.NoError(t, err)
	require.Len(t, entries, 5)
	applied := ApplyOps(st, entries, labels)
	require.Len(t, applied, 5)
	require.Equal(t, []string{OpHold, OpRelease, OpRelease, OpHalt, OpCalendarAdd},
		[]string{applied[0].Op.Op, applied[1].Op.Op, applied[2].Op.Op, applied[3].Op.Op, applied[4].Op.Op})
	require.Empty(t, applied[1].Error)
	require.Contains(t, applied[2].Error, "not held")
	require.Equal(t, CodeCommandRejected, applied[2].Code)
	require.Empty(t, applied[1].Code)
	h := st.Names["rAAPL"].Hold
	require.True(t, h.Released, "hold then release, in order")
	require.True(t, st.Halt.Tripped)
	require.Contains(t, st.Halt.Reason, "bob")
	require.Len(t, st.Calendar, 1)
	require.Equal(t, "SOXX|split|2026-11-05|3", st.Calendar[0].Key())

	// Applying the same entries again changes nothing.
	before, _ := json.Marshal(st)
	require.Empty(t, ApplyOps(st, entries, labels))
	after, _ := json.Marshal(st)
	require.JSONEq(t, string(before), string(after))

	// Only new entries are read and applied, after a save and reload.
	require.NoError(t, s.Save(st, t0))
	require.NoError(t, s.AppendOp(op(OpUnhalt, nil), labels))
	st, err = s.Load()
	require.NoError(t, err)
	entries, err = s.ReadOps(st.Operator.Offset)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	ApplyOps(st, entries, labels)
	require.False(t, st.Halt.Tripped)
	require.Len(t, st.Calendar, 1)
}

func TestOperatorLogPartialAndCorruptLines(t *testing.T) {
	s, st := initStore(t)
	f, err := os.OpenFile(filepath.Join(s.dir, "operator.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("garbage\n{\"op\":\"halt\",\"operator\":\"a\",\"reason\":\"r\"}\n{\"op\":\"unha")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	entries, err := s.ReadOps(0)
	require.NoError(t, err)
	require.Len(t, entries, 2, "the partial last line waits")
	applied := ApplyOps(st, entries, labels)
	require.NotEmpty(t, applied[0].Error)
	require.Empty(t, applied[1].Error)
	require.True(t, st.Halt.Tripped)
	require.Equal(t, entries[1].End, st.Operator.Offset)
}

func TestOperatorStateCommands(t *testing.T) {
	st := New("p", Init{})
	tok := common.HexToAddress("0xbb")
	st.Reality.Trips = []RealityTrip{{Kind: "registry_replaced", Token: tok}, {Kind: "beacon_upgraded"}}
	st.Reality.Delisted[tok] = t0
	st.Reality.CalendarUsed["K"] = common.Hash{1}
	run := func(name string, args map[string]string) error {
		return applyOp(st, Op{Op: name, Args: args, Operator: "o", Reason: "r", At: t0})
	}
	require.NoError(t, run(OpClearTrip, map[string]string{"token": "beacon"}))
	require.Len(t, st.Reality.Trips, 1)
	require.Equal(t, tok, st.Reality.Trips[0].Token)
	require.Error(t, run(OpClearTrip, map[string]string{"token": "beacon"}), "nothing left to clear")
	require.NoError(t, run(OpClearTrip, map[string]string{"token": tok.Hex()}))
	require.Empty(t, st.Reality.Trips)
	require.NoError(t, run(OpClearDelisted, map[string]string{"token": tok.Hex()}))
	require.Empty(t, st.Reality.Delisted)
	require.Error(t, run(OpClearDelisted, map[string]string{"token": tok.Hex()}))
	require.NoError(t, run(OpCalendarUnuse, map[string]string{"key": "K"}))
	require.Error(t, run(OpCalendarUse, map[string]string{"key": "K", "action": "0x01"}))
	require.NoError(t, run(OpCalendarUse, map[string]string{"key": "K", "action": common.Hash{7}.Hex()}))
	require.Equal(t, common.Hash{7}, st.Reality.CalendarUsed["K"])
	st.D21.Frozen["rX"] = Frozen{}
	st.Name("rX").Hold = &Hold{Code: "d21_frozen"}
	require.NoError(t, run(OpRelease, map[string]string{"label": "rX"}))
	require.Empty(t, st.D21.Frozen, "release clears the freeze")
}

func TestHaltLatch(t *testing.T) {
	st := New("p", Init{})
	require.False(t, st.RecordFailure("a", t0, 3))
	require.False(t, st.RecordFailure("b", t0, 3))
	st.RecordSuccess()
	require.False(t, st.RecordFailure("c", t0, 3))
	require.False(t, st.RecordFailure("d", t0, 3))
	require.True(t, st.RecordFailure("e", t0, 3))
	require.True(t, st.Halt.Tripped)
	require.Contains(t, st.Halt.Reason, "e")
	require.False(t, st.RecordFailure("f", t0, 3), "trips once")
}

func TestCloneIsDeep(t *testing.T) {
	st := New("p", Init{})
	st.Name("a").SkipStreak = 1
	st.Reality.Consumed[common.Hash{1}] = t0
	c := st.Clone()
	c.Name("a").SkipStreak = 5
	c.Reality.Consumed[common.Hash{2}] = t0
	require.Equal(t, 1, st.Names["a"].SkipStreak)
	require.Len(t, st.Reality.Consumed, 1)
}

func opBy(name string, args map[string]string) Op {
	return Op{Op: name, Args: args, Operator: "bob", Reason: "review", At: t0}
}

// Label arguments must name a profile asset, at append and at apply.
func TestOperatorLogValidatesLabels(t *testing.T) {
	s, st := initStore(t)
	for _, name := range []string{OpHold, OpRelease} {
		require.ErrorContains(t, s.AppendOp(opBy(name, map[string]string{"label": "rNOPE"}), labels), `label "rNOPE" is not an asset`)
	}
	entries, err := s.ReadOps(0)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing logged")

	// A line that bypassed the CLI is rejected when applied.
	applied := ApplyOps(st, []Entry{{Op: opBy(OpHold, map[string]string{"label": "rNOPE"}), End: 10}}, labels)
	require.Equal(t, CodeCommandRejected, applied[0].Code)
	require.Contains(t, applied[0].Error, "not an asset")
	require.Nil(t, st.Names["rNOPE"])
	require.Equal(t, int64(10), st.Operator.Offset, "recorded and passed")
}

// A partial last line (a writer that died) does not swallow the next entry.
func TestAppendOpAfterPartialLine(t *testing.T) {
	s, st := initStore(t)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "operator.log"), []byte(`{"op":"hal`), 0o600))
	require.NoError(t, s.AppendOp(opBy(OpHalt, nil), labels))
	entries, err := s.ReadOps(0)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Error(t, entries[0].Err)
	require.NoError(t, entries[1].Err)
	applied := ApplyOps(st, entries, labels)
	require.Equal(t, CodeCommandRejected, applied[0].Code)
	require.Empty(t, applied[1].Error)
	require.True(t, st.Halt.Tripped)
}

// A log shorter than the applied offset is a distinct error, never "no new
// entries".
func TestReadOpsTruncatedLog(t *testing.T) {
	s, st := initStore(t)
	require.NoError(t, s.AppendOp(opBy(OpHalt, nil), labels))
	require.NoError(t, s.AppendOp(opBy(OpUnhalt, nil), labels))
	entries, err := s.ReadOps(0)
	require.NoError(t, err)
	ApplyOps(st, entries, labels)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "operator.log"), nil, 0o600))
	require.NoError(t, s.AppendOp(opBy(OpHalt, nil), labels)) // shorter than the offset still
	_, err = s.ReadOps(st.Operator.Offset)
	require.ErrorIs(t, err, ErrOplogTruncated)
	_, err = s.ReadOps(0)
	require.NoError(t, err)
}

// The generation follows the file as soon as the rename lands, even when the
// directory sync then fails, so the next save is not a false conflict.
func TestSaveGenerationFollowsRename(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, st := initStore(t)
	require.NoError(t, os.Chmod(s.dir, 0o300)) // no read: opening the directory to sync fails
	err := s.Save(st, t0)
	require.NoError(t, os.Chmod(s.dir, 0o700))
	require.Error(t, err)
	require.Equal(t, uint64(2), st.Generation)
	require.NoError(t, s.Save(st, t0))
	got, err := s.Load()
	require.NoError(t, err)
	require.Equal(t, uint64(3), got.Generation)
}

// N writers each Load, modify and Save (retrying on conflict): every
// successful save is reflected and no update is lost.
func TestConcurrentWritersLoseNoUpdate(t *testing.T) {
	s, _ := initStore(t)
	const n = 16
	var wg sync.WaitGroup
	var conflicts atomic.Int32
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				st, err := s.Load()
				if err != nil {
					errs <- err
					return
				}
				st.Name(fmt.Sprintf("w%d", i)).SkipStreak = i + 1
				err = s.Save(st, t0)
				if errors.Is(err, ErrConflict) {
					conflicts.Add(1)
					continue
				}
				errs <- err
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := s.Load()
	require.NoError(t, err)
	require.Equal(t, uint64(1+n), got.Generation, "one generation per successful save")
	require.Len(t, got.Names, n)
	for i := range n {
		require.Equal(t, i+1, got.Names[fmt.Sprintf("w%d", i)].SkipStreak)
	}
	t.Logf("%d conflicts retried", conflicts.Load())
}
