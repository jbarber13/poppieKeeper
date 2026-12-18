package signer

import (
	"context"
	"io"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"
	"google.golang.org/grpc/codes"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/kmsemu"
	"github.com/oku-trade/poppie/pkg/perrors"
)

const emuKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

func startEmu(t *testing.T) (*kmsemu.Server, *config.Config) {
	t.Helper()
	srv, err := kmsemu.New(emuKey, "projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1")
	require.NoError(t, err)
	addr, stop, err := srv.Serve("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(stop)
	cfg := config.DefaultConfig()
	cfg.KMSKeyName = "projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
	cfg.KMSEndpoint = addr
	return srv, &cfg
}

// TestGCPKMSSignerAgainstEmulator runs the production KMS signer against
// the emulator: address derivation from the SPKI PEM, and many signatures
// with high-S forced, each recovering to the keeper.
func TestGCPKMSSignerAgainstEmulator(t *testing.T) {
	srv, cfg := startEmu(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	lc := fxtest.NewLifecycle(t)
	s, err := NewGCPKMS(lc, cfg, log)
	require.NoError(t, err)
	require.Equal(t, common.HexToAddress(srv.Address()), s.Address())

	addr, err := KeeperAddress(context.Background(), cfg.KMSKeyName, cfg.KMSEndpoint)
	require.NoError(t, err)
	require.Equal(t, s.Address(), addr)

	chainID := big.NewInt(42161)
	for _, highS := range []float64{0, 1, 0.5} {
		srv.SetFaults(kmsemu.Faults{HighSRate: highS})
		for i := 0; i < 20; i++ {
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: uint64(i), Gas: 21000,
				GasFeeCap: big.NewInt(1e8), GasTipCap: big.NewInt(0), To: &addr})
			signed, err := s.SignTx(context.Background(), tx, chainID)
			require.NoError(t, err)
			from, err := types.Sender(types.LatestSignerForChainID(chainID), signed)
			require.NoError(t, err)
			require.Equal(t, s.Address(), from)
		}
	}
}

func TestGCPKMSSignerFaults(t *testing.T) {
	srv, cfg := startEmu(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv.SetFaults(kmsemu.Faults{WrongAlgorithm: true})
	_, err := NewGCPKMS(fxtest.NewLifecycle(t), cfg, log)
	require.ErrorContains(t, err, "want EC_SIGN_SECP256K1_SHA256")

	srv.SetFaults(kmsemu.Faults{})
	s, err := NewGCPKMS(fxtest.NewLifecycle(t), cfg, log)
	require.NoError(t, err)
	chainID := big.NewInt(42161)
	to := s.Address()
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Gas: 21000, GasFeeCap: big.NewInt(1), To: &to})

	// The KMS client library itself retries Unavailable/DeadlineExceeded
	// (100ms backoff x1.3, 60s per-call timeout). A short outage is
	// absorbed invisibly inside one SignTx call.
	srv.SetFaults(kmsemu.Faults{FailNext: 3, FailCode: codes.Unavailable})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.NoError(t, err)
	require.EqualValues(t, 3, srv.Failures.Load())

	// A sustained outage blocks SignTx until the caller's context ends,
	// or the per-signature timeout (KEEP-9), whichever is first.
	srv.SetFaults(kmsemu.Faults{FailRate: 1, FailCode: codes.Unavailable})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	start := time.Now()
	_, err = s.SignTx(ctx, tx, chainID)
	cancel()
	require.Error(t, err)
	require.GreaterOrEqual(t, time.Since(start), 1900*time.Millisecond)
	require.Equal(t, perrors.KindSigner, perrors.KindOf(err))
	require.True(t, perrors.IsRetryable(err))

	// The per-signature timeout bounds a sustained outage even with no
	// caller deadline (KEEP-9).
	s.(*GCPKMSSigner).timeout = 500 * time.Millisecond
	start = time.Now()
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)
	require.True(t, perrors.IsRetryable(err))
	s.(*GCPKMSSigner).timeout = 0

	// Non-retried codes surface immediately.
	srv.SetFaults(kmsemu.Faults{FailNext: 1, FailCode: codes.PermissionDenied})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.ErrorContains(t, err, "PermissionDenied")
	require.True(t, perrors.IsRetryable(err), "keeper classifies every KMS RPC error as retryable")

	srv.SetFaults(kmsemu.Faults{CorruptSignature: true})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.ErrorContains(t, err, "recovery id")
	require.False(t, perrors.IsRetryable(err))
}

// TestGCPKMSEmulatorEndpointRefusedInProd: the emulator endpoint turns off
// KMS auth and TLS, so it must never be accepted in production.
func TestGCPKMSEmulatorEndpointRefusedInProd(t *testing.T) {
	_, cfg := startEmu(t)
	cfg.Environment = "prod"
	_, err := NewGCPKMS(fxtest.NewLifecycle(t), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.ErrorContains(t, err, "not allowed with POPPIE_ENV=prod")
}
