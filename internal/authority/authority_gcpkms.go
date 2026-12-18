package authority

import (
	"context"
	"fmt"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"

	"github.com/oku-trade/poppie/internal/chain"
)

// secpSignTimeout bounds one secp256k1 authority signature.
const secpSignTimeout = time.Minute

// NewGCPKMSAuthority loads a KMS key version as an AuthoritySigner. It fails
// if the key's algorithm is not the expected one.
func NewGCPKMSAuthority(ctx context.Context, client *kms.KeyManagementClient, keyName string, alg Algorithm) (AuthoritySigner, error) {
	switch alg {
	case AlgSecp256k1:
		s, err := chain.NewKMS(ctx, client, keyName, secpSignTimeout)
		if err != nil {
			return nil, err
		}
		return &gcpKMSSecp256k1Authority{s: s}, nil
	case AlgMLDSA44:
		s := &GCPKMSMLDSA44{client: client, keyName: keyName}
		if err := s.loadPublicKey(ctx); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unknown authority algorithm %q", alg)
	}
}

// gcpKMSSecp256k1Authority reuses the transaction signer's key handling and
// returns V in {27, 28}.
type gcpKMSSecp256k1Authority struct{ s *chain.KMS }

func (a *gcpKMSSecp256k1Authority) Algorithm() Algorithm { return AlgSecp256k1 }

func (a *gcpKMSSecp256k1Authority) PublicKey() []byte { return a.s.PublicKey() }

func (a *gcpKMSSecp256k1Authority) SignDigest(ctx context.Context, digest [32]byte) ([]byte, error) {
	sig, err := a.s.SignDigest(ctx, digest[:])
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

// GCPKMSMLDSA44 signs digests with a GCP KMS PQ_SIGN_ML_DSA_44 key. That
// algorithm is pure ML-DSA: KMS takes the message itself in the request's
// data field (here the 32-byte digest) and signs it with an empty context
// string. Every signature is verified locally before it is returned, so a
// mode or context mismatch with the on-chain verifier fails here, loudly.
type GCPKMSMLDSA44 struct {
	client  *kms.KeyManagementClient
	keyName string
	pub     []byte
	pk      mldsa44.PublicKey
}

func (s *GCPKMSMLDSA44) loadPublicKey(ctx context.Context) error {
	res, err := s.client.GetPublicKey(ctx, &kmspb.GetPublicKeyRequest{
		Name:            s.keyName,
		PublicKeyFormat: kmspb.PublicKey_NIST_PQC,
	})
	if err != nil {
		return fmt.Errorf("kms get public key %q: %w", s.keyName, err)
	}
	if res.GetAlgorithm() != kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_44 {
		return fmt.Errorf("kms key %q has algorithm %s, want PQ_SIGN_ML_DSA_44", s.keyName, res.GetAlgorithm())
	}
	pub := res.GetPublicKey().GetData()
	if len(pub) != mldsa44.PublicKeySize {
		return fmt.Errorf("kms key %q: ml-dsa-44 public key is %d bytes, want %d", s.keyName, len(pub), mldsa44.PublicKeySize)
	}
	if err := s.pk.UnmarshalBinary(pub); err != nil {
		return fmt.Errorf("kms key %q: parse ml-dsa-44 public key: %w", s.keyName, err)
	}
	s.pub = append([]byte(nil), pub...)
	return nil
}

func (s *GCPKMSMLDSA44) Algorithm() Algorithm { return AlgMLDSA44 }

func (s *GCPKMSMLDSA44) PublicKey() []byte { return append([]byte(nil), s.pub...) }

func (s *GCPKMSMLDSA44) SignDigest(ctx context.Context, digest [32]byte) ([]byte, error) {
	res, err := s.client.AsymmetricSign(ctx, &kmspb.AsymmetricSignRequest{
		Name: s.keyName,
		Data: digest[:],
	})
	if err != nil {
		return nil, fmt.Errorf("kms asymmetric sign: %w", err)
	}
	sig := res.GetSignature()
	if !mldsa44.Verify(&s.pk, digest[:], nil, sig) {
		return nil, fmt.Errorf("kms ml-dsa-44 signature (%d bytes) does not verify as pure mode with empty context", len(sig))
	}
	return sig, nil
}
