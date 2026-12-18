// Package integration runs the real push pipeline against the real
// PoppieEulerOracleV2 contract on a local Anvil node. No mocks: real
// ethclient, real ABI encoding, real contract logic. Skipped when anvil or
// forge is not installed.
package integration

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/hermes"
	"github.com/oku-trade/poppie/pkg/monitor"
	"github.com/oku-trade/poppie/pkg/push"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/pkg/signer"
)

// Anvil's default funded account #0.
const anvilKey0 = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

const (
	feedNVDA   = "0xb1073854ed24cbc755dc527418f52b7d271f6cc967bbf8d8129112b18860a593"
	feedNVDAOn = "0x67be9e0e6e0b89b6c1b21e2bf1a525b3b59c476a8a86c30b988b746cd2a16f15"
)

var nvdaAssetAddr = common.HexToAddress("0x1111111111111111111111111111111111111111")

// feedEntry is one fake Hermes feed state.
type feedEntry struct {
	price       string
	publishTime int64
}

type harness struct {
	t       *testing.T
	haltDir string
	client  *ethclient.Client
	signer  *signer.LocalSigner
	chain   *big.Int

	oracleAddr common.Address
	ssoAddr    common.Address
	mcAddr     common.Address

	feeds     sync.Map // normalized feed id -> feedEntry
	hermesURL string
}

func TestPushPipeline(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, bin := range []string{"anvil", "forge"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	h := newHarness(t)
	cfg := h.poppieConfig()
	chain := h.poppieChain()

	// Wire the real components (env/secret/fx layers excluded; everything
	// on the price path is real).
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	runner := h.pushRunner(cfg, chain, log)

	ctx := context.Background()

	t.Run("first push writes price", func(t *testing.T) {
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"NVDAon"}, result.PushedAssets)
		require.NotEmpty(t, result.TxHash)

		// getPrice must return pyth * sValue scaled to 18 decimals:
		// 184.12345678 * 1.05 = 193.329629619
		price := h.getPrice(t, nvdaAssetAddr)
		assert.Equal(t, "193329629619000000000", price.String())
	})

	t.Run("small move passes the breaker", func(t *testing.T) {
		h.setPythPrice("18500000000") // +0.48%
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"NVDAon"}, result.PushedAssets)
		assert.Empty(t, result.Skipped)

		price := h.getPrice(t, nvdaAssetAddr)
		// 185.00 * 1.05 = 194.25
		assert.Equal(t, "194250000000000000000", price.String())
	})

	t.Run("large move is skipped by preflight", func(t *testing.T) {
		h.setPythPrice("22200000000") // +20%, over the 500 bps threshold
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Empty(t, result.PushedAssets)
		require.Len(t, result.Skipped, 1)
		assert.Contains(t, result.Skipped[0].Reason, "circuit breaker")
		assert.Empty(t, result.TxHash, "no tx should be sent when all assets are skipped")

		// Stored price unchanged.
		price := h.getPrice(t, nvdaAssetAddr)
		assert.Equal(t, "194250000000000000000", price.String())
	})

	t.Run("recovers after admin force-push", func(t *testing.T) {
		// Admin injects the post-move price, bypassing the breaker
		// (the documented large-move recovery path).
		forced, _ := new(big.Int).SetString("233100000000000000000", 10) // 222.00 * 1.05
		b := new(ghostabi.Builder)
		b.Address(nvdaAssetAddr).BigInt(forced)
		h.sendTx(t, h.oracleAddr, b.Finish(ghostabi.SIG("adminSetPrice", ghostabi.ADDRESS, ghostabi.INT256).Fn()))

		// The keeper's next push re-validates against the new price and
		// passes.
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"NVDAon"}, result.PushedAssets)
	})
}

// TestSessionSelection verifies extended-hours parity: when the regular
// session is stale (market closed) the keeper pushes the freshest live
// extended-session price, and a reg-only situation holds still.
func TestSessionSelection(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, bin := range []string{"anvil", "forge"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	h := newHarness(t)
	cfg := h.poppieConfig()
	chain := h.poppieChain()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	runner := h.pushRunner(cfg, chain, log)
	ctx := context.Background()

	t.Run("overnight session wins when reg is stale", func(t *testing.T) {
		h.setFeed(feedNVDA, "18412345678", 7*time.Hour)     // reg: market closed
		h.setFeed(feedNVDAOn, "18500000000", 5*time.Second) // on: live
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"NVDAon"}, result.PushedAssets)

		// 185.00 * 1.05 = 194.25 — the overnight price, not the stale reg.
		price := h.getPrice(t, nvdaAssetAddr)
		assert.Equal(t, "194250000000000000000", price.String())
	})

	t.Run("no live session holds still", func(t *testing.T) {
		h.setFeed(feedNVDA, "18412345678", 7*time.Hour)
		h.setFeed(feedNVDAOn, "18600000000", 2*time.Hour) // both stale now
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Empty(t, result.PushedAssets)
		require.Len(t, result.Skipped, 1)
		assert.Contains(t, result.Skipped[0].Reason, "no live session")

		price := h.getPrice(t, nvdaAssetAddr)
		assert.Equal(t, "194250000000000000000", price.String(), "stored price must be unchanged")
	})
}

