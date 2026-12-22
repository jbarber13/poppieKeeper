package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedArbitrumC(t *testing.T) {
	p, err := Load("arbitrum-c")
	require.NoError(t, err)
	require.Equal(t, TierTest, p.Tier)
	require.Equal(t, uint64(42161), p.ChainID)
	require.Equal(t, common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2"), p.Oracle)
	require.Equal(t, common.HexToAddress("0xf9E5aD9959547864bD490b849D5c312C243F3064"), p.ExpectedKeeper)
	require.Equal(t, 30*time.Minute, p.Cadence.Duration)
	require.Len(t, p.Assets, 84)
	raw, err := os.ReadFile("profiles/arbitrum-c.json")
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	require.Equal(t, hex.EncodeToString(sum[:]), p.SHA256)

	a, ok := p.Asset("rAAPL")
	require.True(t, ok)
	require.Equal(t, "AAPL", a.Ticker)
	require.Equal(t, common.HexToAddress("0xaba5e0c80e9f58e391214689fb342049c0d31892"), a.Address)
	require.Len(t, a.Feeds.All(), 4)
	// Single-feed names are priced from the all-hours feed only.
	for _, l := range []string{"rAVGO", "rVTI", "rWMT", "rXOM"} {
		a, ok := p.Asset(l)
		require.True(t, ok, l)
		require.Equal(t, []string{a.Feeds.Alt}, a.Feeds.All(), l)
	}
	_, ok = p.Asset("rUSO")
	require.False(t, ok, "retired")
	require.Equal(t, StockGate{Feed: "iex", Sessions: map[string]StockSession{"regular": {Tolerance: 0.01, MaxQuoteAge: Duration{5 * time.Minute}}}},
		p.StockGate, "gate on, regular only: the IEX feed trades 08:00-17:00 ET and covers no whole other session (K-19)")
	require.Equal(t, StateStore{Store: StoreGCS, Bucket: "poppie-keeper-state", Prefix: "arbitrum-c"}, p.State)
}

// gated is a stock gate with regular and extended sessions.
func gated() StockGate {
	return StockGate{Feed: "sip", Sessions: map[string]StockSession{
		"regular":  {Tolerance: 0.02, MaxQuoteAge: Duration{5 * time.Minute}},
		"extended": {Tolerance: 0.03, MaxQuoteAge: Duration{15 * time.Minute}},
	}}
}

func TestStockGateOff(t *testing.T) {
	raw, err := os.ReadFile("profiles/arbitrum-c.json")
	require.NoError(t, err)
	committed := regexp.MustCompile(`"stock_gate": \{(?s:.*?)\n  \},`)
	require.Len(t, committed.FindAllString(string(raw), -1), 1)
	with := func(gate string) (*Profile, error) {
		return Parse([]byte(committed.ReplaceAllLiteralString(string(raw), `"stock_gate": `+gate+`,`)))
	}

	// Only the literal "off" or an object.
	_, err = with(`"on"`)
	require.ErrorContains(t, err, `want "off"`)
	_, err = with(`{"sessions": {"regular": {"tolerance": 0.02, "max_quote_age": "5m"}}, "mode": "off"}`)
	require.ErrorContains(t, err, "unknown field")
	_, err = with(`{"feed": "", "sessions": {"regular": {"tolerance": 0.02, "max_quote_age": "5m"}}}`)
	require.ErrorContains(t, err, `stock_gate.feed ""`)
	off, err := with(`"off"`)
	require.NoError(t, err)
	require.True(t, off.StockGate.Off)
	require.True(t, off.StockGate.Prices("overnight"))
	on, err := Load("arbitrum-c")
	require.NoError(t, err)
	require.True(t, on.StockGate.Prices("regular"))
	require.False(t, on.StockGate.Prices("extended"))
	require.False(t, on.StockGate.Prices("overnight"))

	// Refused in production.
	p := off
	p.Tier = TierProduction
	require.ErrorContains(t, p.Validate(), `stock_gate "off" is not allowed in the production tier`)
	p.StockGate = gated()
	require.NoError(t, p.Validate())

	// Round trip.
	for _, g := range []StockGate{{Off: true}, gated()} {
		b, err := json.Marshal(g)
		require.NoError(t, err)
		var back StockGate
		require.NoError(t, json.Unmarshal(b, &back))
		require.Equal(t, g, back)
	}
}

func TestLoadRejectsUnknownAndUnsafeNames(t *testing.T) {
	_, err := Load("nope")
	require.ErrorContains(t, err, "not embedded")
	_, err = Load("../profiles/arbitrum-c")
	require.ErrorContains(t, err, "invalid name")
}

func TestParseRejectsUnknownField(t *testing.T) {
	raw, err := os.ReadFile("profiles/arbitrum-c.json")
	require.NoError(t, err)
	bad := strings.Replace(string(raw), `"cadence"`, `"cadance": "1m", "cadence"`, 1)
	_, err = Parse([]byte(bad))
	require.ErrorContains(t, err, "unknown field")
}

func TestValidationRules(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Profile)
		want string
	}{
		{"tier", func(p *Profile) { p.Tier = "staging" }, "tier"},
		{"chain id", func(p *Profile) { p.ChainID = 0 }, "chain_id"},
		{"oracle", func(p *Profile) { p.Oracle = common.Address{} }, "oracle: zero address"},
		{"keeper", func(p *Profile) { p.ExpectedKeeper = common.Address{} }, "expected_keeper: zero address"},
		{"standby zero", func(p *Profile) { p.StandbyKeepers = []common.Address{{}} }, "standby_keepers[0]: zero address"},
		{"standby is the keeper", func(p *Profile) { p.StandbyKeepers = []common.Address{{1}, p.ExpectedKeeper} }, "standby_keepers[1]: 0xf9E5aD9959547864bD490b849D5c312C243F3064 is expected_keeper"},
		{"standby twice", func(p *Profile) { p.StandbyKeepers = []common.Address{{1}, {1}} }, "standby_keepers[1]: duplicate address"},
		{"sequencer", func(p *Profile) { p.SequencerFeed = common.Address{} }, "sequencer_feed: zero address"},
		{"multicall", func(p *Profile) { p.Multicall = common.Address{} }, "multicall: zero address"},
		{"cadence", func(p *Profile) { p.Cadence.Duration = 0 }, "cadence must be positive"},
		{"sequencer grace", func(p *Profile) { p.Keeper.SequencerGrace.Duration = -time.Minute }, "sequencer_grace"},
		{"mid age", func(p *Profile) { p.DataStreams.MidMaxAge.Overnight.Duration = 0 }, "mid_max_age.overnight"},
		{"streak", func(p *Profile) { p.Keeper.SkipPageStreak = 0 }, "skip_page_streak"},
		{"halt streak", func(p *Profile) { p.Keeper.HaltFailureStreak = 0 }, "halt_failure_streak"},
		{"batch", func(p *Profile) { p.Sender.MaxBatch = 0 }, "max_batch"},
		{"gas limit", func(p *Profile) { p.Sender.MaxGasLimit = 0 }, "max_gas_limit"},
		{"fee cap", func(p *Profile) { p.Sender.MaxFeePerGasWei = Wei{} }, "max_fee_per_gas_wei"},
		{"floor", func(p *Profile) { p.Keeper.BalanceFloorWei = Wei{big.NewInt(0)} }, "balance_floor_wei must be positive"},
		{"warn below floor", func(p *Profile) { p.Keeper.BalanceWarnWei = Wei{big.NewInt(1)} }, "balance_warn_wei must be at least"},
		{"spread", func(p *Profile) { p.DataStreams.MaxSpread.Regular = 1.5 }, "max_spread.regular"},
		{"pauses", func(p *Profile) { p.D21.MaxPausesPerHour = 0 }, "max_pauses_per_hour"},
		{"verifier proxy", func(p *Profile) { p.DataStreams.VerifierProxy = common.Address{} }, "data_streams.verifier_proxy: zero address"},
		{"unverified in production", func(p *Profile) {
			p.Tier, p.StockGate = TierProduction, gated()
			p.DataStreams.UnverifiedReports = true
		}, "unverified_reports is not allowed in the production tier"},
		{"stock regular", func(p *Profile) { p.StockGate = gated(); delete(p.StockGate.Sessions, "regular") }, "stock_gate.sessions.regular is required"},
		{"stock feed", func(p *Profile) { p.StockGate.Feed = "sip&symbols=X" }, "stock_gate.feed"},
		{"stock tolerance", func(p *Profile) {
			p.StockGate = gated()
			s := p.StockGate.Sessions["extended"]
			s.Tolerance = 0
			p.StockGate.Sessions["extended"] = s
		}, "extended.tolerance"},
		{"stock session name", func(p *Profile) {
			p.StockGate = gated()
			p.StockGate.Sessions["weekend"] = p.StockGate.Sessions["regular"]
		}, "weekend: unknown session"},
		{"no assets", func(p *Profile) { p.Assets = nil }, "assets: none"},
		{"duplicate label", func(p *Profile) { p.Assets[1].Label = p.Assets[0].Label }, "duplicate label"},
		{"duplicate address", func(p *Profile) { p.Assets[1].Address = p.Assets[0].Address }, "duplicate address"},
		{"zero asset address", func(p *Profile) { p.Assets[0].Address = common.Address{} }, "zero address"},
		{"empty ticker", func(p *Profile) { p.Assets[0].Ticker = "" }, "label, symbol and ticker"},
		{"issuer", func(p *Profile) { p.Assets[0].Issuer = "backed" }, "unknown issuer"},
		{"no feeds", func(p *Profile) { p.Assets[0].Feeds = Feeds{} }, "no Data Streams feed"},
		{"feed format", func(p *Profile) { p.Assets[0].Feeds.Reg = "0x000b12" }, "feeds.reg"},
		{"feed case", func(p *Profile) { p.Assets[0].Feeds.Reg = strings.ToUpper(p.Assets[0].Feeds.Reg) }, "feeds.reg"},
		{"v8 as session feed", func(p *Profile) { p.Assets[0].Feeds.Reg = p.Assets[0].Feeds.Alt }, "feeds.reg"},
		{"v11 as all-hours feed", func(p *Profile) { p.Assets[0].Feeds.Alt = p.Assets[0].Feeds.Ext }, "feeds.alt"},
		{"reality beacon", func(p *Profile) { p.Reality.Beacon = common.Address{} }, "reality.beacon"},
		{"reality grace", func(p *Profile) { p.Reality.PendingGrace.Duration = 0 }, "reality.pending_grace"},
		{"reality prune", func(p *Profile) { p.Reality.PruneAfter = p.Reality.ExecutionWindow }, "prune_after must exceed"},
		{"reality ratio", func(p *Profile) { p.Reality.RatioTolerance = 0 }, "ratio_tolerance"},
		{"reality lookahead", func(p *Profile) { p.Reality.Lookahead.Duration = -time.Hour }, "lookahead must not be negative"},
		{"follower range", func(p *Profile) { p.Follower.MaxRangeBlocks = 0 }, "follower.max_range_blocks"},
		{"reorg depth", func(p *Profile) { p.Follower.ReorgDepth = p.Follower.PinDepth }, "follower.reorg_depth must exceed follower.pin_depth"},
		{"state store", func(p *Profile) { p.State.Store = "s3" }, `state.store "s3"`},
		{"state bucket on file", func(p *Profile) { p.State.Store = ""; p.State.Bucket = "poppie-keeper-state" }, "state.bucket and state.prefix need"},
		{"state gcs bucket", func(p *Profile) { p.State = StateStore{Store: StoreGCS} }, `state.bucket "": want a GCS bucket name`},
		{"state gcs prefix", func(p *Profile) {
			p.State = StateStore{Store: StoreGCS, Bucket: "poppie-keeper-state", Prefix: "/prod"}
		}, `state.prefix "/prod"`},
	}
	for _, c := range cases {
		p, err := Load("arbitrum-c")
		require.NoError(t, err)
		c.mod(p)
		err = p.Validate()
		require.ErrorContains(t, err, c.want, c.name)
	}
}
