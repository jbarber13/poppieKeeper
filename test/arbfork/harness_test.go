// Package arbfork runs the v2 keeper end to end against a local anvil fork
// of Arbitrum One: real issuer tokens (Reality rTokens; xStocks wrappers
// for the parked xStocks module), a freshly deployed PoppieEulerOracle,
// the production KMS signer against kms-emu, and fake Data Streams /
// second-source / Backed API servers. Issuer keys are impersonated to
// create corporate actions, pauses and fees.
//
// Pipeline (issuer-agnostic) scenarios run on Reality names, the issuer
// the Arbitrum chain lists; xStocks scenarios exercise the parked module.
//
// Needs ARB_RPC_URL, anvil and forge; skipped otherwise.
package arbfork

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/issuers/reality"
	"github.com/oku-trade/poppie/pkg/issuers/xstocks"
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/kmsemu"
	"github.com/oku-trade/poppie/pkg/pushv2"
	"github.com/oku-trade/poppie/pkg/quotes"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/pkg/signer"
	"github.com/oku-trade/poppie/test/fakes"
)

// ForkBlock pins the fork (2026-11-10, ~23:30 UTC). Override with
// ARB_FORK_BLOCK.
const ForkBlock = 523123000

const anvilAdmin = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266" // anvil account 0
const kmsKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

// stock prices used to seed and drive the fakes (USD).
var basePrice = map[string]float64{
	"AAPL": 270, "SPY": 680, "NVDA": 190, "TSLA": 440, "QQQ": 620, "MSFT": 510, "GOOGL": 280,
	"NFLX": 110, "COST": 900, "BABA": 160, "SOXX": 300,
}

type harness struct {
	t        *testing.T
	ctx      context.Context
	rpc      *rpc.Client
	rpcURL   string
	eth      *ethclient.Client
	estimate func(ethereum.CallMsg) error // optional hook before each EstimateGas
	oracle   common.Address
	seqFeed  common.Address
	kms      *kmsemu.Server
	signer   signer.GasSigner
	ds       *fakes.DataStreams
	av       *fakes.AlphaVantage
	poly     *fakes.Polygon
	backed   *fakes.Backed
	assets   []chains.Asset
	chain    chains.Chain
	cfg      *config.Config
	calPath  string
	state    keeperstate.File
	haltMgr  *halt.Manager
	logs     *logBuffer
	runner   *pushv2.Runner
	log      *slog.Logger
	prices   map[string]float64 // current stock price per ticker
	mu       sync.Mutex
	timeSkew time.Duration // chain time - wall time, for Now()
	forkAt   string        // fork block number
}

