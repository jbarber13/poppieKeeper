package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// fileStore runs the commands against the embedded profile on the file store (the live one is on GCS).
func fileStore(t *testing.T) {
	t.Helper()
	loadProfile = func(name string) (*profile.Profile, error) {
		p, err := profile.Load(name)
		if p != nil {
			p.State = profile.StateStore{}
		}
		return p, err
	}
	t.Cleanup(func() { loadProfile = profile.Load })
}

func poppie(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), args, &out)
	return out.String(), err
}

func TestStateCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("POPPIE_PROFILE", "arbitrum-c")
	t.Setenv("POPPIE_STATE_DIR", dir)
	fileStore(t)

	_, err := poppie(t, "state", "show")
	require.ErrorIs(t, err, state.ErrMissing)
	_, err = poppie(t, "state", "init", "--operator", "ops", "--reason", "launch")
	require.ErrorContains(t, err, "--ack-bootstrap")
	_, err = poppie(t, "state", "init", "--ack-bootstrap", "--operator", "ops", "--reason", "launch")
	require.NoError(t, err)
	_, err = poppie(t, "state", "init", "--ack-bootstrap", "--operator", "ops", "--reason", "again")
	require.ErrorIs(t, err, state.ErrExists)

	out, err := poppie(t, "state", "show")
	require.NoError(t, err)
	var st state.State
	require.NoError(t, json.Unmarshal([]byte(out), &st))
	require.Equal(t, "ops", st.Init.Operator)

	// Mutations go to the operator log, never to state.json.
	before, err := os.ReadFile(filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	_, err = poppie(t, "state", "hold", "--label", "rAAPL", "--operator", "ops", "--reason", "review")
	require.NoError(t, err)
	_, err = poppie(t, "state", "calendar-add", "--ticker", "AAPL", "--type", "split", "--ex-date", "2027-01-05", "--ratio", "4",
		"--operator", "ops", "--reason", "announced")
	require.NoError(t, err)
	_, err = poppie(t, "state", "hold", "--label", "rNOPE", "--operator", "ops", "--reason", "x")
	require.ErrorContains(t, err, "not an asset of this profile")
	_, err = poppie(t, "state", "release", "--label", "rAAPL")
	require.ErrorContains(t, err, "--operator and --reason")
	after, err := os.ReadFile(filepath.Join(dir, "state.json"))
	require.NoError(t, err)
	require.Equal(t, before, after)

	ops, err := state.Open(dir, "arbitrum-c").ReadOps(0)
	require.NoError(t, err)
	require.Len(t, ops, 2)
	require.Equal(t, state.OpHold, ops[0].Op.Op)
	require.Equal(t, map[string]string{"label": "rAAPL"}, ops[0].Args)
	require.Equal(t, map[string]string{"ticker": "AAPL", "type": "split", "ex_date": "2027-01-05", "ratio": "4"}, ops[1].Args)

	_, err = poppie(t, "state", "frobnicate")
	require.ErrorAs(t, err, &usageError{})
}

func TestVersionAndUsage(t *testing.T) {
	out, err := poppie(t, "version")
	require.NoError(t, err)
	require.Equal(t, "dev\n", out)
	_, err = poppie(t)
	require.ErrorAs(t, err, &usageError{})
}

// The second-source gap goes only when the gate is on with Alpaca credentials.
func TestConfigValidateSecondSource(t *testing.T) {
	t.Setenv("POPPIE_PROFILE", "arbitrum-c")
	t.Setenv("ALPACA_KEY", "")
	t.Setenv("ALPACA_SECRET", "")
	out, err := poppie(t, "config", "validate")
	require.NoError(t, err)
	require.Contains(t, out, "second sources: none configured (ALPACA_KEY, ALPACA_SECRET)")

	t.Setenv("ALPACA_KEY", "k")
	t.Setenv("ALPACA_SECRET", "s")
	out, err = poppie(t, "config", "validate")
	require.NoError(t, err)
	require.NotContains(t, out, "second sources")
	require.NotContains(t, out, "stock gate off")

	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	cfg := &config.Config{AlpacaKey: "k", AlpacaSecret: "s"}
	require.Len(t, secondSources(cfg, p), 1)
	p.StockGate = profile.StockGate{Off: true}
	require.Empty(t, secondSources(cfg, p), "gate off: no source even with credentials")
	require.Contains(t, keeper.Gaps(facts(cfg, p)), "stock gate off: D11 is not enforced, names are priced on Data Streams alone")
}
