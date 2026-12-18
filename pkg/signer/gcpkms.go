package signer

import (
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/secp256k1"
	"go.uber.org/fx"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// GCPKMSModule provides a GasSigner backed by a GCP KMS secp256k1 key. The key
// version resource name comes from POPPIE_KMS_KEY_NAME.
var GCPKMSModule = fx.Module("signer-gcpkms",
	fx.Provide(NewGCPKMS),
)

// GCPKMSSigner signs transactions with a GCP KMS EC_SIGN_SECP256K1_SHA256
// key. The Ethereum keccak256 digest is passed in the request's sha256
// digest slot: KMS signs the provided 32-byte digest directly, so the hash
// label does not affect the signature math.
type GCPKMSSigner struct {
	client  *kms.KeyManagementClient
	keyName string
	pubKey  []byte // uncompressed 65-byte public key
	addr    common.Address
	// timeout bounds one signature, client retries included (KEEP-9);
	// 0 leaves only the caller's context.
	timeout time.Duration
}

// NewGCPKMS constructs the signer: it connects to KMS, fetches the public
// key once, and derives the keeper address. Fails fast if the key is
// missing or not secp256k1.
func NewGCPKMS(lc fx.Lifecycle, cfg *config.Config, log *slog.Logger) (GasSigner, error) {
	if cfg.KMSKeyName == "" {
		return nil, fmt.Errorf("POPPIE_KMS_KEY_NAME is required for the GCP KMS signer")
	}
	if cfg.KMSEndpoint != "" && cfg.Environment == "prod" {
		return nil, fmt.Errorf("POPPIE_KMS_ENDPOINT (unauthenticated emulator endpoint) is not allowed with POPPIE_ENV=prod")
	}
	ctx := context.Background()
	client, err := kms.NewKeyManagementClient(ctx, ClientOptions(cfg.KMSEndpoint)...)
	if err != nil {
		return nil, fmt.Errorf("kms client: %w", err)
	}
	lc.Append(fx.StopHook(client.Close))
	if cfg.KMSEndpoint != "" {
		log.Warn("kms signer using a non-default endpoint without auth or TLS (local emulator only)",
			slog.String("component", "signer"),
			slog.String("kms_endpoint", cfg.KMSEndpoint),
		)
	}

	s := &GCPKMSSigner{client: client, keyName: cfg.KMSKeyName, timeout: cfg.KMSSignTimeout}
	if err := s.loadPublicKey(ctx); err != nil {
		return nil, err
	}
	log.Info("gcp kms signer ready",
		slog.String("component", "signer"),
		slog.String("kms_key", cfg.KMSKeyName),
		slog.String("keeper", s.addr.Hex()),
	)
	return s, nil
}

// KeeperAddress connects to KMS and derives the Ethereum address of the
// given key version. Used by ops tooling (cmd/keeper-address) to know the
// address to fund and to authorize via the oracle's setKeeper.
func KeeperAddress(ctx context.Context, keyName, endpoint string) (common.Address, error) {
	client, err := kms.NewKeyManagementClient(ctx, ClientOptions(endpoint)...)
	if err != nil {
		return common.Address{}, fmt.Errorf("kms client: %w", err)
	}
	defer client.Close()
	s := &GCPKMSSigner{client: client, keyName: keyName}
	if err := s.loadPublicKey(ctx); err != nil {
		return common.Address{}, err
	}
	return s.addr, nil
}

// ClientOptions returns the KMS client options. An empty endpoint means
// production defaults (Google endpoint, ADC credentials, TLS). A non-empty
// endpoint (POPPIE_KMS_ENDPOINT) targets a local emulator: plaintext gRPC,
// no credentials. Never set it in a deployed environment.
func ClientOptions(endpoint string) []option.ClientOption {
	if endpoint == "" {
		return nil
	}
	return []option.ClientOption{
		option.WithEndpoint(endpoint),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

func (s *GCPKMSSigner) loadPublicKey(ctx context.Context) error {
	res, err := s.client.GetPublicKey(ctx, &kmspb.GetPublicKeyRequest{Name: s.keyName})
	if err != nil {
		return fmt.Errorf("kms get public key %q: %w", s.keyName, err)
	}
	if res.GetAlgorithm() != kmspb.CryptoKeyVersion_EC_SIGN_SECP256K1_SHA256 {
		return fmt.Errorf("kms key %q has algorithm %s, want EC_SIGN_SECP256K1_SHA256", s.keyName, res.GetAlgorithm())
	}
	block, _ := pem.Decode([]byte(res.GetPem()))
	if block == nil {
		return fmt.Errorf("kms key %q: invalid public key PEM", s.keyName)
	}
	// SubjectPublicKeyInfo; x509.ParsePKIXPublicKey rejects secp256k1, so
	// unwrap the bit string manually.
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(block.Bytes, &spki); err != nil {
		return fmt.Errorf("kms key %q: parse SPKI: %w", s.keyName, err)
	}
	pub := spki.PublicKey.Bytes
	if len(pub) != 65 || pub[0] != 0x04 {
		return fmt.Errorf("kms key %q: unexpected public key encoding (len %d)", s.keyName, len(pub))
	}
	ecdsaPub, err := crypto.UnmarshalPubkey(pub)
	if err != nil {
		return fmt.Errorf("kms key %q: unmarshal public key: %w", s.keyName, err)
	}
	s.pubKey = pub
	s.addr = crypto.PubkeyToAddress(*ecdsaPub)
	return nil
}

func (s *GCPKMSSigner) Address() common.Address { return s.addr }

func (s *GCPKMSSigner) SignTx(ctx context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	ethSigner := types.LatestSignerForChainID(chainID)
	sig, err := s.signDigest(ctx, ethSigner.Hash(tx).Bytes())
	if err != nil {
		return nil, err
	}
	signed, err := tx.WithSignature(ethSigner, sig)
	if err != nil {
		return nil, perrors.New(perrors.KindSigner, false, fmt.Errorf("with signature: %w", err))
	}
	return signed, nil
}

// signDigest signs a 32-byte digest and returns [R || S || V] with low S and
// V in {0, 1}. RPC errors are retryable; a signature that does not recover to
// the key is not.
func (s *GCPKMSSigner) signDigest(ctx context.Context, digest []byte) ([]byte, error) {
	if s.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	res, err := s.client.AsymmetricSign(ctx, &kmspb.AsymmetricSignRequest{
		Name: s.keyName,
		Digest: &kmspb.Digest{
			Digest: &kmspb.Digest_Sha256{Sha256: digest},
		},
	})
	if err != nil {
		return nil, perrors.New(perrors.KindSigner, true, fmt.Errorf("kms asymmetric sign: %w", err))
	}
	sig, err := s.toEthSignature(res.GetSignature(), digest)
	if err != nil {
		return nil, perrors.New(perrors.KindSigner, false, err)
	}
	return sig, nil
}

// toEthSignature converts a DER-encoded ECDSA signature into Ethereum's
// 65-byte [R || S || V] form: it enforces EIP-2 low-S and recovers V by
// trying both candidates against the known public key.
func (s *GCPKMSSigner) toEthSignature(der, digest []byte) ([]byte, error) {
	var parsed struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &parsed); err != nil {
		return nil, fmt.Errorf("parse DER signature: %w", err)
	}

	// EIP-2: if s > N/2, use N - s.
	n := secp256k1.S256().Params().N
	halfN := new(big.Int).Rsh(n, 1)
	if parsed.S.Cmp(halfN) > 0 {
		parsed.S = new(big.Int).Sub(n, parsed.S)
	}

	sig := make([]byte, 65)
	parsed.R.FillBytes(sig[:32])
	parsed.S.FillBytes(sig[32:64])

	for _, v := range []byte{0, 1} {
		sig[64] = v
		recovered, err := crypto.Ecrecover(digest, sig)
		if err == nil && len(recovered) == 65 && string(recovered) == string(s.pubKey) {
			return sig, nil
		}
	}
	return nil, fmt.Errorf("could not determine recovery id for kms signature")
}
