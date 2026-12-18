package chains

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// Prod deployment targets.
var Prod = Registry{
	"bsc": {
		Name:                  "bsc",
		ChainID:               56,
		EIP1559:                false,
		RPCURLSecretName:       "poppie-rpc-url-bsc",
		OracleAddress:          common.HexToAddress("0xAE83F1A1Ea8a4e7CbcaC3551B88E22Baea25f26D"),
		SyntheticSharesOracle: common.HexToAddress("0xF4Fd8a1B412633e10527454137A29Db7Aa35F15e"),
		MulticallAddress:       multicall3,
		Assets:                 BSCAssets,
		GasBufferBps:           2000, // +20%
		GasLimitBufferBps:      8000, // +80% - BSC underestimates anchor-rotation gas
		ConfirmTimeout:         30 * time.Second,
		KeeperBalanceWarnWei:   uint256.NewInt(50_000_000_000_000_000), // 0.05 BNB
		KeeperBalanceMinWei:    uint256.NewInt(10_000_000_000_000_000), // 0.01 BNB
	},
}
