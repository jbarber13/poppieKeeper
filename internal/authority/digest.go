package authority

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	domainTypeHash  = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	executeTypeHash = crypto.Keccak256Hash([]byte("Execute(bytes32 callHash,uint256 nonce,uint256 deadline)"))
	nameHash        = crypto.Keccak256Hash([]byte("PoppieKeeperAccount"))
	versionHash     = crypto.Keccak256Hash([]byte("1"))
)

// DomainSeparator is the EIP-712 domain separator of the account at
// `account` on chain `chainID`.
func DomainSeparator(chainID *big.Int, account common.Address) common.Hash {
	return crypto.Keccak256Hash(
		domainTypeHash[:], nameHash[:], versionHash[:],
		common.LeftPadBytes(chainID.Bytes(), 32), common.LeftPadBytes(account[:], 32),
	)
}

// Digest is KeeperAccount.hashExecute(data, nonce, deadline).
func Digest(chainID *big.Int, account common.Address, data []byte, nonce, deadline *big.Int) common.Hash {
	callHash := crypto.Keccak256Hash(data)
	structHash := crypto.Keccak256Hash(
		executeTypeHash[:], callHash[:],
		common.LeftPadBytes(nonce.Bytes(), 32), common.LeftPadBytes(deadline.Bytes(), 32),
	)
	sep := DomainSeparator(chainID, account)
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, sep[:], structHash[:])
}
