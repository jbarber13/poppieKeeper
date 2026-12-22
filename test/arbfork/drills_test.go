package arbfork

import (
	"bytes"
	"context"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/freeze"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// cFork is a snapshot of the instance C fork, reverted at cleanup.
func cFork(t *testing.T, ctx context.Context, args ...string) (*harness, string) {
	url := requireTools(t)
	anvilURL, rc := sharedFork(t, url, MonitorForkBlock, args...)
	var snap string
	require.NoError(t, rc.CallContext(ctx, &snap, "evm_snapshot"))
	t.Cleanup(func() { _ = rc.CallContext(context.Background(), new(bool), "evm_revert", snap) })
	return &harness{t: t, ctx: ctx, rpc: rc, eth: ethclient.NewClient(rc)}, anvilURL
}

// expC loads C with pin depth pin for the keeper profile and the watcher.
func expC(t *testing.T, pin uint64) (*profile.Profile, *monitor.Expect) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.Follower.PinDepth = pin
	exp, err := monitor.Load(p)
	require.NoError(t, err)
	exp.C.PinDepth = &pin
	return p, exp
}

func dialC(t *testing.T, ctx context.Context, p *profile.Profile, urls ...string) *chain.Client {
	c, err := chain.Dial(ctx, chain.Endpoints{Reads: urls}, p)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

// warm runs the state diff until it reads (a cold fork fetches C's state
// upstream and its first multicalls can time out), then sets the monitor's
// per-endpoint read deadline, as cmd/monitor does.
func warm(t *testing.T, ctx context.Context, exp *monitor.Expect, c *chain.Client) {
	p, d := exp.Profile, &monitor.Differ{Exp: exp, Call: c}
	for range 6 {
		at, err := c.Safe(ctx)
		require.NoError(t, err)
		if _, err = d.Diff(ctx, at, time.Now(), p.Multicall, p.Keeper.BalanceFloorWei.Int, p.Keeper.BalanceWarnWei.Int); err == nil {
			c.SetReadTimeout(monitor.ReadTimeout)
			return
		}
	}
	t.Fatal("state diff never read")
}

// guardians grants P1 GUARDIAN_ROLE to the keys (as the dev wallet), funds
// them and lists them as freeze keys.
func guardians(h *harness, exp *monitor.Expect, keys ...*chain.Local) {
	m := exp.M
	role := common.BytesToHash(h.view(m.P1.Address, cd("GUARDIAN_ROLE()")))
	for _, k := range keys {
		h.sendAs(m.Roles.OracleAdmin, m.P1.Address, cd("grantRole(bytes32,address)", role, aw(k.Address())))
		h.call("anvil_setBalance", k.Address(), "0x8AC7230489E80000")
		exp.C.FreezeKeys = append(exp.C.FreezeKeys, k.Address())
		exp.C.GuardianKeys = append(exp.C.GuardianKeys, k.Address())
	}
}

// obs captures one instance's logs and the messages its router sends.
type obs struct {
	logs   *lockedWriter
	log    *slog.Logger
	router *monitor.Router
	mu     sync.Mutex
	sent   []sentMsg
}

type sentMsg struct {
	at  time.Time
	msg string
}

func newObs(p *profile.Profile) *obs {
	o := &obs{logs: &lockedWriter{w: &bytes.Buffer{}, mu: &sync.Mutex{}}}
	o.log = slog.New(slog.NewJSONHandler(o.logs, nil))
	o.router = monitor.NewRouter(o.log, p.Name, func(m string) {
		o.mu.Lock()
		o.sent = append(o.sent, sentMsg{time.Now(), m})
		o.mu.Unlock()
	}, time.Now)
	return o
}

// firstSent is when a message containing s was first sent.
func (o *obs) firstSent(s string) (time.Time, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, m := range o.sent {
		if strings.Contains(m.msg, s) {
			return m.at, true
		}
	}
	return time.Time{}, false
}

// found are the findings with id (and severity, when sev is not "").
func (o *obs) found(id, sev string) []map[string]any {
	var out []map[string]any
	for _, f := range o.logs.findings() {
		if f["id"] == id && (sev == "" || f["severity"] == sev) {
			out = append(out, f)
		}
	}
	return out
}

// newWatcher starts a watcher on a fresh store with its cursor at the safe block.
func newWatcher(t *testing.T, ctx context.Context, exp *monitor.Expect, c *chain.Client, frz monitor.Freezer, o *obs) *monitor.Watcher {
	store := monitor.OpenStore(t.TempDir(), exp.Profile.Name)
	head, err := c.SafeAt(ctx, exp.C.Pin())
	require.NoError(t, err)
	_, err = store.Init(state.Cursor{Number: head.Number, Hash: head.Hash}, "test", "fork", time.Now())
	require.NoError(t, err)
	w, err := monitor.New(ctx, monitor.Deps{Exp: exp, Client: c, Store: store, Freezer: frz, Log: o.log, Now: time.Now, Router: o.router})
	require.NoError(t, err)
	return w
}

func pausedUntil(h *harness, p1, hub common.Address) uint64 {
	return new(big.Int).SetBytes(h.view(p1, cd("cfg(address)", aw(hub)))[128:160]).Uint64()
}

func nonceOf(t *testing.T, h *harness, a common.Address) uint64 {
	n, err := h.eth.NonceAt(h.ctx, a, nil)
	require.NoError(t, err)
	return n
}

// rpcRig is a watcher and freeze service reading through three quorum
// endpoints (proxies to the fork); the dev wallet stages triggers.
type rpcRig struct {
	t               *testing.T
	h               *harness
	px              []*proxy
	ob              *obs
	svc             *freeze.Service
	w               *monitor.Watcher
	dev, o, hub, p1 common.Address
}

func newRPCRig(t *testing.T, ctx context.Context) *rpcRig {
	h, anvilURL := cFork(t, ctx)
	p, exp := expC(t, 0)
	m := exp.M
	r := &rpcRig{t: t, h: h, dev: m.Roles.OracleAdmin, o: m.Oracle.Address, hub: m.Hubs[0].Address, p1: m.P1.Address}
	guardian := newKey(t)
	guardians(h, exp, guardian)
	r.px = []*proxy{newProxy(t, anvilURL), newProxy(t, anvilURL), newProxy(t, anvilURL)}
	client := dialC(t, ctx, p, r.px[0].URL, r.px[1].URL, r.px[2].URL)
	warm(t, ctx, exp, client)
	r.ob = newObs(p)
	r.svc = newFreeze(t, ctx, client, p, exp, guardian, nil, 200*time.Millisecond, 500*time.Millisecond, r.ob.router.Events, r.ob.log)
	go r.svc.Run(ctx)
	r.w = newWatcher(t, ctx, exp, client, r.svc, r.ob)
	r.w.Start(ctx)
	require.NoError(t, r.w.Sync(ctx))
	t.Cleanup(r.w.Close)
	return r
}

func (r *rpcRig) stage(to common.Address, data []byte) common.Hash {
	return r.h.sendAs(r.dev, to, data).TxHash
}

func (r *rpcRig) paused() bool { return pausedUntil(r.h, r.p1, r.hub) != 0 }

// detected checks the trigger's one finding, at auto-freeze.
func (r *rpcRig) detected(tx common.Hash) {
	r.t.Helper()
	var got []string
	for _, f := range r.ob.logs.findings() {
		if f["tx_hash"] == tx.Hex() {
			got = append(got, or(f["severity"]))
		}
	}
	require.Equal(r.t, []string{"auto-freeze"}, got, "finding for %s", tx.Hex())
}

func (r *rpcRig) release(ctx context.Context) {
	r.t.Helper()
	r.stage(r.p1, cd("unpause(address)", aw(r.hub)))
	require.NoError(r.t, r.w.Sync(ctx))
	eventually(r.t, "release", func() bool { return len(r.svc.State().Incidents) == 0 })
}

// TestDrillRPCOutage (Monitor.md 5.11 item 5): the watcher and the freeze
// service read through three quorum endpoints. One dead endpoint: a
// trigger is still detected and frozen, nothing pages M-86 while the
// quorum holds, and the dead endpoint alerts M-86; a lying one raises the
// M-86 dissent alert. Two dead: the
// watcher pages M-86 (no quorum) instead of reporting a clean diff, holds
// its cursor, and freezes on the trigger staged meanwhile once one is back.
func TestDrillRPCOutage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRPCRig(t, ctx)

	r.px[2].set(drop)
	tx := r.stage(r.o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))))
	require.NoError(t, r.w.Sync(ctx))
	r.detected(tx)
	eventually(t, "pause, one endpoint dead", r.paused)
	r.w.Diff(ctx)
	r.w.Heartbeat(ctx)
	require.Empty(t, r.ob.found("M-86", "page"), "quorum holds with one endpoint dead")
	require.True(t, slices.ContainsFunc(r.ob.found("M-86", "alert"), func(f map[string]any) bool {
		return f["name"] == "rpc endpoint down" && f["subject"] == "rpc2"
	}), "the dead endpoint alerts")
	r.px[2].set(up)
	r.release(ctx)

	r.px[1].mu.Lock()
	r.px[1].lie = 1
	r.px[1].mu.Unlock()
	r.w.Diff(ctx)
	r.w.Heartbeat(ctx)
	r.px[1].mu.Lock()
	r.px[1].lie = 0
	r.px[1].mu.Unlock()
	require.True(t, slices.ContainsFunc(r.ob.found("M-86", "alert"), func(f map[string]any) bool { return f["name"] == "rpc dissent" }))

	r.px[1].set(drop)
	r.px[2].set(drop)
	r.ob.logs.reset()
	tx = r.stage(r.o, cd("setMaxPriceAge(uint256)", uw(604800)))
	require.ErrorIs(t, r.w.Sync(ctx), chain.ErrNoQuorum)
	r.w.Diff(ctx)
	require.NotEmpty(t, r.ob.found("M-86", "page"), "M-86 pages below quorum")
	require.NotContains(t, r.ob.logs.String(), `"event":"diff"`, "no state diff reported without a quorum")
	r.px[1].set(up)
	require.NoError(t, r.w.Sync(ctx))
	r.detected(tx)
	eventually(t, "pause after the quorum is back", r.paused)
}

