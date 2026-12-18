package signer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"testing"

	kms "cloud.google.com/go/kms/apiv1"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"

	"github.com/oku-trade/poppie/pkg/kmsemu"
)

const (
	testSeed      = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	emuMLDSAKey   = "projects/p/locations/l/keyRings/r/cryptoKeys/pq/cryptoKeyVersions/1"
	emuSecp256Key = "projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
)

// The NIST ACVP key-generation vectors pin our seed handling to FIPS 204:
// the same seed must give the same public key in circl, KMS and any
// on-chain verifier fixture.
func TestMLDSA44ACVPKeyGen(t *testing.T) {
	raw, err := os.ReadFile("testdata/mldsa44_acvp_keygen.json")
	require.NoError(t, err)
	var f struct {
		Tests []struct {
			TcID int    `json:"tcId"`
			Seed string `json:"seed"`
			PK   string `json:"pk"`
		} `json:"tests"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.Tests)
	for _, tc := range f.Tests {
		s, err := NewLocalAuthority(AlgMLDSA44, tc.Seed)
		require.NoError(t, err, "tc %d", tc.TcID)
		require.True(t, strings.EqualFold(tc.PK, hex.EncodeToString(s.PublicKey())), "tc %d public key", tc.TcID)
	}
}

func TestLocalAuthorityRoundTrip(t *testing.T) {
	digest := crypto.Keccak256Hash([]byte("poppie keeper authority"))
	for _, tc := range []struct {
		alg Algorithm
		key string
	}{
		{AlgSecp256k1, emuKey},
		{AlgMLDSA44, testSeed},
	} {
		t.Run(string(tc.alg), func(t *testing.T) {
			s, err := NewLocalAuthority(tc.alg, tc.key)
			require.NoError(t, err)
			require.Equal(t, tc.alg, s.Algorithm())
			sig, err := s.SignDigest(context.Background(), digest)
			require.NoError(t, err)
			require.NoError(t, VerifyDigest(tc.alg, s.PublicKey(), digest, sig))

			other := digest
			other[0] ^= 1
			require.Error(t, VerifyDigest(tc.alg, s.PublicKey(), other, sig), "wrong digest")
			bad := append([]byte(nil), sig...)
			bad[10] ^= 1
			require.Error(t, VerifyDigest(tc.alg, s.PublicKey(), digest, bad), "tampered signature")
		})
	}
}

// ML-DSA must be pure mode with an empty context. A signature made with any
// other context must not verify, so a KMS mode mismatch cannot slip through.
func TestMLDSA44ContextMismatchRejected(t *testing.T) {
	var seed [mldsa44.SeedSize]byte
	pk, sk := mldsa44.NewKeyFromSeed(&seed)
	digest := crypto.Keccak256Hash([]byte("x"))
	sig := make([]byte, mldsa44.SignatureSize)
	require.NoError(t, mldsa44.SignTo(sk, digest[:], []byte("poppie"), false, sig))
	require.Error(t, VerifyDigest(AlgMLDSA44, pk.Bytes(), digest, sig))
}

func TestSecp256k1AuthorityRejectsHighS(t *testing.T) {
	s, err := NewLocalAuthority(AlgSecp256k1, emuKey)
	require.NoError(t, err)
	digest := crypto.Keccak256Hash([]byte("y"))
	sig, err := s.SignDigest(context.Background(), digest)
	require.NoError(t, err)
	require.Contains(t, []byte{27, 28}, sig[64])
	n := crypto.S256().Params().N
	hs := new(big.Int).Sub(n, new(big.Int).SetBytes(sig[32:64]))
	high := append([]byte(nil), sig...)
	hs.FillBytes(high[32:64])
	high[64] = 55 - high[64] // 27 <-> 28
	require.ErrorContains(t, VerifyDigest(AlgSecp256k1, s.PublicKey(), digest, high), "high S")
}

func startDualEmu(t *testing.T) (*kmsemu.Server, *kms.KeyManagementClient, string) {
	t.Helper()
	srv, err := kmsemu.New(emuKey, emuSecp256Key)
	require.NoError(t, err)
	require.NoError(t, srv.AddMLDSA44(testSeed, emuMLDSAKey))
	addr, stop, err := srv.Serve("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(stop)
	client, err := kms.NewKeyManagementClient(context.Background(), ClientOptions(addr)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return srv, client, addr
}

// The production KMS authority code, against the emulator, for both
// algorithms. The emulator's ML-DSA signatures are hedged (randomised), so
// this also shows deterministic and hedged signatures verify alike.
func TestGCPKMSAuthorityAgainstEmulator(t *testing.T) {
	srv, client, _ := startDualEmu(t)
	ctx := context.Background()
	digest := crypto.Keccak256Hash([]byte("keeper push"))

	pq, err := NewGCPKMSAuthority(ctx, client, emuMLDSAKey, AlgMLDSA44)
	require.NoError(t, err)
	local := NewLocalMLDSA44(mustSeed(t))
	require.Equal(t, local.PublicKey(), pq.PublicKey(), "KMS key derives from the same seed")
	for i := 0; i < 5; i++ {
		sig, err := pq.SignDigest(ctx, digest)
		require.NoError(t, err)
		require.Len(t, sig, mldsa44.SignatureSize)
		require.NoError(t, VerifyDigest(AlgMLDSA44, pq.PublicKey(), digest, sig))
	}

	ec, err := NewGCPKMSAuthority(ctx, client, emuSecp256Key, AlgSecp256k1)
	require.NoError(t, err)
	for _, highS := range []float64{0, 1} {
		srv.SetFaults(kmsemu.Faults{HighSRate: highS})
		sig, err := ec.SignDigest(ctx, digest)
		require.NoError(t, err)
		require.NoError(t, VerifyDigest(AlgSecp256k1, ec.PublicKey(), digest, sig))
	}

	// Wrong expectations and a corrupted KMS signature fail loudly.
	_, err = NewGCPKMSAuthority(ctx, client, emuSecp256Key, AlgMLDSA44)
	require.Error(t, err)
	_, err = NewGCPKMSAuthority(ctx, client, emuMLDSAKey, AlgSecp256k1)
	require.Error(t, err)
	srv.SetFaults(kmsemu.Faults{CorruptSignature: true})
	_, err = pq.SignDigest(ctx, digest)
	require.ErrorContains(t, err, "does not verify")
}

func TestAuthorityModuleRefusesEmulatorInProd(t *testing.T) {
	_, _, addr := startDualEmu(t)
	_, cfg := startEmu(t)
	cfg.KMSEndpoint = addr
	cfg.AuthorityKMSKeyName = emuMLDSAKey
	cfg.Environment = "prod"
	_, err := NewGCPKMSAuthorityFromConfig(fxtest.NewLifecycle(t), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.ErrorContains(t, err, "not allowed with POPPIE_ENV=prod")
}

func mustSeed(t *testing.T) *[mldsa44.SeedSize]byte {
	t.Helper()
	b, err := hex.DecodeString(testSeed)
	require.NoError(t, err)
	var s [mldsa44.SeedSize]byte
	copy(s[:], b)
	return &s
}
