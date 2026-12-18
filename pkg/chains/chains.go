// Package chains holds poppie's CONSTANT deployment configuration: oracle
// targets, asset lists, Pyth feed ids, and multiplier sources. This is
// financial configuration — it is compiled-in code, changed only through
// review and a rebuild, never at runtime. Runtime configuration lives in
// pkg/config; Resolve binds the two for one invocation.
package chains

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/manifest"
)

// Module provides the resolved Chain for this invocation.
var Module = fx.Module("chains",
	fx.Provide(Resolve),
)

// PriceSourceType selects which oracle provides prices for an asset.
type PriceSourceType string

const (
	// PriceSourceChainlink uses Chainlink Data Streams.
	PriceSourceChainlink PriceSourceType = "chainlink"
	// PriceSourcePyth uses Pyth Hermes.
	PriceSourcePyth PriceSourceType = "pyth"
)

// MultiplierType selects how the per-asset shares multiplier is sourced.
type MultiplierType string

const (
	// MultiplierFixed uses a compiled-in constant (18 decimals).
	MultiplierFixed MultiplierType = "fixed"
	// MultiplierOndoGM resolves the Ondo GM shares multiplier (API
	// primary, on-chain SyntheticSharesOracle getSValue(address)
	// fallback), 18 decimals.
	MultiplierOndoGM MultiplierType = "ondoGM"
)

// Pipeline selects the push pipeline for a chain.
type Pipeline string

const (
	// PipelineV1 is the BSC keeper (pkg/push).
	PipelineV1 Pipeline = ""
	// PipelineV2 is the multi-issuer keeper with blocking gates (pkg/pushv2).
	PipelineV2 Pipeline = "v2"
)

// Multiplier describes the shares-multiplier source for one asset.
type Multiplier struct {
	Type MultiplierType
	// FixedValue is the 18-decimal multiplier for MultiplierFixed
	// (1e18 == no multiplier).
	FixedValue *uint256.Int
}

// ChainlinkSessionFeeds holds per-session Chainlink Data Streams feed IDs.
type ChainlinkSessionFeeds struct {
	Reg string // regular hours
	Ext string // extended hours (pre + post)
	On  string // overnight
	// Alt is an all-hours feed (v8 schema, e.g. EquityPrice-Timestamped)
	// used alongside or instead of the session feeds. The v2 keeper takes
	// the freshest open report across every feed the asset has.
	Alt string
}

// AllFeedIDs returns all non-empty feed IDs.
func (f ChainlinkSessionFeeds) AllFeedIDs() []string {
	var ids []string
	if f.Reg != "" {
		ids = append(ids, f.Reg)
	}
	if f.Ext != "" {
		ids = append(ids, f.Ext)
	}
	if f.On != "" {
		ids = append(ids, f.On)
	}
	if f.Alt != "" {
		ids = append(ids, f.Alt)
	}
	return ids
}

// SessionFeeds holds the per-session Pyth feed ids for one asset. Reg is
// required; the extended sessions are optional (tier-B assets are
// reg-only and intentionally go stale off-hours).
type SessionFeeds struct {
	Reg  string
	Pre  string
	Post string
	On   string
}

// Feed returns the feed id for a session ("" if not available).
func (f SessionFeeds) Feed(s config.Session) string {
	switch s {
	case config.SessionReg:
		return f.Reg
	case config.SessionPre:
		return f.Pre
	case config.SessionPost:
		return f.Post
	case config.SessionOn:
		return f.On
	default:
		return ""
	}
}