func requireTools(t *testing.T) string {
	t.Helper()
	url := os.Getenv("ARB_RPC_URL")
	if url == "" || testing.Short() {
		t.Skip("ARB_RPC_URL not set (fork tests)")
	}
	for _, b := range []string{"anvil", "forge"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
	return url
}

// pick returns xStocks assets (parked module) by symbol.
func pick(symbols ...string) []chains.Asset {
	var out []chains.Asset
	for _, s := range symbols {
		for _, a := range xstocks.ArbitrumAssets {
			if a.Symbol == s {
				out = append(out, a)
			}
		}
	}
	return out
}

// newHarness starts anvil, deploys and configures the oracle for assets,
// seeds prices, and wires a v2 runner.
func newHarness(t *testing.T, assets []chains.Asset) *harness {
	return newHarnessWith(t, assets, harnessOpts{})
}

// harnessOpts selects the fork. Zero values: ForkBlock (or ARB_FORK_BLOCK)
// with chain time aligned to wall time.
type harnessOpts struct {
	block string
	// keepForkTime starts the chain (and keeper) clock afterForkTime after
	// the fork block's timestamp instead of at wall time, for scenarios
	// that depend on real on-chain schedules near the fork block.
	keepForkTime  bool
	afterForkTime time.Duration
	// chain mutates the chain definition before the runner is built.
	chain func(*chains.Chain)
	// before runs after the oracle is configured, before the runner is
	// built (e.g. seed keeper state).
	before func(*harness)
}

func newHarnessWith(t *testing.T, assets []chains.Asset, o harnessOpts) *harness {
	url := requireTools(t)
	ctx := context.Background()
	os.Setenv("FOUNDRY_DISABLE_NIGHTLY_WARNING", "1")
	build := exec.Command("forge", "build")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "forge build: %s", out)

	block := fmt.Sprint(ForkBlock)
	if b := os.Getenv("ARB_FORK_BLOCK"); b != "" {
		block = b
	}
	if o.block != "" {
		block = o.block
	}
	rpcURL, rc := sharedFork(t, url, block)
	// Each test runs on a snapshot of the shared fork, reverted afterwards.
	var snap hexutil.Big
	require.NoError(t, rc.CallContext(ctx, &snap, "evm_snapshot"))
	t.Cleanup(func() {
		var ok bool
		_ = rc.CallContext(context.Background(), &ok, "evm_revert", snap)
	})
	h := &harness{t: t, ctx: ctx, rpc: rc, rpcURL: rpcURL, eth: ethclient.NewClient(rc), assets: assets, prices: map[string]float64{}, forkAt: block}

	// Align chain time with wall time so Data Streams freshness (wall
	// clock) and on-chain activation times (block clock) agree. With
	// keepForkTime the keeper clock is skewed to chain time instead.
	if o.keepForkTime {
		hd, err := h.eth.HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		h.timeSkew = time.Unix(int64(hd.Time), 0).Add(o.afterForkTime).Sub(time.Now())
	}
	h.call("evm_setNextBlockTimestamp", h.now().Unix())
	h.call("evm_mine")

	// KMS emulator holds the keeper key.
	h.kms, err = kmsemu.New(kmsKey, "")
	require.NoError(t, err)
	addr, stop, err := h.kms.Serve("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(stop)
	h.cfg = &config.Config{}
	*h.cfg = config.DefaultConfig()
	h.cfg.Chain = "arbitrum"
	h.cfg.KMSKeyName = "projects/p/locations/l/keyRings/r/cryptoKeys/keeper/cryptoKeyVersions/1"
	h.cfg.KMSEndpoint = addr
	h.cfg.HaltDir = t.TempDir()
	h.cfg.SequencerGrace = 20 * time.Minute
	h.logs = &logBuffer{}
	log := slog.New(slog.NewJSONHandler(io.MultiWriter(h.logs, logSink()), &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.signer, err = signer.NewGCPKMS(fxtest.NewLifecycle(t), h.cfg, log)
	require.NoError(t, err)
	h.call("anvil_setBalance", h.signer.Address(), "0x8AC7230489E80000") // 10 ETH

	// Contracts.
	h.seqFeed = h.deploy("Mocks.sol", "MockSequencerFeed", nil)
	h.setSequencer(0, h.now().Add(-48*time.Hour))
	ctor := new(ghostabi.Builder).Address(common.HexToAddress(anvilAdmin)).Address(h.signer.Address()).
		Uint256(uint256.NewInt(3600)).Uint256(uint256.NewInt(3600)).Finish()
	h.oracle = h.deploy("PoppieEulerOracle.sol", "PoppieEulerOracle", ctor)

	// Fakes.
	h.ds, h.av, h.poly, h.backed = fakes.NewDataStreams(), fakes.NewAlphaVantage(), fakes.NewPolygon(), fakes.NewBacked()
	t.Cleanup(func() { h.ds.Close(); h.av.Close(); h.poly.Close(); h.backed.Close() })

	// Chain definition.
	// The chain lists exactly the issuer modules of the assets under test.
	h.chain = chains.Dev["arbitrum"]
	h.chain.Issuers = nil
	for _, a := range assets {
		name, ok := chains.IssuerForType(a.Multiplier.Type)
		require.True(t, ok, "no issuer module for %s", a.Symbol)
		if !slices.Contains(h.chain.Issuers, name) {
			h.chain.Issuers = append(h.chain.Issuers, name)
		}
	}
	h.chain.OracleAddress = h.oracle
	h.chain.SequencerUptimeFeed = h.seqFeed
	h.chain.Assets = assets
	h.chain.ConfirmTimeout = 20 * time.Second
	if o.chain != nil {
		o.chain(&h.chain)
	}

	// Corporate-action calendar and state.
	h.calPath = filepath.Join(t.TempDir(), "corp-actions.json")
	h.setCalendar(nil)
	h.state = keeperstate.File{Path: filepath.Join(h.cfg.HaltDir, "state-arbitrum.json")}
	h.haltMgr = halt.NewFileManager(log, filepath.Join(h.cfg.HaltDir, "halt-arbitrum.json"), 3)

	// Configure assets: breaker 20%, cumulative cap 30%; seed prices.
	var addrs []common.Address
	for _, a := range assets {
		addrs = append(addrs, a.Address)
		p, ok := basePrice[a.Ticker]
		if !ok {
			p = 100
		}
		h.prices[a.Ticker] = p
	}
	h.adminConfigure(addrs, 2000, 3000)
	for _, a := range assets {
		m := h.onchainMultiplier(a)
		h.adminSetPrice(a.Address, mul18(fakes.Price18(h.prices[a.Ticker]), m))
		if a.Multiplier.Type == xstocks.Type {
			h.backed.SetMultiplier(a.Symbol, fakes.BackedMult{Current: f18(m)})
		}
	}
	h.refreshFeeds(fakes.StatusRegular)

	h.log = log
	if slices.Contains(h.chain.Issuers, reality.Name) {
		h.seedRealityRegistry()
	}
	if o.before != nil {
		o.before(h)
	}
	h.runner = h.buildRunner()
	return h
}

func (h *harness) buildRunner() *pushv2.Runner {
	log := h.log
	cl, err := chainlink.New(log, &config.Config{ChainlinkBaseURL: h.ds.URL, ChainlinkUserSecretName: "u", ChainlinkPasswordSecretName: "p"}, staticSecrets{})
	require.NoError(h.t, err)
	lm, err := runlock.New(fxtest.NewLifecycle(h.t), log, h.cfg)
	require.NoError(h.t, err)
	h.cfg.XStocksAPIURL, h.cfg.XStocksNetwork = h.backed.URL, "Arbitrum"
	r, err := pushv2.New(pushv2.Deps{
		Log: log, Cfg: h.cfg, Chain: h.chain, Client: hookClient{Client: h.eth, h: h}, Signer: h.signer,
		Primary:  cl,
		Quotes:   []quotes.Source{quotes.NewAlphaVantage(log, h.av.URL, "k"), quotes.NewPolygon(h.poly.URL, "k")},
		Calendar: corpactions.File{Path: h.calPath},
		State:    h.state,
		Halt:     h.haltMgr, Lock: lm,
		StockCfg: gates.DefaultStockConfig(),
		Now:      h.now,
	})
	require.NoError(h.t, err)
	return r
}

func rebuildWithBatch(h *harness, n int) *pushv2.Runner {
	h.chain.MaxPushBatch = n
	return h.buildRunner()
}

type staticSecrets struct{}

func (staticSecrets) GetSecret(_ context.Context, name string) (string, error) {
	return "x-" + name, nil
}

var _ secrets.Provider = staticSecrets{}

// now is chain time (block clock), so warps move the keeper's clock too.
func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().Add(h.timeSkew)
}

// warp advances chain time and the keeper clock together, then mines.
func (h *harness) warp(d time.Duration) {
	h.mu.Lock()
	h.timeSkew += d
	ts := time.Now().Add(h.timeSkew).Unix()
	h.mu.Unlock()
	h.call("evm_setNextBlockTimestamp", ts)
	h.call("evm_mine")
}

// refreshFeeds publishes the current stock prices to Data Streams and both
// second sources at the keeper's now, in the given market status.
func (h *harness) refreshFeeds(status uint32) {
	now := h.now()
	for _, a := range h.assets {
		p := h.prices[a.Ticker]
		for _, id := range a.ChainlinkFeeds.AllFeedIDs() {
			h.ds.Set(id, fakes.Price18(p), now, status)
		}
		h.av.Set(a.Ticker, p, now)
		h.poly.Set(a.Ticker, p, now)
	}
}

func (h *harness) run() *pushv2.Result {
	h.t.Helper()
	h.logs.Reset()
	res, err := h.runner.Run(h.ctx)
	require.NoError(h.t, err, "run failed; logs:\n%s", h.logs.String())
	return res
}

func (h *harness) skipCode(res *pushv2.Result, label string) string {
	for _, s := range res.Skipped {
		if s.Label == label {
			return s.Code
		}
	}
	return ""
}

// --- chain helpers ---

func (h *harness) call(method string, args ...any) json.RawMessage {
	h.t.Helper()
	var out json.RawMessage
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &out, method, args...), method)
	return out
}

