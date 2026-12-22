package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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
// logged while the hub's incident is open or just closed, else paged, and
// by anyone else paged (M-60).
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
	// The incident closed seconds ago (a person unpaused before the scan):
	// a freeze key's pause is logged, anyone else's still pages.
	frz.st = FreezeState{Closed: map[common.Address]time.Time{hub: now().Add(-5 * time.Second)}}
	late := ev(addrs["$p1"], "HubPaused(address indexed,uint40)", []any{"$hub", "1800086400"}, "0x06", addrs["$freeze"])
	lateOther := ev(addrs["$p1"], "HubPaused(address indexed,uint40)", []any{"$hub", "1800086400"}, "0x07", addrs["$other"])
	w.Handle(context.Background(), chain.Batch{Block: issuer.Block{Number: 12, Hash: common.HexToHash("0x0c")}, Logs: []types.Log{late, lateOther}})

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
	require.Equal(t, "log", sev[late.TxHash.Hex()])
	require.Equal(t, "page", sev[lateOther.TxHash.Hex()])
	require.Contains(t, reason[stolen.TxHash.Hex()], "no open incident")
	require.Contains(t, reason[unpaused.TxHash.Hex()], absorbed.Hex(), "M-61 names the absorbed triggers")
}

// node is a one-endpoint JSON-RPC chain: blocks above fork are on branch
// (a reorg changes it); a log is served on its branch ("" below the fork).
type node struct {
	mu     sync.Mutex
	id     uint64
	head   uint64
	fork   uint64
	branch string
	logs   []nodeLog
	from   common.Address // every transaction's sender
	down   bool           // every request but eth_chainId fails
}

type nodeLog struct {
	l      types.Log
	branch string
}

func (n *node) hash(b uint64) common.Hash {
	if b > n.fork {
		return crypto.Keccak256Hash([]byte(n.branch + fmt.Sprint(b)))
	}
	return crypto.Keccak256Hash([]byte(fmt.Sprint(b)))
}

func (n *node) block(b uint64) map[string]any {
	return map[string]any{"number": hexutil.Uint64(b), "hash": n.hash(b), "timestamp": hexutil.Uint64(1_800_000_000 + b)}
}

