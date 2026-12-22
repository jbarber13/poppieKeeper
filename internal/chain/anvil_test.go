package chain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// Anvil accounts 0 (admin, unlocked) and 1 (keeper, signs locally). Public
// test keys only.
const (
	anvilAdmin = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
	keeperKey  = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	arbfork    = "../../test/arbfork"
)

var (
	assetA = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	assetB = common.HexToAddress("0x00000000000000000000000000000000000000b2")
	forge  sync.Once
	forged error
)

type node struct {
	t      *testing.T
	ctx    context.Context
	url    string
	rpc    *rpc.Client
	p      *profile.Profile
	c      *Client
	o      *Oracle
	keeper *Local
	admin  common.Address
}

// startNode starts anvil (chain ID 42161), installs Multicall3, deploys the
// sequencer feed mock and the oracle from test/arbfork/src, configures
// assets A and B (breaker 20%, cumulative cap 30%) and dials the client.
func startNode(t *testing.T) *node {
	t.Helper()
	if testing.Short() {
		t.Skip("anvil tests skipped in -short mode")
	}
	for _, b := range []string{"anvil", "forge"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
	forge.Do(func() {
		cmd := exec.Command("forge", "build", "--root", arbfork)
		cmd.Env = append(os.Environ(), "FOUNDRY_DISABLE_NIGHTLY_WARNING=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			forged = fmt.Errorf("forge build: %v: %s", err, out)
		}
	})
	require.NoError(t, forged)

	ctx := context.Background()
	url := runAnvil(t)
	rc, err := rpc.Dial(url)
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	n := &node{t: t, ctx: ctx, url: url, rpc: rc, admin: common.HexToAddress(anvilAdmin)}
	n.keeper, err = NewLocal(keeperKey)
	require.NoError(t, err)

	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	code, err := os.ReadFile("testdata/multicall3.hex")
	require.NoError(t, err)
	n.call(nil, "anvil_setCode", p.Multicall, "0x"+strings.TrimSpace(string(code)))
	feed := n.deploy("Mocks.sol", "MockSequencerFeed", nil)
	n.send(n.admin, feed, abi.SIG("set", abi.INT256, abi.UINT256).Fn(), u(0), u(uint64(time.Now().Add(-48*time.Hour).Unix())))
	ctor := new(abi.Builder).Address(n.admin).Address(n.keeper.Address()).Uint256(u(3600)).Uint256(u(3600)).Finish()
	oracle := n.deploy("PoppieEulerOracle.sol", "PoppieEulerOracle", ctor)

	p.Oracle, p.SequencerFeed, p.ExpectedKeeper = oracle, feed, n.keeper.Address()
	p.Follower.PinDepth, p.Follower.StartBlock = 0, 1
	p.Sender.MaxFeePerGasWei = profile.Wei{Int: big.NewInt(100e9)}
	p.Sender.ConfirmTimeout.Duration = 5 * time.Second
	n.p = p
	n.c, err = Dial(ctx, Endpoints{Reads: []string{url}}, p)
	require.NoError(t, err)
	t.Cleanup(n.c.Close)
	n.o = NewOracle(n.c, p)

	b := new(abi.Builder)
	b.EnterDynamicArray().Address(assetA).Address(assetB).Exit()
	b.EnterDynamicArray().Uint256(u(2000)).Uint256(u(2000)).Exit()
	b.EnterDynamicArray().Uint256(u(3000)).Uint256(u(3000)).Exit()
	n.sendData(n.admin, oracle, b.Finish(abi.SIG("configureAssets", abi.SLICE(abi.ADDRESS), abi.SLICE(abi.UINT16), abi.SLICE(abi.UINT16)).Fn()))
	return n
}

func runAnvil(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	cmd := exec.Command("anvil", "--port", fmt.Sprint(port), "--chain-id", "42161", "--silent")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if c, err := rpc.Dial(url); err == nil {
			var id hexutil.Uint64
			err = c.Call(&id, "eth_chainId")
			c.Close()
			if err == nil {
				return url
			}
		}
	}
	t.Fatal("anvil did not start")
	return ""
}

func u(v uint64) *uint256.Int { return uint256.NewInt(v) }

func e18(v float64) *uint256.Int {
	x, _ := uint256.FromBig(new(big.Int).Mul(big.NewInt(int64(v*1000)), big.NewInt(1e15)))
	return x
}

