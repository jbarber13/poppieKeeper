package pushv2

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/oracle"
)

// Vendor work covers only names configured and seeded on the oracle
// (POP-98): an unconfigured, unseeded (or paused, price wiped) or unread
// name is dropped; order is kept.
func TestConfiguredAssets(t *testing.T) {
	a := chains.Asset{Symbol: "A", Address: common.HexToAddress("0x01")}
	b := chains.Asset{Symbol: "B", Address: common.HexToAddress("0x02")}
	c := chains.Asset{Symbol: "C", Address: common.HexToAddress("0x03")}
	d := chains.Asset{Symbol: "D", Address: common.HexToAddress("0x04")} // no state read
	states := map[common.Address]oracle.AssetState{
		a.Address: {Configured: true, LastPrice: uint256.NewInt(1)},
		b.Address: {Configured: false, LastPrice: uint256.NewInt(1)},
		c.Address: {Configured: true, LastPrice: uint256.NewInt(2)},
	}
	e := chains.Asset{Symbol: "E", Address: common.HexToAddress("0x05")} // configured, unseeded
	states[e.Address] = oracle.AssetState{Configured: true}
	got := configuredAssets([]chains.Asset{a, b, c, d, e}, states)
	if len(got) != 2 || got[0].Symbol != "A" || got[1].Symbol != "C" {
		t.Fatalf("got %v, want [A C]", got)
	}
	if got := configuredAssets(nil, states); len(got) != 0 {
		t.Fatalf("empty input: got %v", got)
	}
}
