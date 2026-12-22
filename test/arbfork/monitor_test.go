package arbfork

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// MonitorForkBlock is after instance C's S1 stage (block 532,204,265).
const MonitorForkBlock = "535500000"

type freezer struct {
	mu sync.Mutex
	ts []monitor.Trigger
}

func (f *freezer) Freeze(_ context.Context, t monitor.Trigger) {
	f.mu.Lock()
	f.ts = append(f.ts, t)
	f.mu.Unlock()
}

func (f *freezer) Release(common.Address) []common.Hash { return nil }

func (f *freezer) State() monitor.FreezeState { return monitor.FreezeState{} }

// findings are the finding log lines written so far.
func (l *lockedWriter) findings() []map[string]any {
	l.mu.Lock()
	text := l.w.String()
	l.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(text, "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "finding" {
			out = append(out, m)
		}
	}
	return out
}

func cd(sig string, words ...common.Hash) []byte {
	b := crypto.Keccak256([]byte(sig))[:4]
	for _, w := range words {
		b = append(b, w.Bytes()...)
	}
	return b
}

func aw(a common.Address) common.Hash { return common.BytesToHash(a.Bytes()) }

func uw(v int64) common.Hash { return common.BigToHash(big.NewInt(v)) }

// TestMonitorInstanceC runs the watcher against a fork of instance C, stages
// control changes as the dev wallet (C's oracle admin, router and vault
// governor, P1 admin and guardian), and checks rows, severities, triggers,
// attribution, the state diff, the cursor restart and the missing-state refusal.
func TestMonitorInstanceC(t *testing.T) {
	url := requireTools(t)
	ctx := context.Background()
	anvilURL, rc := sharedFork(t, url, MonitorForkBlock)
	var snap string
	require.NoError(t, rc.CallContext(ctx, &snap, "evm_snapshot"))
	t.Cleanup(func() { _ = rc.CallContext(context.Background(), new(bool), "evm_revert", snap) })
	h := &harness{t: t, ctx: ctx, rpc: rc, eth: ethclient.NewClient(rc)}

	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.Follower.PinDepth = 0 // anvil mines a block per transaction
	exp, err := monitor.Load(p)
	require.NoError(t, err)
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: []string{anvilURL}}, p)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	dir := t.TempDir()
	store := monitor.OpenStore(dir, p.Name)

	logs := &lockedWriter{w: &bytes.Buffer{}, mu: &sync.Mutex{}}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	frz := &freezer{}
	var sent []string
	newWatcher := func() (*monitor.Watcher, error) {
		return monitor.New(ctx, monitor.Deps{Exp: exp, Client: client, Store: store, Freezer: frz, Log: log, Now: time.Now,
			Router: monitor.NewRouter(log, p.Name, func(m string) { sent = append(sent, m) }, time.Now)})
	}

	// No state: refuses to start (never a lookback).
	_, err = newWatcher()
	require.ErrorIs(t, err, monitor.ErrMissing)

	head, err := client.Safe(ctx)
	require.NoError(t, err)
	_, err = store.Init(state.Cursor{Number: head.Number, Hash: head.Hash}, "test", "fork", time.Now())
	require.NoError(t, err)
	w, err := newWatcher()
	require.NoError(t, err)
	wctx, cancel := context.WithCancel(ctx)
	w.Start(wctx)
	require.NoError(t, w.Sync(ctx))

	// The state diff of C as forked: report, and no F2 difference. The fork's
	// first multicalls fetch remote state and can time out (M-86): warm it up.
	for i := 0; i < 6; i++ {
		logs.reset()
		w.Diff(ctx)
		warm := true
		for _, f := range logs.findings() {
			warm = warm && f["id"] != "M-86"
		}
		if warm {
			break
		}
	}
	// Escrows cannot be borrowed (no IRM), so only their supply cap must be finite.
	for _, f := range logs.findings() {
		t.Logf("diff before staging: %v %v %v %v %v", f["id"], f["severity"], f["trigger"], f["subject"], f["args"])
		require.NotEqual(t, "F2", f["trigger"], "%v", f)
	}
	logs.reset()

	m := exp.M
	dev := m.Roles.OracleAdmin
	o, hub, r, p1 := m.Oracle.Address, m.Hubs[0].Address, m.Router, m.P1.Address
	rAAPL := common.HexToAddress("0xaBa5e0C80e9f58E391214689fB342049C0d31892")
	dead, beef := common.HexToAddress("0xdead"), common.HexToAddress("0xbeef")
	type stage struct {
		to      common.Address
		data    []byte
		id, sev string
		trigger string
		call    string
	}
	stages := []stage{
		{o, cd("setKeeper(address)", aw(dead)), "M-9", "auto-freeze", "F2", "setKeeper"},
		{o, cd("setAssetThresholds(address,uint16,uint16)", aw(rAAPL), uw(5000), uw(6000)), "M-4", "auto-freeze", "F2", "setAssetThresholds"},
		{o, cd("setAssetThresholds(address,uint16,uint16)", aw(rAAPL), uw(1000), uw(2000)), "M-5", "alert", "", "setAssetThresholds"},
		{o, cd("setMaxPriceAge(uint256)", uw(604800)), "M-6", "auto-freeze", "F2", "setMaxPriceAge"},
		{o, cd("transferAdmin(address)", aw(beef)), "M-10", "auto-freeze", "F2", "transferAdmin"},
		{p1, cd("pause(address,uint256)", aw(hub), uw(3600)), "M-60", "page", "", "pause"},
		{p1, cd("unpause(address)", aw(hub)), "M-61", "page", "", "unpause"},
		{hub, cd("setHookConfig(address,uint32)", aw(common.Address{}), uw(0)), "M-40", "auto-freeze", "F2", "setHookConfig"},
		{r, cd("govSetConfig(address,address,address)", aw(rAAPL), aw(m.External.USD), aw(dead)), "M-33", "auto-freeze", "F2", "govSetConfig"},
	}
	txs := map[string]stage{}
	t0 := time.Now()
	for _, s := range stages {
		rcpt := h.sendAs(dev, s.to, s.data)
		txs[rcpt.TxHash.Hex()] = s
	}
	require.NoError(t, w.Sync(ctx))
	t.Logf("staged %d transactions, synced in %s", len(stages), time.Since(t0).Round(time.Millisecond))
	got := logs.findings()
	for tx, s := range txs {
		var match []map[string]any
		for _, f := range got {
			if f["tx_hash"] == tx {
				match = append(match, f)
			}
		}
		require.Len(t, match, 1, "%s %s", s.id, tx)
		f := match[0]
		require.Equal(t, s.id, f["id"], tx)
		require.Equal(t, s.sev, f["severity"], s.id)
		require.Equal(t, s.trigger, or(f["trigger"]), s.id)
		require.Equal(t, dev.Hex(), f["sender"], s.id)
		require.Equal(t, s.call, f["call"], s.id)
		t.Logf("%s %s %s block_to_alert_ms=%v", s.id, f["severity"], s.call, f["block_to_alert_ms"])
	}
	require.Len(t, got, len(stages))
	frz.mu.Lock()
	var fromEvents []string
	for _, tr := range frz.ts {
		if tr.Tx != (common.Hash{}) {
			fromEvents = append(fromEvents, tr.ID)
		}
	}
	frz.mu.Unlock()
	require.ElementsMatch(t, []string{"M-9", "M-4", "M-6", "M-10", "M-40", "M-33"}, fromEvents)
	require.NotEmpty(t, sent)

	// The diff after staging sees the changed state (an event-triggered diff may
	// already have reported it: an open difference is not reported twice).
	w.Diff(ctx)
	diff := map[string]map[string]any{}
	for _, f := range logs.findings() {
		diff[fmt.Sprint(f["subject"])] = f
	}
	for subject, want := range map[string][2]string{
		"oracle.keeper": {"M-17", "F2"}, "oracle.pendingAdmin": {"M-17", "F2"}, "oracle.maxPriceAge": {"M-17", ""},
		"hub reality.hook target": {"M-40", "F2"}, "rAAPL route": {"M-33", "F2"},
	} {
		f, ok := diff[subject]
		require.True(t, ok, "diff misses %s", subject)
		require.Equal(t, want[0], f["id"], subject)
		require.Equal(t, want[1], or(f["trigger"]), subject)
	}

	// Restart from the cursor: events mined while stopped are seen once,
	// earlier ones are not routed again.
	w.Close()
	cancel()
	logs.reset()
	later := []stage{
		{o, cd("setAnchorWindow(uint256)", uw(3600)), "M-8", "auto-freeze", "F2", "setAnchorWindow"},
		{hub, cd("setHookConfig(address,uint32)", aw(p1), uw(20579)), "", "log", "", ""},
	}
	var laterTx []string
	for _, s := range later {
		laterTx = append(laterTx, h.sendAs(dev, s.to, s.data).TxHash.Hex())
	}
	w2, err := newWatcher()
	require.NoError(t, err)
	w2.Start(ctx)
	require.NoError(t, w2.Sync(ctx))
	got = logs.findings()
	require.Len(t, got, 2, "restart: %v", got)
	for i, f := range got {
		require.Equal(t, laterTx[i], f["tx_hash"])
		require.Equal(t, later[i].id, f["id"])
		require.Equal(t, later[i].sev, f["severity"])
	}
	w2.Close()
	_ = os.Remove(dir)
}

func or(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) reset() {
	l.mu.Lock()
	l.w.Reset()
	l.mu.Unlock()
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