func (n *node) call(out any, method string, args ...any) {
	n.t.Helper()
	require.NoError(n.t, n.rpc.CallContext(n.ctx, out, method, args...), method)
}

func (n *node) mine() { n.call(nil, "evm_mine") }

func (n *node) deploy(file, name string, ctor []byte) common.Address {
	n.t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("%s/out/%s/%s.json", arbfork, file, name))
	require.NoError(n.t, err)
	var art struct {
		Bytecode struct{ Object string } `json:"bytecode"`
	}
	require.NoError(n.t, json.Unmarshal(raw, &art))
	code, err := hex.DecodeString(strings.TrimPrefix(art.Bytecode.Object, "0x"))
	require.NoError(n.t, err)
	r := n.sendTx(map[string]any{"from": n.admin, "data": hexutil.Bytes(append(code, ctor...)), "gas": "0x1000000"})
	return r.ContractAddress
}

// send calls fn(args) on to from an unlocked account; the tx must succeed.
func (n *node) send(from, to common.Address, fn []byte, args ...*uint256.Int) {
	b := new(abi.Builder)
	for _, a := range args {
		b.Uint256(a)
	}
	n.sendData(from, to, b.Finish(fn))
}

func (n *node) sendData(from, to common.Address, data []byte) *types.Receipt {
	n.t.Helper()
	return n.sendTx(map[string]any{"from": from, "to": to, "data": hexutil.Bytes(data), "gas": "0x1000000"})
}

