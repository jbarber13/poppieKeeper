// Package authority is the post-quantum readiness work (POP-110): the
// AuthoritySigner that signs a 32-byte digest a contract verifies (the
// keeper account's IKeeperVerifier), secp256k1 now and ML-DSA-44 later, and
// the KeeperAccount authorisation digest. It is not wired into the keeper.
//
// The KeeperAccount digest (Digest) must match KeeperAccount.hashExecute in
// poppieOracle src/peripheral/pq/KeeperAccount.sol exactly:
// testdata/keeper_account_vector.json is shared with the Solidity tests.
package authority

import "context"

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
