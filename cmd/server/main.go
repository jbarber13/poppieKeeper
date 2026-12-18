// poppie-server: HTTP wrapper around the push or monitor runner for
// serverless deployment (Cloud Run, triggered by Cloud Scheduler).
//
// POPPIE_ROLE selects which runner this deployment hosts:
//   - "push":    serves POST /run -> one push cycle (GCP KMS signer)
//   - "monitor": serves POST /run -> one monitor cycle (no signer)
//
// Deploy with concurrency=1 and max-instances=1 so invocations never
// overlap.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/monitor"
	"github.com/oku-trade/poppie/pkg/push"
)

func main() {
	// set the default slog logger to JSON/stderr immediately so all
	// log output (including pre-fx startup messages) is structured
	slog.SetDefault(app.NewLogger())

	role := os.Getenv("POPPIE_ROLE")
	var opt fx.Option
	var run func(ctx context.Context) (any, error)
	var cfg *config.Config

	var pushRunner *push.Runner
	var monitorRunner *monitor.Runner
	if os.Getenv("POPPIE_WIRING") == "emu" && os.Getenv("POPPIE_ENV") == "prod" {
		slog.Error("POPPIE_WIRING=emu (local stand-ins: env secrets, kms-emu) is not allowed with POPPIE_ENV=prod")
		os.Exit(2)
	}
	switch role {
	case "push":
		pushWiring := app.PushProd()
		if os.Getenv("POPPIE_WIRING") == "emu" {
			// local stand-ins (env secrets, kms-emu); never set in a deployment
			pushWiring = app.PushEmu()
		}
		opt = fx.Options(pushWiring, fx.Populate(&pushRunner, &cfg))
		run = func(ctx context.Context) (any, error) { return pushRunner.Run(ctx) }
	case "monitor":
		monWiring := app.MonitorProd()
		if os.Getenv("POPPIE_WIRING") == "emu" {
			monWiring = app.MonitorLocal()
		}
		opt = fx.Options(monWiring, fx.Populate(&monitorRunner, &cfg))
		run = func(ctx context.Context) (any, error) { return monitorRunner.Run(ctx) }
	default:
		slog.Error("invalid POPPIE_ROLE", "role", role, "valid", "push,monitor")
		os.Exit(1)
	}

	// start the http server BEFORE fx init so cloud run's health check
	// passes while dependencies are being wired. if fx fails, /run
	// returns the startup error but the container stays alive.
	var ready atomic.Bool
	var startupErr atomic.Value // stores error

	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if ready.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("starting"))
		}
	})
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// not ready yet — fx still initializing or failed
		if !ready.Load() {
			status := http.StatusServiceUnavailable
			msg := "server is still starting"
			if err, ok := startupErr.Load().(error); ok {
				status = http.StatusInternalServerError
				msg = fmt.Sprintf("startup failed: %v", err)
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
			return
		}

		if !mu.TryLock() {
			http.Error(w, `{"error":"a run is already in progress"}`, http.StatusConflict)
			return
		}
		defer mu.Unlock()

		runCtx, cancel := context.WithTimeout(r.Context(), cfg.RunTimeout)
		defer cancel()
		result, err := run(runCtx)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{Addr: ":" + port, Handler: mux}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server failed", "error", err.Error())
			os.Exit(1)
		}
	}()

	// now initialize fx (may take seconds for kms/rpc dial)
	fxApp := fx.New(opt)
	startCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := fxApp.Start(startCtx); err != nil {
		slog.Error("startup failed", "error", err.Error())
		startupErr.Store(err)
		// don't exit — keep serving /healthz (503) and /run (500) so
		// cloud run doesn't restart-loop. the scheduler will get 500s
		// and the monitor will flag it.
		select {} // block forever
	}
	ready.Store(true)
	slog.Info("server ready", "role", role, "port", port)

	// wait for shutdown signal
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	shutCtx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	_ = srv.Shutdown(shutCtx)
	_ = fxApp.Stop(shutCtx)
}
