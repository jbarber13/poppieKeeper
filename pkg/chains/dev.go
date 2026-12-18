package chains

import "github.com/ethereum/go-ethereum/common"

// Multicall3 is deployed at the same address on every supported chain.
var multicall3 = common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

// Dev is the registry of non-production targets, keyed by POPPIE_CHAIN.
// Chain files (arbitrum.go) add themselves.
var Dev = Registry{}
