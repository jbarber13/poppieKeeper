// authority-smoke checks a real GCP KMS authority key end to end (POP-110):
// it loads the key, checks its algorithm, signs a fixed digest, verifies the
// signature locally with circl (ML-DSA-44, pure mode, empty context) or
// ecrecover (secp256k1), and prints a JSON golden vector for the on-chain
// verifier tests.
//
//	POPPIE_AUTHORITY_KMS_KEY_NAME=projects/.../cryptoKeyVersions/1 \
//	POPPIE_AUTHORITY_ALG=ml-dsa-44 authority-smoke > vector.json
//
// Read-only apart from one AsymmetricSign call. POPPIE_KMS_ENDPOINT points it
// at kms-emu instead.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/oku-trade/poppie/pkg/signer"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "authority-smoke:", err)
		os.Exit(1)
	}
}

func run() error {
	keyName := os.Getenv("POPPIE_AUTHORITY_KMS_KEY_NAME")
	if keyName == "" {
		return fmt.Errorf("POPPIE_AUTHORITY_KMS_KEY_NAME is required")
	}
	algName := os.Getenv("POPPIE_AUTHORITY_ALG")
	if algName == "" {
		algName = string(signer.AlgMLDSA44)
	}
	alg, err := signer.ParseAlgorithm(algName)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := kms.NewKeyManagementClient(ctx, signer.ClientOptions(os.Getenv("POPPIE_KMS_ENDPOINT"))...)
	if err != nil {
		return fmt.Errorf("kms client: %w", err)
	}
	defer client.Close()

	s, err := signer.NewGCPKMSAuthority(ctx, client, keyName, alg)
	if err != nil {
		return err
	}
	digest := crypto.Keccak256Hash([]byte("poppie authority-smoke v1"))
	sig, err := s.SignDigest(ctx, digest)
	if err != nil {
		return err
	}
	if err := signer.VerifyDigest(alg, s.PublicKey(), digest, sig); err != nil {
		return fmt.Errorf("local verification failed: %w", err)
	}
	fmt.Fprintf(os.Stderr, "ok: %s key %s, %d-byte public key, %d-byte signature verified locally\n",
		alg, keyName, len(s.PublicKey()), len(sig))
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"algorithm": string(alg),
		"keyName":   keyName,
		"publicKey": "0x" + hex.EncodeToString(s.PublicKey()),
		"digest":    digest.Hex(),
		"signature": "0x" + hex.EncodeToString(sig),
	})
}
