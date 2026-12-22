package arbfork

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/freeze"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// TestFreezeInstanceC runs the watcher with the freeze service attached on
// a fork of instance C. Setup as the dev wallet: a guardian key with P1
// GUARDIAN_ROLE; the real GovernorAccessControlEmergency (evk-periphery
// 96b83f8, testdata artifact) as the hub's governorAdmin with a cap key
// holding CAPS_EMERGENCY_ROLE. Then: F2 pauses the hub (a borrow reverts
// Paused), further F2s send nothing, a hook removal cuts the borrow cap
// (non-zero borrows) through the governor, renewal runs and stops on
// unpause, the F1 fallback fires 30 s after an AdminPriceForced unless the
// keeper paused the asset, a tightening change fires nothing, and a key
// with no ETH or with its role revoked pages M-87.
func TestFreezeInstanceC(t *testing.T) {
	url := requireTools(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	anvilURL, rc := sharedFork(t, url, MonitorForkBlock)
	var snap string
	require.NoError(t, rc.CallContext(ctx, &snap, "evm_snapshot"))
	t.Cleanup(func() { _ = rc.CallContext(context.Background(), new(bool), "evm_revert", snap) })
	h := &harness{t: t, ctx: ctx, rpc: rc, eth: ethclient.NewClient(rc)}

	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.Follower.PinDepth = 0
	exp, err := monitor.Load(p)
	require.NoError(t, err)
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: []string{anvilURL}}, p)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	m := exp.M
	dev, o, hub, p1 := m.Roles.OracleAdmin, m.Oracle.Address, m.Hubs[0].Address, m.P1.Address

	// Setup, before the cursor: keys, roles, the governor.
	guardian, capsKey := newKey(t), newKey(t)
	guardianRole := common.BytesToHash(h.view(p1, cd("GUARDIAN_ROLE()")))
	h.sendAs(dev, p1, cd("grantRole(bytes32,address)", guardianRole, aw(guardian.Address())))
	evc := common.BytesToAddress(h.view(hub, cd("EVC()")))
	gov := deployGovernor(h, dev, evc)
	capsRole := common.BytesToHash(h.view(gov, cd("CAPS_EMERGENCY_ROLE()")))
	h.sendAs(dev, gov, cd("grantRole(bytes32,address)", capsRole, aw(capsKey.Address())))
	hookSel := common.BytesToHash(common.RightPadBytes(crypto.Keccak256([]byte("setHookConfig(address,uint32)"))[:4], 32))
	h.sendAs(dev, gov, cd("grantRole(bytes32,address)", hookSel, aw(dev)))
	h.sendAs(dev, hub, cd("setGovernorAdmin(address)", aw(gov)))
	for _, k := range []common.Address{guardian.Address(), capsKey.Address()} {
		h.call("anvil_setBalance", k, "0x8AC7230489E80000")
	}
	borrower := common.HexToAddress("0xb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0bb0b0")
	h.sendAs(borrower, evc, cd("enableController(address,address)", aw(borrower), aw(hub)))
	borrow := cd("borrow(uint256,address)", uw(1), aw(borrower))
	unpausedRevert := revertSel(h, borrower, hub, borrow)
	t.Logf("borrow on the unpaused hub reverts %s", unpausedRevert)
	require.NotEqual(t, "0x9e87fac8", unpausedRevert, "an unpaused hub must not revert Paused")
	supply0, borrow0 := capsOf(h, hub)

	exp.C.Governor = &gov
	exp.C.FreezeKeys = []common.Address{guardian.Address(), capsKey.Address()}
	exp.C.GuardianKeys = []common.Address{guardian.Address()}
	logs := &lockedWriter{w: &bytes.Buffer{}, mu: &sync.Mutex{}}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	var routeMu sync.Mutex
	var sent []string
	router := monitor.NewRouter(log, p.Name, func(m string) { routeMu.Lock(); sent = append(sent, m); routeMu.Unlock() }, time.Now)
	svc := newFreeze(t, ctx, client, p, exp, guardian, capsKey, 200*time.Millisecond, 500*time.Millisecond, router.Events, log)
	go svc.Run(ctx)

	dir := t.TempDir()
	store := monitor.OpenStore(dir, p.Name)
	head, err := client.Safe(ctx)
	require.NoError(t, err)
	_, err = store.Init(state.Cursor{Number: head.Number, Hash: head.Hash}, "test", "fork", time.Now())
	require.NoError(t, err)
	w, err := monitor.New(ctx, monitor.Deps{Exp: exp, Client: client, Store: store, Freezer: svc, Log: log, Now: time.Now, Router: router})
	require.NoError(t, err)
	w.Start(ctx)
	require.NoError(t, w.Sync(ctx))
	nonce := func(k *chain.Local) uint64 {
		n, err := client.NonceAt(ctx, k.Address(), "latest")
		require.NoError(t, err)
		return n
	}
	until := func() uint64 { return new(big.Int).SetBytes(h.view(p1, cd("cfg(address)", aw(hub)))[128:160]).Uint64() }
	stage := func(to common.Address, data []byte) common.Hash {
		tx := h.sendAs(dev, to, data).TxHash
		require.NoError(t, w.Sync(ctx))
		return tx
	}

	// F2 (M-9 setKeeper): the hub is paused for maxPauseDuration (86400 on C, below 72 h).
	t0 := time.Now()
	keeperTx := stage(o, cd("setKeeper(address)", aw(common.HexToAddress("0xdead"))))
	eventually(t, "P1 pause", func() bool { return until() != 0 })
	blk, err := h.eth.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, blk.Time+86400, until())
	require.Equal(t, uint64(1), nonce(guardian))
	require.Equal(t, "0x9e87fac8", revertSel(h, borrower, hub, borrow), "a borrow on the paused hub reverts P1 Paused()")
	s, b := capsOf(h, hub)
	require.Equal(t, [2]uint16{supply0, borrow0}, [2]uint16{s, b}, "hook is P1: caps unchanged")
	line := timingLine(t, logs, keeperTx, "pause")
	t.Logf("F2 setKeeper -> P1 pause in %s; timing %v", time.Since(t0).Round(time.Millisecond), line)
	for _, k := range []string{"detected_ms", "decided_ms", "submitted_ms", "included_ms"} {
		require.Positive(t, line[k].(float64), k)
	}
	require.LessOrEqual(t, line["decided_ms"].(float64), line["submitted_ms"].(float64))
	require.LessOrEqual(t, line["submitted_ms"].(float64), line["included_ms"].(float64))
	require.NotEqual(t, common.Hash{}.Hex(), line["tx_hash"])
	saved, err := store.Load()
	require.NoError(t, err)
	require.Contains(t, saved.Freeze.Incidents, hub, "incident persisted")
	eventually(t, "result page", func() bool {
		routeMu.Lock()
		defer routeMu.Unlock()
		return strings.Contains(strings.Join(sent, "\n"), "**D21** page")
	})

	// More F2s: nothing sent (P1 read first).
	rAAPL := common.HexToAddress("0xaBa5e0C80e9f58E391214689fB342049C0d31892")
	for _, s := range []struct {
		to   common.Address
		data []byte
	}{
		{o, cd("setAssetThresholds(address,uint16,uint16)", aw(rAAPL), uw(5000), uw(6000))},
		{o, cd("setMaxPriceAge(uint256)", uw(604800))},
		{o, cd("transferAdmin(address)", aw(common.HexToAddress("0xbeef")))},
		{m.Router, cd("govSetConfig(address,address,address)", aw(rAAPL), aw(m.External.USD), aw(common.HexToAddress("0xdead")))},
	} {
		tx := stage(s.to, s.data)
		require.Contains(t, timingLine(t, logs, tx, "pause")["outcome"], "already paused")
	}
	require.Equal(t, uint64(1), nonce(guardian))
	require.Equal(t, uint64(0), nonce(capsKey))
	pausedSev := ""
	for _, f := range logs.findings() {
		if f["name"] == "HubPaused" {
			pausedSev = or(f["severity"])
		}
	}
	require.Equal(t, "log", pausedSev, "M-60 by a freeze key is logged")

	// M-40: hook removed (through the governor): borrow cap to the largest
	// encoding at or below totalBorrows, supply kept. C's hub has no
	// borrows; a real borrow needs funded collateral, liquidity and fresh
	// prices, so totalBorrows (EVK VaultStorage slot 3, upper 18 bytes,
	// Owed = assets << 31) is written to 123.456789 USDC.
	slot := common.BigToHash(big.NewInt(3))
	var raw common.Hash
	require.NoError(t, rc.CallContext(ctx, &raw, "eth_getStorageAt", hub, slot, "latest"))
	shares := new(big.Int).SetBytes(raw[18:])
	owed := new(big.Int).Lsh(big.NewInt(123_456_789), 31+112)
	h.call("anvil_setStorageAt", hub, slot, common.BigToHash(owed.Or(owed, shares)))
	written := new(big.Int).SetBytes(h.view(hub, cd("totalBorrows()")))
	require.GreaterOrEqual(t, written.Int64(), int64(123_456_789), "totalBorrows written")
	hookTx := stage(gov, append(cd("setHookConfig(address,uint32)", aw(common.Address{}), uw(0)), hub.Bytes()...))
	eventually(t, "cap freeze", func() bool { _, b := capsOf(h, hub); return b != borrow0 })
	borrows := new(big.Int).SetBytes(h.view(hub, cd("totalBorrows()")))
	s, b = capsOf(h, hub)
	t.Logf("cap freeze: totalBorrows %s, borrow cap raw %d -> %d (%s), supply %d; %v", borrows, borrow0, b, freeze.Resolve(b), s,
		timingLine(t, logs, hookTx, "caps")["outcome"])
	require.Equal(t, freeze.FreezeCap(borrows), b)
	require.Equal(t, "123000000", freeze.Resolve(b).String())
	require.Equal(t, supply0, s)
	require.Equal(t, uint64(1), nonce(capsKey))
	require.Equal(t, uint64(1), nonce(guardian))
	// The cap key cannot loosen or cut LTVs or hooks through the real governor.
	escrow := m.Hubs[0].Collateral[len(m.Hubs[0].Collateral)-1].Escrow
	for name, data := range map[string][]byte{
		"setCaps raise":        cd("setCaps(uint16,uint16)", uw(int64(supply0)), uw(int64(borrow0))),
		"setCaps supply raise": cd("setCaps(uint16,uint16)", uw(int64(supply0)+64), uw(int64(b))),
		"setLTV":               cd("setLTV(address,uint16,uint16,uint32)", aw(escrow), uw(0), uw(0), uw(0)),
		"setHookConfig all":    cd("setHookConfig(address,uint32)", aw(common.Address{}), uw(65535)),
		"setHookConfig P1":     cd("setHookConfig(address,uint32)", aw(p1), uw(20579)),
	} {
		require.NotEmpty(t, revertSel(h, capsKey.Address(), gov, append(data, hub.Bytes()...)), "cap key %s through the governor must revert", name)
	}

	// Renewal: under a third of the duration left -> a new pause; none after unpause.
	u0 := until()
	h.call("evm_increaseTime", 16*3600+60)
	h.call("evm_mine")
	eventually(t, "renewal", func() bool { return until() > u0 })
	require.Equal(t, uint64(2), nonce(guardian))
	stage(p1, cd("unpause(address)", aw(hub)))
	eventually(t, "release", func() bool { _, open := svc.State().Incidents[hub]; return !open })
	h.call("evm_increaseTime", 30*3600)
	h.call("evm_mine")
	time.Sleep(3 * time.Second)
	require.Equal(t, uint64(2), nonce(guardian), "no renewal after HubUnpaused")
	require.Zero(t, until())

	// F1 fallback, no keeper: 30 s of chain time after AdminPriceForced, the hub pauses.
	assets := unpausedAssets(h, o, p)
	require.GreaterOrEqual(t, len(assets), 2)
	forced := stage(o, cd("adminSetPrice(address,uint128)", aw(assets[0]), uw(1e18)))
	time.Sleep(2 * time.Second)
	require.Zero(t, until(), "not before 30 s")
	h.call("evm_increaseTime", 31)
	h.call("evm_mine")
	eventually(t, "F1 fallback pause", func() bool { return until() != 0 })
	require.Equal(t, uint64(3), nonce(guardian))
	t.Logf("F1 fallback timing %v", timingLine(t, logs, forced, "pause"))
	stage(p1, cd("unpause(address)", aw(hub)))
	eventually(t, "release", func() bool { return len(svc.State().Incidents) == 0 })

	// F1 landed first (the keeper slot pauses the asset): nothing sent.
	stage(o, cd("adminSetPrice(address,uint128)", aw(assets[1]), uw(1e18)))
	keeper := common.BytesToAddress(h.view(o, cd("keeper()")))
	h.sendAs(keeper, o, append(cd("pauseAssets(address[])", uw(32), uw(1)), aw(assets[1]).Bytes()...))
	require.NoError(t, w.Sync(ctx))
	h.call("evm_increaseTime", 31)
	h.call("evm_mine")
	eventually(t, "F1 check", func() bool { return strings.Contains(logs.String(), "the keeper paused the asset") })
	require.Zero(t, until())
	require.Equal(t, uint64(3), nonce(guardian))

	// Negative: a tightening change fires nothing.
	before := strings.Count(logs.String(), `"event":"freeze_timing"`)
	stage(o, cd("setAssetThresholds(address,uint16,uint16)", aw(rAAPL), uw(1000), uw(2000)))
	time.Sleep(2 * time.Second)
	require.Equal(t, before, strings.Count(logs.String(), `"event":"freeze_timing"`))
	require.Equal(t, uint64(3), nonce(guardian))
	require.Equal(t, uint64(1), nonce(capsKey))

	// Failure drills (Monitor.md 5.11): a guardian key with the role and no
	// ETH, and one funded whose role was revoked: M-87 pages, nothing lands.
	broke, revoked := newKey(t), newKey(t)
	h.sendAs(dev, p1, cd("grantRole(bytes32,address)", guardianRole, aw(broke.Address())))
	h.sendAs(dev, p1, cd("grantRole(bytes32,address)", guardianRole, aw(revoked.Address())))
	h.sendAs(dev, p1, cd("revokeRole(bytes32,address)", guardianRole, aw(revoked.Address())))
	h.call("anvil_setBalance", revoked.Address(), "0x8AC7230489E80000")
	cfg := freeze.ConfigOf(exp, p.ExpectedKeeper)
	cfg.Governor = nil
	sp := *p
	sp.Sender.ConfirmTimeout = profile.Duration{Duration: 10 * time.Second}
	for name, key := range map[string]*chain.Local{"no ETH": broke, "role revoked": revoked} {
		var pages []monitor.Finding
		snd, err := chain.NewSender(ctx, client, key, &sp)
		require.NoError(t, err)
		svc, err := freeze.New(ctx, cfg, client, snd, nil, func(fs []monitor.Finding) { pages = append(pages, fs...) }, log, time.Now)
		require.NoError(t, err)
		svc.Freeze(ctx, monitor.Trigger{Kind: monitor.F2, ID: "M-9", Contract: o})
		svc.Step(ctx)
		var pausePage *monitor.Finding
		for i := range pages {
			require.Equal(t, "M-87", pages[i].ID)
			if pages[i].Label == "freeze pause" {
				pausePage = &pages[i]
			}
		}
		require.NotNil(t, pausePage, "%s: %v", name, pages)
		t.Logf("%s page: %s (%s)", name, pausePage.Args, pausePage.Reason)
		require.Zero(t, until(), name)
		require.Zero(t, nonce(key), name)
	}

	w.Close()
	_ = os.Remove(dir)
}