// --- harness ---

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()

	// Build contracts.
	build := exec.Command("forge", "build")
	build.Dir = "."
	out, err := build.CombinedOutput()
	require.NoError(t, err, "forge build: %s", out)

	// Start anvil on a free port.
	port := freePort(t)
	anvil := exec.Command("anvil", "--port", fmt.Sprint(port), "--silent")
	require.NoError(t, anvil.Start())
	t.Cleanup(func() { _ = anvil.Process.Kill(); _, _ = anvil.Process.Wait() })

	rpcURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := waitForRPC(t, rpcURL)

	s, err := signer.NewLocal(anvilKey0)
	require.NoError(t, err)

	h := &harness{t: t, client: client, signer: s, chain: big.NewInt(31337), haltDir: t.TempDir()}
	h.setPythPrice("18412345678") // $184.12345678 at expo -8

	// Deploy contracts.
	h.mcAddr = h.deploy(t, "Mocks.sol", "MiniMulticall3", nil)
	h.ssoAddr = h.deploy(t, "Mocks.sol", "MockSyntheticSharesOracle", nil)
	ctorArgs := new(ghostabi.Builder).
		Address(s.Address()). // admin
		Address(s.Address()). // keeper
		Uint256(uint256.NewInt(3600)).
		Finish()
	h.oracleAddr = h.deploy(t, "PoppieEulerOracleV2.sol", "PoppieEulerOracleV2", ctorArgs)

	// setSValue(nvdaAssetAddr, 1.05e18)
	b := new(ghostabi.Builder)
	b.Address(nvdaAssetAddr).Uint256(uint256.MustFromDecimal("1050000000000000000"))
	h.sendTx(t, h.ssoAddr, b.Finish(ghostabi.SIG("setSValue", ghostabi.ADDRESS, ghostabi.UINT256).Fn()))

	// configureAssets([nvda], [500 bps])
	b = new(ghostabi.Builder)
	arr := b.EnterDynamicArray()
	arr.Address(nvdaAssetAddr)
	arr.Exit()
	arr = b.EnterDynamicArray()
	arr.Uint256(uint256.NewInt(500))
	arr.Exit()
	h.sendTx(t, h.oracleAddr, b.Finish(ghostabi.SIG("configureAssets", ghostabi.SLICE(ghostabi.ADDRESS), ghostabi.SLICE(ghostabi.UINT256)).Fn()))

	// Fake Hermes server serving every feed set via setFeed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var parsed []map[string]any
		h.feeds.Range(func(k, v any) bool {
			entry := v.(feedEntry)
			parsed = append(parsed, map[string]any{
				"id": k.(string),
				"price": map[string]any{
					"price":        entry.price,
					"conf":         "1000",
					"expo":         -8,
					"publish_time": entry.publishTime,
				},
			})
			return true
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"parsed": parsed})
	}))
	t.Cleanup(srv.Close)
	h.hermesURL = srv.URL

	_ = ctx
	return h
}

// pushRunner wires the real push pipeline against the harness chain via
// the production assembly path (env-var secrets are unused because the
// harness config has no secret-backed sources configured).
func (h *harness) pushRunner(cfg *config.Config, chain chains.Chain, log *slog.Logger) *push.Runner {
	runner, err := push.NewRunner(log, cfg, chain, h.client, h.signer, secrets.EnvProvider{}, h.haltManager(log, cfg), h.pushLock(log, cfg))
	require.NoError(h.t, err)
	return runner
}

// monitorRunner wires the real monitor pipeline against the harness chain.
func (h *harness) monitorRunner(cfg *config.Config, chain chains.Chain, log *slog.Logger) *monitor.Runner {
	runner, err := monitor.NewRunner(log, cfg, chain, h.client, secrets.EnvProvider{}, h.haltManager(log, cfg))
	require.NoError(h.t, err)
	return runner
}

// haltManager returns a file-backed halt latch in the harness temp dir.
func (h *harness) haltManager(log *slog.Logger, cfg *config.Config) *halt.Manager {
	return halt.NewFileManager(log, filepath.Join(h.haltDir, "halt-"+cfg.Chain+".json"), cfg.HaltFailureStreak)
}

func (h *harness) pushLock(log *slog.Logger, cfg *config.Config) *runlock.Manager {
	return runlock.NewFileManager(log, filepath.Join(h.haltDir, "lock-"+cfg.Chain+"-push.json"), cfg.RunTimeout+30*time.Second)
}

