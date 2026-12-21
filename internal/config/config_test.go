package config

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

type env map[string]string

func (e env) get(k string) string { return e[k] }
func (e env) unset(k string) error {
	delete(e, k)
	return nil
}

func TestLoadReadsOnceAndUnsetsSecrets(t *testing.T) {
	e := env{"POPPIE_PROFILE": "arbitrum-c", "POPPIE_RPC_URL": "https://rpc/key", "KEEPER_PRIVATE_KEY": "0xabc",
		"STREAMS_USER_ID": "u", "STREAMS_SECRET": "s", "ALPACA_KEY": "ak", "ALPACA_SECRET": "as", "POPPIE_DISCORD_WEBHOOK": "https://discord/hook", "POPPIE_LOG_LEVEL": "debug"}
	c, err := Load(e.get, e.unset)
	require.NoError(t, err)
	require.Equal(t, &Config{Profile: "arbitrum-c", RPCURL: "https://rpc/key", StateDir: "/data", PrivateKey: "0xabc",
		StreamsUser: "u", StreamsSecret: "s", AlpacaKey: "ak", AlpacaSecret: "as", Discord: "https://discord/hook", Listen: ":8080", LogLevel: slog.LevelDebug}, c)
	require.Equal(t, env{"POPPIE_PROFILE": "arbitrum-c", "POPPIE_LOG_LEVEL": "debug"}, e, "secrets are unset")
	require.NoError(t, c.CheckRun())
}

func TestLoadAndChecksRefuse(t *testing.T) {
	_, err := Load(env{}.get, env{}.unset)
	require.ErrorContains(t, err, "POPPIE_PROFILE is required")
	_, err = Load(env{"POPPIE_PROFILE": "x", "POPPIE_LOG_LEVEL": "loud"}.get, env{}.unset)
	require.ErrorContains(t, err, "POPPIE_LOG_LEVEL")

	c := &Config{Profile: "x"}
	err = c.CheckRun()
	require.ErrorContains(t, err, "POPPIE_RPC_URL is required")
	require.ErrorContains(t, err, "STREAMS_USER_ID and STREAMS_SECRET are required")
	require.ErrorContains(t, err, "a signer is required")
	require.NotContains(t, err.Error(), "ALPACA", "no second source is not a config error (the keeper fails closed)")
	c.PrivateKey, c.KMSKeyName = "k", "projects/p"
	require.ErrorContains(t, c.CheckSigner(), "not both")
	c = &Config{RPCURL: "r", StreamsUser: "u", StreamsSecret: "s", PrivateKey: "k", AlpacaKey: "ak"}
	require.EqualError(t, c.CheckRun(), "set both ALPACA_KEY and ALPACA_SECRET, or neither")
}
