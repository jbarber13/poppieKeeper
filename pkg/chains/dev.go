package chains

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// DEV deployment targets. Chain configuration is hardcoded: chains,
// assets, feed ids, multipliers, and thresholds are financial
// configuration that must go through code review and a rebuild to change.
// Environment variables (env.go) carry only deployment concerns; the
// dev/prod registry is selected by POPPIE_ENV.

// Multicall3 is deployed at the same address on Ethereum mainnet and BSC.
var multicall3 = common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

// Dev is the registry of DEV oracle targets, keyed by the
// POPPIE_CHAIN value. The BSC entry points at the dev PoppieEulerOracle
// deployment. Prod targets live in prod.go.
var Dev = Registry{
	"ethereum": {
		Name:             "ethereum",
		ChainID:          1,
		EIP1559:          true,
		RPCURLSecretName: "poppie-rpc-url-ethereum",
		// TODO: set after PoppieEulerOracleV2 is deployed (or use
		// POPPIE_ORACLE_ADDRESS for non-prod environments).
		OracleAddress: common.Address{},
		// Ondo SyntheticSharesOracle on Ethereum.
		SyntheticSharesOracle: common.HexToAddress("0x9BC39DB6fbB44B91a48b8D5A6C208B82B1741bE6"),
		MulticallAddress:      multicall3,
		Assets:                EthereumAssets,
		GasBufferBps:          2000, // +20%
		GasLimitBufferBps:     5000, // +50%
		ConfirmTimeout:        45 * time.Second,
		// 0.05 ETH
		// warn at 0.01 ETH — triggers monitoring alert
		KeeperBalanceWarnWei: uint256.NewInt(10_000_000_000_000_000),
		// hard min at 0.003 ETH — blocks pushes below this
		KeeperBalanceMinWei: uint256.NewInt(3_000_000_000_000_000),
	},
	"bsc": {
		Name:             "bsc",
		ChainID:          56,
		EIP1559:          false,
		RPCURLSecretName: "poppie-rpc-url-bsc",
		// Dev PoppieEulerOracle deployment on BSC (packed struct, uint128 prices).
		OracleAddress: common.HexToAddress("0x8cCFe4A49614DE7F3204D436b254fC874De9AC76"),
		// Ondo SyntheticSharesOracle on BNB Chain.
		SyntheticSharesOracle: common.HexToAddress("0xF4Fd8a1B412633e10527454137A29Db7Aa35F15e"),
		MulticallAddress:      multicall3,
		Assets:                BSCAssets,
		GasBufferBps:          2000, // +20%
		GasLimitBufferBps:     8000, // +80% - BSC underestimates anchor-rotation gas
		ConfirmTimeout:        30 * time.Second,
		// warn at 0.003 BNB — triggers monitoring alert
		KeeperBalanceWarnWei: uint256.NewInt(3_000_000_000_000_000),
		// hard min at 0.001 BNB — blocks pushes below this
		KeeperBalanceMinWei: uint256.NewInt(1_000_000_000_000_000),
	},
}
