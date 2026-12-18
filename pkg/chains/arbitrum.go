package chains

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// arbitrumV2 is the v2 Arbitrum target. Its assets come from the listed
// issuer modules (Assemble). The oracle address comes from
// POPPIE_MANIFEST (the deployment manifest) or POPPIE_ORACLE_ADDRESS.
var arbitrumV2 = Chain{
	Name:             "arbitrum",
	ChainID:          42161,
	EIP1559:          true,
	RPCURLSecretName: "poppie-rpc-url-arbitrum",
	MulticallAddress: multicall3,
	// Reality only for now (D10). Other issuers (pkg/issuers/xstocks, ...)
	// are separate modules; list them here to price their assets.
	Issuers:              []string{"reality"},
	GasBufferBps:         2000,
	GasLimitBufferBps:    5000,
	ConfirmTimeout:       30 * time.Second,
	KeeperBalanceWarnWei: uint256.NewInt(20_000_000_000_000_000), // 0.02 ETH
	KeeperBalanceMinWei:  uint256.NewInt(5_000_000_000_000_000),  // 0.005 ETH
	Pipeline:             PipelineV2,
	SequencerUptimeFeed:  common.HexToAddress("0xFdB631F5EE196F0ed6FAa767959853A9F217697D"),
	MaxPushBatch:         100,
}

func init() {
	Dev["arbitrum"] = arbitrumV2
}
