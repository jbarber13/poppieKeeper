package keeperaccount

import (
	"context"
	"encoding/json"
	"flag"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/signer"
)

var update = flag.Bool("update", false, "rewrite testdata/keeper_account_vector.json")

// Fixed, public test keys. Never use them for anything real.
const (
	ecdsaKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80" // anvil #0
	pqSeed   = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
)

type vector struct {
	ChainID         uint64         `json:"chainId"`
	Account         common.Address `json:"account"`
	Data            hexutil.Bytes  `json:"data"`
	Nonce           uint64         `json:"nonce"`
	Deadline        uint64         `json:"deadline"`
	DomainSeparator common.Hash    `json:"domainSeparator"`
	Digest          common.Hash    `json:"digest"`
	ECDSASigner     common.Address `json:"ecdsaSigner"`
	ECDSASignature  hexutil.Bytes  `json:"ecdsaSignature"`
	PQPublicKey     hexutil.Bytes  `json:"pqPublicKey"`
	PQSignature     hexutil.Bytes  `json:"pqSignature"`
}

func pushCalldata(t *testing.T) []byte {
	t.Helper()
	parsed, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"keeperPushPrices","inputs":[{"name":"assets","type":"address[]"},{"name":"prices","type":"uint128[]"}]}]`))
	require.NoError(t, err)
	data, err := parsed.Pack("keeperPushPrices",
		[]common.Address{common.HexToAddress("0xA000"), common.HexToAddress("0xA001")},
		[]*big.Int{big.NewInt(1e18), big.NewInt(2e18)})
	require.NoError(t, err)
	return data
}

// TestKeeperAccountVector builds the vector the Solidity tests replay
// (poppieOracle test-peripheral/fixtures/keeper_account_vector.json). Run with
// -update to regenerate, then copy the file across.
func TestKeeperAccountVector(t *testing.T) {
	ctx := context.Background()
	v := vector{
		ChainID:  42161,
		Account:  common.HexToAddress("0x00000000000000000000000000000000000Ac0c7"),
		Data:     pushCalldata(t),
		Nonce:    7,
		Deadline: 1_700_000_600,
	}
	chainID := new(big.Int).SetUint64(v.ChainID)
	v.DomainSeparator = DomainSeparator(chainID, v.Account)
	v.Digest = Digest(chainID, v.Account, v.Data, new(big.Int).SetUint64(v.Nonce), new(big.Int).SetUint64(v.Deadline))

	ec, err := signer.NewLocalAuthority(signer.AlgSecp256k1, ecdsaKey)
	require.NoError(t, err)
	pub, err := crypto.UnmarshalPubkey(ec.PublicKey())
	require.NoError(t, err)
	v.ECDSASigner = crypto.PubkeyToAddress(*pub)
	v.ECDSASignature, err = ec.SignDigest(ctx, v.Digest)
	require.NoError(t, err)

	pq, err := signer.NewLocalAuthority(signer.AlgMLDSA44, pqSeed)
	require.NoError(t, err)
	v.PQPublicKey = pq.PublicKey()
	v.PQSignature, err = pq.SignDigest(ctx, v.Digest) // deterministic, so the vector is stable
	require.NoError(t, err)
	require.NoError(t, signer.VerifyDigest(signer.AlgMLDSA44, v.PQPublicKey, v.Digest, v.PQSignature))

	got, err := json.MarshalIndent(v, "", " ")
	require.NoError(t, err)
	path := "testdata/keeper_account_vector.json"
	if *update {
		require.NoError(t, os.WriteFile(path, append(got, '\n'), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got), "vector drifted; rerun with -update and copy to poppieOracle")
}