// sendAs sends an unsigned transaction from an impersonated account.
func (h *harness) sendAs(from common.Address, to common.Address, data []byte) {
	h.t.Helper()
	h.call("anvil_impersonateAccount", from)
	h.call("anvil_setBalance", from, "0x8AC7230489E80000")
	var hash common.Hash
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &hash, "eth_sendTransaction", map[string]any{
		"from": from, "to": to, "data": hexutil.Bytes(data), "gas": "0x1000000",
	}))
	r := h.receipt(hash)
	require.Equal(h.t, uint64(1), r.Status, "tx from %s to %s reverted", from, to)
}

func (h *harness) receipt(hash common.Hash) *types.Receipt {
	h.t.Helper()
	for i := 0; i < 100; i++ {
		r, err := h.eth.TransactionReceipt(h.ctx, hash)
		if err == nil {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("no receipt for %s", hash)
	return nil
}

func (h *harness) deploy(file, name string, ctor []byte) common.Address {
	h.t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("out/%s/%s.json", file, name))
	require.NoError(h.t, err)
	var art struct {
		Bytecode struct{ Object string } `json:"bytecode"`
	}
	require.NoError(h.t, json.Unmarshal(raw, &art))
	code, _ := hex.DecodeString(strings.TrimPrefix(art.Bytecode.Object, "0x"))
	var hash common.Hash
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &hash, "eth_sendTransaction", map[string]any{
		"from": anvilAdmin, "data": hexutil.Bytes(append(code, ctor...)), "gas": "0x1000000",
	}))
	r := h.receipt(hash)
	require.Equal(h.t, uint64(1), r.Status)
	return r.ContractAddress
}

