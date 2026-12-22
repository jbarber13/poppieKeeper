// Package arbfork runs the keeper end to end against a local anvil fork of
// Arbitrum One: real Reality rTokens, a freshly deployed PoppieEulerOracle,
// the keeper service (push cycle, D21, operator log) with a local signer, and
// fake Data Streams / Alpaca API servers. Issuer keys are
// impersonated to create corporate actions, pauses and fees.
//
// Needs ARB_RPC_URL, anvil and forge; skipped otherwise.
package arbfork

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/kmsfake"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/reality"
	"github.com/oku-trade/poppie/internal/state"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// ForkBlock pins the fork (2026-11-10, ~23:30 UTC). Override with
// ARB_FORK_BLOCK.
const ForkBlock = 523123000

const anvilAdmin = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266" // anvil account 0
const keeperKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

// stock prices used to seed and drive the fakes (USD).
var basePrice = map[string]float64{
	"AAPL": 270, "SPY": 680, "NVDA": 190, "TSLA": 440, "QQQ": 620, "MSFT": 510, "GOOGL": 280,
	"NFLX": 110, "COST": 900, "BABA": 160, "SOXX": 300,
}

type harness struct {
	t     *testing.T
	ctx   context.Context
	rpc   *rpc.Client // anvil, direct
	eth   *ethclient.Client
	proxy *proxy // what the keeper talks to
	// replicas: further read endpoints (harnessOpts.quorum)
	replicas []*proxy
	client   *chain.Client
	oracle   common.Address
	seqFeed  common.Address
	kms      *kmsfake.Server // set with harnessOpts.kms
	signer   chain.Signer
	ds       *fakes.DataStreams
	alpaca   *fakes.Alpaca
	// noSource builds the keeper without a second source (no credentials).
	noSource bool
	assets   []profile.Asset
	p        *profile.Profile
	store    *state.Store
	logs     *logBuffer
	log      *slog.Logger
	k        *keeper.Keeper
	stop     context.CancelFunc
	prices   map[string]float64 // current stock price per ticker
	mu       sync.Mutex
	timeSkew time.Duration // chain time - wall time, for now()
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

// harnessOpts selects the fork and the keeper's setup. Zero values:
// ForkBlock (or ARB_FORK_BLOCK) with chain time aligned to wall time, a
// local signer, max batch 100.
type harnessOpts struct {
	block string
	// keepForkTime starts the chain (and keeper) clock afterForkTime after
	// the fork block's timestamp instead of at wall time, for scenarios
	// that depend on real on-chain schedules near the fork block.
	keepForkTime  bool
	afterForkTime time.Duration
	// kms signs with the KMS signer against kmsfake instead of a local key.
	kms bool
	// profile mutates the profile before the keeper is built.
	profile func(*profile.Profile)
	// before runs on the initial state before the keeper loads it.
	before func(*harness, *state.State)
	// noSource builds the keeper without a second source, as with no
	// ALPACA_KEY/ALPACA_SECRET.
	noSource bool
	// quorum reads through three endpoints (proxies to anvil); h.replicas
	// are the second and third, which can be made to lie.
	quorum bool
}

func newHarness(t *testing.T, assets []profile.Asset) *harness {
	return newHarnessWith(t, assets, harnessOpts{})
}

// newHarnessWith starts anvil, deploys and configures the oracle for
// assets, seeds prices and the keeper state (Reality registry book up to
// the fork block), and starts the keeper's follower.
func newHarnessWith(t *testing.T, assets []profile.Asset, o harnessOpts) *harness {
	url := requireTools(t)
	ctx := context.Background()
	os.Setenv("FOUNDRY_DISABLE_NIGHTLY_WARNING", "1")
	out, err := exec.Command("forge", "build").CombinedOutput()
	require.NoError(t, err, "forge build: %s", out)

	block := fmt.Sprint(ForkBlock)
	if b := os.Getenv("ARB_FORK_BLOCK"); b != "" {
		block = b
	}
	if o.block != "" {
		block = o.block
	}
	anvilURL, rc := sharedFork(t, url, block)
	// Each test runs on a snapshot of the shared fork, reverted afterwards.
	var snap hexutil.Big
	require.NoError(t, rc.CallContext(ctx, &snap, "evm_snapshot"))
	t.Cleanup(func() {
		var ok bool
		_ = rc.CallContext(context.Background(), &ok, "evm_revert", snap)
	})
	h := &harness{t: t, ctx: ctx, rpc: rc, eth: ethclient.NewClient(rc), assets: assets, prices: map[string]float64{}, forkAt: block}

	// Align chain time with wall time so Data Streams freshness (wall
	// clock) and on-chain activation times (block clock) agree. With
	// keepForkTime the keeper clock is skewed to chain time instead.
	if o.keepForkTime {
		hd, err := h.eth.HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		h.timeSkew = time.Until(time.Unix(int64(hd.Time), 0).Add(o.afterForkTime))
	}
	h.mine()

	h.logs = &logBuffer{}
	h.log = slog.New(slog.NewJSONHandler(io.MultiWriter(h.logs, logSink()), &slog.HandlerOptions{Level: slog.LevelDebug}))
	if o.kms {
		h.kms, err = kmsfake.New(keeperKey, "")
		require.NoError(t, err)
		addr, stop, err := h.kms.Serve("127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(stop)
		kc, err := kms.NewKeyManagementClient(ctx, kmsfake.ClientOptions(addr)...)
		require.NoError(t, err)
		t.Cleanup(func() { kc.Close() })
		h.signer, err = chain.NewKMS(ctx, kc, "projects/p/locations/l/keyRings/r/cryptoKeys/keeper/cryptoKeyVersions/1", 2*time.Second)
		require.NoError(t, err)
	} else {
		h.signer, err = chain.NewLocal(keeperKey)
		require.NoError(t, err)
	}
	h.call("anvil_setBalance", h.signer.Address(), "0x8AC7230489E80000") // 10 ETH

	// Contracts.
	h.seqFeed = h.deploy("Mocks.sol", "MockSequencerFeed", nil)
	h.setSequencer(0, h.now().Add(-48*time.Hour))
	ctor := new(ghostabi.Builder).Address(common.HexToAddress(anvilAdmin)).Address(h.signer.Address()).
		Uint256(uint256.NewInt(3600)).Uint256(uint256.NewInt(3600)).Finish()
	h.oracle = h.deploy("PoppieEulerOracle.sol", "PoppieEulerOracle", ctor)

	// Fakes.
	h.ds, h.alpaca = fakes.NewDataStreams(), fakes.NewAlpaca()
	h.noSource = o.noSource
	t.Cleanup(func() { h.ds.Close(); h.alpaca.Close() })

	// The profile: arbitrum-c with the fork's contracts, the assets under
	// test, and its stock gate (regular 2%, 5 min) plus an extended session
	// (3%, 15 min) so pre-market scenarios price; the fake Alpaca quotes
	// every session. Overnight is not priced.
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.Oracle, p.SequencerFeed, p.ExpectedKeeper, p.Assets = h.oracle, h.seqFeed, h.signer.Address(), assets
	require.False(t, p.StockGate.Off)
	p.StockGate.Sessions["extended"] = profile.StockSession{Tolerance: 0.03, MaxQuoteAge: profile.Duration{Duration: 15 * time.Minute}}
	p.Follower.PinDepth = 0 // anvil mines only on transactions
	p.Sender.ConfirmTimeout = profile.Duration{Duration: 20 * time.Second}
	// anvil suggests a 1 gwei tip (Arbitrum: 0), above the profile's 1 gwei cap.
	p.Sender.MaxFeePerGasWei = profile.Wei{Int: big.NewInt(10_000_000_000)}
	if o.profile != nil {
		o.profile(p)
	}
	require.NoError(t, p.Validate())
	h.p = p
	h.installDON()

	// Configure assets: breaker 20%, cumulative cap 30%; seed prices.
	var addrs []common.Address
	for _, a := range assets {
		addrs = append(addrs, a.Address)
		pr, ok := basePrice[a.Ticker]
		if !ok {
			pr = 100
		}
		h.prices[a.Ticker] = pr
	}
	h.adminConfigure(addrs, 2000, 3000)
	for _, a := range assets {
		h.adminSetPrice(a.Address, mul18(fakes.Price18(h.prices[a.Ticker]), h.onchainMultiplier(a)))
	}
	h.refreshFeeds(fakes.StatusRegular)

	// The keeper talks to anvil through a proxy that can intercept gas
	// estimates, and has its own client for the harness's reads.
	h.proxy = newProxy(t, anvilURL)
	reads := []string{h.proxy.URL}
	if o.quorum {
		h.replicas = []*proxy{newProxy(t, anvilURL), newProxy(t, anvilURL)}
		reads = append(reads, h.replicas[0].URL, h.replicas[1].URL)
	}
	h.client, err = chain.Dial(ctx, chain.Endpoints{Reads: reads}, p)
	require.NoError(t, err)
	t.Cleanup(h.client.Close)

	h.store = state.Open(t.TempDir(), p.Name)
	st, err := h.store.Init(true, "arbfork", "fork test", h.now())
	require.NoError(t, err)
	h.seedState(st)
	if o.before != nil {
		o.before(h, st)
	}
	require.NoError(t, h.store.Save(st, h.now()))
	h.startKeeper()
	return h
}

// startKeeper builds the keeper from the current state and starts its
// follower.
func (h *harness) startKeeper() {
	h.t.Helper()
	h.k = h.newKeeper("")
	kctx, cancel := context.WithCancel(h.ctx)
	h.stop = cancel
	h.t.Cleanup(cancel)
	h.k.Start(kctx)
}

// newKeeper builds a keeper from the current state (listen: its HTTP
// address, "" for none).
func (h *harness) newKeeper(listen string) *keeper.Keeper {
	h.t.Helper()
	k, err := h.tryKeeper(listen)
	require.NoError(h.t, err, "keeper start; logs:\n%s", h.logs.String())
	return k
}

// tryKeeper is newKeeper with the start-up error.
func (h *harness) tryKeeper(listen string) (*keeper.Keeper, error) {
	h.t.Helper()
	reg, err := issuer.NewRegistry(reality.New(h.p))
	require.NoError(h.t, err)
	var sources []quotes.Source
	if !h.p.StockGate.Off && !h.noSource {
		sources = []quotes.Source{quotes.NewAlpacaAt(h.alpaca.URL, "k", "s", h.p.StockGate.Feed)}
	}
	return keeper.New(h.ctx, keeper.Deps{
		Profile: h.p, Client: h.client, Signer: h.signer, Store: h.store,
		Streams: datastreams.NewAt(h.ds.URL, "u", "s", h.p.DataStreams.FetchConcurrency),
		Quotes:  sources, Issuers: reg, Alerts: alert.NewRouter(h.log, h.p.Name, nil), Log: h.log, Now: h.now, Listen: listen,
	})
}

// seedState applies Reality's real registry logs up to the fork block to the
// book (scanning older blocks on the fork would go to the upstream RPC), and
// puts the follower cursor at the current head: the blocks between hold only
// the harness's setup.
func (h *harness) seedState(st *state.State) {
	h.t.Helper()
	fb := h.forkBlock()
	var logs []types.Log
	for _, l := range registryFixture(h.t) {
		if l.BlockNumber <= fb {
			logs = append(logs, l)
		}
	}
	hd, err := h.eth.HeaderByNumber(h.ctx, new(big.Int).SetUint64(fb))
	require.NoError(h.t, err)
	alerts := reality.New(h.p).Apply(st, logs, issuer.Block{Number: fb, Hash: hd.Hash(), Time: time.Unix(int64(hd.Time), 0)})
	for _, a := range alerts {
		require.NotEqual(h.t, reality.CodeLogUndecodable, a.Code, a.Detail)
	}
	head, err := h.client.Head(h.ctx)
	require.NoError(h.t, err)
	st.Follower = state.Cursor{Number: head.Number, Hash: head.Hash}
}

// now is chain time (block clock), so warps move the keeper's clock too.
func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().Add(h.timeSkew)
}

// mine mines a block at the keeper's now (or one second after the head,
// when setup transactions already moved the chain clock past it).
func (h *harness) mine() {
	h.t.Helper()
	hd, err := h.eth.HeaderByNumber(h.ctx, nil)
	require.NoError(h.t, err)
	h.call("evm_setNextBlockTimestamp", max(h.now().Unix(), int64(hd.Time)+1))
	h.call("evm_mine")
}

// warp advances chain time and the keeper clock together, then mines.
func (h *harness) warp(d time.Duration) {
	h.mu.Lock()
	h.timeSkew += d
	h.mu.Unlock()
	h.mine()
}

// refreshFeeds publishes the current stock prices to Data Streams and the
// second source at the keeper's now, in the given market status.
func (h *harness) refreshFeeds(status uint32) {
	now := h.now()
	for _, a := range h.assets {
		p := h.prices[a.Ticker]
		for _, id := range a.Feeds.All() {
			h.ds.Set(id, fakes.Price18(p), now, status)
		}
		h.alpaca.Set(a.Ticker, p, now)
	}
}

// sync lets the keeper's follower catch up (applying issuer logs and D21).
func (h *harness) sync() {
	h.t.Helper()
	require.NoError(h.t, h.k.Sync(h.ctx), "logs:\n%s", h.logs.String())
}

// run mines a fresh block, applies the operator log, catches the follower
// up and runs one push cycle.
func (h *harness) run() state.Run {
	h.t.Helper()
	h.logs.Reset()
	h.mine()
	h.k.ApplyOperator()
	h.sync()
	r := h.k.Cycle(h.ctx)
	require.NoError(h.t, h.k.Err())
	return r
}

func skipCode(r state.Run, label string) string {
	for _, s := range r.Skipped {
		if s.Label == label {
			return s.Code
		}
	}
	return ""
}

// operator appends an operator command, as `poppie state <op>` does.
func (h *harness) operator(op string, args map[string]string) {
	h.t.Helper()
	labels := make([]string, len(h.p.Assets))
	for i, a := range h.p.Assets {
		labels[i] = a.Label
	}
	require.NoError(h.t, h.store.AppendOp(state.Op{Op: op, Args: args, Operator: "arbfork", Reason: "test", At: h.now()}, labels))
}

// calendar adds corporate-action calendar entries through the operator log.
func (h *harness) calendar(events ...state.CalendarEvent) {
	for _, e := range events {
		args := map[string]string{"ticker": e.Ticker, "type": string(e.Type), "ex_date": e.ExDate.Format("2006-01-02")}
		if e.Ratio != 0 {
			args["ratio"] = fmt.Sprint(e.Ratio)
		}
		if e.Amount != 0 {
			args["amount"] = fmt.Sprint(e.Amount)
		}
		h.operator(state.OpCalendarAdd, args)
	}
	h.k.ApplyOperator()
}

// --- chain helpers ---

func (h *harness) call(method string, args ...any) json.RawMessage {
	h.t.Helper()
	var out json.RawMessage
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &out, method, args...), method)
	return out
}

