// Package app assembles fx module sets for each entry point so wiring
// lives in one place. Entry points pick a profile (prod/dev) and a role
// (push/monitor) and run one-shot.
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

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/monitor"
	"github.com/oku-trade/poppie/pkg/push"
	"github.com/oku-trade/poppie/pkg/pushv2"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/pkg/signer"
)

// common holds the genuinely shared fx components: logger, configs, and
// the chain client. Everything else (hermes, multipliers, oracle access)
// is constructed by the runner that owns it.
func common() fx.Option {
	return fx.Options(
		loggingModule,
		config.Module,
		chains.Module,
		evm.Module,
		halt.Module,
	)
}

// HaltCLI is the minimal wiring for cmd/halt: just config + the halt
// manager, no chain client or runner.
func HaltCLI() fx.Option {
	return fx.Options(
		loggingModule,
		config.Module,
		halt.Module,
	)
}

// PushProd wires the production pusher: GCP Secret Manager + GCP KMS.
func PushProd() fx.Option {
	return fx.Options(
		common(),
		runlock.Module,
		secrets.GCPModule,
		signer.GCPKMSModule,
		push.Module,
	)
}

// PushLocal wires the pusher for local laptop development: env secrets +
// local private key. This is backend wiring, not an environment —
// dev/staging/prod environments all use the Prod wirings against
// different GCP projects.
func PushLocal() fx.Option {
	return fx.Options(
		common(),
		runlock.Module,
		secrets.EnvModule,
		signer.LocalModule,
		push.Module,
	)
}

// PushEmu wires the production pusher code paths against local stand-ins:
// env secrets instead of Secret Manager, and the production GCP KMS
// signer pointed at cmd/kms-emu via POPPIE_KMS_ENDPOINT. The halt latch
// and run lock use POPPIE_HALT_DIR, or GCS when POPPIE_OPS_BUCKET is set
// (with STORAGE_EMULATOR_HOST for fake-gcs-server). Development only.
func PushEmu() fx.Option {
	return fx.Options(
		common(),
		runlock.Module,
		secrets.EnvModule,
		signer.GCPKMSModule,
		push.Module,
	)
}

// PushV2Emu wires the v2 pipeline against local stand-ins (env secrets,
// kms-emu). Development only.
func PushV2Emu() fx.Option {
	return fx.Options(
		common(),
		runlock.Module,
		secrets.EnvModule,
		signer.GCPKMSModule,
		pushv2.Module,
	)
}

// MonitorProd wires the production monitor: GCP Secret Manager, no signer.
func MonitorProd() fx.Option {
	return fx.Options(
		common(),
		secrets.GCPModule,
		monitor.Module,
	)
}

// MonitorLocal wires the monitor for local laptop development: env
// secrets, no signer.
func MonitorLocal() fx.Option {
	return fx.Options(
		common(),
		secrets.EnvModule,
		monitor.Module,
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
