// Package kmsfake is a local stand-in for the two GCP KMS calls the keeper
// uses (GetPublicKey, AsymmetricSign) on an EC_SIGN_SECP256K1_SHA256 key,
// and optionally a second PQ_SIGN_ML_DSA_44 key (AddMLDSA44, POP-110).
// It exists so the production KMS signer code path can run without a
// Google account. Development and test only.
//
// It behaves like KMS where the keeper depends on it:
//   - the public key is returned as an SPKI PEM (secp256k1 OID), which
//     x509.ParsePKIXPublicKey rejects, as with real KMS;
//   - signatures are DER-encoded and NOT normalised to low-S: by default
//     about half are returned high-S, so the signer's EIP-2 handling and
//     recovery-id search are exercised;
//   - the ML-DSA-44 key returns its public key only in NIST_PQC format
//     (raw FIPS 204 bytes) and signs the request's data field (pure mode,
//     empty context string), as the authority signer expects. Real KMS
//     behaviour is confirmed by `poppie key authority-smoke`, not by this emulator.
//
// Faults can be injected at runtime (see Faults) to test retry, halt and
// nonce behaviour.
package kmsfake

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/secp256k1"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// Faults controls injected misbehaviour. Zero value = healthy.
type Faults struct {
	// Latency is added to every call.
	Latency time.Duration `json:"latency"`
	// FailRate is the probability [0,1] that AsymmetricSign fails.
	FailRate float64 `json:"fail_rate"`
	// FailCode is the gRPC code used for injected failures
	// (default Unavailable).
	FailCode codes.Code `json:"fail_code"`
	// FailNext fails exactly the next N sign calls, then recovers.
	FailNext int `json:"fail_next"`
	// HighSRate is the probability that a signature is returned high-S
	// (default 0.5 when NeverHighS is false).
	HighSRate float64 `json:"high_s_rate"`
	// WrongAlgorithm makes GetPublicKey report a non-secp256k1 key.
	WrongAlgorithm bool `json:"wrong_algorithm"`
	// CorruptSignature returns a valid DER signature over the wrong digest.
	CorruptSignature bool `json:"corrupt_signature"`
}

// Server implements the subset of KeyManagementService the keeper uses.
type Server struct {
	kmspb.UnimplementedKeyManagementServiceServer

	key     *ecdsa.PrivateKey
	keyName string // accepted resource name; "" accepts any

	mldsa        *mldsa44.PrivateKey // optional second key
	mldsaPub     []byte
	mldsaKeyName string // resource name routed to the ML-DSA key

	mu     sync.Mutex
	faults Faults

	Signs    atomic.Int64 // successful AsymmetricSign calls
	Failures atomic.Int64 // injected failures
}

// New builds a server for a hex secp256k1 private key. keyName, if set,
// is the only resource name accepted (NotFound otherwise), mirroring KMS.
func New(hexKey, keyName string) (*Server, error) {
	if len(hexKey) >= 2 && hexKey[:2] == "0x" {
		hexKey = hexKey[2:]
	}
	k, err := crypto.HexToECDSA(hexKey)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	return &Server{key: k, keyName: keyName, faults: Faults{HighSRate: 0.5}}, nil
}

// AddMLDSA44 adds a PQ_SIGN_ML_DSA_44 key, derived from a hex 32-byte
// seed, served under keyName (required, and different from the secp256k1
// key's name). Call before Serve.
func (s *Server) AddMLDSA44(seedHex, keyName string) error {
	if keyName == "" || keyName == s.keyName {
		return fmt.Errorf("ml-dsa-44 key needs its own resource name")
	}
	b, err := hex.DecodeString(strings.TrimPrefix(seedHex, "0x"))
	if err != nil || len(b) != mldsa44.SeedSize {
		return fmt.Errorf("ml-dsa-44 seed must be %d hex bytes", mldsa44.SeedSize)
	}
	var seed [mldsa44.SeedSize]byte
	copy(seed[:], b)
	pk, sk := mldsa44.NewKeyFromSeed(&seed)
	s.mldsa, s.mldsaPub, s.mldsaKeyName = sk, pk.Bytes(), keyName
	return nil
}

func (s *Server) isMLDSA(name string) bool { return s.mldsa != nil && name == s.mldsaKeyName }

// SetFaults replaces the active fault set.
func (s *Server) SetFaults(f Faults) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = f
}

// Faults returns the active fault set.
func (s *Server) GetFaults() Faults {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.faults
}

// Address is the Ethereum address of the emulated key.
func (s *Server) Address() string { return crypto.PubkeyToAddress(s.key.PublicKey).Hex() }

func (s *Server) checkName(name string) error {
	if s.keyName != "" && name != s.keyName {
		return status.Errorf(codes.NotFound, "key %q not found", name)
	}
	return nil
}

var (
	oidECPublicKey = asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}
	oidSecp256k1   = asn1.ObjectIdentifier{1, 3, 132, 0, 10}
)

