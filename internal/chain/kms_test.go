package chain

import (
	"context"
	"encoding/asn1"
	"math/big"
	"testing"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/oku-trade/poppie/internal/kmsfake"
)

const (
	emuKey     = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	emuKeyName = "projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
)

func startKMS(t *testing.T) (*kmsfake.Server, *kms.KeyManagementClient) {
	t.Helper()
	srv, err := kmsfake.New(emuKey, emuKeyName)
	require.NoError(t, err)
	addr, stop, err := srv.Serve("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(stop)
	client, err := kms.NewKeyManagementClient(context.Background(), kmsfake.ClientOptions(addr)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return srv, client
}

// The KMS signer against the fake: address derivation from the SPKI PEM, and
// many signatures with high S forced, each recovering to the keeper.
func TestGCPKMSSignerAgainstEmulator(t *testing.T) {
	srv, client := startKMS(t)
	s, err := NewKMS(context.Background(), client, emuKeyName, time.Minute)
	require.NoError(t, err)
	require.Equal(t, common.HexToAddress(srv.Address()), s.Address())
	local, err := NewLocal(emuKey)
	require.NoError(t, err)
	require.Equal(t, local.Address(), s.Address())

	chainID := big.NewInt(42161)
	addr := s.Address()
	for _, highS := range []float64{0, 1, 0.5} {
		srv.SetFaults(kmsfake.Faults{HighSRate: highS})
		for i := 0; i < 20; i++ {
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: uint64(i), Gas: 21000,
				GasFeeCap: big.NewInt(1e8), GasTipCap: big.NewInt(0), To: &addr})
			signed, err := s.SignTx(context.Background(), tx, chainID)
			require.NoError(t, err)
			from, err := types.Sender(types.LatestSignerForChainID(chainID), signed)
			require.NoError(t, err)
			require.Equal(t, s.Address(), from)
			_, _, sv := signed.RawSignatureValues()
			require.LessOrEqual(t, sv.Cmp(secpHalfN), 0, "low S")
		}
	}

	_, err = NewKMS(context.Background(), client, "projects/p/locations/l/keyRings/r/cryptoKeys/other/cryptoKeyVersions/1", time.Minute)
	require.ErrorContains(t, err, "NotFound")
}

func TestGCPKMSSignerFaults(t *testing.T) {
	srv, client := startKMS(t)
	srv.SetFaults(kmsfake.Faults{WrongAlgorithm: true})
	_, err := NewKMS(context.Background(), client, emuKeyName, time.Minute)
	require.ErrorContains(t, err, "want EC_SIGN_SECP256K1_SHA256")

	srv.SetFaults(kmsfake.Faults{})
	s, err := NewKMS(context.Background(), client, emuKeyName, time.Minute)
	require.NoError(t, err)
	chainID := big.NewInt(42161)
	to := s.Address()
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Gas: 21000, GasFeeCap: big.NewInt(1), To: &to})

	// The KMS client retries Unavailable itself: a short outage is absorbed
	// inside one SignTx.
	srv.SetFaults(kmsfake.Faults{FailNext: 3, FailCode: codes.Unavailable})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.NoError(t, err)
	require.EqualValues(t, 3, srv.Failures.Load())

	// A sustained outage ends at the caller's deadline...
	srv.SetFaults(kmsfake.Faults{FailRate: 1, FailCode: codes.Unavailable})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	start := time.Now()
	_, err = s.SignTx(ctx, tx, chainID)
	cancel()
	require.Error(t, err)
	require.GreaterOrEqual(t, time.Since(start), 1900*time.Millisecond)

	// ...or at the signer's own bound with no caller deadline.
	s.timeout = 500 * time.Millisecond
	start = time.Now()
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)

	// Non-retried codes surface immediately.
	srv.SetFaults(kmsfake.Faults{FailNext: 1, FailCode: codes.PermissionDenied})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.ErrorContains(t, err, "PermissionDenied")

	// A signature over another digest does not recover to the key.
	srv.SetFaults(kmsfake.Faults{CorruptSignature: true})
	_, err = s.SignTx(context.Background(), tx, chainID)
	require.ErrorContains(t, err, "recovery id")

	_, err = NewKMS(context.Background(), client, emuKeyName, 0)
	require.ErrorContains(t, err, "sign timeout must be positive")
}

// R and S outside [1, N-1] are rejected before they are written into the
// 32-byte fields (FillBytes panics on a value that does not fit).
func TestEthSignatureRangeChecks(t *testing.T) {
	key, err := crypto.HexToECDSA(emuKey)
	require.NoError(t, err)
	pub := crypto.FromECDSAPub(&key.PublicKey)
	digest := crypto.Keccak256([]byte("x"))
	sig, err := crypto.Sign(digest, key)
	require.NoError(t, err)
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64])
	der := func(r, s *big.Int) []byte {
		b, err := asn1.Marshal(struct{ R, S *big.Int }{r, s})
		require.NoError(t, err)
		return b
	}

	got, err := ethSignature(der(r, s), digest, pub)
	require.NoError(t, err)
	require.Equal(t, sig, got)
	got, err = ethSignature(der(r, new(big.Int).Sub(secpN, s)), digest, pub)
	require.NoError(t, err)
	require.Equal(t, sig, got, "high S normalised")

	huge := new(big.Int).Lsh(big.NewInt(1), 300)
	for name, bad := range map[string][]byte{
		"zero R":     der(big.NewInt(0), s),
		"zero S":     der(r, big.NewInt(0)),
		"R = N":      der(secpN, s),
		"S = N":      der(r, secpN),
		"R > 256bit": der(huge, s),
		"S > 256bit": der(r, huge),
		"negative S": der(r, big.NewInt(-5)),
	} {
		_, err := ethSignature(bad, digest, pub)
		require.ErrorContains(t, err, "out of range", name)
	}
	_, err = ethSignature(append(der(r, s), 0), digest, pub)
	require.ErrorContains(t, err, "trailing data")
}
