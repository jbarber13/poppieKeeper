package arbfork

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/monitor"
)

const timingRuns = 10

// Budgets (Monitor.md 3.3), per stage, in ms. The F1 fallback's decide
// stage holds the 30 s wait for the keeper's F1 by design.
var budgets = map[string]int64{"detect": 5000, "decide": 5000, "submit": 10000, "mined": 30000, "total": 60000, "page": 30000}

var stages = []string{"detect", "decide", "submit", "mined", "total", "page"}

type stats struct{ Min, Median, P95, Max int64 }

type timingRow struct {
	Trigger string             `json:"trigger"`
	Runs    int                `json:"runs"`
	MS      map[string][]int64 `json:"ms"`
	Stats   map[string]stats   `json:"stats"`
	Budget  map[string]int64   `json:"budget_ms"`
	Pass    map[string]bool    `json:"pass"`
}

// TestFreezeTiming (POP-128, Monitor.md 5.11 item 4) stages each trigger
// timingRuns times on a fork of instance C mining every 250 ms, with the
// monitor's pin depth (2; the keeper profile keeps 20) and the real
// cadences (follower poll 1 s, freeze tick 2 s, receipt poll 1 s, read
// deadline 5 s), and measures in wall-clock ms from
// the trigger receipt: detect (finding logged), decide, submit and mined
// (the freeze service's timing record; mined is the receipt seen by the
// service), total and page (first chat message naming the trigger). Each
// run reverts to a snapshot and uses a fresh watcher, store and freeze
// service. Writes $TIMING_OUT/timing.json and timing.md, then asserts the
// p95 of each stage against its budget.
func TestFreezeTiming(t *testing.T) {
	if os.Getenv("ARBFORK_TIMING") == "" {
		t.Skip("ARBFORK_TIMING not set (slow)")
	}
	out := os.Getenv("TIMING_OUT")
	require.NotEmpty(t, out, "TIMING_OUT")
	require.NoError(t, os.MkdirAll(filepath.Join(out, "logs"), 0o755))
	ctx := context.Background()
	h, anvilURL := cFork(t, ctx, "--block-time", "0.25")
	p, exp := expC(t, 20)
	exp.C.PinDepth = nil // the monitor's default, not the keeper's 20
	client := dialC(t, ctx, p, anvilURL)
	m := exp.M
	dev, o, hub := m.Roles.OracleAdmin, m.Oracle.Address, m.Hubs[0].Address

	guardian, capsKey := newKey(t), newKey(t)
	guardians(h, exp, guardian)
	evc := common.BytesToAddress(h.view(hub, cd("EVC()")))
	gov := deployGovernor(h, dev, evc)
	h.sendAs(dev, gov, cd("grantRole(bytes32,address)", common.BytesToHash(h.view(gov, cd("CAPS_EMERGENCY_ROLE()"))), aw(capsKey.Address())))
	h.sendAs(dev, gov, cd("grantRole(bytes32,address)", common.BytesToHash(common.RightPadBytes(cd("setHookConfig(address,uint32)"), 32)), aw(dev)))
	h.sendAs(dev, hub, cd("setGovernorAdmin(address)", aw(gov)))
	h.call("anvil_setBalance", capsKey.Address(), "0x8AC7230489E80000")
	exp.C.Governor = &gov
	exp.C.FreezeKeys = append(exp.C.FreezeKeys, capsKey.Address())
	exp.M.Roles.VaultGovernor = gov
	assets := unpausedAssets(h, o, p)
	require.NotEmpty(t, assets)

	// Past the pin depth, so a run's cursor starts after the setup.
	setup := h.head()
	eventually(t, "idle blocks", func() bool { return h.head() > setup+2*p.Follower.PinDepth })
	warm(t, ctx, exp, client)
	var snap hexutil.Big
	require.NoError(t, h.rpc.CallContext(ctx, &snap, "evm_snapshot"))

	rAAPL := common.HexToAddress("0xaBa5e0C80e9f58E391214689fB342049C0d31892")
	type trigger struct {
		name    string
		to      common.Address
		data    []byte
		actions []string
		f1      bool
	}
	triggers := []trigger{
		{"F2 setKeeper (M-9)", o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))), []string{"pause"}, false},
		{"F2 setAssetThresholds loosened (M-4)", o, cd("setAssetThresholds(address,uint16,uint16)", aw(rAAPL), uw(5000), uw(6000)), []string{"pause"}, false},
		{"F2 setMaxPriceAge raised (M-6)", o, cd("setMaxPriceAge(uint256)", uw(604800)), []string{"pause"}, false},
		{"F2 transferAdmin (M-10)", o, cd("transferAdmin(address)", aw(common.HexToAddress("0xbeef"))), []string{"pause"}, false},
		{"F2 router govSetConfig (M-33)", m.Router, cd("govSetConfig(address,address,address)", aw(rAAPL), aw(m.External.USD), aw(common.HexToAddress("0xdead"))), []string{"pause"}, false},
		{"F2 hub hook removed (M-40)", gov, append(cd("setHookConfig(address,uint32)", aw(common.Address{}), uw(0)), hub.Bytes()...), []string{"pause", "caps"}, false},
		{"F1 fallback adminSetPrice (M-1)", o, cd("adminSetPrice(address,uint128)", aw(assets[0]), uw(1e18)), []string{"pause"}, true},
	}

	// One discarded run fills anvil's cache of C's state (a cold fork reads it upstream).
	var rows []*timingRow
	for i, tr := range append([]trigger{triggers[0]}, triggers...) {
		ms := map[string]map[string][]int64{}
		n := timingRuns
		if i == 0 {
			n = 1
		}
		for run := range n {
			h.call("evm_revert", snap)
			require.NoError(t, h.rpc.CallContext(ctx, &snap, "evm_snapshot"))
			// anvil loses state at blocks before a revert: start past it.
			at := h.head()
			eventually(t, "safe block past the snapshot", func() bool { return h.head() > at+p.Follower.PinDepth+4 })
			logPath := filepath.Join(out, "logs", fmt.Sprintf("%d-%d.log", i, run))
			for action, r := range timeRun(t, logPath, h, client, exp, guardian, capsKey, dev, tr.to, tr.data, tr.actions) {
				if ms[action] == nil {
					ms[action] = map[string][]int64{}
				}
				for k, v := range r {
					ms[action][k] = append(ms[action][k], v)
				}
			}
		}
		if i == 0 {
			continue
		}
		for _, action := range tr.actions {
			name := tr.name
			if len(tr.actions) > 1 {
				name += map[string]string{"pause": ": P1 pause", "caps": ": borrow-cap freeze"}[action]
			}
			row := &timingRow{Trigger: name, Runs: n, MS: ms[action], Stats: map[string]stats{}, Budget: map[string]int64{}, Pass: map[string]bool{}}
			for _, s := range stages {
				b := budgets[s]
				if tr.f1 && s == "decide" {
					b += 30000
				}
				row.Stats[s], row.Budget[s] = statsOf(row.MS[s]), b
				row.Pass[s] = row.Stats[s].P95 <= b
			}
			rows = append(rows, row)
		}
	}
	raw, err := json.MarshalIndent(rows, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(out, "timing.json"), raw, 0o644))
	md := timingMD(rows)
	require.NoError(t, os.WriteFile(filepath.Join(out, "timing.md"), []byte(md), 0o644))
	t.Log("\n" + md)
	for _, r := range rows {
		for _, s := range stages {
			assert.LessOrEqual(t, r.Stats[s].P95, r.Budget[s], "%s: %s p95", r.Trigger, s)
		}
	}
}

