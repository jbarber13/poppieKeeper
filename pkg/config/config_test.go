package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	// Declared defaults applied without reading the process environment.
	assert.Equal(t, "dev", c.Environment)
	assert.Equal(t, "https://hermes.pyth.network", c.HermesBaseURL)
	assert.Equal(t, "https://api.gm.ondo.finance", c.OndoAPIURL)
	assert.Equal(t, AllSessions, c.Sessions)
	assert.Equal(t, 3, c.PushMaxAttempts)
	assert.Empty(t, c.Chain, "chain has no default")
}

func TestValidate(t *testing.T) {
	valid := func() Config {
		c := DefaultConfig()
		c.Chain = "bsc"
		c.OndoAPIKeySecretName = "poppie-ondo-api-key"
		c.ChainlinkUserSecretName = "poppie-chainlink-username"
		c.ChainlinkPasswordSecretName = "poppie-chainlink-password"
		return c
	}

	t.Run("ok", func(t *testing.T) {
		c := valid()
		require.NoError(t, c.Validate())
	})

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantMsg string
	}{
		{"missing chain", func(c *Config) { c.Chain = "" }, "POPPIE_CHAIN"},
		{"bad session", func(c *Config) { c.SessionNames = []string{"reg", "afterhours"} }, "unknown session"},
		{"missing reg session", func(c *Config) { c.SessionNames = []string{"on"} }, "reg session"},
		{"zero freshness", func(c *Config) { c.FeedFreshness = 0 }, "feed freshness"},
		{"zero attempts", func(c *Config) { c.PushMaxAttempts = 0 }, "attempts"},
		{"zero mid staleness", func(c *Config) { c.MidStalenessOn = 0 }, "POPPIE_MID_STALENESS_ON"},
		{"zero open grace", func(c *Config) { c.RegularOpenGrace = 0 }, "POPPIE_REGULAR_OPEN_GRACE"},
		{"spread as percent", func(c *Config) { c.MaxSpreadReg = 1 }, "POPPIE_MAX_SPREAD_REG"},
		{"zero spread", func(c *Config) { c.MaxSpreadExt = 0 }, "POPPIE_MAX_SPREAD_EXT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := valid()
			tt.mutate(&c)
			err := c.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
		})
	}
}

func TestValidatePopulatesSessions(t *testing.T) {
	c := DefaultConfig()
	c.Chain = "bsc"
	c.OndoAPIKeySecretName = "poppie-ondo-api-key"
	c.ChainlinkUserSecretName = "poppie-chainlink-username"
	c.ChainlinkPasswordSecretName = "poppie-chainlink-password"
	c.SessionNames = []string{"reg", "on", "reg"}
	require.NoError(t, c.Validate())
	assert.Equal(t, []Session{SessionReg, SessionOn}, c.Sessions, "deduplicated and typed")
}

func TestParseSessions(t *testing.T) {
	got, err := ParseSessions([]string{"reg", "pre", "post", "on", "reg"})
	require.NoError(t, err)
	assert.Equal(t, AllSessions, got)

	_, err = ParseSessions([]string{"reg", "afterhours"})
	require.Error(t, err)

	_, err = ParseSessions([]string{"on"})
	require.Error(t, err, "reg must always be enabled")
}
