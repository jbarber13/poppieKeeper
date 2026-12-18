package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const good = `{
  "chainId": 42161,
  "oracle": {"address": "0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2", "maxPriceAge": 86400, "anchorWindow": null},
  "roles": {"oracleKeeper": null},
  "bands": {"C": {"borrowLtv": 5000, "breakerBps": 2000, "cumCapBps": null}},
  "hubs": [{
    "address": "0x1296b5d145CC0F54C23896F37570D477e22EF9Ec",
    "defaultBand": "C",
    "collateral": [
      {"symbol": "rAAPL", "issuer": "reality", "asset": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "token": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "seeded": true},
      {"symbol": "AAPLx", "issuer": "backed", "band": "gone", "retired": "2026-12-07: Reality only"}
    ]
  }]
}`

func write(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "m.json")
	require.NoError(t, os.WriteFile(p, []byte(s), 0o644))
	return p
}

func TestLoad(t *testing.T) {
	m, err := Load(write(t, good))
	require.NoError(t, err)
	assert.EqualValues(t, 42161, m.ChainID)
	assert.Equal(t, common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2"), m.Oracle.Address)
	require.NotNil(t, m.Oracle.MaxPriceAge)
	assert.EqualValues(t, 86400, *m.Oracle.MaxPriceAge)
	assert.Nil(t, m.Oracle.AnchorWindow, "null is undecided")
	assert.Nil(t, m.Roles.OracleKeeper, "null is undecided")
	assert.Nil(t, m.Bands["C"].CumCapBps)
	c := m.Hubs[0].Collateral[0]
	assert.Equal(t, "C", c.EffectiveBand(m.Hubs[0]), "no band: the hub default")
	assert.True(t, c.Seeded)
}

func TestLoadRefuses(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"no chain id":         {`"chainId": 42161`, `"chainId": 0`, "chainId"},
		"no oracle":           {`"address": "0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2"`, `"address": "0x0000000000000000000000000000000000000000"`, "oracle.address"},
		"bad address":         {`"0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2"`, `"0x9F9C"`, "parse manifest"},
		"hub without address": {`"address": "0x1296b5d145CC0F54C23896F37570D477e22EF9Ec"`, `"address": "0x0000000000000000000000000000000000000000"`, "hub with no address"},
		"undefined band":      {`"defaultBand": "C"`, `"defaultBand": "D"`, `band "D"`},
		"live without token":  {`"token": "0xaba5e0c80e9f58e391214689fb342049c0d31892"`, `"token": "0x0000000000000000000000000000000000000000"`, "collateral rAAPL"},
		"bad json":            {`"chainId"`, `chainId`, "parse manifest"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, good, c.from)
			_, err := Load(write(t, strings.Replace(good, c.from, c.to, 1)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
	_, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	require.Error(t, err)
}