// sendAs sends an unsigned transaction from an impersonated account.
func (h *harness) sendAs(from common.Address, to common.Address, data []byte) *types.Receipt {
	h.t.Helper()
	h.call("anvil_impersonateAccount", from)
	h.call("anvil_setBalance", from, "0x8AC7230489E80000")
	var hash common.Hash
	require.NoError(h.t, h.rpc.CallContext(h.ctx, &hash, "eth_sendTransaction", map[string]any{
		"from": from, "to": to, "data": hexutil.Bytes(data), "gas": "0x1000000",
	}))
	r := h.receipt(hash)
	require.Equal(h.t, uint64(1), r.Status, "tx from %s to %s reverted", from, to)
	return r
}

func (h *harness) receipt(hash common.Hash) *types.Receipt {
	h.t.Helper()
	for range 100 {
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

func (h *harness) viewU(to common.Address, data []byte) *uint256.Int {
	v, err := ghostabi.NewDecoder(h.view(to, data)).Uint256()
	require.NoError(h.t, err)
	return v
}

func (h *harness) onchainMultiplier(a profile.Asset) *uint256.Int {
	return h.viewU(a.Address, ghostabi.SIG("uiMultiplier").Fn())
}

func (h *harness) oraclePrice(a profile.Asset) *uint256.Int {
	b := new(ghostabi.Builder)
	b.Address(a.Address)
	return h.viewU(h.oracle, b.Finish(ghostabi.SIG("getPrice", ghostabi.ADDRESS).Fn()))
}

// assetConfig reads an asset's oracle config at the head.
func (h *harness) assetConfig(a common.Address) (paused bool, last *uint256.Int) {
	h.t.Helper()
	head, err := h.client.Head(h.ctx)
	require.NoError(h.t, err)
	cfg, err := chain.NewOracle(h.client, h.p).Configs(h.ctx, head, []common.Address{a})
	require.NoError(h.t, err)
	return cfg[a].Paused, cfg[a].LastPrice
}

// lastPrice is the oracle's stored last price (getPrice reverts StalePrice
// after the multi-hour warps here).
func (h *harness) lastPrice(a profile.Asset) *uint256.Int {
	_, p := h.assetConfig(a.Address)
	return p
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

func (h *harness) adminSetPrice(asset common.Address, price *uint256.Int) *types.Receipt {
	b := new(ghostabi.Builder)
	b.Address(asset).Uint256(price)
	return h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("adminSetPrice", ghostabi.ADDRESS, ghostabi.UINT128).Fn()))
}

func (h *harness) adminPause(asset common.Address) *types.Receipt {
	b := new(ghostabi.Builder)
	arr := b.EnterDynamicArray()
	arr.Address(asset)
	arr.Exit()
	return h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("pauseAssets", ghostabi.SLICE(ghostabi.ADDRESS)).Fn()))
}