func (n *node) sendTx(tx map[string]any) *types.Receipt {
	n.t.Helper()
	var h common.Hash
	n.call(&h, "eth_sendTransaction", tx)
	var r *types.Receipt
	for i := 0; i < 100 && r == nil; i++ {
		n.call(&r, "eth_getTransactionReceipt", h)
		if r == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	require.NotNil(n.t, r)
	require.Equal(n.t, types.ReceiptStatusSuccessful, r.Status)
	return r
}

func (n *node) adminSetPrice(a common.Address, p *uint256.Int) *types.Receipt {
	return n.sendData(n.admin, n.p.Oracle, new(abi.Builder).Address(a).Uint256(p).Finish(abi.SIG("adminSetPrice", abi.ADDRESS, abi.UINT128).Fn()))
}

func (n *node) adminPause(a common.Address) *types.Receipt {
	b := new(abi.Builder)
	b.EnterDynamicArray().Address(a).Exit()
	return n.sendData(n.admin, n.p.Oracle, b.Finish(sigPauseAssets.Fn()))
}

func (n *node) pin() issuer.Block {
	n.t.Helper()
	b, err := n.c.Pin(n.ctx)
	require.NoError(n.t, err)
	return b
}

func (n *node) sender(wait, poll time.Duration) *Sender {
	n.t.Helper()
	s, err := newSender(n.ctx, n.c, n.keeper, n.p, wait, poll)
	require.NoError(n.t, err)
	return s
}

func (n *node) push(assets []common.Address, prices ...*uint256.Int) Call {
	data, err := EncodePushPrices(assets, prices)
	require.NoError(n.t, err)
	return Call{To: n.p.Oracle, Data: data}
}

func (n *node) pause(assets ...common.Address) Call {
	data, err := EncodePauseAssets(assets)
	require.NoError(n.t, err)
	return Call{To: n.p.Oracle, Data: data}
}

func TestAnvilPinnedReads(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	b1 := n.pin()

	r, err := n.o.Read(n.ctx, b1, n.keeper.Address(), []common.Address{assetA, assetB})
	require.NoError(t, err)
	require.Equal(t, n.keeper.Address(), r.Keeper)
	require.EqualValues(t, 3600, r.AnchorWindow)
	require.False(t, r.Sequencer.Down)
	require.WithinDuration(t, time.Now().Add(-48*time.Hour), r.Sequencer.StartedAt, time.Minute)
	require.Equal(t, "10000000000000000000000", r.Balance.String(), "anvil account balance")
	a := r.Assets[assetA]
	require.True(t, a.Configured)
	require.False(t, a.Paused)
	require.EqualValues(t, 2000, a.BreakerBps)
	require.EqualValues(t, 3000, a.CumulativeCapBps)
	require.Equal(t, e18(100), a.LastPrice)
	require.Equal(t, e18(100), a.AnchorPrice)
	require.Equal(t, uint64(b1.Time.Unix()), a.LastPriceTime)
	require.True(t, r.Assets[assetB].Configured)
	require.True(t, r.Assets[assetB].LastPrice.IsZero())
	require.NoError(t, n.o.HasCode(n.ctx, b1))
	seq, err := n.o.Sequencer(n.ctx, b1)
	require.NoError(t, err)
	require.Equal(t, r.Sequencer, seq, "the standalone sequencer read matches the batched one")
	// Split across several aggregate3 calls, the reads are the same.
	n.c.maxCalls = 2
	split, err := n.o.Read(n.ctx, b1, n.keeper.Address(), []common.Address{assetA, assetB})
	require.NoError(t, err)
	require.Equal(t, r, split)
	n.c.maxCalls = n.p.MulticallMaxCalls

	// A later write does not change reads at the pinned hash.
	n.adminSetPrice(assetA, e18(105))
	cfg, err := n.o.Configs(n.ctx, b1, []common.Address{assetA})
	require.NoError(t, err)
	require.Equal(t, e18(100), cfg[assetA].LastPrice)
	b2 := n.pin()
	require.Equal(t, b1.Number+1, b2.Number)
	cfg, err = n.o.Configs(n.ctx, b2, []common.Address{assetA})
	require.NoError(t, err)
	require.Equal(t, e18(105), cfg[assetA].LastPrice)

	// An unknown block hash is an error, not a read at latest.
	_, err = n.o.Configs(n.ctx, issuer.Block{Number: b2.Number, Hash: common.Hash{1}}, []common.Address{assetA})
	require.Error(t, err)
	// No code at an asset address.
	require.ErrorContains(t, (&Oracle{c: n.c, addr: assetA}).HasCode(n.ctx, b2), "has no code")

	// Pin depth: head minus k.
	n.mine()
	n.mine()
	n.c.depth = 2
	head, err := n.c.Head(n.ctx)
	require.NoError(t, err)
	require.Equal(t, head.Number-2, n.pin().Number)
	// A pinned block older than the head lag limit fails. anvil can stamp
	// blocks mined in one second ahead of the wall clock, so wait until the
	// wall clock is past the pinned block's own time.
	pinned := n.pin()
	n.c.maxLag = time.Nanosecond
	time.Sleep(time.Until(pinned.Time.Add(1100 * time.Millisecond)))
	_, err = n.c.Pin(n.ctx)
	require.ErrorContains(t, err, "behind wall clock")
}

func TestAnvilPushAndPauseLand(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	n.adminSetPrice(assetB, e18(50))
	s := n.sender(time.Second, 100*time.Millisecond)
	n0 := s.Nonce()

	r, err := s.Submit(n.ctx, n.push([]common.Address{assetA, assetB}, e18(101), e18(51)))
	require.NoError(t, err)
	require.Equal(t, []common.Address{assetA, assetB}, r.Priced)
	require.Empty(t, r.Paused)
	require.Equal(t, n0+1, s.Nonce())
	b := n.pin()
	cfg, err := n.o.Configs(n.ctx, b, []common.Address{assetA, assetB})
	require.NoError(t, err)
	require.Equal(t, e18(101), cfg[assetA].LastPrice)
	require.Equal(t, e18(51), cfg[assetB].LastPrice)
	require.Equal(t, r.Block, b.Number)
	require.Equal(t, r.BlockHash, b.Hash)

	r, err = s.Submit(n.ctx, n.pause(assetA))
	require.NoError(t, err)
	require.Equal(t, []common.Address{assetA}, r.Paused)
	require.Empty(t, r.Priced)
	cfg, err = n.o.Configs(n.ctx, n.pin(), []common.Address{assetA})
	require.NoError(t, err)
	require.True(t, cfg[assetA].Paused)
	require.True(t, cfg[assetA].LastPrice.IsZero())

	// Pausing again reverts at estimate, names the asset, sends nothing.
	_, err = s.Submit(n.ctx, n.pause(assetA))
	var rev *RevertError
	require.ErrorAs(t, err, &rev)
	require.Equal(t, "AssetAlreadyPaused", rev.Name)
	require.Equal(t, assetA, rev.Asset)
	require.Equal(t, n0+2, s.Nonce())
	latest, err := n.c.NonceAt(n.ctx, n.keeper.Address(), "latest")
	require.NoError(t, err)
	require.Equal(t, n0+2, latest)
}

// One of three endpoints accepts every request and never answers: a
// transaction is not held up until that endpoint's 20 s timeout. Hung first,
// it costs localTimeout for each of nonce, estimate and header (60 s at the
// read timeout). A receipt poll on which the two healthy endpoints split
// (one has not seen the receipt yet) waits localTimeout for the hung one,
// not the read timeout.
func TestAnvilHungEndpointDoesNotDelaySend(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	n.adminSetPrice(assetB, e18(100))
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method != "eth_chainId" {
			<-r.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hexutil.Uint64(n.p.ChainID)})
	}))
	t.Cleanup(hung.Close)
	var late atomic.Int64 // receipt answers left that say "not found"
	behind := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Method == "eth_getTransactionReceipt" && late.Add(-1) >= 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": nil})
			return
		}
		resp, err := http.Post(n.url, "application/json", bytes.NewReader(body))
		if err != nil {
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(behind.Close)
	for _, tc := range []struct {
		name  string
		reads []string
		asset common.Address
		late  int64
		limit time.Duration
	}{
		{"last", []string{n.url, n.url + "/", hung.URL}, assetA, 0, 10 * time.Second},
		{"first", []string{hung.URL, n.url, n.url + "/"}, assetB, 0, 50 * time.Second},
		{"split receipt", []string{n.url, behind.URL, hung.URL}, assetA, 1, 12 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Dial(n.ctx, Endpoints{Reads: tc.reads}, n.p)
			require.NoError(t, err)
			t.Cleanup(c.Close)
			s, err := newSender(n.ctx, c, n.keeper, n.p, time.Second, 100*time.Millisecond)
			require.NoError(t, err)
			late.Store(tc.late)
			start := time.Now()
			r, err := s.Submit(n.ctx, n.push([]common.Address{tc.asset}, e18(101)))
			require.NoError(t, err)
			require.Equal(t, []common.Address{tc.asset}, r.Priced)
			require.Less(t, time.Since(start), tc.limit)
			require.LessOrEqual(t, late.Load(), int64(0), "the split was not exercised")
		})
	}
}

