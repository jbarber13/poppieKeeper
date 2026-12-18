package signer

import (
	"context"
	"fmt"
	"log/slog"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// AuthorityGCPKMSModule provides an AuthoritySigner backed by the GCP KMS key
// version in POPPIE_AUTHORITY_KMS_KEY_NAME, of the type in
// POPPIE_AUTHORITY_ALG (default ml-dsa-44).
var AuthorityGCPKMSModule = fx.Module("authority-gcpkms",
	fx.Provide(NewGCPKMSAuthorityFromConfig),
)

// NewGCPKMSAuthorityFromConfig connects to KMS and loads the authority key.
func NewGCPKMSAuthorityFromConfig(lc fx.Lifecycle, cfg *config.Config, log *slog.Logger) (AuthoritySigner, error) {
	if cfg.AuthorityKMSKeyName == "" {
		return nil, fmt.Errorf("POPPIE_AUTHORITY_KMS_KEY_NAME is required for the GCP KMS authority signer")
	}
	if cfg.KMSEndpoint != "" && cfg.Environment == "prod" {
		return nil, fmt.Errorf("POPPIE_KMS_ENDPOINT (unauthenticated emulator endpoint) is not allowed with POPPIE_ENV=prod")
	}
	alg, err := ParseAlgorithm(cfg.AuthorityAlgorithm)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	client, err := kms.NewKeyManagementClient(ctx, ClientOptions(cfg.KMSEndpoint)...)
	if err != nil {
		return nil, fmt.Errorf("kms client: %w", err)
	}
	lc.Append(fx.StopHook(client.Close))
	s, err := NewGCPKMSAuthority(ctx, client, cfg.AuthorityKMSKeyName, alg)
	if err != nil {
		return nil, err
	}
	log.Info("gcp kms authority signer ready",
		slog.String("component", "signer"),
		slog.String("kms_key", cfg.AuthorityKMSKeyName),
		slog.String("algorithm", string(alg)),
	)
	return s, nil
}

// NewGCPKMSAuthority loads a KMS key version as an AuthoritySigner. It fails
// if the key's algorithm is not the expected one.
func NewGCPKMSAuthority(ctx context.Context, client *kms.KeyManagementClient, keyName string, alg Algorithm) (AuthoritySigner, error) {
	switch alg {
	case AlgSecp256k1:
		s := &GCPKMSSigner{client: client, keyName: keyName}
		if err := s.loadPublicKey(ctx); err != nil {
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
type gcpKMSSecp256k1Authority struct{ s *GCPKMSSigner }

func (a *gcpKMSSecp256k1Authority) Algorithm() Algorithm { return AlgSecp256k1 }

func (a *gcpKMSSecp256k1Authority) PublicKey() []byte { return append([]byte(nil), a.s.pubKey...) }

func (a *gcpKMSSecp256k1Authority) SignDigest(ctx context.Context, digest [32]byte) ([]byte, error) {
	sig, err := a.s.signDigest(ctx, digest[:])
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
		return nil, perrors.New(perrors.KindSigner, true, fmt.Errorf("kms asymmetric sign: %w", err))
	}
	sig := res.GetSignature()
	if !mldsa44.Verify(&s.pk, digest[:], nil, sig) {
		return nil, perrors.New(perrors.KindSigner, false,
			fmt.Errorf("kms ml-dsa-44 signature (%d bytes) does not verify as pure mode with empty context", len(sig)))
	}
	return sig, nil
}
