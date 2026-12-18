package signer

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// AuthorityLocalModule provides an AuthoritySigner from POPPIE_AUTHORITY_KEY
// (hex): a secp256k1 private key, or a 32-byte ML-DSA-44 seed, per
// POPPIE_AUTHORITY_ALG. Dev and test only.
var AuthorityLocalModule = fx.Module("authority-local",
	fx.Provide(NewLocalAuthorityFromEnv),
)

// NewLocalAuthorityFromEnv builds a local AuthoritySigner from the environment.
func NewLocalAuthorityFromEnv(cfg *config.Config, log *slog.Logger) (AuthoritySigner, error) {
	alg, err := ParseAlgorithm(cfg.AuthorityAlgorithm)
	if err != nil {
		return nil, err
	}
	raw := os.Getenv("POPPIE_AUTHORITY_KEY")
	if raw == "" {
		return nil, fmt.Errorf("POPPIE_AUTHORITY_KEY is required for the local authority signer")
	}
	s, err := NewLocalAuthority(alg, raw)
	if err != nil {
		return nil, err
	}
	log.Info("local authority signer ready",
		slog.String("component", "signer"),
		slog.String("algorithm", string(alg)),
	)
	return s, nil
}

// NewLocalAuthority builds an AuthoritySigner from a hex key: a secp256k1
// private key, or a 32-byte ML-DSA-44 seed (FIPS 204 xi).
func NewLocalAuthority(alg Algorithm, hexKey string) (AuthoritySigner, error) {
	switch alg {
	case AlgSecp256k1:
		key, err := crypto.HexToECDSA(strings.TrimPrefix(hexKey, "0x"))
		if err != nil {
			return nil, fmt.Errorf("parse secp256k1 key: %w", err)
		}
		return &LocalSecp256k1Authority{key: key}, nil
	case AlgMLDSA44:
		b, err := hex.DecodeString(strings.TrimPrefix(hexKey, "0x"))
		if err != nil {
			return nil, fmt.Errorf("parse ml-dsa-44 seed: %w", err)
		}
		if len(b) != mldsa44.SeedSize {
			return nil, fmt.Errorf("ml-dsa-44 seed is %d bytes, want %d", len(b), mldsa44.SeedSize)
		}
		var seed [mldsa44.SeedSize]byte
		copy(seed[:], b)
		return NewLocalMLDSA44(&seed), nil
	default:
		return nil, fmt.Errorf("unknown authority algorithm %q", alg)
	}
}

// LocalSecp256k1Authority signs digests with an in-memory secp256k1 key.
type LocalSecp256k1Authority struct{ key *ecdsa.PrivateKey }

func (s *LocalSecp256k1Authority) Algorithm() Algorithm { return AlgSecp256k1 }

func (s *LocalSecp256k1Authority) PublicKey() []byte { return crypto.FromECDSAPub(&s.key.PublicKey) }

func (s *LocalSecp256k1Authority) SignDigest(_ context.Context, digest [32]byte) ([]byte, error) {
	sig, err := crypto.Sign(digest[:], s.key) // low-S, V in {0, 1}
	if err != nil {
		return nil, perrors.New(perrors.KindSigner, false, err)
	}
	sig[64] += 27
	return sig, nil
}

// LocalMLDSA44 signs digests with an in-memory ML-DSA-44 key. Signing is
// deterministic (FIPS 204 deterministic variant), so a seed and digest give
// a fixed signature, which makes golden test vectors possible. Both
// deterministic and hedged signatures verify the same way.
type LocalMLDSA44 struct {
	pk *mldsa44.PublicKey
	sk *mldsa44.PrivateKey
}

// NewLocalMLDSA44 derives an ML-DSA-44 key pair from a 32-byte seed.
func NewLocalMLDSA44(seed *[mldsa44.SeedSize]byte) *LocalMLDSA44 {
	pk, sk := mldsa44.NewKeyFromSeed(seed)
	return &LocalMLDSA44{pk: pk, sk: sk}
}

func (s *LocalMLDSA44) Algorithm() Algorithm { return AlgMLDSA44 }

func (s *LocalMLDSA44) PublicKey() []byte { return s.pk.Bytes() }

func (s *LocalMLDSA44) SignDigest(_ context.Context, digest [32]byte) ([]byte, error) {
	sig := make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(s.sk, digest[:], nil, false, sig); err != nil {
		return nil, perrors.New(perrors.KindSigner, false, err)
	}
	return sig, nil
}
