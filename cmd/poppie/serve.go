package main

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"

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
	f := facts(cfg)
	switch p.Tier {
	case profile.TierProduction:
		if gaps := keeper.Gaps(f); len(gaps) > 0 {
			return fmt.Errorf("production tier refuses to start: %v", gaps)
		}
	default:
		log.Warn("test tier: running without these guarantees", "event", "relaxed_guarantees", "relaxed", keeper.Relaxed(p, f))
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	signer, closeSigner, err := newSigner(ctx, cfg, p)
	if err != nil {
		return err
	}
	defer closeSigner()
	client, err := chain.Dial(ctx, cfg.RPCURL, p)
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
		go discord.Run(ctx)
	}
	k, err := keeper.New(ctx, keeper.Deps{
		Profile: p, Client: client, Signer: signer, Store: state.Open(cfg.StateDir, p.Name),
		Streams: datastreams.New(cfg.StreamsUser, cfg.StreamsSecret, p.DataStreams.FetchConcurrency),
		Issuers: issuers, Alerts: alert.NewRouter(log, p.Name, discord), Log: log, Listen: cfg.Listen,
	})
	if err != nil {
		return err
	}
	return k.Run(ctx)
}
