package chain

import (
	"bytes"
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/secp256k1"
)

// KMS signs with a GCP KMS EC_SIGN_SECP256K1_SHA256 key. The keccak256
// digest goes in the request's sha256 slot: KMS signs the 32 bytes as given.
type KMS struct {
	client  *kms.KeyManagementClient
	keyName string
	pubKey  []byte // uncompressed, 65 bytes
	addr    common.Address
	timeout time.Duration // bounds one signature, client retries included
}

// NewKMS loads the key version's public key and derives the address. It
// fails if the key is missing or not secp256k1.
func NewKMS(ctx context.Context, client *kms.KeyManagementClient, keyName string, timeout time.Duration) (*KMS, error) {
	if keyName == "" {
		return nil, fmt.Errorf("kms signer: key name is required")
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("kms signer: sign timeout must be positive")
	}
	s := &KMS{client: client, keyName: keyName, timeout: timeout}
	res, err := client.GetPublicKey(ctx, &kmspb.GetPublicKeyRequest{Name: keyName})
	if err != nil {
		return nil, fmt.Errorf("kms get public key %q: %w", keyName, err)
	}
	if res.GetAlgorithm() != kmspb.CryptoKeyVersion_EC_SIGN_SECP256K1_SHA256 {
		return nil, fmt.Errorf("kms key %q has algorithm %s, want EC_SIGN_SECP256K1_SHA256", keyName, res.GetAlgorithm())
	}
	block, _ := pem.Decode([]byte(res.GetPem()))
	if block == nil {
		return nil, fmt.Errorf("kms key %q: invalid public key PEM", keyName)
	}
	// SubjectPublicKeyInfo; x509.ParsePKIXPublicKey rejects secp256k1.
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(block.Bytes, &spki); err != nil {
		return nil, fmt.Errorf("kms key %q: parse SPKI: %w", keyName, err)
	}
	pub := spki.PublicKey.Bytes
	if len(pub) != 65 || pub[0] != 0x04 {
		return nil, fmt.Errorf("kms key %q: unexpected public key encoding (len %d)", keyName, len(pub))
	}
	ecdsaPub, err := crypto.UnmarshalPubkey(pub)
	if err != nil {
		return nil, fmt.Errorf("kms key %q: unmarshal public key: %w", keyName, err)
	}
	s.pubKey, s.addr = pub, crypto.PubkeyToAddress(*ecdsaPub)
	return s, nil
}

func (s *KMS) Address() common.Address { return s.addr }

// PublicKey is the uncompressed 65-byte public key.
func (s *KMS) PublicKey() []byte { return append([]byte(nil), s.pubKey...) }

func (s *KMS) SignTx(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	signer := types.LatestSignerForChainID(chainID)
	sig, err := s.SignDigest(ctx, signer.Hash(tx).Bytes())
	if err != nil {
		return nil, err
	}
	return tx.WithSignature(signer, sig)
}

// SignDigest signs a 32-byte digest and returns R || S || V with low S and V
// in {0, 1}, verified by recovery against the key.
func (s *KMS) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	res, err := s.client.AsymmetricSign(ctx, &kmspb.AsymmetricSignRequest{
		Name:   s.keyName,
		Digest: &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: digest}},
	})
	if err != nil {
		return nil, fmt.Errorf("kms asymmetric sign: %w", err)
	}
	return ethSignature(res.GetSignature(), digest, s.pubKey)
}

var (
	secpN     = secp256k1.S256().Params().N
	secpHalfN = new(big.Int).Rsh(secpN, 1)
)

// ethSignature converts a DER ECDSA signature to R || S || V: R and S must be
// in [1, N-1], S is normalised to low S (EIP-2) and V is the candidate that
// recovers pub.
func ethSignature(der, digest, pub []byte) ([]byte, error) {
	var parsed struct{ R, S *big.Int }
	rest, err := asn1.Unmarshal(der, &parsed)
	if err != nil {
		return nil, fmt.Errorf("parse DER signature: %w", err)
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("parse DER signature: trailing data")
	}
	for _, v := range []*big.Int{parsed.R, parsed.S} {
		if v.Sign() <= 0 || v.Cmp(secpN) >= 0 {
			return nil, fmt.Errorf("kms signature component out of range")
		}
	}
	if parsed.S.Cmp(secpHalfN) > 0 {
		parsed.S = new(big.Int).Sub(secpN, parsed.S)
	}
	sig := make([]byte, 65)
	parsed.R.FillBytes(sig[:32])
	parsed.S.FillBytes(sig[32:64])
	for _, v := range []byte{0, 1} {
		sig[64] = v
		if got, err := crypto.Ecrecover(digest, sig); err == nil && bytes.Equal(got, pub) {
			return sig, nil
		}
	}
	return nil, fmt.Errorf("could not determine recovery id for kms signature")
}