func (h *harness) setSequencer(answer int64, startedAt time.Time) {
	b := new(ghostabi.Builder)
	b.Uint256(uint256.NewInt(uint64(answer))).Uint256(uint256.NewInt(uint64(startedAt.Unix())))
	h.sendAs(common.HexToAddress(anvilAdmin), h.seqFeed, b.Finish(ghostabi.SIG("set", ghostabi.INT256, ghostabi.UINT256).Fn()))
}

func (h *harness) setThresholds(asset common.Address, breaker, cum uint64) {
	b := new(ghostabi.Builder)
	b.Address(asset).Uint256(uint256.NewInt(breaker)).Uint256(uint256.NewInt(cum))
	h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("setAssetThresholds",
		ghostabi.ADDRESS, ghostabi.UINT16, ghostabi.UINT16).Fn()))
}

// oracleEvents returns the oracle's events named name from block from on.
func (h *harness) oracleEvents(from uint64, name string) []chain.Event {
	h.t.Helper()
	logs, err := h.eth.FilterLogs(h.ctx, ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(from), Addresses: []common.Address{h.oracle}})
	require.NoError(h.t, err)
	var out []chain.Event
	for _, l := range logs {
		if e, ok := chain.DecodeEvent(h.oracle, l); ok && e.Name == name {
			out = append(out, e)
		}
	}
	return out
}

