package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/profile"
)

// appendixA is Monitor.md Appendix A (computed there with cast sig-event).
var appendixA = map[string]string{
	"AdminPriceForced(address,uint128)":                     "0x30757dc1fca2eb30c9d5496406ce46c0fdb1c24ff65aab732df54e177dbb485a",
	"AssetThresholdsUpdated(address,uint16,uint16)":         "0x5b89f63daa6fe9a2698e0d301b85a5b129e67611ad591b0bf5f9ba06691d2682",
	"MaxPriceAgeUpdated(uint256,uint256)":                   "0x23d7699acdcc135096fefb30738c302da5792f78f39d038c1e7d74fd9c646cb2",
	"AssetMaxPriceAgeUpdated(address,uint40,uint40)":        "0x7df9780894884f29fee1eb650b325a5d647af74b8bf838be5cfcc6702a0cebef",
	"AnchorWindowUpdated(uint256,uint256)":                  "0x3f75b78999328f356623255e63c180db46a0f84d5df9197ed0e72bc74f5e9272",
	"KeeperUpdated(address,address)":                        "0x53d3703fe259def57584466f32d1b94c30278008c683c21b04501c4966f13a69",
	"AdminTransferStarted(address,address)":                 "0xe5cd1c804f1c9cc6d7009e4c0fb532f0e2d8863524c3323a6b3790c3f80bf25c",
	"AdminTransferred(address,address)":                     "0xf8ccb027dfcd135e000e9d45e6cc2d662578a8825d4c45b5e32e0adf67e79ec6",
	"AssetConfigured(address,uint16,uint16)":                "0xe53dc1b462221a1bc818c5fc11735ac9e7c54becdff88c670f3b8146a365cf90",
	"AssetPaused(address)":                                  "0x26e4b25da0c1b41ac54f864e3251b2c51f295a05f9430007e1b76290f7727b5f",
	"AssetUnpaused(address)":                                "0x7d9c502792f129a6d057ffd31e3238836fd7cc29d2a180086d11002b5499129e",
	"PriceUpdated(address,uint128,uint128,uint40)":          "0xf6c13020076d9ef7d2f465f7e541ac06152cf31b191aa6cb18487c943ef9c325",
	"AnchorRotated(address,uint128,uint128,uint40)":         "0xd281ae4df8e3e0a805a2bd295785570a47b30c5d041c13b88a48ed1513755fb8",
	"PricesRefreshed(address[])":                            "0x8d6170102cadbd926f1d56c4c2b37ca73a0ba35a0d93f17cfd8ddf3df16b3d2d",
	"BaseRegistered(address,uint8)":                         "0x6396466affe2e0a505e0b37e91e53004763282dd32527feaa31f08b1e063c1c5",
	"BaseUnregistered(address)":                             "0x081114066753a4a10716c733da392e5408f0f97a7cbe3c79cbe83f2703856416",
	"ConfigSet(address,address,address)":                    "0x4ac83f39568b63f952374c82351889b07aff4f7e261232a20ba5a2a6d82b9ce0",
	"ResolvedVaultSet(address,address)":                     "0x15beaec71c94ee69b5a824e905ca6d1260da10196b715c38b565b80180f630ce",
	"FallbackOracleSet(address)":                            "0xef21cd88756d665855f56a2652b7eda229d6f3102988a95975e46964d24d478a",
	"GovernorSet(address,address)":                          "0xf31bb200dbf42bb9cecaa49dceb87eae178b024ad3cf2930b4aaac5cb0f96ec0",
	"GovSetHookConfig(address,uint32)":                      "0xabadffb695acdb6863cd1324a91e5c359712b9110a55f9103774e2fb67dedb6a",
	"GovSetCaps(uint16,uint16)":                             "0xadbdcd178dfddc478805a3703b6cf3b72ca5e78ecebacffe1aad03188cc1cbf4",
	"GovSetLTV(address,uint16,uint16,uint16,uint48,uint32)": "0xc69392046c26324e9eee913208811542aabcbde6a41ce9ee3b45473b18eb3c76",
	"GovSetGovernorAdmin(address)":                          "0x1c145a4cd16d4148579b0f2296884ac4aa47536e4ef10a32e1cdc0dc3dd20ea4",
	"GovSetFeeReceiver(address)":                            "0x836a1afef2bc89de2cb4713cc8d312fccf2ff835230721c5f41f13374707413a",
	"GovSetInterestRateModel(address)":                      "0xe5f2a795fc5f8baf1b05659293834c88859298226d87422c88624b4c9f4d3a43",
	"GovSetInterestFee(uint16)":                             "0x634a58674e370383703eff32d9d4e4b3d1add94d50e8bcb631b04995d8e47341",
	"GovSetConfigFlags(uint32)":                             "0xe7f84c52c0ef295afe77de8cb30516d6f28d50306f979b45776dd1b619ae5ffc",
	"GovSetMaxLiquidationDiscount(uint16)":                  "0x558a63d245d08220a137de3573129d3921e70e806adccf3a068c4723b9b3322d",
	"GovSetLiquidationCoolOffTime(uint16)":                  "0xdf4edc1d288e7b3306b287d03fd77b2070b8b308c702bf7297f72d928175dfa5",
	"RoleGranted(bytes32,address,address)":                  "0x2f8788117e7eff1d82e926ec794901d17c78024a50270940304540a733656f0d",
	"RoleRevoked(bytes32,address,address)":                  "0xf6391f5c32d9c69d2a47ea670b442974b53935d1edc7fd64eb21e047a839171b",
	"HubSet(address,uint128,uint32,uint16,address,uint8)":   "0xf05267184c961a43e8cc8b59527f042b198b85989a3c92306663d8d563d9e667",
	"HubPaused(address,uint40)":                             "0x6daa022e515483bc17b401766fce6ac2761200643fc97c7e8831c5338b776658",
	"HubUnpaused(address)":                                  "0xffb3985ed3c4eb13d4f163b46e40be1e11c1c793d3772a0f6f19a31e11555e09",
	"DebtCapSet(address,uint256)":                           "0x749d7f95e569966089bcabec8590b6dd5e77fe26756f508e8450497c4c86e4b8",
	"Denied(address)":                                       "0xe7d05e27c4cddc4a17e346cc1468f78eb961172691d9eda368c4b9b1c0d8e02f",
	"Undenied(address)":                                     "0xafe6da64505b696cee147976d4b6ac530ac6829d3e65c27169d08cc2cbeae2c2",
	"BorrowsCounted(address,uint256,uint256)":               "0x9e281fd962e13a8ba7a7d03087483af6dd15971bd7d14868f1dcc75de1a6fe92",
	"ExecutionSuccess(bytes32,uint256)":                     "0x442e715f626346e8c54381002da614f62bee8d27386535b2521ec8540898556e",
	"AddedOwner(address)":                                   "0x9465fa0c962cc76958e6373a993326400c1c94f8be2fe3a952adfa7f60b2ea26",
	"RemovedOwner(address)":                                 "0xf8d49fc529812e9a7c5c50e69c20f0dccc0db8fa95c98bc58cc9a4f1c1299eaf",
	"ChangedThreshold(uint256)":                             "0x610f7ff2b304ae8903c3de74c60c6ab1f7d6226b3f52c5161905bb5ad4039c93",
	"EnabledModule(address)":                                "0xecdf3a3effea5783a3c4c2140e677577666428d44ed9d474a0b3a4c9943f8440",
	"DisabledModule(address)":                               "0xaab4fa2b463f581b2b32cb3b7e3b704b9ce37cc209b5fb4d77e593ace4054276",
	"ChangedGuard(address)":                                 "0x1151116914515bc0891ff9047a6cb32cf902546f83066499bcf8ba33d2353fa2",
	"ChangedFallbackHandler(address)":                       "0x5ac6c46c93c8d0e53714ba3b53db3e7c046da994313d7ed0d192028bc7c228b0",
	"ExecutionFromModuleSuccess(address)":                   "0x6895c13664aa4f67288b25d7a21d7aaa34916e355fb9b6fae0a139a9085becb8",
	"Blacklisted(address)":                                  "0xffa4e6181777692565cf28528fc88fd1516ea86b56da075235fa575af6a4b855",
	"Delisted()":                                            "0x6023d0e329f777e73a0993e4465e95af019b772f6b22c14a016c0ef822bbf6a8",
	"Relisted()":                                            "0xe2dbbdd619b6b0136b32a045ceb8d5315e24c323f6f4a0edc3b5e262d97ffc15",
	"CorporateActionOracleSet(address,address)":             "0xb363a1a680b3bcf3be45111bae8b7d00ea20dc42bf3fa9e7221b83e0e89e16a6",
	"UIMultiplierUpdated(uint256,uint256,uint256)":          "0x2205df4534432b2f60654a3fdb48737ffdaf3e9edb1a498bd985bc026b15b055",
	"Paused(address)":                                       "0x62e78cea01bee320cd4e420270b5ea74000d11b0c9f74754ebdbfc544b05a258",
	"AccountFrozen(address)":                                "0x4f2a367e694e71282f29ab5eaa04c4c0be45ac5bf2ca74fb67068b98bdc2887d",
	"Upgraded(address)":                                     "0xbc7cd75a20ee27fd9adebab32041f755214dbc6bffa90cc0225b39da2e5c2d3b",
	"ActionUpdated(bytes32,address,bytes32,uint256,bytes32,string,uint8,uint8,bytes)":  "0x47f9e26c91a2cc80890dfdc5f40e1c4107c018f4bb7714957e6667af2ac01b32",
	"ActionExecuted(bytes32,address,bytes32,uint256,bytes32,string,uint8,uint8,bytes)": "0x591982a42277a644d20517748e4d15b93fc9dae32684391ac214efe113ebf56b",
	"ExpirationDurationUpdated(uint256,uint256)":                                       "0x0a4412876b8dc706bffee949706fae9dc41d9dedd16615b77894b94ede68fa93",
}

