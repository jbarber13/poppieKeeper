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
	Profile    string // POPPIE_PROFILE
	RPCURL     string // POPPIE_RPC_URL (secret: carries the API key)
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
var secrets = []string{"POPPIE_RPC_URL", "KEEPER_PRIVATE_KEY", "STREAMS_USER_ID", "STREAMS_SECRET", "ALPACA_KEY", "ALPACA_SECRET", "POPPIE_DISCORD_WEBHOOK"}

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
		Profile: get("POPPIE_PROFILE", ""), RPCURL: get("POPPIE_RPC_URL", ""), StateDir: get("POPPIE_STATE_DIR", "/data"),
		PrivateKey: get("KEEPER_PRIVATE_KEY", ""), KMSKeyName: get("POPPIE_KMS_KEY_NAME", ""),
		StreamsUser: get("STREAMS_USER_ID", ""), StreamsSecret: get("STREAMS_SECRET", ""),
		AlpacaKey: get("ALPACA_KEY", ""), AlpacaSecret: get("ALPACA_SECRET", ""),
		Discord: get("POPPIE_DISCORD_WEBHOOK", ""), Listen: get("POPPIE_LISTEN", ":8080"),
	}
	for _, k := range secrets {
		if err := unsetenv(k); err != nil {
			return nil, fmt.Errorf("unset %s: %w", k, err)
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
	if c.RPCURL == "" {
		errs = append(errs, errors.New("POPPIE_RPC_URL is required"))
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
