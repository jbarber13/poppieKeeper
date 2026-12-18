// Package app holds the shared fx wiring for the operator CLIs.
package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/halt"
)

// HaltCLI is the minimal wiring for cmd/halt: just config + the halt
// manager, no chain client or runner.
func HaltCLI() fx.Option {
	return fx.Options(
		loggingModule,
		config.Module,
		halt.Module,
	)
}

// RunOneShot starts the fx app, executes fn, and stops the app. Callers
// populate their runner via fx.Populate in opt and close over it in fn.
// The result is printed as JSON to stdout. Exits non-zero on failure.
func RunOneShot(opt fx.Option, fn func(ctx context.Context) (any, error)) {
	var cfg *config.Config
	fxApp := fx.New(fx.Options(opt, fx.Populate(&cfg)))

	startCtx, cancelStart := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStart()
	if err := fxApp.Start(startCtx); err != nil {
		slog.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}

	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	runCtx, cancelRun := context.WithTimeout(signalCtx, cfg.RunTimeout)
	defer cancelRun()

	result, runErr := fn(runCtx)

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStop()
	if err := fxApp.Stop(stopCtx); err != nil {
		slog.Error("shutdown failed", "error", err.Error())
	}
	if runErr != nil {
		os.Exit(1)
	}
	if result != nil {
		// single-line JSON to stderr so Cloud Logging parses it as one entry
		enc := json.NewEncoder(os.Stderr)
		_ = enc.Encode(result)
	}
}
