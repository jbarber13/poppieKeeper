// Package config is poppie's RUNTIME configuration — and only that. Every
// field is a deployment concern parsed from environment variables: which
// environment/chain to run, which GCP project, operational tuning.
//
// Constant financial configuration (oracle targets, assets, feed ids,
// multipliers) is compiled-in code and lives in pkg/chains; it is resolved
// for an invocation by chains.Resolve using this Config.
package config

import (
	"fmt"
	"time"

	env "github.com/caarlos0/env/v11"
)

// Session identifies a Pyth equity trading session. Which sessions are
// enabled is a runtime choice; which feeds an asset has per session is
// constant data (chains.SessionFeeds).
type Session string

const (
	SessionReg  Session = "reg"  // regular hours 09:30-16:00 ET
	SessionPre  Session = "pre"  // pre-market 04:00-09:30 ET
	SessionPost Session = "post" // after hours 16:00-20:00 ET
	SessionOn   Session = "on"   // overnight 20:00-04:00 ET
)

// AllSessions is the canonical ordering used for iteration.
var AllSessions = []Session{SessionReg, SessionPre, SessionPost, SessionOn}

// Config is the runtime configuration for one invocation. Tests construct
// it directly (start from DefaultConfig) — no env vars required.
type Config struct {
	// Environment selects the compiled-in oracle-target registry in
	// pkg/chains: "dev" or "prod". Defaults to dev so a deployment can
	// never reach prod targets by omission.
	Environment string `env:"POPPIE_ENV" envDefault:"dev"`

	// Chain selects the chain within the environment's registry.
	Chain string `env:"POPPIE_CHAIN"`

	// OracleAddress overrides the compiled-in oracle address. Used by
	// test deployments pointing at their own oracle.
	OracleAddress string `env:"POPPIE_ORACLE_ADDRESS"`

	// Manifest is the path of the deployment manifest (pkg/manifest). When
	// set, the oracle address comes from it and the v2 keeper checks the
	// chain against it at launch.
	Manifest string `env:"POPPIE_MANIFEST"`

	// HermesBaseURL is the Pyth Hermes endpoint.
	HermesBaseURL string `env:"POPPIE_HERMES_URL" envDefault:"https://hermes.pyth.network"`

	// HermesAPIKeySecretName optionally names a secret holding the Hermes
	// bearer token. Empty disables auth.
	HermesAPIKeySecretName string `env:"POPPIE_HERMES_API_KEY_SECRET"`

	// SessionNames are the enabled trading sessions (reg, pre, post, on).
	// Parsed into Sessions by Validate.
	SessionNames []string `env:"POPPIE_SESSIONS" envDefault:"reg,pre,post,on"`

	// Sessions is the typed form of SessionNames, populated by Validate.
	Sessions []Session `env:"-"`

	// FeedFreshness is the maximum age of a price report (Data Streams
	// observationsTimestamp, Pyth publish_time) for it to count as live.
	// A Data Streams report can be fresh while its mid is frozen: the v2
	// keeper also checks the mid's own age (MidStaleness*).
	FeedFreshness time.Duration `env:"POPPIE_FEED_FRESHNESS" envDefault:"10m"`

	// MidStaleness* is the max age of a Data Streams mid price (v11
	// lastSeenTimestampNs, v8 lastUpdateTimestamp) per session; older is
	// skipped as mid_stale (Chainlink 24/5 guide). Placeholders until
	// POP-43 sets them.
	MidStalenessReg time.Duration `env:"POPPIE_MID_STALENESS_REG" envDefault:"5m"`
	MidStalenessExt time.Duration `env:"POPPIE_MID_STALENESS_EXT" envDefault:"15m"`
	MidStalenessOn  time.Duration `env:"POPPIE_MID_STALENESS_ON" envDefault:"15m"`

	// MaxSpread* is the max Data Streams (ask - bid) / mid per session,
	// as a fraction (0.01 = 1%); wider is skipped as wide_spread. Not
	// applied when bid or ask is zero. Placeholders until POP-43.
	MaxSpreadReg float64 `env:"POPPIE_MAX_SPREAD_REG" envDefault:"0.01"`
	MaxSpreadExt float64 `env:"POPPIE_MAX_SPREAD_EXT" envDefault:"0.03"`
	MaxSpreadOn  float64 `env:"POPPIE_MAX_SPREAD_ON" envDefault:"0.05"`

	// RegularOpenGrace is how long after 09:30 ET a regular-hours mid
	// that predates the open is a planned skip (regular_open_pending)
	// rather than mid_stale: Chainlink's regular feed can carry the
	// previous close for seconds to minutes after the open.
	RegularOpenGrace time.Duration `env:"POPPIE_REGULAR_OPEN_GRACE" envDefault:"10m"`

	// OndoAPIURL is the Ondo Global Markets API base URL (multiplier
	// primary source).
	OndoAPIURL string `env:"POPPIE_ONDO_API_URL" envDefault:"https://api.gm.ondo.finance"`

	// OndoAPIKeySecretName names a secret holding the Ondo GM API key
	// (x-api-key). Empty disables the API source; multipliers then come
	// solely from the on-chain SyntheticSharesOracle.
	OndoAPIKeySecretName string `env:"POPPIE_ONDO_API_KEY_SECRET"`

	// KMSKeyName is the full GCP KMS key version resource name. Required
	// by the GCP KMS signer module only.
	KMSKeyName string `env:"POPPIE_KMS_KEY_NAME"`

	// KMSEndpoint overrides the GCP KMS endpoint (host:port) and disables
	// auth and TLS. Local emulator only (cmd/kms-emu); empty in every
	// deployed environment.
	KMSEndpoint string `env:"POPPIE_KMS_ENDPOINT"`

	// KMSSignTimeout bounds one KMS signature, client retries included
	// (KEEP-9). Without it a sustained KMS outage blocks each sign for
	// the client's 60 s default and eats the run budget.
	KMSSignTimeout time.Duration `env:"POPPIE_KMS_SIGN_TIMEOUT" envDefault:"15s"`

	// AuthorityKMSKeyName is the GCP KMS key version that signs keeper
	// account authorisations (signer.AuthoritySigner, POP-110). Required by
	// the GCP KMS authority module only; not wired into push yet.
	AuthorityKMSKeyName string `env:"POPPIE_AUTHORITY_KMS_KEY_NAME"`
	// AuthorityAlgorithm is the expected scheme of the authority key:
	// "secp256k1" or "ml-dsa-44". The signer refuses a key of another type.
	AuthorityAlgorithm string `env:"POPPIE_AUTHORITY_ALG" envDefault:"ml-dsa-44"`

	// GCPProject hosts Secret Manager secrets. Required by the GCP
	// secrets module only.
	GCPProject string `env:"POPPIE_GCP_PROJECT"`

	// OpsBucket is the GCS bucket holding the per-chain halt latch
	// (production). Empty + empty HaltDir disables the latch.
	OpsBucket string `env:"POPPIE_OPS_BUCKET"`

	// HaltDir is a local directory for the halt latch (development).
	HaltDir string `env:"POPPIE_HALT_DIR"`

	// HaltFailureStreak is the number of consecutive failed push runs
	// that trips the halt latch. <=0 disables streak tripping.
	HaltFailureStreak int `env:"POPPIE_HALT_FAILURE_STREAK" envDefault:"3"`

	// RunTimeout bounds one invocation's work. Entry points wrap the root
	// context with this timeout so external calls, retries, and receipt
	// polling can terminate gracefully before the platform kills the process.
	RunTimeout time.Duration `env:"POPPIE_RUN_TIMEOUT" envDefault:"110s"`

	// PushMaxAttempts bounds in-process retries of the push flow.
	PushMaxAttempts int `env:"POPPIE_PUSH_MAX_ATTEMPTS" envDefault:"3"`

	// RetryBaseDelay is the initial retry backoff (doubles per attempt).
	RetryBaseDelay time.Duration `env:"POPPIE_RETRY_BASE_DELAY" envDefault:"2s"`

	// StaleWarnFraction of maxPriceAge at which the monitor warns.
	StaleWarnFraction float64 `env:"POPPIE_STALE_WARN_FRACTION" envDefault:"0.8"`

	// BreakerWarnFraction of the breaker threshold at which the monitor
	// warns.
	BreakerWarnFraction float64 `env:"POPPIE_BREAKER_WARN_FRACTION" envDefault:"0.7"`

	// ChainlinkBaseURL is the Chainlink Data Streams API base URL.
	ChainlinkBaseURL string `env:"POPPIE_CHAINLINK_BASE_URL" envDefault:"https://api.dataengine.chain.link"`

	// ChainlinkUserSecretName names a GCP secret (poppie-chainlink-username)
	// holding the Chainlink Data Streams username UUID.
	ChainlinkUserSecretName string `env:"POPPIE_CHAINLINK_USER_SECRET"`

	// ChainlinkPasswordSecretName names a GCP secret (poppie-chainlink-password)
	// holding the Chainlink Data Streams HMAC signing password.
	ChainlinkPasswordSecretName string `env:"POPPIE_CHAINLINK_PASSWORD_SECRET"`

	// ChainlinkAPIKeySecretName names a GCP secret (poppie-chainlink-apikey)
	// holding the Chainlink Data Streams API key UUID.
	ChainlinkAPIKeySecretName string `env:"POPPIE_CHAINLINK_APIKEY_SECRET"`

	// PolygonAPIKeySecretName names a secret holding the Polygon/Massive
	// API key for sanity-check price comparison. Empty disables the source.
	PolygonAPIKeySecretName string `env:"POPPIE_POLYGON_API_KEY_SECRET"`

	// AlphaVantageAPIKeySecretName names a secret holding the Alpha
	// Vantage API key for sanity-check price comparison. Empty disables.
	AlphaVantageAPIKeySecretName string `env:"POPPIE_ALPHAVANTAGE_API_KEY_SECRET"`

	// SanityThresholdPct is the maximum percentage deviation between our
	// price and a reference source before logging an error. Default 15%.
	SanityThresholdPct float64 `env:"POPPIE_SANITY_THRESHOLD_PCT" envDefault:"15"`

	// --- v2 pipeline (pkg/pushv2) ---

	// XStocksAPIURL is Backed's public xStocks API base URL.
	XStocksAPIURL string `env:"POPPIE_XSTOCKS_API_URL" envDefault:"https://api.xstocks.fi"`
	// XStocksNetwork is Backed's network name for this chain.
	XStocksNetwork string `env:"POPPIE_XSTOCKS_NETWORK" envDefault:"Arbitrum"`
	// AlphaVantageURL and PolygonURL override vendor base URLs (fakes).
	AlphaVantageURL string `env:"POPPIE_ALPHAVANTAGE_URL"`
	PolygonURL      string `env:"POPPIE_POLYGON_URL"`
	// StatePath is the v2 per-name state file. Defaults to
	// <POPPIE_HALT_DIR>/state-<chain>.json.
	StatePath string `env:"POPPIE_STATE_PATH"`
	// CorpActionsFile is the reviewed corporate-action calendar (JSON).
	CorpActionsFile string `env:"POPPIE_CORP_ACTIONS_FILE"`
	// SequencerGrace is how long after an L2 sequencer restart the keeper
	// waits before pushing, so users can act before liquidations resume.
	SequencerGrace time.Duration `env:"POPPIE_SEQUENCER_GRACE" envDefault:"20m"`
	// FetchConcurrency bounds in-flight Data Streams and issuer API calls.
	FetchConcurrency int `env:"POPPIE_FETCH_CONCURRENCY" envDefault:"8"`
	// SkipPageStreak pages when a name is skipped this many consecutive
	// runs during a priced session.
	SkipPageStreak int `env:"POPPIE_SKIP_PAGE_STREAK" envDefault:"2"`

	// --- dev-only rehearsal overrides (refused outside POPPIE_ENV=dev) ---

	// DevRealityAssets adds Reality rTokens to a dev chain's asset list,
	// for rehearsals on a fork where the token only exists after the fork
	// (e.g. a token created through Reality's own factory on a Tenderly
	// VNet). Comma-separated SYMBOL:TICKER:ADDRESS; feeds are copied from
	// a compiled-in asset with the same ticker.
	DevRealityAssets string `env:"POPPIE_DEV_REALITY_ASSETS"`
	// DevRealityStartBlock overrides the Reality registry scan start block
	// (the fork block on a rehearsal fork).
	DevRealityStartBlock uint64 `env:"POPPIE_DEV_REALITY_START_BLOCK"`

	// RealityScanChunk is the block range per eth_getLogs in the Reality
	// registry scan (0: 10,000). Raise it on an RPC that allows wide ranges
	// so a fresh book (125-day lookback) catches up in fewer runs.
	RealityScanChunk uint64 `env:"POPPIE_REALITY_SCAN_CHUNK"`
	// RealityScanMaxBlocks caps the blocks scanned per run (0: 2,000,000).
	RealityScanMaxBlocks uint64 `env:"POPPIE_REALITY_SCAN_MAX_BLOCKS"`
}

