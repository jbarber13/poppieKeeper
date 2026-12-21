// Package config reads the keeper's environment once: only endpoints and
// secrets live there (everything else is in the embedded profile). Secret
// variables are unset after reading.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// Config is the process environment.
type Config struct {
	Profile string // POPPIE_PROFILE
	// RPCURLs are the read endpoints (secrets: they carry API keys):
	// POPPIE_RPC_URLS, comma separated, or the single POPPIE_RPC_URL.
	RPCURLs []string
	// LogRPCURL is the eth_getLogs endpoint, POPPIE_LOG_RPC_URL (secret;
	// "": the first read endpoint).
	LogRPCURL  string
	StateDir   string // POPPIE_STATE_DIR, default /data
	PrivateKey string // KEEPER_PRIVATE_KEY (secret)
	KMSKeyName string // POPPIE_KMS_KEY_NAME
	// Data Streams credentials (secrets).
	StreamsUser   string // STREAMS_USER_ID
	StreamsSecret string // STREAMS_SECRET
	// Alpaca market data credentials (secrets): the D11 second source.
	AlpacaKey    string // ALPACA_KEY
	AlpacaSecret string // ALPACA_SECRET
	Discord      string // POPPIE_DISCORD_WEBHOOK (secret)
	Listen       string // POPPIE_LISTEN, default :8080
	LogLevel     slog.Level
}

// secrets are unset once read.
var secrets = []string{"POPPIE_RPC_URL", "POPPIE_RPC_URLS", "POPPIE_LOG_RPC_URL", "KEEPER_PRIVATE_KEY", "STREAMS_USER_ID", "STREAMS_SECRET", "ALPACA_KEY", "ALPACA_SECRET", "POPPIE_DISCORD_WEBHOOK"}

// Load reads the environment through getenv and unsets the secrets through
// unsetenv (os.Getenv, os.Unsetenv in main).
func Load(getenv func(string) string, unsetenv func(string) error) (*Config, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	c := &Config{
		Profile: get("POPPIE_PROFILE", ""), LogRPCURL: get("POPPIE_LOG_RPC_URL", ""), StateDir: get("POPPIE_STATE_DIR", "/data"),
		PrivateKey: get("KEEPER_PRIVATE_KEY", ""), KMSKeyName: get("POPPIE_KMS_KEY_NAME", ""),
		StreamsUser: get("STREAMS_USER_ID", ""), StreamsSecret: get("STREAMS_SECRET", ""),
		AlpacaKey: get("ALPACA_KEY", ""), AlpacaSecret: get("ALPACA_SECRET", ""),
		Discord: get("POPPIE_DISCORD_WEBHOOK", ""), Listen: get("POPPIE_LISTEN", ":8080"),
	}
	one, many := get("POPPIE_RPC_URL", ""), get("POPPIE_RPC_URLS", "")
	for _, k := range secrets {
		if err := unsetenv(k); err != nil {
			return nil, fmt.Errorf("unset %s: %w", k, err)
		}
	}
	switch {
	case one != "" && many != "":
		return nil, errors.New("set one of POPPIE_RPC_URL and POPPIE_RPC_URLS, not both")
	case one != "":
		c.RPCURLs = []string{one}
	case many != "":
		for _, u := range strings.Split(many, ",") {
			if u = strings.TrimSpace(u); u == "" {
				return nil, errors.New("POPPIE_RPC_URLS: empty entry")
			}
			c.RPCURLs = append(c.RPCURLs, u)
		}
	}
	if err := c.LogLevel.UnmarshalText([]byte(get("POPPIE_LOG_LEVEL", "INFO"))); err != nil {
		return nil, fmt.Errorf("POPPIE_LOG_LEVEL: %w", err)
	}
	if c.Profile == "" {
		return nil, errors.New("POPPIE_PROFILE is required")
	}
	return c, nil
}

// CheckSigner fails unless exactly one signer is configured.
func (c *Config) CheckSigner() error {
	switch {
	case c.PrivateKey != "" && c.KMSKeyName != "":
		return errors.New("set one of KEEPER_PRIVATE_KEY and POPPIE_KMS_KEY_NAME, not both")
	case c.PrivateKey == "" && c.KMSKeyName == "":
		return errors.New("a signer is required: KEEPER_PRIVATE_KEY or POPPIE_KMS_KEY_NAME")
	}
	return nil
}

// CheckRun fails unless everything `poppie run` needs is set.
func (c *Config) CheckRun() error {
	var errs []error
	if len(c.RPCURLs) == 0 {
		errs = append(errs, errors.New("POPPIE_RPC_URLS (or POPPIE_RPC_URL) is required"))
	}
	if c.StreamsUser == "" || c.StreamsSecret == "" {
		errs = append(errs, errors.New("STREAMS_USER_ID and STREAMS_SECRET are required"))
	}
	if (c.AlpacaKey == "") != (c.AlpacaSecret == "") {
		errs = append(errs, errors.New("set both ALPACA_KEY and ALPACA_SECRET, or neither"))
	}
	if err := c.CheckSigner(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