func (h *harness) view(to common.Address, data []byte) []byte {
	h.t.Helper()
	out, err := h.eth.CallContract(h.ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	require.NoError(h.t, err)
	return out
}

func (h *harness) viewAddr(to common.Address, fn string) common.Address {
	a, err := ghostabi.NewDecoder(h.view(to, ghostabi.SIG(fn).Fn())).Address()
	require.NoError(h.t, err)
	return a
}

func (h *harness) viewU(to common.Address, data []byte) *uint256.Int {
	v, err := ghostabi.NewDecoder(h.view(to, data)).Uint256()
	require.NoError(h.t, err)
	return v
}

func (h *harness) onchainMultiplier(a chains.Asset) *uint256.Int {
	if a.Multiplier.Type == reality.Type {
		return h.viewU(a.Address, ghostabi.SIG("uiMultiplier").Fn())
	}
	b := new(ghostabi.Builder)
	b.Uint256(uint256.NewInt(1e18))
	return h.viewU(a.Address, b.Finish(ghostabi.SIG("convertToAssets", ghostabi.UINT256).Fn()))
}

func (h *harness) oraclePrice(a chains.Asset) *uint256.Int {
	b := new(ghostabi.Builder)
	b.Address(a.Address)
	return h.viewU(h.oracle, b.Finish(ghostabi.SIG("getPrice", ghostabi.ADDRESS).Fn()))
}

func (h *harness) adminConfigure(addrs []common.Address, breaker, cum uint64) {
	b := new(ghostabi.Builder)
	arr := b.EnterDynamicArray()
	for _, a := range addrs {
		arr.Address(a)
	}
	arr.Exit()
	for _, v := range []uint64{breaker, cum} {
		arr = b.EnterDynamicArray()
		for range addrs {
			arr.Uint256(uint256.NewInt(v))
		}
		arr.Exit()
	}
	h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("configureAssets",
		ghostabi.SLICE(ghostabi.ADDRESS), ghostabi.SLICE(ghostabi.UINT16), ghostabi.SLICE(ghostabi.UINT16)).Fn()))
}