func (s *Server) GetPublicKey(ctx context.Context, req *kmspb.GetPublicKeyRequest) (*kmspb.PublicKey, error) {
	f := s.GetFaults()
	time.Sleep(f.Latency)
	if s.isMLDSA(req.GetName()) {
		return s.mldsaPublicKey(req, f)
	}
	if err := s.checkName(req.GetName()); err != nil {
		return nil, err
	}
	pub := crypto.FromECDSAPub(&s.key.PublicKey)
	spki := struct {
		Algorithm struct {
			Algorithm  asn1.ObjectIdentifier
			Parameters asn1.ObjectIdentifier
		}
		PublicKey asn1.BitString
	}{}
	spki.Algorithm.Algorithm = oidECPublicKey
	spki.Algorithm.Parameters = oidSecp256k1
	spki.PublicKey = asn1.BitString{Bytes: pub, BitLength: len(pub) * 8}
	der, err := asn1.Marshal(spki)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal spki: %v", err)
	}
	alg := kmspb.CryptoKeyVersion_EC_SIGN_SECP256K1_SHA256
	if f.WrongAlgorithm {
		alg = kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256
	}
	return &kmspb.PublicKey{
		Pem:       string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		Algorithm: alg,
		Name:      req.GetName(),
	}, nil
}

func (s *Server) AsymmetricSign(ctx context.Context, req *kmspb.AsymmetricSignRequest) (*kmspb.AsymmetricSignResponse, error) {
	s.mu.Lock()
	f := s.faults
	fail := false
	if s.faults.FailNext > 0 {
		s.faults.FailNext--
		fail = true
	} else if f.FailRate > 0 && mrand.Float64() < f.FailRate {
		fail = true
	}
	s.mu.Unlock()

	select {
	case <-time.After(f.Latency):
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if !s.isMLDSA(req.GetName()) {
		if err := s.checkName(req.GetName()); err != nil {
			return nil, err
		}
	}
	if fail {
		s.Failures.Add(1)
		code := f.FailCode
		if code == codes.OK {
			code = codes.Unavailable
		}
		return nil, status.Errorf(code, "kmsfake: injected failure")
	}
	if s.isMLDSA(req.GetName()) {
		return s.mldsaSign(req, f)
	}
	digest := req.GetDigest().GetSha256()
	if len(digest) != 32 {
		return nil, status.Errorf(codes.InvalidArgument, "digest must be 32 bytes, got %d", len(digest))
	}
	if f.CorruptSignature {
		d := make([]byte, 32)
		_, _ = rand.Read(d)
		digest = d
	}
	sig, err := crypto.Sign(digest, s.key) // low-S, [R||S||V]
	if err != nil {
		return nil, status.Errorf(codes.Internal, "sign: %v", err)
	}
	r := new(big.Int).SetBytes(sig[:32])
	sv := new(big.Int).SetBytes(sig[32:64])
	if mrand.Float64() < f.HighSRate {
		sv = new(big.Int).Sub(secp256k1.S256().Params().N, sv)
	}
	der, err := asn1.Marshal(struct{ R, S *big.Int }{r, sv})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal der: %v", err)
	}
	s.Signs.Add(1)
	return &kmspb.AsymmetricSignResponse{Signature: der, Name: req.GetName()}, nil
}

func (s *Server) mldsaPublicKey(req *kmspb.GetPublicKeyRequest, f Faults) (*kmspb.PublicKey, error) {
	if req.GetPublicKeyFormat() != kmspb.PublicKey_NIST_PQC {
		return nil, status.Errorf(codes.InvalidArgument, "kmsfake: ml-dsa-44 public key is served in NIST_PQC format only")
	}
	alg := kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_44
	if f.WrongAlgorithm {
		alg = kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256
	}
	return &kmspb.PublicKey{
		Algorithm:       alg,
		Name:            req.GetName(),
		PublicKeyFormat: kmspb.PublicKey_NIST_PQC,
		PublicKey:       &kmspb.ChecksummedData{Data: append([]byte(nil), s.mldsaPub...)},
	}, nil
}

func (s *Server) mldsaSign(req *kmspb.AsymmetricSignRequest, f Faults) (*kmspb.AsymmetricSignResponse, error) {
	data := req.GetData()
	if len(data) == 0 || req.GetDigest() != nil {
		return nil, status.Errorf(codes.InvalidArgument, "kmsfake: ml-dsa-44 (pure) signs the data field, not a digest")
	}
	if f.CorruptSignature {
		d := make([]byte, len(data))
		_, _ = rand.Read(d)
		data = d
	}
	sig := make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(s.mldsa, data, nil, true, sig); err != nil {
		return nil, status.Errorf(codes.Internal, "sign: %v", err)
	}
	s.Signs.Add(1)
	return &kmspb.AsymmetricSignResponse{Signature: sig, Name: req.GetName()}, nil
}

// Serve starts a plaintext gRPC server on addr ("127.0.0.1:0" for a free
// port) and returns the bound address and a stop function.
func (s *Server) Serve(addr string) (string, func(), error) {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	g := grpc.NewServer()
	kmspb.RegisterKeyManagementServiceServer(g, s)
	go func() { _ = g.Serve(lis) }()
	return lis.Addr().String(), g.Stop, nil
}

// ClientOptions are the KMS client options for a fake served at addr:
// plaintext gRPC, no credentials. Tests only.
func ClientOptions(addr string) []option.ClientOption {
	return []option.ClientOption{
		option.WithEndpoint(addr),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}
