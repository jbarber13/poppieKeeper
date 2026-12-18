// Package signer abstracts signing so production (GCP KMS) and development
// (local keys, KMS emulator) wire the same interfaces. The private key never
// enters this process in the KMS implementations.
//
// There are two roles (POP-110, post-quantum readiness):
//
//   - GasSigner signs Ethereum transactions. Ethereum transactions are
//     secp256k1 today, so this stays secp256k1. Once on-chain authority moves
//     to a keeper smart account, the gas signer only pays gas: it can submit
//     calls but cannot authorise them.
//   - AuthoritySigner signs a 32-byte digest that a contract verifies (the
//     keeper account's IKeeperVerifier). Its algorithm can change, secp256k1
//     now and ML-DSA-44 later, without changing the transaction path.
package signer

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// GasSigner signs Ethereum transactions for the keeper account.
type GasSigner interface {
	// Address returns the address that sends (and pays for) transactions.
	Address() common.Address
	// SignTx signs the transaction for the given chain id.
	SignTx(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error)
}

// Algorithm names an AuthoritySigner's signature scheme.
type Algorithm string

const (
	// AlgSecp256k1 signatures are 65 bytes, R || S || V, with low S (EIP-2)
	// and V in {27, 28}, the form Solidity's ecrecover and OpenZeppelin's
	// ECDSA.recover accept. PublicKey is the 65-byte uncompressed key.
	AlgSecp256k1 Algorithm = "secp256k1"
	// AlgMLDSA44 signatures are FIPS 204 ML-DSA-44, pure mode, empty context
	// string, over the 32-byte digest as the message (the input BEP-736 and
	// GCP KMS PQ_SIGN_ML_DSA_44 use). Signatures are 2,420 bytes; PublicKey
	// is the 1,312-byte FIPS 204 encoding.
	AlgMLDSA44 Algorithm = "ml-dsa-44"
)

// AuthoritySigner signs digests that a contract verifies.
type AuthoritySigner interface {
	Algorithm() Algorithm
	// PublicKey returns the encoded public key (see the Algorithm constants).
	PublicKey() []byte
	// SignDigest signs a 32-byte digest, typically an EIP-712 hash.
	SignDigest(ctx context.Context, digest [32]byte) ([]byte, error)
}