// After a confirmed transaction, an endpoint still at the old nonce does not
// move the sender's nonce back: the next endpoint is asked, or the only one
// again until it has caught up. A nonce that stays lower (a reorg) is taken.
func TestAnvilLaggingNonce(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	var snap hexutil.Big
	n.call(&snap, "evm_snapshot")
	var stale atomic.Int64 // answers left at one nonce below the chain's
	lagging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "eth_getTransactionCount" && stale.Add(-1) >= 0 {
			nonce, _ := n.c.NonceAt(r.Context(), n.keeper.Address(), "latest")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hexutil.Uint64(nonce - 1)})
			return
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "method": req.Method, "params": req.Params})
		resp, err := http.Post(n.url, "application/json", bytes.NewReader(body))
		if err != nil {
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(lagging.Close)

	for _, tc := range []struct {
		name  string
		reads []string
		stale int64
	}{
		{"next endpoint", []string{lagging.URL, n.url}, 1000},
		{"catches up", []string{lagging.URL}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Dial(n.ctx, Endpoints{Reads: tc.reads}, n.p)
			require.NoError(t, err)
			t.Cleanup(c.Close)
			stale.Store(0)
			s, err := newSender(n.ctx, c, n.keeper, n.p, time.Second, 50*time.Millisecond)
			require.NoError(t, err)
			_, err = s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(101)))
			require.NoError(t, err)
			next := s.Nonce()
			stale.Store(tc.stale)
			_, err = s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(102)))
			require.NoError(t, err)
			require.Equal(t, next+1, s.Nonce())
		})
	}

	t.Run("reorg", func(t *testing.T) {
		s := n.sender(time.Second, 50*time.Millisecond)
		require.Positive(t, s.Nonce())
		var ok bool
		n.call(&ok, "evm_revert", snap)
		require.True(t, ok)
		_, err := s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(101)))
		require.NoError(t, err)
		require.EqualValues(t, 1, s.Nonce())
	})
}

