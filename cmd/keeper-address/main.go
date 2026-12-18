// keeper-address prints the Ethereum address of a GCP KMS signing key.
// Used during bootstrap to know which address to fund and to authorize
// via the oracle's setKeeper.
//
// Usage:
//
//	keeper-address projects/P/locations/L/keyRings/R/cryptoKeys/K/cryptoKeyVersions/1
//	POPPIE_KMS_KEY_NAME=... keeper-address
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/oku-trade/poppie/pkg/signer"
)

func main() {
	keyName := os.Getenv("POPPIE_KMS_KEY_NAME")
	if len(os.Args) > 1 {
		keyName = os.Args[1]
	}
	if keyName == "" {
		fmt.Fprintln(os.Stderr, "usage: keeper-address <kms-key-version-resource-name>")
		os.Exit(2)
	}
	addr, err := signer.KeeperAddress(context.Background(), keyName, os.Getenv("POPPIE_KMS_ENDPOINT"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(addr.Hex())
}