// Asset describes one asset the keeper prices.
type Asset struct {
	// Label is the human-readable name used in logs. Must equal the Ondo
	// GM primaryMarket symbol (e.g. "NVDAon") — the API multiplier source
	// matches on it.
	Label string
	// Address is the ERC-20 address on the target chain.
	Address common.Address
	// Feeds are the per-session Pyth feed ids for the underlying
	// (e.g. NVDA/USD regular + extended sessions).
	Feeds SessionFeeds
	// ChainlinkFeeds are the per-session Chainlink Data Streams feed IDs.
	// Reg is the regular hours feed, Ext is extended hours, On is overnight.
	// Empty strings mean that session is not available.
	ChainlinkFeeds ChainlinkSessionFeeds
	// Multiplier is the shares-multiplier source.
	Multiplier Multiplier
	// PriceSource selects which oracle provides prices for this asset.
	PriceSource PriceSourceType

	// v2 fields.

	// Symbol is the issuer's symbol (e.g. "AAPLx"), used for issuer APIs.
	Symbol string
	// Ticker is the underlying stock ticker (e.g. "AAPL"), used for
	// second-source quotes and the corporate-action calendar.
	Ticker string
	// Token is the issuer token behind Address when Address is a wrapper
	// (xStocks: Address is the V2 wrapper, Token the rebasing xStock).
	// Reality: the rToken itself (equal to Address).
	Token common.Address
}

// Chain describes one compiled-in deployment target.
type Chain struct {
	// Name is the canonical chain name ("ethereum", "bsc"), selected via
	// config.Chain.
	Name string
	// ChainID is the EVM chain id, verified against the RPC at startup.
	ChainID uint64
	// EIP1559 selects dynamic-fee transactions; false means legacy gas.
	EIP1559 bool
	// RPCURLSecretName is the secrets.Provider key holding the RPC URL.
	RPCURLSecretName string
	// OracleAddress is the deployed PoppieEulerOracleV2. May be zero
	// pre-deployment and supplied via config.OracleAddress.
	OracleAddress common.Address
	// SyntheticSharesOracle is Ondo's shares oracle on this chain.
	SyntheticSharesOracle common.Address
	// MulticallAddress is the Multicall3 deployment.
	MulticallAddress common.Address
	// Assets is the compiled-in asset list.
	Assets []Asset
	// GasBufferBps is added on top of estimated gas price/fee caps
	// (e.g. 2000 = +20%).
	GasBufferBps uint64
	// GasLimitBufferBps is added on top of the estimated gas limit.
	GasLimitBufferBps uint64
	// ConfirmTimeout bounds how long the writer waits for a receipt.
	ConfirmTimeout time.Duration
	// KeeperBalanceWarnWei is the monitor's low-balance warning threshold
	// (emits a warning log, does not block pushes).
	KeeperBalanceWarnWei *uint256.Int
	// KeeperBalanceMinWei is the hard minimum — preflight refuses to push
	// when the keeper balance is below this (prevents wasting gas on a tx
	// that will fail with insufficient funds mid-execution).
	KeeperBalanceMinWei *uint256.Int

	// Pipeline selects the push pipeline (v1 BSC keeper or v2).
	Pipeline Pipeline
	// SequencerUptimeFeed is Chainlink's L2 sequencer uptime feed (v2,
	// L2s only). Zero disables the sequencer gate.
	SequencerUptimeFeed common.Address
	// MaxPushBatch caps assets per keeperPushPrices transaction (v2).
	// 0 means no chunking.
	MaxPushBatch int
	// Issuers lists the issuer modules (pkg/issuers/*) that price this
	// chain's v2 assets; their compiled-in assets for the chain are added
	// by Assemble. Every v2 asset must belong to a listed issuer.
	Issuers []string
	// Manifest is the deployment manifest (POPPIE_MANIFEST), nil if none.
	// Resolve takes the oracle address from it.
	Manifest *manifest.Manifest
}

// Registry maps chain names to their deployment targets for one
// environment.
type Registry = map[string]Chain

// Registries holds every compiled-in environment, keyed by POPPIE_ENV.
var Registries = map[string]Registry{
	"dev":  Dev,
	"prod": Prod,
}

