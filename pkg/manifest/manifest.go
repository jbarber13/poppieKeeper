// Package manifest reads poppieOracle's deployment manifest
// (deployments/<name>.json): the intended state of one deployment, which
// the keeper checks against the chain. It holds only the fields the keeper
// relies on. A null value means undecided: the keeper skips that check.
package manifest

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"
)

type Manifest struct {
	ChainID uint64 `json:"chainId"`
	Oracle  struct {
		Address      common.Address `json:"address"`
		MaxPriceAge  *uint64        `json:"maxPriceAge"`
		AnchorWindow *uint64        `json:"anchorWindow"`
	} `json:"oracle"`
	Roles struct {
		OracleKeeper *common.Address `json:"oracleKeeper"`
	} `json:"roles"`
	Bands map[string]Band `json:"bands"`
	Hubs  []Hub           `json:"hubs"`
}

// Band is the oracle-side risk parameters of a collateral band.
type Band struct {
	BreakerBps *uint64 `json:"breakerBps"`
	CumCapBps  *uint64 `json:"cumCapBps"`
}

type Hub struct {
	Address     common.Address `json:"address"`
	DefaultBand string         `json:"defaultBand"`
	Collateral  []Collateral   `json:"collateral"`
}

type Collateral struct {
	Symbol string `json:"symbol"`
	Ticker string `json:"ticker"`
	Issuer string `json:"issuer"`
	// Asset is the oracle's key for the name; Token is the issuer token
	// (equal for Reality).
	Asset  common.Address `json:"asset"`
	Token  common.Address `json:"token"`
	Band   string         `json:"band"`
	Seeded bool           `json:"seeded"`
	// Retired is the reason a retired name left the deployment; empty if live.
	Retired string `json:"retired"`
}

// Load reads and validates a manifest.
func Load(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	return &m, nil
}

func (m *Manifest) validate() error {
	if m.ChainID == 0 {
		return fmt.Errorf("chainId not set")
	}
	if m.Oracle.Address == (common.Address{}) {
		return fmt.Errorf("oracle.address not set")
	}
	for _, h := range m.Hubs {
		if h.Address == (common.Address{}) {
			return fmt.Errorf("hub with no address")
		}
		for _, c := range h.Collateral {
			if c.Retired != "" {
				continue
			}
			if c.Asset == (common.Address{}) || c.Token == (common.Address{}) {
				return fmt.Errorf("collateral %s: asset or token not set", c.Symbol)
			}
			if _, ok := m.Bands[c.EffectiveBand(h)]; !ok {
				return fmt.Errorf("collateral %s: band %q is not defined", c.Symbol, c.EffectiveBand(h))
			}
		}
	}
	return nil
}

// EffectiveBand is the collateral's band, or its hub's default.
func (c Collateral) EffectiveBand(h Hub) string {
	if c.Band != "" {
		return c.Band
	}
	return h.DefaultBand
}
