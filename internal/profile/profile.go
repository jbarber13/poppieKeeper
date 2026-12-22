// Package profile is the embedded per-deployment configuration: addresses,
// assets with their Data Streams feeds, and every threshold.
package profile

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

//go:embed profiles/*.json
var files embed.FS

// Tier is the deployment tier.
type Tier string

const (
	TierTest       Tier = "test"
	TierProduction Tier = "production"
)

// IssuerReality is the only issuer type today.
const IssuerReality = "reality"

// Profile is one deployment.
type Profile struct {
	Name           string         `json:"name"`
	Tier           Tier           `json:"tier"`
	ChainID        uint64         `json:"chain_id"`
	Oracle         common.Address `json:"oracle"`
	ExpectedKeeper common.Address `json:"expected_keeper"`
	// StandbyKeepers may sign instead of ExpectedKeeper once the oracle's
	// keeper() is one of them (failover, K-59B).
	StandbyKeepers []common.Address `json:"standby_keepers,omitempty"`
	SequencerFeed  common.Address   `json:"sequencer_feed"`
	Multicall      common.Address   `json:"multicall"`
	// MulticallMaxCalls caps calls per aggregate3.
	MulticallMaxCalls int         `json:"multicall_max_calls"`
	Cadence           Duration    `json:"cadence"`
	Keeper            Keeper      `json:"keeper"`
	Sender            Sender      `json:"sender"`
	Follower          Follower    `json:"follower"`
	DataStreams       DataStreams `json:"data_streams"`
	StockGate         StockGate   `json:"stock_gate"`
	Reality           Reality     `json:"reality"`
	D21               D21         `json:"d21"`
	State             StateStore  `json:"state"`
	Assets            []Asset     `json:"assets"`

	// SHA256 of the embedded file (hex), set by Load.
	SHA256 string `json:"-"`
}

// Keeper holds run-level thresholds.
type Keeper struct {
	RunTimeout        Duration `json:"run_timeout"`
	SkipPageStreak    int      `json:"skip_page_streak"`
	HaltFailureStreak int      `json:"halt_failure_streak"`
	SequencerGrace    Duration `json:"sequencer_grace"`
	// MaxHeadLag: the pinned head's timestamp may trail wall clock by at most this.
	MaxHeadLag Duration `json:"max_head_lag"`
	// MaxFutureSkew: reports and quotes dated further ahead of now are rejected.
	MaxFutureSkew   Duration `json:"max_future_skew"`
	BalanceFloorWei Wei      `json:"balance_floor_wei"`
	BalanceWarnWei  Wei      `json:"balance_warn_wei"`
}

// Sender holds transaction limits.
type Sender struct {
	GasBufferBps      uint64   `json:"gas_buffer_bps"`
	GasLimitBufferBps uint64   `json:"gas_limit_buffer_bps"`
	MaxFeePerGasWei   Wei      `json:"max_fee_per_gas_wei"`
	MaxGasLimit       uint64   `json:"max_gas_limit"`
	MaxBatch          int      `json:"max_batch"`
	ConfirmTimeout    Duration `json:"confirm_timeout"`
	SignTimeout       Duration `json:"sign_timeout"`
}

// Follower holds the chain view: how deep a block must be before the keeper
// reads at it or follows its logs, and where log following starts.
type Follower struct {
	// PinDepth: reads and logs stop at head minus this many blocks.
	PinDepth uint64 `json:"pin_depth"`
	// StartBlock: where following starts with no cursor (0: the safe block
	// minus InitialLookbackBlocks).
	StartBlock            uint64 `json:"start_block"`
	InitialLookbackBlocks uint64 `json:"initial_lookback_blocks"`
	// MaxRangeBlocks is the widest eth_getLogs range tried; it halves on a
	// range-limit error.
	MaxRangeBlocks uint64 `json:"max_range_blocks"`
	// ReorgDepth: how far back the follower keeps rewind points. A reorg of
	// the cursor block rewinds to the newest point still canonical and
	// rescans; one deeper than this halts.
	ReorgDepth uint64 `json:"reorg_depth"`
}

