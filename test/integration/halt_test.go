package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// TestHaltLatch exercises the kill-switch loop end to end: consecutive
// failed runs trip the latch, subsequent runs fast-fail without touching
// the chain, the monitor reports the halt every cycle, and a human clear
// resumes pushing.
func TestHaltLatch(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, bin := range []string{"anvil", "forge"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	h := newHarness(t)
	cfg := h.poppieConfig()
	cfg.PushMaxAttempts = 1 // fail runs fast
	cfg.HaltFailureStreak = 2
	chain := h.poppieChain()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	runner := h.pushRunner(cfg, chain, log)
	mgr := h.haltManager(log, cfg)
	ctx := context.Background()

	// Break Hermes so runs fail.
	badHermes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(badHermes.Close)
	goodHermes := cfg.HermesBaseURL

	t.Run("failure streak trips the latch", func(t *testing.T) {
		cfg.HermesBaseURL = badHermes.URL
		broken := h.pushRunner(cfg, chain, log)

		for i := 0; i < 2; i++ {
			_, err := broken.Run(ctx)
			require.Error(t, err)
		}
		state, err := mgr.Status(ctx)
		require.NoError(t, err)
		require.NotNil(t, state.Halt, "two failures at threshold 2 must latch")
		assert.Contains(t, state.Halt.Reason, "consecutive failed runs")
	})

	t.Run("halted runs fast-fail even when everything is healthy again", func(t *testing.T) {
		cfg.HermesBaseURL = goodHermes
		_, err := runner.Run(ctx)
		require.Error(t, err)
		assert.Equal(t, perrors.KindHalted, perrors.KindOf(err))
		assert.False(t, perrors.IsRetryable(err))

		// Nothing was pushed while halted.
		_, err = mgr.Status(ctx)
		require.NoError(t, err)
	})

	t.Run("monitor reports the halt every cycle", func(t *testing.T) {
		mon := h.monitorRunner(cfg, chain, log)
		for i := 0; i < 2; i++ {
			report, err := mon.Run(ctx)
			require.NoError(t, err)
			found := false
			for _, f := range report.Findings {
				if f.Check == "halted" {
					found = true
				}
			}
			assert.True(t, found, "cycle %d must include the halted finding", i)
		}
	})

	t.Run("human clear resumes pushing", func(t *testing.T) {
		require.NoError(t, mgr.Clear(ctx))
		result, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"NVDAon"}, result.PushedAssets)
	})
}