// Resolve selects and validates the Chain for a runtime Config, applying
// the oracle-address override. This is the fx provider that hands constant
// chain data to components; tests construct Chain values directly.
func Resolve(c *config.Config) (Chain, error) {
	if (c.DevRealityAssets != "" || c.DevRealityStartBlock != 0) && c.Environment != "dev" {
		return Chain{}, fmt.Errorf("POPPIE_DEV_REALITY_* are dev-only (POPPIE_ENV=%s)", c.Environment)
	}
	registry, ok := Registries[c.Environment]
	if !ok {
		return Chain{}, fmt.Errorf("unknown environment %q (valid: dev, prod)", c.Environment)
	}
	chain, ok := registry[c.Chain]
	if !ok {
		names := make([]string, 0, len(registry))
		for n := range registry {
			names = append(names, n)
		}
		sort.Strings(names)
		return Chain{}, fmt.Errorf("unknown chain %q in %s registry (compiled-in chains: %v)", c.Chain, c.Environment, names)
	}

	if c.OracleAddress != "" {
		if !common.IsHexAddress(c.OracleAddress) {
			return Chain{}, fmt.Errorf("POPPIE_ORACLE_ADDRESS %q is not a valid address", c.OracleAddress)
		}
		chain.OracleAddress = common.HexToAddress(c.OracleAddress)
	}
	if c.Manifest != "" {
		m, err := manifest.Load(c.Manifest)
		if err != nil {
			return Chain{}, err
		}
		if m.ChainID != chain.ChainID {
			return Chain{}, fmt.Errorf("manifest chain id %d, chain %s has %d", m.ChainID, chain.Name, chain.ChainID)
		}
		if chain.OracleAddress != (common.Address{}) && chain.OracleAddress != m.Oracle.Address {
			return Chain{}, fmt.Errorf("oracle address %s (POPPIE_ORACLE_ADDRESS or compiled in) differs from manifest oracle %s", chain.OracleAddress, m.Oracle.Address)
		}
		chain.OracleAddress = m.Oracle.Address
		chain.Manifest = m
	}
	chain, err := Assemble(chain)
	if err != nil {
		return Chain{}, err
	}
	for _, name := range chain.Issuers {
		if def := issuerDefs[name]; def.DevOverrides != nil {
			if err := def.DevOverrides(c, &chain); err != nil {
				return Chain{}, err
			}
		}
	}
	if err := chain.Validate(); err != nil {
		return Chain{}, err
	}
	return chain, nil
}

// Validate fails fast on any misconfiguration of a deployment target.
func (ch *Chain) Validate() error {
	if ch.ChainID == 0 {
		return fmt.Errorf("chain %s: zero chain id", ch.Name)
	}
	if ch.OracleAddress == (common.Address{}) {
		return fmt.Errorf("chain %s: oracle address not set (set in the chain registry or POPPIE_ORACLE_ADDRESS)", ch.Name)
	}
	if ch.MulticallAddress == (common.Address{}) {
		return fmt.Errorf("chain %s: multicall address not set", ch.Name)
	}
	if ch.RPCURLSecretName == "" {
		return fmt.Errorf("chain %s: rpc url secret name not set", ch.Name)
	}
	if len(ch.Assets) == 0 {
		return fmt.Errorf("chain %s: no assets configured", ch.Name)
	}
	if err := ch.validateAssets(); err != nil {
		return err
	}
	if ch.GasBufferBps == 0 {
		return fmt.Errorf("chain %s: gas buffer not set", ch.Name)
	}
	if ch.ConfirmTimeout <= 0 {
		return fmt.Errorf("chain %s: confirm timeout not set", ch.Name)
	}
	if ch.KeeperBalanceWarnWei == nil || ch.KeeperBalanceWarnWei.IsZero() {
		return fmt.Errorf("chain %s: keeper balance warn threshold not set", ch.Name)
	}
	if ch.KeeperBalanceMinWei == nil || ch.KeeperBalanceMinWei.IsZero() {
		return fmt.Errorf("chain %s: keeper balance min threshold not set", ch.Name)
	}
	return nil
}

