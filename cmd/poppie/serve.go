package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/reality"
	"github.com/oku-trade/poppie/internal/state"
)

// serve is `poppie run`.
func serve(ctx context.Context, cfg *config.Config, p *profile.Profile) error {
	if err := cfg.CheckRun(); err != nil {
		return err
	}
	log := newLogger(cfg)
	f := facts(cfg, p)
	switch p.Tier {
	case profile.TierProduction:
		if gaps := keeper.Gaps(f); len(gaps) > 0 {
			return fmt.Errorf("production tier refuses to start: %v", gaps)
		}
	default:
		log.Warn("test tier: running without these guarantees", "event", "relaxed_guarantees", "relaxed", keeper.Gaps(f))
	}
	if !f.GateOff && f.SecondSources == 0 {
		log.Error("stock gate on with no second source: every cycle fails closed", "event", "no_second_sources", "error_kind", "no_second_sources")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	signer, closeSigner, err := newSigner(ctx, cfg, p)
	if err != nil {
		return err
	}
	defer closeSigner()
	client, err := chain.Dial(ctx, chain.Endpoints{Reads: cfg.RPCURLs, Logs: cfg.LogRPCURL}, p)
	if err != nil {
		return err
	}
	defer client.Close()
	issuers, err := issuer.NewRegistry(reality.New(p))
	if err != nil {
		return err
	}
	var discord *alert.Discord
	if cfg.Discord != "" {
		discord = alert.NewDiscord(cfg.Discord, log)
		defer discord.Start()() // a fatal error's page goes out before the process ends
	}
	store, closeStore, err := openStore(ctx, cfg, p)
	if err != nil {
		return err
	}
	defer closeStore()
	alerts := alert.NewRouter(log, p.Name, discord)
	if awaitState(ctx, store, alerts, log, cfg.Listen, p.Name, stateRetry); ctx.Err() != nil {
		return nil
	}
	k, err := keeper.New(ctx, keeper.Deps{
		Profile: p, Client: client, Signer: signer, Store: store,
		Streams: datastreams.New(cfg.StreamsUser, cfg.StreamsSecret, p.DataStreams.FetchConcurrency),
		Quotes:  secondSources(cfg, p), Issuers: issuers, Alerts: alerts, Log: log, Listen: cfg.Listen,
	})
	if err != nil {
		return err
	}
	return k.Run(ctx)
}

const stateRetry = 10 * time.Second

// awaitState keeps the process up while the state is missing or unreadable,
// so the operator can reach the machine (fly ssh) to run `poppie state init`
// or repair it, instead of a restart loop. It pages once, answers every HTTP
// request with 503 and re-reads the state every retry. It returns once the
// state loads or ctx ends.
func awaitState(ctx context.Context, store state.Backend, alerts *alert.Router, log *slog.Logger, listen, profile string, retry time.Duration) {
	_, err := store.Load()
	if err == nil {
		return
	}
	alerts.Route(state.New(profile, state.Init{}), alert.Alert{Code: "state_unavailable", Detail: err.Error()}, time.Now())
	if listen != "" {
		why := "state unavailable: " + err.Error()
		srv := &http.Server{Addr: listen, ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, why, http.StatusServiceUnavailable)
		})}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("http server failed", "event", "http_failed", "error", err.Error())
			}
		}()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
	}
	t := time.NewTicker(retry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := store.Load(); err == nil {
				log.Info("state available, starting", "event", "state_available")
				return
			}
		}
	}
}