// TestDrillPrimaryDown (Monitor.md 2.2): the first endpoint (the
// default log endpoint, asked first for nonces) is dead. Logs come from the others and the
// pause is broadcast to them: a trigger is detected, frozen, and lands.
func TestDrillPrimaryDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRPCRig(t, ctx)
	r.px[0].set(drop)
	tx := r.stage(r.o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))))
	sctx, scancel := context.WithTimeout(ctx, time.Minute)
	defer scancel()
	require.NoError(t, r.w.Sync(sctx), "logs read with the primary dead")
	r.detected(tx)
	outcome := timingLine(t, r.ob.logs, tx, "pause")["outcome"].(string)
	require.True(t, strings.HasPrefix(outcome, "paused until"), outcome)
	require.True(t, r.paused())
	require.Empty(t, r.ob.found("M-87", ""))
	r.px[0].set(up)
}

// TestDrillRPCBlackhole (Monitor.md 3.3, 5.11 item 5): one of three quorum
// endpoints accepts requests and never answers. The trigger must still be
// frozen within the 60 s budget.
func TestDrillRPCBlackhole(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRPCRig(t, ctx)
	r.px[2].set(hang)
	t0 := time.Now()
	tx := r.stage(r.o, cd("transferAdmin(address)", aw(common.HexToAddress("0xbeef"))))
	synced := make(chan error, 1)
	go func() { synced <- r.w.Sync(ctx) }()
	for deadline := time.Now().Add(6 * time.Minute); !r.paused() && time.Now().Before(deadline); {
		time.Sleep(200 * time.Millisecond)
	}
	took := time.Now().UnixMilli() - t0.UnixMilli()
	require.True(t, r.paused(), "no pause within 6 min")
	require.NoError(t, <-synced)
	r.detected(tx)
	line := timingLine(t, r.ob.logs, tx, "pause")
	rel := func(k string) int64 { return int64(line[k].(float64)) - t0.UnixMilli() }
	t.Logf("wall-clock ms from the trigger sent: detected %d, decided %d, submitted %d, pause seen on-chain %d, receipt seen by the service %d: %s",
		rel("detected_ms"), rel("decided_ms"), rel("submitted_ms"), took, rel("included_ms"), line["outcome"])
	require.Empty(t, r.ob.found("M-87", ""))
	assert.LessOrEqual(t, took, int64(60000), "automatic freeze budget (Monitor.md 3.3), ms")
	r.px[2].set(up)
}

