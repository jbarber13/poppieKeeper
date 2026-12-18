package integration

import (
	"context"
	"log/slog"
	"math/big"
	"os"
	"os/exec"
	"testing"

	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/monitor"
)

func TestMonitorChecks(t *testing.T) {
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
	chain := h.poppieChain()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	runner := h.monitorRunner(cfg, chain, log)

	ctx := context.Background()

	t.Run("warns before first price", func(t *testing.T) {
		report, err := runner.Run(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, report.Findings)
		assert.Equal(t, "price_stale", report.Findings[0].Check)
		assert.Equal(t, monitor.SeverityWarning, report.Findings[0].Severity)
		assert.Equal(t, 0, report.Errors)
	})

	t.Run("clean after price is set", func(t *testing.T) {
		// adminSetPrice at the current market price.
		price, _ := new(big.Int).SetString("193329629619000000000", 10)
		b := new(ghostabi.Builder)
		b.Address(nvdaAssetAddr).BigInt(price)
		h.sendTx(t, h.oracleAddr, b.Finish(ghostabi.SIG("adminSetPrice", ghostabi.ADDRESS, ghostabi.INT256).Fn()))

		report, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Equal(t, 0, report.Warnings)
		assert.Equal(t, 0, report.Errors)
	})

	t.Run("does not consult pyth when market gaps", func(t *testing.T) {
		h.setPythPrice("22200000000") // +20% vs stored, threshold is 500 bps
		report, err := runner.Run(ctx)
		require.NoError(t, err)
		assert.Equal(t, 0, report.Errors)
		for _, f := range report.Findings {
			assert.NotEqual(t, "hermes_fetch", f.Check)
		}
	})
}
