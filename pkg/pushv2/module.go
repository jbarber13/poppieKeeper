package pushv2

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"

	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/halt"
	_ "github.com/oku-trade/poppie/pkg/issuers/all" // link every issuer module
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/quotes"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/pkg/signer"
)

// Module provides the v2 *Runner.
var Module = fx.Module("pushv2", fx.Provide(NewFromConfig))

// NewFromConfig wires production components from config and secrets.
func NewFromConfig(log *slog.Logger, cfg *config.Config, chain chains.Chain, client evm.Client,
	s signer.GasSigner, provider secrets.Provider, hm *halt.Manager, lm *runlock.Manager) (*Runner, error) {
	if chain.Pipeline != chains.PipelineV2 {
		return nil, fmt.Errorf("chain %s is not a v2 chain", chain.Name)
	}
	cl, err := chainlink.New(log, cfg, provider)
	if err != nil {
		return nil, fmt.Errorf("init chainlink: %w", err)
	}
	var srcs []quotes.Source
	if cfg.AlphaVantageAPIKeySecretName != "" {
		k, err := provider.GetSecret(context.Background(), cfg.AlphaVantageAPIKeySecretName)
		if err != nil {
			return nil, fmt.Errorf("alphavantage key: %w", err)
		}
		srcs = append(srcs, quotes.NewAlphaVantage(log, cfg.AlphaVantageURL, k))
	}
	if cfg.PolygonAPIKeySecretName != "" {
		k, err := provider.GetSecret(context.Background(), cfg.PolygonAPIKeySecretName)
		if err != nil {
			return nil, fmt.Errorf("polygon key: %w", err)
		}
		srcs = append(srcs, quotes.NewPolygon(cfg.PolygonURL, k))
	}
	if len(srcs) == 0 {
		// D11 (amended 2026-12-11): the second source is mandatory. Refuse
		// to start, and log at Error so the alert pipeline pages, rather
		// than run a keeper whose stock gate can only skip every name.
		log.Error("no second price source configured: refusing to start (D11)",
			"component", "pushv2", "error_kind", "no_second_sources")
		return nil, fmt.Errorf("no second price source configured (POPPIE_ALPHAVANTAGE_API_KEY_SECRET or POPPIE_POLYGON_API_KEY_SECRET): D11 requires one")
	}
	if cfg.CorpActionsFile == "" {
		return nil, fmt.Errorf("POPPIE_CORP_ACTIONS_FILE is required for the v2 multiplier gates")
	}
	statePath := cfg.StatePath
	if statePath == "" {
		if cfg.HaltDir == "" {
			return nil, fmt.Errorf("POPPIE_STATE_PATH or POPPIE_HALT_DIR is required for v2 keeper state")
		}
		statePath = filepath.Join(cfg.HaltDir, "state-"+chain.Name+".json")
	}
	return New(Deps{
		Log: log, Cfg: cfg, Chain: chain, Client: client, Signer: s,
		Primary:  cl,
		Quotes:   srcs,
		Calendar: corpactions.File{Path: cfg.CorpActionsFile},
		State:    keeperstate.File{Path: statePath},
		Halt:     hm, Lock: lm,
		StockCfg: gates.DefaultStockConfig(),
	})
}