func (h *harness) head() uint64 {
	h.t.Helper()
	n, err := h.eth.BlockNumber(h.ctx)
	require.NoError(h.t, err)
	return n
}

func mul18(a *big.Int, m *uint256.Int) *uint256.Int {
	x := new(big.Int).Mul(a, m.ToBig())
	x.Div(x, big.NewInt(1e18))
	v, _ := uint256.FromBig(x)
	return v
}

// forkBlock is the block the shared fork was taken at.
func (h *harness) forkBlock() uint64 {
	var fb uint64
	_, err := fmt.Sscan(h.forkAt, &fb)
	require.NoError(h.t, err)
	return fb
}

// --- RPC proxy ---

// proxy forwards JSON-RPC to anvil; estimate, when set, runs before each
// eth_estimateGas with the call data, and an error it returns is sent back
// as the node's error (the estimate is not forwarded).
type proxy struct {
	*httptest.Server
	mu       sync.Mutex
	estimate func(data []byte) error
	lie      byte // non-zero: answer every eth_call with its last byte xor lie
	outage   outage
	receipts chan struct{} // non-nil: receipt requests wait until it is closed
}

// outage makes a proxy fail every request: drop closes the connection (a
// dead provider), hang answers nothing until the client gives up (a
// blackholed one).
type outage int