// Load parses the process environment into a validated Config.
func Load() (*Config, error) {
	var c Config
	if err := env.Parse(&c); err != nil {
		return nil, fmt.Errorf("parse environment: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// DefaultConfig returns a Config populated with the declared defaults
// only, ignoring the process environment entirely. Tests start from this
// and set the fields they care about.
func DefaultConfig() Config {
	var c Config
	// An explicit empty environment applies envDefault tags only.
	_ = env.ParseWithOptions(&c, env.Options{Environment: map[string]string{}})
	c.Sessions, _ = ParseSessions(c.SessionNames)
	return c
}

// Validate checks the runtime layer and populates the typed Sessions.
// Oracle-target validation happens in chains.Resolve.
func (c *Config) Validate() error {
	if c.Chain == "" {
		return fmt.Errorf("chain is required (POPPIE_CHAIN)")
	}
	sessions, err := ParseSessions(c.SessionNames)
	if err != nil {
		return err
	}
	c.Sessions = sessions
	if c.FeedFreshness <= 0 {
		return fmt.Errorf("feed freshness must be positive")
	}
	if err := c.validateDataStreams(); err != nil {
		return err
	}
	if c.PushMaxAttempts < 1 {
		return fmt.Errorf("push max attempts must be >= 1")
	}
	if c.RunTimeout <= 0 {
		return fmt.Errorf("run timeout must be positive")
	}
	return nil
}

// validateDataStreams checks the Data Streams input checks (POP-108).
func (c *Config) validateDataStreams() error {
	for name, d := range map[string]time.Duration{
		"POPPIE_MID_STALENESS_REG": c.MidStalenessReg, "POPPIE_MID_STALENESS_EXT": c.MidStalenessExt,
		"POPPIE_MID_STALENESS_ON": c.MidStalenessOn, "POPPIE_REGULAR_OPEN_GRACE": c.RegularOpenGrace,
	} {
		if d <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	for name, v := range map[string]float64{
		"POPPIE_MAX_SPREAD_REG": c.MaxSpreadReg, "POPPIE_MAX_SPREAD_EXT": c.MaxSpreadExt, "POPPIE_MAX_SPREAD_ON": c.MaxSpreadOn,
	} {
		if v <= 0 || v >= 1 {
			return fmt.Errorf("%s must be between 0 and 1 (a fraction: 0.01 = 1%%)", name)
		}
	}
	return nil
}

// DataStreamsPolicy is the Data Streams input-check policy for
// chainlink.Select, built from this config.
func (c *Config) DataStreamsPolicy() DataStreamsPolicy {
	return DataStreamsPolicy{
		ReportMaxAge: c.FeedFreshness,
		MidMaxAge:    [3]time.Duration{c.MidStalenessReg, c.MidStalenessExt, c.MidStalenessOn},
		MaxSpread:    [3]float64{c.MaxSpreadReg, c.MaxSpreadExt, c.MaxSpreadOn},
		OpenGrace:    c.RegularOpenGrace,
	}
}

// DataStreamsPolicy carries the Data Streams checks without importing
// pkg/chainlink (which imports this package). Index 0 regular, 1
// extended, 2 overnight.
type DataStreamsPolicy struct {
	ReportMaxAge time.Duration
	MidMaxAge    [3]time.Duration
	MaxSpread    [3]float64
	OpenGrace    time.Duration
}

// ParseSessions validates session names. Reg must always be enabled — it
// is the canonical session and every asset has a reg feed.
func ParseSessions(raw []string) ([]Session, error) {
	seen := map[Session]bool{}
	var out []Session
	for _, r := range raw {
		s := Session(r)
		switch s {
		case SessionReg, SessionPre, SessionPost, SessionOn:
		default:
			return nil, fmt.Errorf("unknown session %q (valid: reg, pre, post, on)", r)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if !seen[SessionReg] {
		return nil, fmt.Errorf("the reg session must be enabled")
	}
	return out, nil
}
