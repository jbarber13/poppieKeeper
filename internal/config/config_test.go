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
	require.Equal(t, &Config{Profile: "arbitrum-c", RPCURLs: []string{"https://rpc/key"}, StateDir: "/data", PrivateKey: "0xabc",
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
	require.ErrorContains(t, err, "POPPIE_RPC_URLS (or POPPIE_RPC_URL) is required")
	require.ErrorContains(t, err, "STREAMS_USER_ID and STREAMS_SECRET are required")
	require.ErrorContains(t, err, "a signer is required")
	require.NotContains(t, err.Error(), "ALPACA", "no second source is not a config error (the keeper fails closed)")
	c.PrivateKey, c.KMSKeyName = "k", "projects/p"
	require.ErrorContains(t, c.CheckSigner(), "not both")
	c = &Config{RPCURLs: []string{"r"}, StreamsUser: "u", StreamsSecret: "s", PrivateKey: "k", AlpacaKey: "ak"}
	require.EqualError(t, c.CheckRun(), "set both ALPACA_KEY and ALPACA_SECRET, or neither")
}

func TestLoadRPCEndpoints(t *testing.T) {
	e := env{"POPPIE_PROFILE": "p", "POPPIE_RPC_URLS": "https://a/k1, https://b ,https://c/k3", "POPPIE_LOG_RPC_URL": "https://logs"}
	c, err := Load(e.get, e.unset)
	require.NoError(t, err)
	require.Equal(t, []string{"https://a/k1", "https://b", "https://c/k3"}, c.RPCURLs)
	require.Equal(t, "https://logs", c.LogRPCURL)
	require.Equal(t, env{"POPPIE_PROFILE": "p"}, e, "endpoints are secrets")

	_, err = Load(env{"POPPIE_PROFILE": "p", "POPPIE_RPC_URL": "https://a", "POPPIE_RPC_URLS": "https://b"}.get, env{}.unset)
	require.EqualError(t, err, "set one of POPPIE_RPC_URL and POPPIE_RPC_URLS, not both")
	_, err = Load(env{"POPPIE_PROFILE": "p", "POPPIE_RPC_URLS": "https://a,,https://b"}.get, env{}.unset)
	require.EqualError(t, err, "POPPIE_RPC_URLS: empty entry")
}
