package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/state"
)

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