func (l *lockedWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.String()
}

func newKey(t *testing.T) *chain.Local {
	k, err := crypto.GenerateKey()
	require.NoError(t, err)
	l, err := chain.NewLocal(hex.EncodeToString(crypto.FromECDSA(k)))
	require.NoError(t, err)
	return l
}

// newFreeze builds the freeze service as cmd/monitor does (10 s confirm
// timeout); caps may be nil (no governor); tick and renew 0 are the defaults.
func newFreeze(t *testing.T, ctx context.Context, c *chain.Client, p *profile.Profile, exp *monitor.Expect, guardian, caps *chain.Local,
	tick, renew time.Duration, route func([]monitor.Finding), log *slog.Logger) *freeze.Service {
	sp := *p
	sp.Sender.ConfirmTimeout = profile.Duration{Duration: 10 * time.Second}
	g, err := chain.NewSender(ctx, c, guardian, &sp)
	require.NoError(t, err)
	var k freeze.Sender
	if caps != nil {
		k, err = chain.NewSender(ctx, c, caps, &sp)
		require.NoError(t, err)
	}
	cfg := freeze.ConfigOf(exp, p.ExpectedKeeper)
	cfg.Tick, cfg.Renew = tick, renew
	s, err := freeze.New(ctx, cfg, c, g, k, route, log, time.Now)
	require.NoError(t, err)
	return s
}