// DataStreams holds the Data Streams input checks.
type DataStreams struct {
	ReportMaxAge     Duration  `json:"report_max_age"`
	MidMaxAge        Sessions  `json:"mid_max_age"`
	MaxSpread        Fractions `json:"max_spread"`
	RegularOpenGrace Duration  `json:"regular_open_grace"`
	FetchConcurrency int       `json:"fetch_concurrency"`
	// VerifierProxy is the Data Streams VerifierProxy whose Verifier holds
	// the DON signer sets reports are checked against (K-14).
	VerifierProxy common.Address `json:"verifier_proxy"`
	// UnverifiedReports turns DON signature verification off (test tier only).
	UnverifiedReports bool `json:"unverified_reports,omitempty"`
}

// Sessions is one duration per Data Streams session group.
type Sessions struct {
	Regular   Duration `json:"regular"`
	Extended  Duration `json:"extended"`
	Overnight Duration `json:"overnight"`
}

// Fractions is one fraction (0.01 = 1%) per session group.
type Fractions struct {
	Regular   float64 `json:"regular"`
	Extended  float64 `json:"extended"`
	Overnight float64 `json:"overnight"`
}

// StockGate is the second-source gate (D11) per session ("regular",
// "extended", "overnight"). A session without an entry is not priced.
//
// The profile value "off" (`"stock_gate": "off"`) turns the gate off: every
// session is priced on Data Streams alone and D11 is not enforced. Only the
// test tier may set it.
type StockGate struct {
	Off bool `json:"-"`
	// Feed is the Alpaca market data feed ("iex" when absent; "sip" needs a
	// paid plan).
	Feed     string                  `json:"feed"`
	Sessions map[string]StockSession `json:"sessions"`
}

// StockGateOff is the profile value that turns the stock gate off.
const StockGateOff = "off"

func (g StockGate) MarshalJSON() ([]byte, error) {
	if g.Off {
		return json.Marshal(StockGateOff)
	}
	type plain StockGate
	return json.Marshal(plain(g))
}

func (g *StockGate) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		if s != StockGateOff {
			return fmt.Errorf("stock_gate: %q: want %q or an object with sessions", s, StockGateOff)
		}
		*g = StockGate{Off: true}
		return nil
	}
	type plain StockGate
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	v := plain{Feed: "iex"}
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("stock_gate: %w", err)
	}
	*g = StockGate(v)
	return nil
}

// Prices reports whether the keeper prices a session: every session with
// the gate off, else the sessions the gate covers.
func (g StockGate) Prices(session string) bool {
	if g.Off {
		return true
	}
	_, ok := g.Sessions[session]
	return ok
}

// StockSession is one session's tolerance and quote age.
type StockSession struct {
	Tolerance   float64  `json:"tolerance"`
	MaxQuoteAge Duration `json:"max_quote_age"`
}

// Reality is the Reality deployment and its gate configuration.
type Reality struct {
	Registry          common.Address `json:"registry"`
	Beacon            common.Address `json:"beacon"`
	Implementation    common.Address `json:"implementation"`
	Lookahead         Duration       `json:"lookahead"`
	DividendLookahead Duration       `json:"dividend_lookahead"`
	PendingGrace      Duration       `json:"pending_grace"`
	RegimeGrace       Duration       `json:"regime_grace"`
	RatioTolerance    float64        `json:"ratio_tolerance"`
	CalendarWindow    Duration       `json:"calendar_window"`
	ExecutionWindow   Duration       `json:"execution_window"`
	PruneAfter        Duration       `json:"prune_after"`
}

// State stores.
const (
	StoreFile = "file" // POPPIE_STATE_DIR; the default
	StoreGCS  = "gcs"
)