// A guard revert names the asset; the caller drops it and the rest lands.
func TestAnvilGuardRevertNamesAsset(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	n.adminSetPrice(assetB, e18(100))
	s := n.sender(time.Second, 100*time.Millisecond)

	_, err := s.Submit(n.ctx, n.push([]common.Address{assetA, assetB}, e18(100.5), e18(200)))
	var rev *RevertError
	require.ErrorAs(t, err, &rev)
	require.Equal(t, "CircuitBreakerTriggered", rev.Name)
	require.Equal(t, assetB, rev.Asset)
	require.Equal(t, []*big.Int{big.NewInt(10000), big.NewInt(2000)}, rev.Args)

	r, err := s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(100.5)))
	require.NoError(t, err)
	require.Equal(t, []common.Address{assetA}, r.Priced)

	// Not the keeper: a revert without an asset.
	other, err := NewLocal("ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	require.NoError(t, err)
	s2, err := newSender(n.ctx, n.c, other, n.p, time.Second, 100*time.Millisecond)
	require.NoError(t, err)
	_, err = s2.Submit(n.ctx, n.push([]common.Address{assetA}, e18(100.6)))
	require.ErrorAs(t, err, &rev)
	require.Equal(t, "OnlyKeeper", rev.Name)
	require.False(t, rev.HasAsset())
}

// signTransfer signs a 0-value self transfer from the keeper at nonce with
// the given fee cap.
func (n *node) signTransfer(nonce uint64, feeCap *big.Int) *types.Transaction {
	n.t.Helper()
	to := n.keeper.Address()
	tx, err := n.keeper.SignTx(n.ctx, types.NewTx(&types.DynamicFeeTx{ChainID: n.c.ChainID(), Nonce: nonce, Gas: 21000,
		GasFeeCap: feeCap, GasTipCap: feeCap, To: &to}), n.c.ChainID())
	require.NoError(n.t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(n.t, err)
	n.call(nil, "eth_sendRawTransaction", hexutil.Bytes(raw))
	return tx
}

func TestAnvilStartupWaitsForPendingNonce(t *testing.T) {
	n := startNode(t)
	n.call(nil, "evm_setAutomine", false)
	n.signTransfer(0, big.NewInt(10e9))

	_, err := newSender(n.ctx, n.c, n.keeper, n.p, 300*time.Millisecond, 50*time.Millisecond)
	require.ErrorContains(t, err, "1 pending transaction(s) (nonce 0, pending 1)")

	go func() { time.Sleep(300 * time.Millisecond); _ = n.rpc.Call(nil, "evm_mine") }()
	s := n.sender(5*time.Second, 50*time.Millisecond)
	require.EqualValues(t, 1, s.Nonce())
}

// No receipt within the confirm timeout and the nonce unmoved: the same
// nonce is resent, and the transaction that lands is used.
func TestAnvilResendAfterReceiptTimeout(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	s := n.sender(time.Second, 50*time.Millisecond)
	s.cfg.ConfirmTimeout.Duration = 300 * time.Millisecond
	n.call(nil, "evm_setAutomine", false)
	go func() { time.Sleep(450 * time.Millisecond); _ = n.rpc.Call(nil, "evm_mine") }()

	start := time.Now()
	r, err := s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(101)))
	require.NoError(t, err)
	require.Greater(t, time.Since(start), 300*time.Millisecond, "the first wait timed out")
	require.Equal(t, []common.Address{assetA}, r.Priced)
	require.EqualValues(t, 1, s.Nonce())
	tx, _, err := ethclient.NewClient(n.c.primary()).TransactionByHash(n.ctx, r.Hash)
	require.NoError(t, err)
	require.EqualValues(t, 0, tx.Nonce())
}

// The nonce was used by a transaction the sender did not send: no receipt of
// ours exists, and the sender reports it and moves to the chain's nonce.
func TestAnvilNonceTakenByAnotherTransaction(t *testing.T) {
	n := startNode(t)
	n.adminSetPrice(assetA, e18(100))
	s := n.sender(time.Second, 50*time.Millisecond)
	s.cfg.ConfirmTimeout.Duration = 400 * time.Millisecond
	n.call(nil, "evm_setAutomine", false)
	go func() {
		time.Sleep(150 * time.Millisecond)
		n.signTransfer(0, big.NewInt(50e9)) // replaces ours in the pool
		_ = n.rpc.Call(nil, "evm_mine")
	}()
	_, err := s.Submit(n.ctx, n.push([]common.Address{assetA}, e18(101)))
	require.ErrorContains(t, err, "nonce 0 used by a transaction this sender did not send")
	require.EqualValues(t, 1, s.Nonce())
	cfg, err := n.o.Configs(n.ctx, n.pin(), []common.Address{assetA})
	require.NoError(t, err)
	require.Equal(t, e18(100), cfg[assetA].LastPrice, "the push never landed")
}

