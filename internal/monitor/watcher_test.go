package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type fakeFreezer struct {
	triggers []Trigger
	released []common.Address
	st       FreezeState
}

func (f *fakeFreezer) Freeze(_ context.Context, t Trigger) { f.triggers = append(f.triggers, t) }
func (f *fakeFreezer) State() FreezeState                  { return f.st }
func (f *fakeFreezer) Release(hub common.Address) []common.Hash {
	f.released = append(f.released, hub)
	return f.st.Incidents[hub].Triggers
}

// The freezer gets the asset and t0 of an F1-fallback trigger, a Release on
// HubUnpaused (M-61), and its state is saved; a P1 pause by a freeze key is
// logged, by anyone else paged (M-60).
func TestWatcherFreezer(t *testing.T) {
	exp, addrs := rowExpect(t)
	store := OpenStore(t.TempDir(), "arbitrum-c")
	st, err := store.Init(state.Cursor{Number: 9}, "op", "test", time.Now())
	require.NoError(t, err)
	var logs bytes.Buffer
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }
	hub := addrs["$hub"]
	absorbed := common.HexToHash("0xab")
	frz := &fakeFreezer{st: FreezeState{Incidents: map[common.Address]Incident{hub: {Opened: now(), Triggers: []common.Hash{absorbed}}}}}
	w := &Watcher{d: Deps{Exp: exp, Store: store, Router: NewRouter(slog.New(slog.NewJSONHandler(&logs, nil)), "c", nil, now), Now: now,
		Freezer: frz, Log: slog.New(slog.NewJSONHandler(&logs, nil))}, st: st, dec: NewDecoder(exp), txs: map[common.Hash]chain.Tx{}}
	w.dec.Paused = func(context.Context, common.Address, common.Hash) (bool, error) { return false, nil }
	ev := func(at common.Address, sig string, vals []any, tx string, from common.Address) types.Log {
		l := encode(t, at, sig, vals, addrs)
		l.TxHash, l.BlockNumber, l.BlockTimestamp = common.HexToHash(tx), 10, 1_799_999_990
		w.txs[l.TxHash] = chain.Tx{From: from}
		return l
	}
	forced := ev(addrs["$oracle"], "AdminPriceForced(address indexed,uint128)", []any{"$asset", "5"}, "0x01", addrs["$devWallet"])
	byKey := ev(addrs["$p1"], "HubPaused(address indexed,uint40)", []any{"$hub", "1800086400"}, "0x02", addrs["$freeze"])
	byOther := ev(addrs["$p1"], "HubPaused(address indexed,uint40)", []any{"$hub", "1800086400"}, "0x03", addrs["$other"])
	unpaused := ev(addrs["$p1"], "HubUnpaused(address indexed)", []any{"$hub"}, "0x04", addrs["$devWallet"])
	w.Handle(context.Background(), chain.Batch{Block: issuer.Block{Number: 10, Hash: common.HexToHash("0x0a")}, Logs: []types.Log{forced, byKey, byOther, unpaused}})
	saved, err := store.Load()
	require.NoError(t, err)
	require.Contains(t, saved.Freeze.Incidents, hub)
	// A freeze key's pause with no open incident for the hub: a stolen key pages (Monitor.md 5.10).
	frz.st = FreezeState{}
	stolen := ev(addrs["$p1"], "HubPaused(address indexed,uint40)", []any{"$hub", "1800086400"}, "0x05", addrs["$freeze"])
	w.Handle(context.Background(), chain.Batch{Block: issuer.Block{Number: 11, Hash: common.HexToHash("0x0b")}, Logs: []types.Log{stolen}})

	require.Len(t, frz.triggers, 1)
	require.Equal(t, F1Fallback, frz.triggers[0].Kind)
	require.Equal(t, addrs["$asset"], frz.triggers[0].Target)
	require.Equal(t, time.Unix(1_799_999_990, 0).UTC(), frz.triggers[0].BlockTime)
	require.Equal(t, []common.Address{hub}, frz.released)
	sev, reason := map[string]string{}, map[string]string{}
	for _, line := range strings.Split(logs.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "finding" {
			sev[m["tx_hash"].(string)], reason[m["tx_hash"].(string)] = m["severity"].(string), fmt.Sprint(m["reason"])
		}
	}
	require.Equal(t, "log", sev[byKey.TxHash.Hex()])
	require.Equal(t, "page", sev[byOther.TxHash.Hex()])
	require.Equal(t, "page", sev[stolen.TxHash.Hex()])
	require.Contains(t, reason[stolen.TxHash.Hex()], "no open incident")
	require.Contains(t, reason[unpaused.TxHash.Hex()], absorbed.Hex(), "M-61 names the absorbed triggers")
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
