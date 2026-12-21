package monitor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/state"
)

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s := OpenStore(dir, "arbitrum-c")
	now := time.Now()
	_, err := s.Load()
	require.ErrorIs(t, err, ErrMissing)
	_, err = s.Init(state.Cursor{Number: 5}, "", "why", now)
	require.Error(t, err)
	st, err := s.Init(state.Cursor{Number: 5}, "op", "why", now)
	require.NoError(t, err)
	_, err = s.Init(state.Cursor{Number: 5}, "op", "why", now)
	require.ErrorIs(t, err, state.ErrExists)

	stale, err := s.Load()
	require.NoError(t, err)
	st.Cursor.Number = 6
	require.NoError(t, s.Save(st, now))
	require.ErrorIs(t, s.Save(stale, now), state.ErrConflict)
	got, err := s.Load()
	require.NoError(t, err)
	require.Equal(t, uint64(6), got.Cursor.Number)

	_, err = OpenStore(dir, "other").Load()
	require.ErrorIs(t, err, state.ErrProfile)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "monitor.json"), []byte("{"), 0o600))
	_, err = s.Load()
	require.ErrorIs(t, err, state.ErrCorrupt)
}

type sink struct{ msgs []string }

func (s *sink) send(m string) { s.msgs = append(s.msgs, m) }

func TestRouter(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var out sink
	var logs bytes.Buffer
	r := NewRouter(slog.New(slog.NewJSONHandler(&logs, nil)), "arbitrum-c", out.send, func() time.Time { return now })
	oracle := common.HexToAddress("0x9F9C")
	forced := func(tx string) Finding {
		return Finding{ID: "M-1", Sev: AutoFreeze, Trigger: F1Fallback, Contract: oracle, Event: "AdminPriceForced", Args: "asset=x",
			Call: "adminSetPrice", Sender: common.HexToAddress("0x3CB6"), Tx: common.HexToHash(tx), Expected: "no forced price", Runbook: "R3",
			BlockTime: now.Add(-3 * time.Second)}
	}
	// Two forced prices in one batch page separately (one message, both named).
	r.Events([]Finding{forced("0x01"), forced("0x02"), {ID: "M-23", Sev: Log, Tx: common.HexToHash("0x03")}})
	require.Len(t, out.msgs, 1)
	for _, s := range []string{"**M-1**", common.HexToHash("0x01").Hex(), common.HexToHash("0x02").Hex(), "adminSetPrice", "expected: no forced price", "runbook R3", "intent: none"} {
		require.Contains(t, out.msgs[0], s)
	}
	require.NotContains(t, out.msgs[0], "M-23")
	require.Contains(t, logs.String(), `"block_to_alert_ms":3000`)

	// A standing condition pages once, again after it clears and returns.
	open := map[string]time.Time{}
	cond := Finding{ID: "M-17", Sev: Page, Contract: oracle, Subject: "oracle.keeper"}
	out.msgs = nil
	r.Conditions(open, "diff", []Finding{cond})
	r.Conditions(open, "diff", []Finding{cond})
	require.Len(t, out.msgs, 1)
	r.Conditions(open, "diff", nil)
	r.Conditions(open, "diff", []Finding{cond})
	require.Len(t, out.msgs, 2)
	// Another class does not clear it.
	r.Conditions(open, "beat", nil)
	r.Conditions(open, "diff", []Finding{cond})
	require.Len(t, out.msgs, 2)
}

// A rescanned log (same tx and index) is routed once; another index is not folded.
func TestWatcherDedup(t *testing.T) {
	exp := fixtureExpect(t, nil)
	store := OpenStore(t.TempDir(), "arbitrum-c")
	st, err := store.Init(state.Cursor{Number: 9}, "op", "test", time.Now())
	require.NoError(t, err)
	var logs bytes.Buffer
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }
	w := &Watcher{d: Deps{Exp: exp, Store: store, Router: NewRouter(slog.New(slog.NewJSONHandler(&logs, nil)), "c", nil, now), Now: now,
		Log: slog.New(slog.NewJSONHandler(&logs, nil))}, st: st, dec: NewDecoder(exp), txs: map[common.Hash]chain.Tx{}}
	refresh := encode(t, exp.M.Oracle.Address, "PricesRefreshed(address[])", []any{[]any{"0xaba5e0c80e9f58e391214689fb342049c0d31892"}}, nil)
	refresh.TxHash, refresh.BlockNumber, refresh.Index = common.HexToHash("0xaa"), 10, 1
	other := refresh
	other.Index = 2
	b := func(n uint64, ls ...types.Log) chain.Batch {
		return chain.Batch{Block: issuer.Block{Number: n, Hash: common.BigToHash(common.Big1)}, Logs: ls}
	}
	w.Handle(context.Background(), b(10, refresh))
	w.Handle(context.Background(), b(11, refresh, other))
	require.Equal(t, 2, strings.Count(logs.String(), `"msg":"finding"`))
	require.Equal(t, uint64(11), w.st.Cursor.Number)
	saved, err := store.Load()
	require.NoError(t, err)
	require.Len(t, saved.Seen, 2)
	require.False(t, errors.Is(w.fatal, state.ErrConflict))
}