// TestDrillStaleInflightPause (finding-inflight-dedup.md): the pause for a
// first trigger lands but its receipt is held; the dev wallet unpauses
// (R15) and a second trigger arrives. When the receipt comes, the second
// trigger still gets its own pause and the hub ends paused.
func TestDrillStaleInflightPause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, anvilURL := cFork(t, ctx)
	p, exp := expC(t, 0)
	m := exp.M
	dev, o, hub, p1 := m.Roles.OracleAdmin, m.Oracle.Address, m.Hubs[0].Address, m.P1.Address
	guardian := newKey(t)
	guardians(h, exp, guardian)
	px := newProxy(t, anvilURL)
	client := dialC(t, ctx, p, px.URL)
	ob := newObs(p)
	svc := newFreeze(t, ctx, client, p, exp, guardian, nil, 200*time.Millisecond, 500*time.Millisecond, ob.router.Events, ob.log)
	go svc.Run(ctx)
	w := newWatcher(t, ctx, exp, client, svc, ob)
	w.Start(ctx)
	require.NoError(t, w.Sync(ctx))
	defer w.Close()

	hold := make(chan struct{})
	px.mu.Lock()
	px.receipts = hold
	px.mu.Unlock()
	h.sendAs(dev, o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))))
	require.NoError(t, w.Sync(ctx))
	eventually(t, "first pause on-chain", func() bool { return pausedUntil(h, p1, hub) != 0 })
	h.sendAs(dev, p1, cd("unpause(address)", aw(hub)))
	require.NoError(t, w.Sync(ctx))
	tx := h.sendAs(dev, o, cd("setMaxPriceAge(uint256)", uw(604800))).TxHash
	require.NoError(t, w.Sync(ctx))
	close(hold)
	outcome := timingLine(t, ob.logs, tx, "pause")["outcome"].(string)
	require.True(t, strings.HasPrefix(outcome, "paused until"), outcome)
	time.Sleep(2 * time.Second) // renewal checks run
	require.NotZero(t, pausedUntil(h, p1, hub), "the hub ends paused")
	require.Contains(t, svc.State().Incidents, hub)
}