func (h *harness) adminSetPrice(asset common.Address, price *uint256.Int) {
	b := new(ghostabi.Builder)
	b.Address(asset).Uint256(price)
	h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("adminSetPrice", ghostabi.ADDRESS, ghostabi.UINT128).Fn()))
}

func (h *harness) setSequencer(answer int64, startedAt time.Time) {
	b := new(ghostabi.Builder)
	b.Uint256(uint256.NewInt(uint64(answer))).Uint256(uint256.NewInt(uint64(startedAt.Unix())))
	h.sendAs(common.HexToAddress(anvilAdmin), h.seqFeed, b.Finish(ghostabi.SIG("set", ghostabi.INT256, ghostabi.UINT256).Fn()))
}

// scheduleMultiplier calls updateMultiplierValue as Backed's updater.
func (h *harness) scheduleMultiplier(a chains.Asset, newMult *uint256.Int, activation time.Time) {
	updater := h.viewAddr(a.Token, "multiplierUpdater")
	cur := h.onchainMultiplier(a)
	b := new(ghostabi.Builder)
	b.Uint256(newMult).Uint256(cur).Uint256(uint256.NewInt(uint64(activation.Unix())))
	h.sendAs(updater, a.Token, b.Finish(ghostabi.SIG("updateMultiplierValue", ghostabi.UINT256, ghostabi.UINT256, ghostabi.UINT256).Fn()))
}

// pause sets isPaused on the token or wrapper as its pauser.
func (h *harness) pause(target common.Address, on bool) {
	pauser := h.viewAddr(target, "pauser")
	b := new(ghostabi.Builder)
	if on {
		b.Uint256(uint256.NewInt(1))
	} else {
		b.Uint256(uint256.NewInt(0))
	}
	h.sendAs(pauser, target, b.Finish(ghostabi.SIG("setPause", ghostabi.BOOL).Fn()))
}

func (h *harness) setCalendar(events []corpactions.Event) {
	if events == nil {
		events = []corpactions.Event{}
	}
	raw, _ := json.Marshal(events)
	require.NoError(h.t, os.WriteFile(h.calPath, raw, 0o644))
}

func mul18(a *big.Int, m *uint256.Int) *uint256.Int {
	x := new(big.Int).Mul(a, m.ToBig())
	x.Div(x, big.NewInt(1e18))
	v, _ := uint256.FromBig(x)
	return v
}

func f18(v *uint256.Int) float64 {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(v.ToBig()), big.NewFloat(1e18)).Float64()
	return f
}

func freePortErr() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

type fork struct {
	once sync.Once
	url  string
	rpc  *rpc.Client
	err  string
	proc *exec.Cmd
}

var (
	forksMu sync.Mutex
	forks   = map[string]*fork{}
)

// sharedFork starts one anvil fork per block per test binary (killed in
// TestMain). Starting anvil is the flaky step in this environment, so it
// is done once per block.
func sharedFork(t *testing.T, url, block string) (string, *rpc.Client) {
	t.Helper()
	forksMu.Lock()
	f, ok := forks[block]
	if !ok {
		f = &fork{}
		forks[block] = f
	}
	forksMu.Unlock()
	f.once.Do(func() {
		f.url, f.rpc, f.proc, f.err = startAnvil(url, block)
	})
	if f.rpc == nil {
		t.Fatalf("anvil did not come up: %s", f.err)
	}
	return f.url, f.rpc
}

func TestMain(m *testing.M) {
	code := m.Run()
	for _, f := range forks {
		if f.proc != nil {
			_ = f.proc.Process.Kill()
		}
	}
	os.Exit(code)
}

