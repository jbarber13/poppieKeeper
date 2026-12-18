package authority

import (
	"bytes"
	"fmt"
	"math/big"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/secp256k1"
)

// VerifyDigest checks an AuthoritySigner signature off-chain, with the same
// rules the on-chain verifiers apply. It is the reference used by tests and
// the KMS smoke check (cmd/authority-smoke).
func VerifyDigest(alg Algorithm, pub []byte, digest [32]byte, sig []byte) error {
	switch alg {
	case AlgSecp256k1:
		if len(sig) != 65 {
			return fmt.Errorf("secp256k1 signature is %d bytes, want 65", len(sig))
		}
		if sig[64] != 27 && sig[64] != 28 {
			return fmt.Errorf("secp256k1 signature v=%d, want 27 or 28", sig[64])
		}
		halfN := new(big.Int).Rsh(secp256k1.S256().Params().N, 1)
		if new(big.Int).SetBytes(sig[32:64]).Cmp(halfN) > 0 {
			return fmt.Errorf("secp256k1 signature has high S")
		}
		norm := append([]byte(nil), sig...)
		norm[64] -= 27
		got, err := crypto.Ecrecover(digest[:], norm)
		if err != nil {
			return fmt.Errorf("ecrecover: %w", err)
		}
		if !bytes.Equal(got, pub) {
			return fmt.Errorf("secp256k1 signature does not match public key")
		}
		return nil
	case AlgMLDSA44:
		if len(pub) != mldsa44.PublicKeySize {
			return fmt.Errorf("ml-dsa-44 public key is %d bytes, want %d", len(pub), mldsa44.PublicKeySize)
		}
		if len(sig) != mldsa44.SignatureSize {
			return fmt.Errorf("ml-dsa-44 signature is %d bytes, want %d", len(sig), mldsa44.SignatureSize)
		}
		var pk mldsa44.PublicKey
		if err := pk.UnmarshalBinary(pub); err != nil {
			return fmt.Errorf("ml-dsa-44 public key: %w", err)
		}
		if !mldsa44.Verify(&pk, digest[:], nil, sig) {
			return fmt.Errorf("ml-dsa-44 signature invalid (pure mode, empty context)")
		}
		return nil
	default:
		return fmt.Errorf("unknown authority algorithm %q", alg)
	}
}

// ParseAlgorithm validates an algorithm name from configuration.
func ParseAlgorithm(s string) (Algorithm, error) {
	switch a := Algorithm(s); a {
	case AlgSecp256k1, AlgMLDSA44:
		return a, nil
	default:
		return "", fmt.Errorf("unknown authority algorithm %q (want %q or %q)", s, AlgSecp256k1, AlgMLDSA44)
	}
}