// collect reads batches until stop returns true or the deadline passes. A
// failed poll fails the test unless allowErr.
func collect(t *testing.T, out <-chan Batch, allowErr bool, stop func([]Batch) bool) []Batch {
	t.Helper()
	var got []Batch
	deadline := time.After(20 * time.Second)
	for !stop(got) {
		select {
		case b := <-out:
			if b.Err != nil {
				require.True(t, allowErr, "follower poll failed: %v", b.Err)
				continue
			}
			got = append(got, b)
		case <-deadline:
			t.Fatalf("follower: timed out after %d batches", len(got))
		}
	}
	return got
}

func events(addr common.Address, bs []Batch) []Event {
	var out []Event
	for _, b := range bs {
		for _, l := range b.Logs {
			if e, ok := DecodeEvent(addr, l); ok {
				out = append(out, e)
			}
		}
	}
	return out
}

func TestAnvilFollowerSeesAdminEvents(t *testing.T) {
	n := startNode(t)
	f := NewFollower(n.c, n.p, n.o.Filter())
	f.poll = 50 * time.Millisecond
	f.rng = 3 // several batches while catching up
	out := make(chan Batch, 16)
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx, state.Cursor{}, out) }()

	forced := n.adminSetPrice(assetA, e18(100))
	paused := n.adminPause(assetA)
	got := collect(t, out, false, func(bs []Batch) bool {
		return len(bs) > 0 && bs[len(bs)-1].Block.Number >= paused.BlockNumber.Uint64()
	})
	evs := events(n.p.Oracle, got)
	require.Len(t, evs, 2)
	require.Equal(t, "AdminPriceForced", evs[0].Name)
	require.Equal(t, assetA, evs[0].Asset)
	require.Equal(t, e18(100).ToBig(), evs[0].Price)
	require.Equal(t, forced.TxHash, evs[0].Log.TxHash)
	require.Equal(t, "AssetPaused", evs[1].Name)
	require.Equal(t, assetA, evs[1].Asset)

	// Batches are contiguous from the start block and carry canonical hashes.
	next := n.p.Follower.StartBlock
	for _, b := range got {
		require.Equal(t, next, b.From)
		require.LessOrEqual(t, b.Block.Number-b.From+1, uint64(3))
		blk, err := n.c.BlockAt(n.ctx, b.Block.Number)
		require.NoError(t, err)
		require.Equal(t, blk.Hash, b.Block.Hash)
		next = b.Block.Number + 1
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestAnvilFollowerDetectsReorg(t *testing.T) {
	n := startNode(t)
	var snap hexutil.Big
	n.call(&snap, "evm_snapshot")
	n.adminSetPrice(assetA, e18(100))
	head, err := n.c.Head(n.ctx)
	require.NoError(t, err)

	f := NewFollower(n.c, n.p, n.o.Filter())
	f.poll = 50 * time.Millisecond
	out := make(chan Batch, 16)
	done := make(chan error, 1)
	go func() { done <- f.Run(n.ctx, state.Cursor{}, out) }()
	got := collect(t, out, false, func(bs []Batch) bool { return len(bs) > 0 && bs[len(bs)-1].Block.Number >= head.Number })
	cursor := got[len(got)-1].Block
	require.Len(t, events(n.p.Oracle, got), 1)

	// Replace the head with a different block at the same height.
	var ok bool
	n.call(&ok, "evm_revert", snap)
	require.True(t, ok)
	n.call(nil, "evm_setNextBlockTimestamp", cursor.Time.Unix()+7)
	n.adminSetPrice(assetA, e18(99))
	replaced, err := n.c.BlockAt(n.ctx, cursor.Number)
	require.NoError(t, err)
	require.NotEqual(t, cursor.Hash, replaced.Hash)

	// Between the revert and the new block the cursor block is missing: a
	// failed poll, not a reorg.
	got = collect(t, out, true, func(bs []Batch) bool { return len(bs) > 0 && bs[len(bs)-1].Reorg })
	r := got[len(got)-1]
	require.Equal(t, cursor.Number, r.Block.Number)
	require.Equal(t, cursor.Hash, r.Block.Hash)
	require.ErrorIs(t, <-done, ErrReorg)

	// A read pinned to the orphaned hash fails instead of reading the new chain.
	_, err = n.o.Configs(n.ctx, cursor, []common.Address{assetA})
	require.Error(t, err)
}