// validateAssets checks every asset definition on a chain. Used by both
// chain validation and the compiled-config CI test (which tolerates empty
// asset lists pre-deployment).
func (ch *Chain) validateAssets() error {
	seen := map[common.Address]bool{}
	for i, a := range ch.Assets {
		if a.Label == "" {
			return fmt.Errorf("chain %s: asset %d has no label", ch.Name, i)
		}
		if a.Address == (common.Address{}) {
			return fmt.Errorf("asset %s: zero address", a.Label)
		}
		if seen[a.Address] {
			return fmt.Errorf("asset %s: duplicate address %s", a.Label, a.Address)
		}
		seen[a.Address] = true
		switch a.PriceSource {
		case PriceSourceChainlink:
			// v1 prices the regular session; v2 takes the freshest open
			// report across every feed the asset has.
			if ch.Pipeline != PipelineV2 && a.ChainlinkFeeds.Reg == "" {
				return fmt.Errorf("asset %s: chainlink regular-session feed is required", a.Label)
			}
			if len(a.ChainlinkFeeds.AllFeedIDs()) == 0 {
				return fmt.Errorf("asset %s: at least one chainlink feed is required", a.Label)
			}
		case PriceSourcePyth:
			if a.Feeds.Reg == "" {
				return fmt.Errorf("asset %s: pyth regular-session feed is required", a.Label)
			}
		default:
			return fmt.Errorf("asset %s: unknown price source %q (valid: chainlink, pyth)", a.Label, a.PriceSource)
		}
		for _, s := range config.AllSessions {
			id := a.Feeds.Feed(s)
			if id == "" {
				continue
			}
			if err := ValidateFeedID(id); err != nil {
				return fmt.Errorf("asset %s (%s session): %w", a.Label, s, err)
			}
		}
		switch a.Multiplier.Type {
		case MultiplierFixed:
			if a.Multiplier.FixedValue == nil || a.Multiplier.FixedValue.IsZero() {
				return fmt.Errorf("asset %s: fixed multiplier must be non-zero", a.Label)
			}
		case MultiplierOndoGM:
			if ch.SyntheticSharesOracle == (common.Address{}) {
				return fmt.Errorf("asset %s: ondoGM multiplier requires chain SyntheticSharesOracle", a.Label)
			}
		default:
			def, ok := issuerByType(a.Multiplier.Type)
			if !ok {
				return fmt.Errorf("asset %s: unknown multiplier type %q (issuer module not linked in?)", a.Label, a.Multiplier.Type)
			}
			if ch.Pipeline != PipelineV2 {
				return fmt.Errorf("asset %s: issuer %s requires the v2 pipeline", a.Label, def.Name)
			}
			if !ch.listsIssuer(def.Name) {
				return fmt.Errorf("asset %s: issuer %s is not listed in chain %s Issuers", a.Label, def.Name, ch.Name)
			}
			if def.ValidateAsset != nil {
				if err := def.ValidateAsset(ch, a); err != nil {
					return fmt.Errorf("asset %s: %w", a.Label, err)
				}
			}
		}
	}
	return nil
}

// ValidateFeedID checks a Pyth feed id is a 0x-prefixed 32-byte hex string.
func ValidateFeedID(id string) error {
	if len(id) != 66 || id[:2] != "0x" {
		return fmt.Errorf("pyth feed id %q must be 0x-prefixed 32-byte hex", id)
	}
	if _, err := strconv.ParseUint(id[2:18], 16, 64); err != nil {
		return fmt.Errorf("pyth feed id %q is not hex: %w", id, err)
	}
	return nil
}

// NeedsPriceSource returns true if any asset in the list uses the given source.
func NeedsPriceSource(assets []Asset, src PriceSourceType) bool {
	for _, a := range assets {
		if a.PriceSource == src {
			return true
		}
	}
	return false
}

// CollectFeedIDs returns the deduplicated feed ids for every enabled
// session of every asset, for one batched Hermes request.
func CollectFeedIDs(assets []Asset, sessions []config.Session) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range assets {
		for _, s := range sessions {
			id := a.Feeds.Feed(s)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