const (
	up outage = iota
	drop
	hang
)

func (p *proxy) set(o outage) {
	p.mu.Lock()
	p.outage = o
	p.mu.Unlock()
}

func newProxy(t *testing.T, target string) *proxy {
	p := &proxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		o := p.outage
		p.mu.Unlock()
		switch o {
		case drop:
			if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
				c.Close()
			}
			return
		case hang:
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
			}
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []struct {
				Data  hexutil.Bytes `json:"data"`
				Input hexutil.Bytes `json:"input"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		p.mu.Lock()
		hold := p.receipts
		p.mu.Unlock()
		if hold != nil && req.Method == "eth_getTransactionReceipt" {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if req.Method == "eth_estimateGas" && len(req.Params) > 0 {
			p.mu.Lock()
			hook := p.estimate
			p.mu.Unlock()
			if hook != nil {
				data := req.Params[0].Input
				if len(data) == 0 {
					data = req.Params[0].Data
				}
				if err := hook(data); err != nil {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
						"error": map[string]any{"code": -32000, "message": err.Error()}})
					return
				}
			}
		}
		resp, err := http.Post(target, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		p.mu.Lock()
		lie := p.lie
		p.mu.Unlock()
		var res struct {
			ID     json.RawMessage `json:"id"`
			Result hexutil.Bytes   `json:"result"`
		}
		if lie != 0 && req.Method == "eth_call" && json.Unmarshal(out, &res) == nil && len(res.Result) > 0 {
			res.Result[len(res.Result)-1] ^= lie
			out, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": res.ID, "result": res.Result})
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(out)
	}))
	t.Cleanup(p.Server.Close)
	return p
}

func (p *proxy) onEstimate(f func(data []byte) error) {
	p.mu.Lock()
	p.estimate = f
	p.mu.Unlock()
}

// isPush reports keeperPushPrices calldata.
func isPush(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], ghostabi.SIG("keeperPushPrices", ghostabi.SLICE(ghostabi.ADDRESS), ghostabi.SLICE(ghostabi.UINT128)).Fn())
}

// --- anvil ---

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

// sharedFork starts one anvil fork per block and extra anvil arguments per
// test binary (killed in TestMain). Starting anvil is the flaky step in
// this environment, so it is done once per block.
func sharedFork(t *testing.T, url, block string, args ...string) (string, *rpc.Client) {
	t.Helper()
	key := strings.Join(append([]string{block}, args...), " ")
	forksMu.Lock()
	f, ok := forks[key]
	if !ok {
		f = &fork{}
		forks[key] = f
	}
	forksMu.Unlock()
	f.once.Do(func() {
		f.url, f.rpc, f.proc, f.err = startAnvil(url, block, args...)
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
func startAnvil(forkURL, block string, extra ...string) (string, *rpc.Client, *exec.Cmd, string) {
	var lastOut string
	for attempt := 1; attempt <= 10; attempt++ {
		port, err := freePortErr()
		if err != nil {
			return "", nil, nil, err.Error()
		}
		var out strings.Builder
		anvil := exec.Command("anvil", append([]string{"--fork-url", forkURL, "--fork-block-number", block,
			"--port", fmt.Sprint(port), "--no-rate-limit", "--silent"}, extra...)...)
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

// --- logs ---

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

// alerts returns the codes of alert lines at level (ERROR: page class).
func (l *logBuffer) alerts(level string) []string {
	var out []string
	for _, line := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if m["event"] == "alert" && m["level"] == level {
			c, _ := m["code"].(string)
			out = append(out, c)
		}
	}
	return out
}

// pages returns the codes of page-class alerts (ERROR lines).
func (l *logBuffer) pages() []string { return l.alerts("ERROR") }

func logSink() io.Writer {
	if os.Getenv("ARBFORK_VERBOSE") != "" {
		return os.Stderr
	}
	return io.Discard
}

func count(xs []string, x string) int {
	return len(slices.DeleteFunc(slices.Clone(xs), func(s string) bool { return s != x }))
}