// deployGovernor deploys GovernorAccessControlEmergency(evc, admin) from
// the forge artifact (solc 0.8.24, evk-periphery 96b83f8).
func deployGovernor(h *harness, admin, evc common.Address) common.Address {
	raw, err := os.ReadFile("testdata/GovernorAccessControlEmergency.json")
	require.NoError(h.t, err)
	var art struct {
		Bytecode struct{ Object string } `json:"bytecode"`
	}
	require.NoError(h.t, json.Unmarshal(raw, &art))
	code := append(common.FromHex(art.Bytecode.Object), append(aw(evc).Bytes(), aw(admin).Bytes()...)...)
	h.call("anvil_impersonateAccount", admin)
	var hash common.Hash
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &hash, "eth_sendTransaction", map[string]any{"from": admin, "data": hexutil.Bytes(code), "gas": "0x1000000"}))
	r := h.receipt(hash)
	require.Equal(h.t, uint64(1), r.Status)
	return r.ContractAddress
}

// revertSel is the 4-byte revert selector of an eth_call ("" when it succeeds).
func revertSel(h *harness, from, to common.Address, data []byte) string {
	var out hexutil.Bytes
	err := h.rpc.CallContext(h.ctx, &out, "eth_call", map[string]any{"from": from, "to": to, "data": hexutil.Bytes(data), "gas": "0x1000000"}, "latest")
	if err == nil {
		return ""
	}
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok && len(s) >= 10 {
			return s[:10]
		}
	}
	return "revert: " + err.Error()
}

func capsOf(h *harness, hub common.Address) (uint16, uint16) {
	w := h.view(hub, cd("caps()"))
	return uint16(new(big.Int).SetBytes(w[:32]).Uint64()), uint16(new(big.Int).SetBytes(w[32:64]).Uint64())
}

// unpausedAssets are profile assets the oracle reports configured and unpaused.
func unpausedAssets(h *harness, o common.Address, p *profile.Profile) []common.Address {
	var out []common.Address
	for _, a := range p.Assets {
		w := h.view(o, cd("getAssetConfig(address)", aw(a.Address)))
		if len(w) >= 64 && w[63] == 0 && new(big.Int).SetBytes(w[:32]).Sign() != 0 {
			out = append(out, a.Address)
		}
	}
	return out
}

// timingLine waits for the freeze_timing record of an action on a trigger tx.
func timingLine(t *testing.T, l *lockedWriter, tx common.Hash, action string) map[string]any {
	var found map[string]any
	eventually(t, "timing "+action+" "+tx.Hex(), func() bool {
		for _, s := range strings.Split(l.String(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(s), &m) == nil && m["event"] == "freeze_timing" && m["trigger_tx"] == tx.Hex() && m["action"] == action {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