// The appendix itself is consistent, and every catalogue row's topic0 is
// one of its hashes.
func TestTopicsMatchAppendixA(t *testing.T) {
	byHash := map[common.Hash]string{}
	for sig, h := range appendixA {
		require.Equal(t, common.HexToHash(h), crypto.Keccak256Hash([]byte(sig)), sig)
		byHash[common.HexToHash(h)] = sig
	}
	for _, r := range Catalogue {
		_, ok := byHash[Topic0(r.Event)]
		require.True(t, ok, "%s %s: topic0 %s not in Appendix A", r.ID, r.Event, Topic0(r.Event).Hex())
	}
}

// fixtureExpect is the embedded expected state, mutated.
func fixtureExpect(t *testing.T, mutate func(*Manifest, *Config, *profile.Profile)) *Expect {
	t.Helper()
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	var m Manifest
	var c Config
	raw, err := files.ReadFile("profiles/arbitrum-c.manifest.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &m))
	raw, err = files.ReadFile("profiles/arbitrum-c.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &c))
	if mutate != nil {
		mutate(&m, &c, p)
	}
	e, err := NewExpect(m, c, p)
	require.NoError(t, err)
	return e
}

type want struct {
	id  string
	sev Severity
	k   Kind
}

// TestAlertFixtures replays the 18 staged cases of alert-fixtures.json
// (block 532,208,625). Old alert names map to rows: oracle_admin_call ->
// M-1/M-4/M-6/M-9/M-10 by event; keeper_pause -> M-13; router_config_change
// -> M-33; hook_change -> M-40; cap_change -> M-45 (page: raw 0 is unlimited
// and unplanned; the fixture said alert); reality_delisted -> M-90;
// reality_relisted -> M-91 (page per Monitor.md; the fixture said alert);
// reality_escrow_frozen -> M-100; reality_paused -> M-99;
// reality_control_changed -> M-93/M-92/M-94; unexplained_multiplier_change
// -> M-97; registry_action_executed_early -> M-98. The fixtures carry no
// block timestamps: the Reality cases take theirs from UIMultiplierUpdated's
// timestamp word (block.timestamp in the token). rBITI and rCYPH are not in
// C's current list: they are added as listed tokens here (see the
// unlisted case in TestNegatives).
func TestAlertFixtures(t *testing.T) {
	exp := fixtureExpect(t, func(_ *Manifest, _ *Config, p *profile.Profile) {
		for _, a := range []string{"0xbfd9398fb53e56c73fc61f5c72dc52db040bf5de", "0x1589859861c5cffc21e55b53b66b396bd038f7b6"} {
			p.Assets = append(p.Assets, profile.Asset{Label: "fixture-" + a[:6], Address: common.HexToAddress(a)})
		}
	})
	expected := map[string][]want{
		"oracle.adminSetPrice":                                 {{"M-1", AutoFreeze, F1Fallback}},
		"oracle.setAssetThresholds":                            {{"M-4", AutoFreeze, F2}},
		"oracle.setMaxPriceAge":                                {{"M-6", AutoFreeze, F2}},
		"oracle.setKeeper":                                     {{"M-9", AutoFreeze, F2}},
		"oracle.transferAdmin":                                 {{"M-10", AutoFreeze, F2}},
		"oracle.pauseAssets by keeper":                         {{"M-13", Page, None}},
		"router.govSetConfig":                                  {{"M-33", AutoFreeze, F2}},
		"hub.setHookConfig (hook removed)":                     {{"M-40", AutoFreeze, F2}},
		"hub.setCaps":                                          {{"M-45", Page, None}},
		"reality.delist (listed name)":                         {{"M-90", Page, None}},
		"reality.delist then relist":                           {{"M-91", Page, None}},
		"reality.freezeAccount (Poppie escrow)":                {{"M-100", Page, None}},
		"reality.pause (operator)":                             {{"M-99", Page, None}},
		"reality.setActionOracle (registry replaced)":          {{"M-93", Page, None}},
		"reality.beacon upgradeTo":                             {{"M-92", AutoFreeze, F2}},
		"reality.registry setExpirationDuration (creator EOA)": {{"M-94", Page, None}},
		"reality.duplicate rebase executed (rBITI 0x928e)":     {{"M-97", Page, None}, {"M-97", Log, None}},
		"reality.rebase before effective time (rCYPH)":         {{"M-98", Alert, None}, {"M-97", Log, None}},
	}
	cases := loadFixtures(t)
	require.Len(t, cases, 18)
	for _, c := range cases {
		w, ok := expected[c.Case]
		require.True(t, ok, c.Case)
		d := NewDecoder(exp)
		d.Paused = func(context.Context, common.Address, common.Hash) (bool, error) { return false, nil }
		fs := d.Batch(context.Background(), c.Logs)
		require.Len(t, fs, len(w), c.Case)
		for i, f := range fs {
			require.Equal(t, w[i], want{f.ID, f.Sev, f.Trigger}, "%s log %d: %s", c.Case, i, f.Reason)
		}
	}
}

type fixtureCase struct {
	Case string
	Logs []types.Log
}

func loadFixtures(t *testing.T) []fixtureCase {
	raw, err := os.ReadFile("testdata/alert-fixtures.json")
	require.NoError(t, err)
	var doc struct {
		Cases []struct {
			Case  string `json:"case"`
			Block uint64 `json:"block"`
			Logs  []struct {
				Address common.Address `json:"address"`
				Topics  []common.Hash  `json:"topics"`
				Data    hexutil.Bytes  `json:"data"`
			} `json:"logs"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	ui := common.HexToHash(appendixA["UIMultiplierUpdated(uint256,uint256,uint256)"])
	var out []fixtureCase
	for _, c := range doc.Cases {
		fc := fixtureCase{Case: c.Case}
		var ts uint64
		for _, l := range c.Logs {
			if l.Topics[0] == ui {
				ts = new(big.Int).SetBytes(l.Data[64:96]).Uint64()
			}
		}
		tx := crypto.Keccak256Hash([]byte(c.Case))
		for i, l := range c.Logs {
			fc.Logs = append(fc.Logs, types.Log{Address: l.Address, Topics: l.Topics, Data: l.Data, BlockNumber: c.Block,
				TxHash: tx, Index: uint(i), BlockTimestamp: ts})
		}
		out = append(out, fc)
	}
	return out
}

// rowExpect has a governor, a critical and a plain Safe, a freeze key and
// CFG_DONT_SOCIALIZE_DEBT expected (C has none of these: decoder-only).
func rowExpect(t *testing.T) (*Expect, map[string]common.Address) {
	gov, safe, safe2, freeze := common.HexToAddress("0x6060"), common.HexToAddress("0x5afe"), common.HexToAddress("0x5af2"), common.HexToAddress("0xf4ee")
	exp := fixtureExpect(t, func(_ *Manifest, c *Config, _ *profile.Profile) {
		c.Governor = &gov
		c.Safes = []Safe{{Address: safe, Label: "oracle", Critical: true}, {Address: safe2, Label: "reserve"}}
		c.FreezeKeys = []common.Address{freeze}
		c.ConfigFlags = 1
	})
	m := exp.M
	return exp, map[string]common.Address{
		"$oracle": m.Oracle.Address, "$adapter": m.Oracle.Adapter, "$router": m.Router, "$p1": m.P1.Address, "$hub": m.Hubs[0].Address,
		"$escrow": common.HexToAddress("0x6D6Eca68b2FaAa5E94138743fA6A64C8BAF38744"), "$asset": common.HexToAddress("0xaba5e0c80e9f58e391214689fb342049c0d31892"),
		"$usdc": m.External.USDC, "$usd": m.External.USD, "$token": exp.Profile.Assets[0].Address, "$registry": exp.Profile.Reality.Registry,
		"$governor": gov, "$safe": safe, "$safe2": safe2, "$freeze": freeze, "$devWallet": m.Roles.OracleAdmin,
		"$other": common.HexToAddress("0xbeef"), "$zero": {},
	}
}

// encode ABI-encodes an event from its own signature in the test data
// ("Name(type [indexed],...)"), independently of the catalogue.
func encode(t *testing.T, at common.Address, sig string, vals []any, addrs map[string]common.Address) types.Log {
	t.Helper()
	open := strings.IndexByte(sig, '(')
	var canon []string
	var data abi.Arguments
	var dataVals []any
	l := types.Log{Address: at}
	for i, f := range strings.Split(sig[open+1:len(sig)-1], ",") {
		parts := strings.Fields(f)
		typ, err := abi.NewType(parts[0], "", nil)
		require.NoError(t, err)
		canon = append(canon, parts[0])
		v := value(t, typ, vals[i], addrs)
		if len(parts) == 2 {
			packed, err := abi.Arguments{{Type: typ}}.Pack(v)
			require.NoError(t, err)
			l.Topics = append(l.Topics, common.BytesToHash(packed))
			continue
		}
		data = append(data, abi.Argument{Type: typ})
		dataVals = append(dataVals, v)
	}
	l.Topics = append([]common.Hash{crypto.Keccak256Hash([]byte(sig[:open] + "(" + strings.Join(canon, ",") + ")"))}, l.Topics...)
	var err error
	l.Data, err = data.Pack(dataVals...)
	require.NoError(t, err)
	return l
}

func value(t *testing.T, typ abi.Type, v any, addrs map[string]common.Address) any {
	switch typ.T {
	case abi.AddressTy:
		if a, ok := addrs[v.(string)]; ok {
			return a
		}
		return common.HexToAddress(v.(string))
	case abi.SliceTy:
		var out []common.Address
		for _, x := range v.([]any) {
			out = append(out, value(t, *typ.Elem, x, addrs).(common.Address))
		}
		return out
	case abi.FixedBytesTy:
		return [32]byte(common.HexToHash(v.(string)))
	case abi.StringTy:
		return v.(string)
	case abi.BytesTy:
		return common.FromHex(v.(string))
	}
	n, ok := new(big.Int).SetString(v.(string), 10)
	require.True(t, ok)
	switch typ.Size {
	case 8:
		return uint8(n.Uint64())
	case 16:
		return uint16(n.Uint64())
	case 32:
		return uint32(n.Uint64())
	case 64:
		return n.Uint64()
	}
	return n
}

// TestEncodedRows covers every in-scope row without a staged fixture
// (testdata/rows.json), including the value-dependent negatives.
func TestEncodedRows(t *testing.T) {
	exp, addrs := rowExpect(t)
	raw, err := os.ReadFile("testdata/rows.json")
	require.NoError(t, err)
	var rows []struct {
		At, Sig, Want, Sev, Trigger, Reason string
		Args                                []any
		Paused                              bool
	}
	require.NoError(t, json.Unmarshal(raw, &rows))
	covered := map[string]bool{}
	for i, r := range rows {
		name := fmt.Sprintf("%d %s", i, r.Sig)
		d := NewDecoder(exp)
		d.Paused = func(context.Context, common.Address, common.Hash) (bool, error) { return r.Paused, nil }
		l := encode(t, addrs[r.At], r.Sig, r.Args, addrs)
		l.TxHash, l.BlockTimestamp = crypto.Keccak256Hash([]byte(name)), 1_700_000_000
		f, ok := d.Decode(context.Background(), l, []types.Log{l})
		require.True(t, ok, name)
		require.Equal(t, r.Want, f.ID, "%s: %s", name, f.Reason)
		require.Equal(t, r.Sev, f.Sev.String(), name)
		require.Equal(t, Kind(r.Trigger), f.Trigger, name)
		require.Contains(t, f.Reason, r.Reason, name)
		covered[r.Want] = true
	}
	staged := []string{"M-1", "M-4", "M-6", "M-9", "M-10", "M-13", "M-33", "M-40", "M-45", "M-90", "M-91", "M-92", "M-93", "M-94", "M-97", "M-98", "M-99", "M-100"}
	for _, id := range staged {
		covered[id] = true
	}
	for _, r := range Catalogue {
		require.True(t, covered[r.ID], "row %s has no fixture", r.ID)
	}
}

func TestNegatives(t *testing.T) {
	exp, addrs := rowExpect(t)
	ctx := context.Background()
	d := NewDecoder(exp)
	keeper := encode(t, addrs["$oracle"], "KeeperUpdated(address indexed,address indexed)", []any{"$devWallet", "$other"}, addrs)

	// An event from an unwatched address is ignored.
	l := keeper
	l.Address = common.HexToAddress("0x1234")
	_, ok := d.Decode(ctx, l, nil)
	require.False(t, ok)

	// A wrong topic0 does not decode.
	l = keeper
	l.Topics = append([]common.Hash{crypto.Keccak256Hash([]byte("KeeperUpdated(address,uint256)"))}, l.Topics[1:]...)
	_, ok = d.Decode(ctx, l, nil)
	require.False(t, ok)

	// A watched topic whose data does not decode takes the row's severity,
	// at least page, with its trigger.
	l = encode(t, addrs["$oracle"], "AssetThresholdsUpdated(address indexed,uint16,uint16)", []any{"$asset", "1000", "2000"}, addrs)
	l.Data = l.Data[:32]
	f, ok := d.Decode(ctx, l, nil)
	require.True(t, ok)
	require.Equal(t, want{"M-4", AutoFreeze, F2}, want{f.ID, f.Sev, f.Trigger})

	// M-1 with a failed paused read assumes unpaused (fail closed).
	d.Paused = func(context.Context, common.Address, common.Hash) (bool, error) { return false, fmt.Errorf("rpc down") }
	l = encode(t, addrs["$oracle"], "AdminPriceForced(address indexed,uint128)", []any{"$asset", "1"}, addrs)
	f, _ = d.Decode(ctx, l, nil)
	require.Equal(t, want{"M-1", AutoFreeze, F1Fallback}, want{f.ID, f.Sev, f.Trigger})

	// M-67 with a manifest limit of 0: the contract would revert any net
	// borrow, so a counted one means the chain's limit is another.
	zero := NewDecoder(fixtureExpect(t, func(m *Manifest, _ *Config, _ *profile.Profile) { m.Hubs[0].P1.LimitUSDC6 = 0 }))
	for _, c := range []struct {
		hub, used string
		sev       Severity
		reason    string
	}{
		{"$hub", "1", Alert, "used 1 above a zero manifest limit"},
		{"$hub", "0", Log, ""},
		{"$other", "1", Log, ""}, // not in the manifest
	} {
		f, _ = zero.Decode(ctx, encode(t, addrs["$p1"], "BorrowsCounted(address indexed,uint256,uint256)", []any{c.hub, "0", c.used}, addrs), nil)
		require.Equal(t, want{"M-67", c.sev, None}, want{f.ID, f.Sev, f.Trigger}, c)
		require.Equal(t, c.reason, f.Reason, c)
	}

	// M-95: a re-emitted ActionUpdated with a changed date pages; the same
	// one again does not.
	act := func(date string) types.Log {
		return encode(t, addrs["$registry"], "ActionUpdated(bytes32 indexed,address indexed,bytes32,uint256,bytes32,string,uint8,uint8,bytes)",
			[]any{"0x33", "$token", "0x00", date, "0x00", "split", "0", "0", "0x"}, addrs)
	}
	d = NewDecoder(exp)
	for i, c := range []struct {
		date string
		id   string
	}{{"1800000000", ""}, {"1800000000", ""}, {"1800086400", "M-95"}} {
		f, ok := d.Decode(ctx, act(c.date), nil)
		require.True(t, ok)
		require.Equal(t, c.id, f.ID, "step %d", i)
	}

	// The Reality fixture logs on unlisted tokens raise nothing above log.
	for _, c := range loadFixtures(t) {
		if !strings.Contains(c.Case, "rebase") {
			continue
		}
		for _, f := range NewDecoder(fixtureExpect(t, nil)).Batch(ctx, c.Logs) {
			require.Equal(t, Log, f.Sev, c.Case)
		}
	}
}