// startAnvil starts a fork, retrying: in this environment DNS for the RPC
// host sometimes resolves to an unreachable address and anvil exits with
// "failed to fetch network chain ID" (connect timeout).
func startAnvil(forkURL, block string) (string, *rpc.Client, *exec.Cmd, string) {
	var lastOut string
	for attempt := 1; attempt <= 10; attempt++ {
		port, err := freePortErr()
		if err != nil {
			return "", nil, nil, err.Error()
		}
		var out strings.Builder
		anvil := exec.Command("anvil", "--fork-url", forkURL, "--fork-block-number", block,
			"--port", fmt.Sprint(port), "--no-rate-limit", "--silent")
		anvil.Stderr = &out
		if err := anvil.Start(); err != nil {
			return "", nil, nil, err.Error()
		}
		exited := make(chan struct{})
		go func() { _ = anvil.Wait(); close(exited) }()
		rpcURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		if c := waitRPC(rpcURL, exited, 45*time.Second); c != nil {
			return rpcURL, c, anvil, ""
		}
		_ = anvil.Process.Kill()
		<-exited
		lastOut = strings.ReplaceAll(out.String(), forkURL, "<fork-url>")
		fmt.Fprintf(os.Stderr, "anvil attempt %d failed: %s\n", attempt, strings.TrimSpace(lastOut))
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	return "", nil, nil, lastOut
}

func waitRPC(url string, exited <-chan struct{}, timeout time.Duration) *rpc.Client {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return nil
		default:
		}
		c, err := rpc.Dial(url)
		if err == nil {
			var id hexutil.Big
			if err := c.Call(&id, "eth_chainId"); err == nil {
				return c
			}
			c.Close()
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

// logBuffer keeps JSON log lines for assertions.
type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logBuffer) Reset()         { l.mu.Lock(); l.buf.Reset(); l.mu.Unlock() }
func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

// errors returns error_kind values of ERROR-level lines (what pages).
func (l *logBuffer) errors() []string {
	var out []string
	for _, line := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if m["level"] == "ERROR" {
			k, _ := m["error_kind"].(string)
			out = append(out, k)
		}
	}
	return out
}

func logSink() io.Writer {
	if os.Getenv("ARBFORK_VERBOSE") != "" {
		return os.Stderr
	}
	return io.Discard
}

// hookClient lets a test act just before the keeper estimates a push (for
// example change the oracle so the push reverts, or fail the RPC call).
type hookClient struct {
	*ethclient.Client
	h *harness
}

func (c hookClient) EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error) {
	if c.h.estimate != nil {
		if err := c.h.estimate(msg); err != nil {
			return 0, err
		}
	}
	return c.Client.EstimateGas(ctx, msg)
}

func (h *harness) setThresholds(asset common.Address, breaker, cum uint64) {
	b := new(ghostabi.Builder)
	b.Address(asset).Uint256(uint256.NewInt(breaker)).Uint256(uint256.NewInt(cum))
	h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("setAssetThresholds",
		ghostabi.ADDRESS, ghostabi.UINT16, ghostabi.UINT16).Fn()))
}

// seedRealityRegistry seeds the keeper state with Reality's registry book
// as scanned up to the fork block (from the real registry logs in
// testdata/reality) and starts the scan after it: scanning older blocks on
// the fork would go to the upstream RPC (and Alchemy's free tier allows 10
// blocks per eth_getLogs).
func (h *harness) seedRealityRegistry() {
	h.t.Helper()
	fb := h.forkBlock()
	h.cfg.DevRealityStartBlock = fb + 1
	st, err := h.state.Load()
	require.NoError(h.t, err)
	var b reality.Book
	for _, l := range registryFixture(h.t) {
		if l.BlockNumber > fb {
			continue
		}
		ev, ok, err := reality.Decode(l)
		require.True(h.t, ok)
		require.NoError(h.t, err)
		b.Apply([]reality.Event{ev})
	}
	b.ScannedTo = fb
	require.NoError(h.t, st.SetIssuer(reality.Name, &b))
	require.NoError(h.t, h.state.Save(st))
}

// forkBlock is the block the shared fork was taken at.
func (h *harness) forkBlock() uint64 {
	var fb uint64
	_, err := fmt.Sscan(h.forkAt, &fb)
	require.NoError(h.t, err)
	return fb
}