// StateStore is where state.json and operator.log live (K-51).
type StateStore struct {
	Store  string `json:"store,omitempty"`
	Bucket string `json:"bucket,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

// D21 holds the emergency asset freeze limits.
type D21 struct {
	MaxPausesPerHour int `json:"max_pauses_per_hour"`
}

// Asset is one priced name.
type Asset struct {
	Label   string         `json:"label"`
	Symbol  string         `json:"symbol"`
	Ticker  string         `json:"ticker"`
	Address common.Address `json:"address"`
	Issuer  string         `json:"issuer"`
	Feeds   Feeds          `json:"feeds"`
}

// Feeds are an asset's Data Streams feed IDs: v11 session feeds and the v8
// all-hours feed (Alt). Any may be empty.
type Feeds struct {
	Reg string `json:"reg,omitempty"`
	Ext string `json:"ext,omitempty"`
	On  string `json:"on,omitempty"`
	Alt string `json:"alt,omitempty"`
}

// All returns the non-empty feed IDs.
func (f Feeds) All() []string {
	var out []string
	for _, id := range []string{f.Reg, f.Ext, f.On, f.Alt} {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// Duration is a time.Duration written as "30m".
type Duration struct{ time.Duration }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration: want a string like \"30m\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Wei is an amount in wei written as a decimal string.
type Wei struct{ *big.Int }

func (w Wei) MarshalJSON() ([]byte, error) {
	if w.Int == nil {
		return json.Marshal("0")
	}
	return json.Marshal(w.String())
}

func (w *Wei) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("wei: want a decimal string")
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return fmt.Errorf("wei: %q is not a decimal integer", s)
	}
	w.Int = v
	return nil
}

// Load reads and validates the embedded profile name.
func Load(name string) (*Profile, error) {
	if !profileRe.MatchString(name) {
		return nil, fmt.Errorf("profile %q: invalid name", name)
	}
	raw, err := files.ReadFile("profiles/" + name + ".json")
	if err != nil {
		return nil, fmt.Errorf("profile %q: not embedded", name)
	}
	p, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("profile %s: %w", name, err)
	}
	if p.Name != name {
		return nil, fmt.Errorf("profile %s: file names itself %q", name, p.Name)
	}
	return p, nil
}

// Parse decodes (unknown fields rejected) and validates a profile.
func Parse(raw []byte) (*Profile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	p.SHA256 = hex.EncodeToString(sum[:])
	return &p, nil
}

var (
	feedRe     = regexp.MustCompile(`^0x[0-9a-f]{64}$`)
	dataFeedRe = regexp.MustCompile(`^[a-z0-9_]+$`)
	nameRe     = regexp.MustCompile(`^[A-Za-z0-9.\-]+$`)
	profileRe  = regexp.MustCompile(`^[a-z0-9-]+$`)
	bucketRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$`)
)