// TestDrillTwoInstances (Monitor.md 2.1, 5.11 item 5): two watchers with
// freeze services, separate stores, endpoints and guardian keys, on one
// fork. Both up: a trigger pauses the hub, the final paused-until is what
// one pause gives from the last pause sent, and nothing pages M-87 or M-60.
// One down: the other still pauses.
func TestDrillTwoInstances(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, anvilURL := cFork(t, ctx)
	p, expA := expC(t, 0)
	_, expB := expC(t, 0)
	m := expA.M
	dev, o, hub, p1 := m.Roles.OracleAdmin, m.Oracle.Address, m.Hubs[0].Address, m.P1.Address
	keys := []*chain.Local{newKey(t), newKey(t)}
	guardians(h, expA, keys...)
	expB.C.FreezeKeys, expB.C.GuardianKeys = expA.C.FreezeKeys, expA.C.GuardianKeys
	type inst struct {
		ob     *obs
		svc    *freeze.Service
		w      *monitor.Watcher
		cancel context.CancelFunc
	}
	var in []*inst
	for i, exp := range []*monitor.Expect{expA, expB} {
		ictx, icancel := context.WithCancel(ctx)
		client := dialC(t, ictx, p, newProxy(t, anvilURL).URL)
		ob := newObs(p)
		svc := newFreeze(t, ictx, client, p, exp, keys[i], nil, 200*time.Millisecond, 500*time.Millisecond, ob.router.Events, ob.log)
		go svc.Run(ictx)
		w := newWatcher(t, ictx, exp, client, svc, ob)
		w.Start(ictx)
		require.NoError(t, w.Sync(ictx))
		in = append(in, &inst{ob, svc, w, icancel})
	}
	syncAll := func(is ...*inst) {
		var wg sync.WaitGroup
		for _, x := range is {
			wg.Go(func() { assert.NoError(t, x.w.Sync(ctx)) })
		}
		wg.Wait()
	}

	tx := h.sendAs(dev, o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead")))).TxHash
	syncAll(in...)
	var last uint64
	sends := 0
	for i, x := range in {
		line := timingLine(t, x.ob.logs, tx, "pause")
		outcome := line["outcome"].(string)
		t.Logf("instance %d: %s", i, outcome)
		require.True(t, strings.HasPrefix(outcome, "paused until") || strings.HasPrefix(outcome, "already paused until"), outcome)
		if strings.HasPrefix(outcome, "paused until") {
			sends++
			r := h.receipt(common.HexToHash(line["tx_hash"].(string)))
			require.Equal(t, uint64(1), r.Status)
			b, err := h.eth.HeaderByNumber(ctx, r.BlockNumber)
			require.NoError(t, err)
			last = max(last, b.Time+uint64(x.svc.Duration().Seconds()))
		}
	}
	require.GreaterOrEqual(t, sends, 1)
	require.Equal(t, last, pausedUntil(h, p1, hub), "paused until = one pause from the last pause sent")
	require.Equal(t, uint64(sends), nonceOf(t, h, keys[0].Address())+nonceOf(t, h, keys[1].Address()))

	// The watchers scan the pauses before a person unpauses (R15).
	syncAll(in...)
	h.sendAs(dev, p1, cd("unpause(address)", aw(hub)))
	syncAll(in...)
	for i, x := range in {
		eventually(t, "release", func() bool { return len(x.svc.State().Incidents) == 0 })
		require.Empty(t, x.ob.found("M-87", ""), "instance %d", i)
		require.Empty(t, x.ob.found("M-60", "page"), "instance %d: the other's pause pages", i)
	}

	// A person unpauses before the watchers scan the pauses: each service's
	// renewal check closes its incident first. Still no M-60 page.
	tx = h.sendAs(dev, o, cd("setMaxPriceAge(uint256)", uw(604800))).TxHash
	syncAll(in...)
	for _, x := range in {
		timingLine(t, x.ob.logs, tx, "pause")
	}
	h.sendAs(dev, p1, cd("unpause(address)", aw(hub)))
	for _, x := range in {
		eventually(t, "closed by the renewal check", func() bool { return len(x.svc.State().Incidents) == 0 })
	}
	syncAll(in...)
	for i, x := range in {
		require.Empty(t, x.ob.found("M-60", "page"), "instance %d: a pause of an incident closed meanwhile pages", i)
	}

	// Instance A down: B pauses alone.
	in[0].cancel()
	in[0].w.Close()
	nA, nB := nonceOf(t, h, keys[0].Address()), nonceOf(t, h, keys[1].Address())
	tx = h.sendAs(dev, o, cd("transferAdmin(address)", aw(common.HexToAddress("0xbeef")))).TxHash
	require.NoError(t, in[1].w.Sync(ctx))
	require.True(t, strings.HasPrefix(timingLine(t, in[1].ob.logs, tx, "pause")["outcome"].(string), "paused until"))
	require.NotZero(t, pausedUntil(h, p1, hub))
	require.Equal(t, nA, nonceOf(t, h, keys[0].Address()))
	require.Equal(t, nB+1, nonceOf(t, h, keys[1].Address()))
	in[1].w.Close()
}

// TestDrillFalsePositive (Monitor.md 5.8, 5.11 item 6): an F2 and an F1
// fallback freeze, each recovered by R15 (the dev wallet reverts the
// control change, then unpauses the hub): the borrow reverts for its usual
// reason again, renewals stop, and a later trigger freezes again.
func TestDrillFalsePositive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, anvilURL := cFork(t, ctx)
	p, exp := expC(t, 0)
	m := exp.M
	dev, o, hub, p1 := m.Roles.OracleAdmin, m.Oracle.Address, m.Hubs[0].Address, m.P1.Address
	guardian := newKey(t)
	guardians(h, exp, guardian)
	client := dialC(t, ctx, p, anvilURL)
	ob := newObs(p)
	svc := newFreeze(t, ctx, client, p, exp, guardian, nil, 200*time.Millisecond, 500*time.Millisecond, ob.router.Events, ob.log)
	go svc.Run(ctx)
	w := newWatcher(t, ctx, exp, client, svc, ob)
	w.Start(ctx)
	require.NoError(t, w.Sync(ctx))
	evc := common.BytesToAddress(h.view(hub, cd("EVC()")))
	borrower := common.HexToAddress("0xb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0b0")
	h.sendAs(borrower, evc, cd("enableController(address,address)", aw(borrower), aw(hub)))
	borrow := cd("borrow(uint256,address)", uw(1), aw(borrower))
	usual := revertSel(h, borrower, hub, borrow)
	require.NotEqual(t, "0x9e87fac8", usual)
	stage := func(to common.Address, data []byte) {
		h.sendAs(dev, to, data)
		require.NoError(t, w.Sync(ctx))
	}
	warp := func(d time.Duration) {
		h.call("evm_increaseTime", int64(d.Seconds()))
		h.call("evm_mine")
	}
	frozen := func(what string) {
		t.Helper()
		eventually(t, what, func() bool { return pausedUntil(h, p1, hub) != 0 })
		require.Equal(t, "0x9e87fac8", revertSel(h, borrower, hub, borrow), "%s: borrow reverts Paused", what)
	}
	recovered := func(what string) {
		t.Helper()
		stage(p1, cd("unpause(address)", aw(hub)))
		eventually(t, what+" incident closed", func() bool { return len(svc.State().Incidents) == 0 })
		require.Equal(t, usual, revertSel(h, borrower, hub, borrow), "%s: borrow reverts for its usual reason", what)
		n := nonceOf(t, h, guardian.Address())
		warp(svc.Duration()*2/3 + time.Minute)
		time.Sleep(2 * time.Second)
		require.Equal(t, n, nonceOf(t, h, guardian.Address()), "%s: no renewal after recovery", what)
		require.Zero(t, pausedUntil(h, p1, hub))
	}

	keeper := common.BytesToAddress(h.view(o, cd("keeper()")))
	stage(o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))))
	frozen("F2 setKeeper")
	stage(o, cd("setKeeper(address)", aw(keeper)))
	recovered("F2")
	stage(o, cd("setMaxPriceAge(uint256)", uw(604800)))
	frozen("F2 after recovery")
	stage(o, cd("setMaxPriceAge(uint256)", uw(int64(m.Oracle.MaxPriceAge))))
	recovered("F2 again")

	assets := unpausedAssets(h, o, p)
	require.NotEmpty(t, assets)
	stage(o, cd("adminSetPrice(address,uint128)", aw(assets[0]), uw(1e18)))
	warp(freeze.F1Wait + time.Second)
	frozen("F1 fallback")
	recovered("F1 fallback")
	stage(o, cd("adminSetPrice(address,uint128)", aw(assets[0]), uw(2e18)))
	warp(freeze.F1Wait + time.Second)
	frozen("F1 fallback after recovery")
	w.Close()
}