// timeRun runs one watcher and freeze service, stages a trigger as the dev
// wallet and returns per action the stage durations in ms.
func timeRun(t *testing.T, logPath string, h *harness, client *chain.Client, exp *monitor.Expect, guardian, capsKey *chain.Local, dev, to common.Address,
	data []byte, actions []string) map[string]map[string]int64 {
	ctx, cancel := context.WithCancel(h.ctx)
	ob := newObs(exp.Profile)
	svc := newFreeze(t, ctx, client, exp.Profile, exp, guardian, capsKey, 0, 0, ob.router.Events, ob.log)
	w := newWatcher(t, ctx, exp, client, svc, ob)
	var wg sync.WaitGroup
	wg.Go(func() { svc.Run(ctx) })
	wg.Go(func() { _ = w.Run(ctx) })
	defer func() {
		cancel()
		wg.Wait()
		var b strings.Builder
		b.WriteString(ob.logs.String())
		for _, m := range ob.sent {
			fmt.Fprintf(&b, "SENT %s %q\n", m.at.Format(time.RFC3339Nano), m.msg)
		}
		require.NoError(t, os.WriteFile(logPath, []byte(b.String()), 0o644))
	}()
	// Synced and past the startup diff (after a revert anvil sometimes
	// misses forked bytecode and the diff's multicall fails: M-86).
	eventually(t, "startup diff", func() bool {
		l := ob.logs.String()
		return strings.Contains(l, `"event":"diff"`) || strings.Contains(l, `"name":"state diff"`)
	})

	h.call("anvil_impersonateAccount", dev)
	var tx common.Hash
	require.NoError(t, h.rpc.CallContext(ctx, &tx, "eth_sendTransaction", map[string]any{"from": dev, "to": to, "data": hexutil.Bytes(data), "gas": "0x1000000"}))
	var t0 time.Time
	eventually(t, "trigger mined", func() bool {
		r, err := h.eth.TransactionReceipt(ctx, tx)
		if err != nil {
			return false
		}
		t0 = time.Now().Round(0) // wall clock, as the service's records
		require.Equal(t, uint64(1), r.Status)
		return true
	})

	var detected time.Time
	eventually(t, "finding", func() bool {
		for _, f := range ob.logs.findings() {
			if f["tx_hash"] == tx.Hex() {
				require.Equal(t, "auto-freeze", f["severity"])
				var err error
				detected, err = time.Parse(time.RFC3339Nano, f["time"].(string))
				require.NoError(t, err)
				return true
			}
		}
		return false
	})
	var paged time.Time
	eventually(t, "page", func() bool { var ok bool; paged, ok = ob.firstSent(tx.Hex()); return ok })
	paged = paged.Round(0)
	out := map[string]map[string]int64{}
	for _, a := range actions {
		line := timingLine(t, ob.logs, tx, a)
		outcome := line["outcome"].(string)
		require.True(t, strings.HasPrefix(outcome, map[string]string{"pause": "paused until", "caps": "borrow cap raw"}[a]), "%s: %s", a, outcome)
		at := func(k string) time.Time { return time.UnixMilli(int64(line[k].(float64))) }
		out[a] = map[string]int64{
			"detect": detected.Sub(t0).Milliseconds(),
			"decide": at("decided_ms").Sub(detected).Milliseconds(),
			"submit": at("submitted_ms").Sub(at("decided_ms")).Milliseconds(),
			"mined":  at("included_ms").Sub(at("submitted_ms")).Milliseconds(),
			"total":  at("included_ms").Sub(t0).Milliseconds(),
			"page":   paged.Sub(t0).Milliseconds(),
		}
	}
	return out
}