// poppieChain is the constant-config layer for the harness deployment.
func (h *harness) poppieChain() chains.Chain {
	return chains.Chain{
		Name:                  "anvil",
		ChainID:               31337,
		EIP1559:               true,
		RPCURLSecretName:      "unused",
		OracleAddress:         h.oracleAddr,
		SyntheticSharesOracle: h.ssoAddr,
		MulticallAddress:      h.mcAddr,
		GasBufferBps:          2000,
		GasLimitBufferBps:     3000,
		ConfirmTimeout:        30 * time.Second,
		KeeperBalanceWarnWei:  uint256.NewInt(1),
		KeeperBalanceMinWei:   uint256.NewInt(1),
		Assets: []chains.Asset{{
			Label:       "NVDAon",
			Address:     nvdaAssetAddr,
			Feeds:       chains.SessionFeeds{Reg: feedNVDA, On: feedNVDAOn},
			Multiplier:  chains.Multiplier{Type: chains.MultiplierOndoGM},
			PriceSource: chains.PriceSourcePyth,
		}},
	}
}

// poppieConfig is the runtime-config layer; no env vars involved.
func (h *harness) poppieConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Chain = "anvil"
	cfg.HermesBaseURL = h.hermesURL
	cfg.Sessions = []config.Session{config.SessionReg, config.SessionOn}
	cfg.PushMaxAttempts = 2
	cfg.RetryBaseDelay = 100 * time.Millisecond
	return &cfg
}

// setPythPrice sets the regular-session feed to a live price.
func (h *harness) setPythPrice(p string) {
	h.setFeed(feedNVDA, p, 0)
}

// setFeed sets one fake Hermes feed with the given publish age.
func (h *harness) setFeed(feedID, price string, age time.Duration) {
	h.feeds.Store(hermes.NormalizeFeedID(feedID), feedEntry{
		price:       price,
		publishTime: time.Now().Add(-age).Unix(),
	})
}

// deploy reads the forge artifact and deploys via a raw create tx.
func (h *harness) deploy(t *testing.T, sourceFile, contract string, ctorArgs []byte) common.Address {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("out/%s/%s.json", sourceFile, contract))
	require.NoError(t, err)
	var artifact struct {
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
	}
	require.NoError(t, json.Unmarshal(raw, &artifact))
	code, err := hex.DecodeString(artifact.Bytecode.Object[2:])
	require.NoError(t, err)

	receipt := h.send(t, nil, append(code, ctorArgs...))
	require.NotEqual(t, common.Address{}, receipt.ContractAddress)
	return receipt.ContractAddress
}

func (h *harness) sendTx(t *testing.T, to common.Address, calldata []byte) {
	t.Helper()
	receipt := h.send(t, &to, calldata)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status, "tx reverted")
}

func (h *harness) send(t *testing.T, to *common.Address, data []byte) *types.Receipt {
	t.Helper()
	ctx := context.Background()
	n, err := h.client.PendingNonceAt(ctx, h.signer.Address())
	require.NoError(t, err)
	gasPrice, err := h.client.SuggestGasPrice(ctx)
	require.NoError(t, err)

	msg := ethereum.CallMsg{From: h.signer.Address(), To: to, Data: data}
	gasLimit, err := h.client.EstimateGas(ctx, msg)
	require.NoError(t, err)

	tx := types.NewTx(&types.LegacyTx{
		Nonce:    n,
		GasPrice: gasPrice,
		Gas:      gasLimit + gasLimit/2,
		To:       to,
		Data:     data,
	})
	signed, err := h.signer.SignTx(ctx, tx, h.chain)
	require.NoError(t, err)
	require.NoError(t, h.client.SendTransaction(ctx, signed))

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		receipt, err := h.client.TransactionReceipt(ctx, signed.Hash())
		if err == nil {
			return receipt
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("tx %s not mined", signed.Hash())
	return nil
}

func (h *harness) getPrice(t *testing.T, asset common.Address) *big.Int {
	t.Helper()
	b := new(ghostabi.Builder)
	b.Address(asset)
	ret, err := h.client.CallContract(context.Background(), ethereum.CallMsg{
		To:   &h.oracleAddr,
		Data: b.Finish(ghostabi.SIG("getPrice", ghostabi.ADDRESS).Fn()),
	}, nil)
	require.NoError(t, err)
	price, err := ghostabi.NewDecoder(ret).BigInt()
	require.NoError(t, err)
	return price
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitForRPC(t *testing.T, url string) *ethclient.Client {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		client, err := ethclient.Dial(url)
		if err == nil {
			if _, err := client.ChainID(context.Background()); err == nil {
				return client
			}
			client.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("anvil did not come up")
	return nil
}