func (n *node) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down && req.Method != "eth_chainId" {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	var res any
	switch req.Method {
	case "eth_chainId":
		res = hexutil.Uint64(n.id)
	case "eth_blockNumber":
		res = hexutil.Uint64(n.head)
	case "eth_getBlockByNumber":
		var tag string
		_ = json.Unmarshal(req.Params[0], &tag)
		b := n.head
		if tag != "latest" {
			b, _ = hexutil.DecodeUint64(tag)
		}
		if b <= n.head {
			res = n.block(b)
		}
	case "eth_getLogs":
		var q struct{ FromBlock, ToBlock hexutil.Uint64 }
		_ = json.Unmarshal(req.Params[0], &q)
		out := []types.Log{}
		for _, nl := range n.logs {
			b := nl.l.BlockNumber
			if b >= uint64(q.FromBlock) && b <= uint64(q.ToBlock) && b <= n.head && nl.branch == map[bool]string{true: n.branch, false: ""}[b > n.fork] {
				l := nl.l
				l.BlockHash, l.BlockTimestamp = n.hash(b), 1_800_000_000+b
				out = append(out, l)
			}
		}
		res = out
	case "eth_getTransactionByHash":
		res = map[string]any{"from": n.from, "input": "0x748747e6"}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
}

func (n *node) set(f func()) { n.mu.Lock(); f(); n.mu.Unlock() }

// The watcher acts at its own pin depth (default 2, not the keeper
// profile's 20) and rewinds and rescans a reorg deeper than that: a
// trigger re-included on the new branch is not handed over twice, one only
// on the new branch is, and nothing is lost.
func TestWatcherPinAndReorg(t *testing.T) {
	exp, addrs := rowExpect(t)
	require.EqualValues(t, 20, exp.Profile.Follower.PinDepth)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n := &node{id: exp.Profile.ChainID, head: 100, fork: 1 << 62, from: addrs["$devWallet"]}
	srv := httptest.NewServer(n)
	defer srv.Close()
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: []string{srv.URL}}, exp.Profile)
	require.NoError(t, err)
	defer client.Close()
	store := OpenStore(t.TempDir(), "arbitrum-c")
	_, err = store.Init(state.Cursor{Number: 100, Hash: n.hash(100)}, "op", "test", time.Now())
	require.NoError(t, err)
	var logs bytes.Buffer
	lw := &syncWriter{w: &logs}
	log := slog.New(slog.NewJSONHandler(lw, nil))
	frz := &fakeFreezer{}
	w, err := New(ctx, Deps{Exp: exp, Client: client, Store: store, Router: NewRouter(log, "c", nil, time.Now), Freezer: frz, Log: log, Now: time.Now})
	require.NoError(t, err)
	w.Start(ctx)
	ev := func(sig string, vals []any, tx string, b uint64, branch string) nodeLog {
		l := encode(t, addrs["$oracle"], sig, vals, addrs)
		l.TxHash, l.BlockNumber = common.HexToHash(tx), b
		return nodeLog{l, branch}
	}
	keeper := func(b uint64, branch string) nodeLog {
		return ev("KeeperUpdated(address indexed,address indexed)", []any{"$devWallet", "$other"}, "0x0a", b, branch)
	}

	n.set(func() { n.logs, n.head = []nodeLog{keeper(102, "")}, 104 })
	require.NoError(t, w.Sync(ctx))
	require.Len(t, frz.triggers, 1, "a trigger 2 blocks deep is acted on")

	n.set(func() {
		n.fork, n.branch, n.head = 101, "b", 106
		n.logs = []nodeLog{keeper(103, "b"), ev("AdminTransferStarted(address indexed,address indexed)", []any{"$devWallet", "$other"}, "0x0b", 104, "b")}
	})
	require.NoError(t, w.Sync(ctx))
	require.Equal(t, []string{"M-9", "M-10"}, []string{frz.triggers[0].ID, frz.triggers[len(frz.triggers)-1].ID})
	require.Len(t, frz.triggers, 2, "the re-included trigger is not handed over again")
	require.Equal(t, 1, strings.Count(lw.String(), `"name":"reorg"`))
	require.Equal(t, 1, strings.Count(lw.String(), `"tx_hash":"`+common.HexToHash("0x0a").Hex()))
	require.Equal(t, uint64(104), w.State().Cursor.Number)
	require.Equal(t, n.hash(104), w.State().Cursor.Hash)
}

// An endpoint that fails 3 reads in a row alerts M-86 from the watcher,
// once per reminder while it stays down, and its recovery is noted.
func TestWatcherDeadEndpoint(t *testing.T) {
	exp, _ := rowExpect(t)
	ctx := context.Background()
	var urls []string
	var nodes []*node
	for range 3 {
		n := &node{id: exp.Profile.ChainID, head: 100, fork: 1 << 62}
		srv := httptest.NewServer(n)
		defer srv.Close()
		nodes, urls = append(nodes, n), append(urls, srv.URL)
	}
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: urls}, exp.Profile)
	require.NoError(t, err)
	defer client.Close()
	store := OpenStore(t.TempDir(), "arbitrum-c")
	_, err = store.Init(state.Cursor{Number: 100, Hash: nodes[0].hash(100)}, "op", "test", time.Now())
	require.NoError(t, err)
	var out sink
	now := time.Unix(1_800_000_000, 0)
	log := slog.New(slog.DiscardHandler)
	w, err := New(ctx, Deps{Exp: exp, Client: client, Store: store, Router: NewRouter(log, "c", out.send, func() time.Time { return now }),
		Log: log, Now: func() time.Time { return now }})
	require.NoError(t, err)
	about := func(s string) (n int) {
		for _, m := range out.msgs {
			if strings.Contains(m, "**M-86**") && strings.Contains(m, s) {
				n++
			}
		}
		return n
	}
	nodes[1].set(func() { nodes[1].down = true })
	for range 2 {
		w.Heartbeat(ctx)
	}
	require.Zero(t, about("rpc1"), "two failed reads")
	for range 3 {
		w.Heartbeat(ctx)
	}
	require.Equal(t, 1, about("endpoint down"))
	require.Equal(t, 1, about("rpc1"))
	now = now.Add(Reminder)
	w.Heartbeat(ctx)
	require.Equal(t, 2, about("endpoint down"), "reminder")
	nodes[1].set(func() { nodes[1].down = false })
	w.Heartbeat(ctx)
	require.Equal(t, 1, about("endpoint recovered"))
	w.Heartbeat(ctx)
	require.Equal(t, 1, about("endpoint recovered"))
	require.Equal(t, 2, about("endpoint down"))
}