// statsOf: median of the middle values, p95 by nearest rank (with 10 runs, the maximum).
func statsOf(v []int64) stats {
	s := slices.Sorted(slices.Values(v))
	n := len(s)
	return stats{Min: s[0], Median: (s[(n-1)/2] + s[n/2]) / 2, P95: s[int(math.Ceil(0.95*float64(n)))-1], Max: s[n-1]}
}

func timingMD(rows []*timingRow) string {
	var b strings.Builder
	b.WriteString("# D21 freeze timing (POP-128)\n\n")
	b.WriteString("Local anvil fork of instance C (block " + MonitorForkBlock + ") mining every 250 ms; monitor pin depth 2 (~0.5 s; keeper profile 20); follower poll 1 s, " +
		"freeze tick 2 s, receipt poll 1 s; one RPC endpoint, local (~ms). Arbitrum's sequencer and a remote RPC add their latency: these are not " +
		"production numbers. Wall-clock ms from the trigger receipt seen by the test (anvil block timestamps are whole seconds, not wall time). " +
		"Stages: detect = finding logged; decide = freeze decision after detection (F1 fallback: includes the 30 s wait for the keeper, budget 35 s); " +
		"submit = decision to send; mined = send to receipt seen by the service; total = trigger to receipt; page = first chat message naming the trigger. " +
		"p95 by nearest rank (10 runs: the maximum).\n\n")
	b.WriteString("| Trigger | Runs | detect p95 | decide p95 | submit p95 | mined p95 | total p95 (median) | page p95 (median) | Budget |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, r := range rows {
		var fails []string
		for _, s := range stages {
			if !r.Pass[s] {
				fails = append(fails, s)
			}
		}
		verdict := "pass"
		if len(fails) > 0 {
			verdict = "FAIL: " + strings.Join(fails, ", ")
		}
		st := r.Stats
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d (%d) | %d (%d) | %s |\n", r.Trigger, r.Runs, st["detect"].P95, st["decide"].P95,
			st["submit"].P95, st["mined"].P95, st["total"].P95, st["total"].Median, st["page"].P95, st["page"].Median, verdict)
	}
	b.WriteString("\nBudgets (ms, p95): detect 5000, decide 5000 (F1 fallback 35000), submit 10000, mined 30000, total 60000, page 30000; T_freeze 300000.\n")
	return b.String()
}