// Validate checks addresses, assets, feed IDs and thresholds.
func (p *Profile) Validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	if p.Name == "" {
		bad("name is required")
	}
	if p.Tier != TierTest && p.Tier != TierProduction {
		bad("tier %q: want test or production", p.Tier)
	}
	if p.ChainID == 0 {
		bad("chain_id is required")
	}
	for f, a := range map[string]common.Address{"oracle": p.Oracle, "expected_keeper": p.ExpectedKeeper,
		"sequencer_feed": p.SequencerFeed, "multicall": p.Multicall} {
		if a == (common.Address{}) {
			bad("%s: zero address", f)
		}
	}
	for i, a := range p.StandbyKeepers {
		switch {
		case a == (common.Address{}):
			bad("standby_keepers[%d]: zero address", i)
		case a == p.ExpectedKeeper:
			bad("standby_keepers[%d]: %s is expected_keeper", i, a.Hex())
		case slices.Contains(p.StandbyKeepers[:i], a):
			bad("standby_keepers[%d]: duplicate address %s", i, a.Hex())
		}
	}
	positive := map[string]time.Duration{
		"cadence": p.Cadence.Duration, "keeper.run_timeout": p.Keeper.RunTimeout.Duration,
		"keeper.sequencer_grace": p.Keeper.SequencerGrace.Duration, "keeper.max_head_lag": p.Keeper.MaxHeadLag.Duration,
		"keeper.max_future_skew": p.Keeper.MaxFutureSkew.Duration, "sender.confirm_timeout": p.Sender.ConfirmTimeout.Duration,
		"sender.sign_timeout":         p.Sender.SignTimeout.Duration,
		"data_streams.report_max_age": p.DataStreams.ReportMaxAge.Duration, "data_streams.regular_open_grace": p.DataStreams.RegularOpenGrace.Duration,
		"data_streams.mid_max_age.regular": p.DataStreams.MidMaxAge.Regular.Duration, "data_streams.mid_max_age.extended": p.DataStreams.MidMaxAge.Extended.Duration,
		"data_streams.mid_max_age.overnight": p.DataStreams.MidMaxAge.Overnight.Duration,
	}
	for f, d := range positive {
		if d <= 0 {
			bad("%s must be positive", f)
		}
	}
	ints := map[string]int{"multicall_max_calls": p.MulticallMaxCalls, "keeper.skip_page_streak": p.Keeper.SkipPageStreak,
		"keeper.halt_failure_streak": p.Keeper.HaltFailureStreak, "sender.max_batch": p.Sender.MaxBatch,
		"data_streams.fetch_concurrency": p.DataStreams.FetchConcurrency, "d21.max_pauses_per_hour": p.D21.MaxPausesPerHour}
	for f, v := range ints {
		if v < 1 {
			bad("%s must be at least 1", f)
		}
	}
	if p.Follower.InitialLookbackBlocks == 0 || p.Follower.MaxRangeBlocks == 0 {
		bad("follower.initial_lookback_blocks and follower.max_range_blocks must be positive")
	}
	if p.Follower.ReorgDepth <= p.Follower.PinDepth {
		bad("follower.reorg_depth must exceed follower.pin_depth")
	}
	if p.Sender.MaxGasLimit == 0 {
		bad("sender.max_gas_limit must be positive")
	}
	for f, w := range map[string]Wei{"keeper.balance_floor_wei": p.Keeper.BalanceFloorWei,
		"keeper.balance_warn_wei": p.Keeper.BalanceWarnWei, "sender.max_fee_per_gas_wei": p.Sender.MaxFeePerGasWei} {
		if w.Int == nil || w.Sign() <= 0 {
			bad("%s must be positive", f)
		}
	}
	if p.Keeper.BalanceFloorWei.Int != nil && p.Keeper.BalanceWarnWei.Int != nil && p.Keeper.BalanceWarnWei.Cmp(p.Keeper.BalanceFloorWei.Int) < 0 {
		bad("keeper.balance_warn_wei must be at least keeper.balance_floor_wei")
	}
	for f, v := range map[string]float64{"data_streams.max_spread.regular": p.DataStreams.MaxSpread.Regular,
		"data_streams.max_spread.extended": p.DataStreams.MaxSpread.Extended, "data_streams.max_spread.overnight": p.DataStreams.MaxSpread.Overnight} {
		if !(v > 0 && v < 1) {
			bad("%s must be a fraction in (0, 1)", f)
		}
	}
	switch {
	case p.DataStreams.UnverifiedReports && p.Tier == TierProduction:
		bad("data_streams.unverified_reports is not allowed in the production tier (K-14)")
	case !p.DataStreams.UnverifiedReports && p.DataStreams.VerifierProxy == (common.Address{}):
		bad("data_streams.verifier_proxy: zero address (required unless unverified_reports)")
	}
	switch {
	case p.StockGate.Off && p.Tier == TierProduction:
		bad("stock_gate %q is not allowed in the production tier (D11)", StockGateOff)
	case p.StockGate.Off:
	default:
		if !dataFeedRe.MatchString(p.StockGate.Feed) {
			bad("stock_gate.feed %q: want a feed name (lowercase letters, digits, '_')", p.StockGate.Feed)
		}
		if _, ok := p.StockGate.Sessions["regular"]; !ok {
			bad("stock_gate.sessions.regular is required")
		}
	}
	for s, v := range p.StockGate.Sessions {
		if s != "regular" && s != "extended" && s != "overnight" {
			bad("stock_gate.sessions.%s: unknown session", s)
		}
		if !(v.Tolerance > 0 && v.Tolerance < 1) {
			bad("stock_gate.sessions.%s.tolerance must be a fraction in (0, 1)", s)
		}
		if v.MaxQuoteAge.Duration <= 0 {
			bad("stock_gate.sessions.%s.max_quote_age must be positive", s)
		}
	}
	switch st := p.State; st.Store {
	case "", StoreFile:
		if st.Bucket != "" || st.Prefix != "" {
			bad("state.bucket and state.prefix need state.store %q", StoreGCS)
		}
	case StoreGCS:
		if !bucketRe.MatchString(st.Bucket) {
			bad("state.bucket %q: want a GCS bucket name", st.Bucket)
		}
		if strings.HasPrefix(st.Prefix, "/") || strings.HasSuffix(st.Prefix, "/") || strings.Contains(st.Prefix, "//") {
			bad("state.prefix %q: want path segments without leading, trailing or double slashes", st.Prefix)
		}
	default:
		bad("state.store %q: want %q or %q", st.Store, StoreFile, StoreGCS)
	}
	errs = append(errs, p.validateAssets()...)
	return errors.Join(errs...)
}