// The calendar decides whether a silent keeper pages (M-23): not on a holiday,
// not after an early close, yes on a trading day. With no fresh calendar the
// weekday rule applies and M-86 alerts (never pages) once per reminder.
func TestWatcherCalendar(t *testing.T) {
	exp, _ := rowExpect(t)
	ctx := context.Background()
	n := &node{id: exp.Profile.ChainID, head: 100, fork: 1 << 62}
	srv := httptest.NewServer(n)
	defer srv.Close()
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: []string{srv.URL}}, exp.Profile)
	require.NoError(t, err)
	defer client.Close()
	store := OpenStore(t.TempDir(), "arbitrum-c")
	_, err = store.Init(state.Cursor{Number: 100, Hash: n.hash(100)}, "op", "test", time.Now())
	require.NoError(t, err)

	// beats runs a watcher started at start through a beat 90 minutes later (the keeper's
	// cadence is 30 min: silent for three pushes) and returns what it sent.
	beats := func(cal *Calendar, start time.Time) (*Watcher, *sink, *time.Time) {
		out, now := &sink{}, start
		log := slog.New(slog.DiscardHandler)
		w, err := New(ctx, Deps{Exp: exp, Client: client, Store: store, Router: NewRouter(log, "c", out.send, func() time.Time { return now }),
			Calendar: cal, Log: log, Now: func() time.Time { return now }})
		require.NoError(t, err)
		now = start.Add(90 * time.Minute)
		w.Heartbeat(ctx)
		return w, out, &now
	}
	count := func(out *sink, s string) (c int) {
		for _, m := range out.msgs {
			if strings.Contains(m, s) {
				c++
			}
		}
		return c
	}
	const m23, m86 = "**M-23** page", "**M-86** alert"

	for name, c := range map[string]struct {
		fetched, start time.Time
		pages          bool
	}{
		"holiday":                 {ny(2026, 12, 24, 12, 0), ny(2026, 12, 25, 10, 0), false},
		"after an early close":    {ny(2026, 12, 23, 12, 0), ny(2026, 12, 24, 13, 30), false},
		"a trading day":           {ny(2026, 12, 27, 12, 0), ny(2026, 12, 28, 10, 0), true},
		"early close day, before": {ny(2026, 12, 23, 12, 0), ny(2026, 12, 24, 10, 0), true},
	} {
		_, out, _ := beats(loaded(t, c.fetched), c.start)
		require.Equal(t, c.pages, count(out, m23) == 1, name)
		require.Zero(t, count(out, "M-86"), name+": a fresh calendar is quiet")
	}

	// No calendar fetched: the holiday pages by the weekday rule, M-86 alerts once per reminder.
	w, out, now := beats(NewCalendarAt("http://unused", "k", "s"), ny(2026, 12, 25, 10, 0))
	require.Equal(t, 1, count(out, m23), "the weekday rule pages on a holiday")
	require.Equal(t, 1, count(out, m86))
	require.Contains(t, strings.Join(out.msgs, "\n"), "market calendar unavailable: holiday false pages possible")
	require.Zero(t, count(out, "**M-86** page"))
	w.Heartbeat(ctx)
	require.Equal(t, 1, count(out, m86), "quiet within the reminder")
	*now = now.Add(Reminder)
	w.Heartbeat(ctx)
	require.Equal(t, 2, count(out, m86), "again after it")

	// A calendar gone stale alerts the same way.
	_, out, _ = beats(loaded(t, ny(2026, 12, 21, 12, 0)), ny(2026, 12, 25, 10, 0))
	require.Equal(t, 1, count(out, m86))
	require.Contains(t, strings.Join(out.msgs, "\n"), "last fetched 2026-12-21T17:00:00Z")

	// Not wired (nil): the weekday rule and no alert.
	_, out, _ = beats(nil, ny(2026, 12, 25, 10, 0))
	require.Equal(t, 1, count(out, m23))
	require.Zero(t, count(out, "M-86"))
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.String()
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
