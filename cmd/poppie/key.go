package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/oku-trade/poppie/internal/authority"
	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/profile"
)

func keyCmd(ctx context.Context, args []string, cfg *config.Config, p *profile.Profile, out io.Writer) error {
	if len(args) == 0 {
		return usageError{}
	}
	switch args[0] {
	case "address":
		s, closeSigner, err := newSigner(ctx, cfg, p)
		if err != nil {
			return err
		}
		defer closeSigner()
		fmt.Fprintln(out, s.Address().Hex())
		if !p.AllowsKeeper(s.Address()) {
			fmt.Fprintf(os.Stderr, "warning: profile %s expects keeper %s (standby %v)\n", p.Name, p.ExpectedKeeper.Hex(), p.StandbyKeepers)
		}
		return nil
	case "authority-smoke":
		return authoritySmoke(ctx, args[1:], out)
	}
	return usageError{}
}

// authoritySmoke checks a real GCP KMS authority key end to end (POP-110):
// it loads the key, checks its algorithm, signs a fixed digest, verifies the
// signature locally and prints a JSON golden vector for the on-chain
// verifier tests. Read-only apart from one AsymmetricSign call.
func authoritySmoke(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("key authority-smoke", flag.ContinueOnError)
	keyName := fs.String("key", "", "KMS key version resource name (required)")
	algName := fs.String("alg", string(authority.AlgMLDSA44), "ml-dsa-44 or secp256k1")
	if err := fs.Parse(args); err != nil || *keyName == "" {
		return usageError{}
	}
	alg, err := authority.ParseAlgorithm(*algName)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return fmt.Errorf("kms client: %w", err)
	}
	defer client.Close()
	s, err := authority.NewGCPKMSAuthority(ctx, client, *keyName, alg)
	if err != nil {
		return err
	}
	digest := crypto.Keccak256Hash([]byte("poppie authority-smoke v1"))
	sig, err := s.SignDigest(ctx, digest)
	if err != nil {
		return err
	}
	if err := authority.VerifyDigest(alg, s.PublicKey(), digest, sig); err != nil {
		return fmt.Errorf("local verification failed: %w", err)
	}
	fmt.Fprintf(os.Stderr, "ok: %s key %s, %d-byte public key, %d-byte signature verified locally\n", alg, *keyName, len(s.PublicKey()), len(sig))
	return json.NewEncoder(out).Encode(map[string]string{
		"algorithm": string(alg),
		"keyName":   *keyName,
		"publicKey": "0x" + hex.EncodeToString(s.PublicKey()),
		"digest":    digest.Hex(),
		"signature": "0x" + hex.EncodeToString(sig),
	})
}