func (p *Profile) validateAssets() []error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	if len(p.Assets) == 0 {
		bad("assets: none")
	}
	labels, addrs := map[string]bool{}, map[common.Address]bool{}
	reality := false
	for i, a := range p.Assets {
		at := fmt.Sprintf("assets[%d] %s", i, a.Label)
		if !nameRe.MatchString(a.Label) || !nameRe.MatchString(a.Symbol) || !nameRe.MatchString(a.Ticker) {
			bad("%s: label, symbol and ticker are required (letters, digits, '.', '-')", at)
		}
		if labels[a.Label] {
			bad("%s: duplicate label", at)
		}
		labels[a.Label] = true
		if a.Address == (common.Address{}) {
			bad("%s: zero address", at)
		}
		if addrs[a.Address] {
			bad("%s: duplicate address %s", at, a.Address.Hex())
		}
		addrs[a.Address] = true
		switch a.Issuer {
		case IssuerReality:
			reality = true
		default:
			bad("%s: unknown issuer %q", at, a.Issuer)
		}
		if len(a.Feeds.All()) == 0 {
			bad("%s: no Data Streams feed", at)
		}
		for role, id := range map[string]string{"reg": a.Feeds.Reg, "ext": a.Feeds.Ext, "on": a.Feeds.On, "alt": a.Feeds.Alt} {
			if id == "" {
				continue
			}
			want := "0x000b"
			if role == "alt" {
				want = "0x0008"
			}
			if !feedRe.MatchString(id) || !strings.HasPrefix(id, want) {
				bad("%s: feeds.%s %q: want lowercase 0x + 64 hex starting %s", at, role, id, want)
			}
		}
	}
	if reality {
		errs = append(errs, p.Reality.validate()...)
	}
	return errs
}

func (r Reality) validate() []error {
	var errs []error
	for f, a := range map[string]common.Address{"registry": r.Registry, "beacon": r.Beacon, "implementation": r.Implementation} {
		if a == (common.Address{}) {
			errs = append(errs, fmt.Errorf("reality.%s: zero address", f))
		}
	}
	for f, d := range map[string]time.Duration{"dividend_lookahead": r.DividendLookahead.Duration, "pending_grace": r.PendingGrace.Duration,
		"regime_grace": r.RegimeGrace.Duration, "calendar_window": r.CalendarWindow.Duration, "execution_window": r.ExecutionWindow.Duration,
		"prune_after": r.PruneAfter.Duration} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("reality.%s must be positive", f))
		}
	}
	if r.Lookahead.Duration < 0 {
		errs = append(errs, fmt.Errorf("reality.lookahead must not be negative"))
	}
	if r.PruneAfter.Duration <= r.ExecutionWindow.Duration {
		errs = append(errs, fmt.Errorf("reality.prune_after must exceed reality.execution_window"))
	}
	if !(r.RatioTolerance > 0 && r.RatioTolerance < 1) {
		errs = append(errs, fmt.Errorf("reality.ratio_tolerance must be a fraction in (0, 1)"))
	}
	return errs
}

// AllowsKeeper reports whether a may sign for this profile: the expected keeper or a
// standby (K-58, K-59B).
func (p *Profile) AllowsKeeper(a common.Address) bool {
	return a == p.ExpectedKeeper || slices.Contains(p.StandbyKeepers, a)
}

// Asset returns the asset with label.
func (p *Profile) Asset(label string) (Asset, bool) {
	for _, a := range p.Assets {
		if a.Label == label {
			return a, true
		}
	}
	return Asset{}, false
}
