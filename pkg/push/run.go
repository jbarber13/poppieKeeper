// Package push orchestrates one price-push cycle: fetch Pyth prices, apply
// shares multipliers, preflight the circuit breaker, and submit
// keeperPushPrices. The core Run function is platform-agnostic; entry
// points (CLI, HTTP) are thin wrappers.
package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/hermes"
	"github.com/oku-trade/poppie/pkg/ondo"
	"github.com/oku-trade/poppie/pkg/oracle"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/sanity"
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/pkg/signer"
)

// Module provides the *Runner.
var Module = fx.Module("push",
	fx.Provide(NewRunner),
)

// SkippedAsset records an asset excluded from the push and why.
type SkippedAsset struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// Result summarizes one push cycle.
type Result struct {
	Chain        string         `json:"chain"`
	TxHash       string         `json:"tx_hash,omitempty"`
	PushedAssets []string       `json:"pushed_assets"`
	Skipped      []SkippedAsset `json:"skipped,omitempty"`
	Duration     string         `json:"duration"`
}

// Runner executes push cycles.
type Runner struct {
	log      *slog.Logger
	cfg      *config.Config
	chain    chains.Chain
	client   evm.Client
	signer   signer.GasSigner
	hermes   *hermes.Client
	mult     ondo.Fetcher
	reader   *oracle.Reader
	writer   *oracle.Writer
	retrier  *Retrier
	halt     *halt.Manager
	lock     *runlock.Manager
	haltGate  *ondo.HaltGate    // nil when Ondo API key is not configured
	sanity    *sanity.Checker   // nil when no sanity sources are configured
	chainlink *chainlink.Client // nil when price source is not chainlink
}

// NewRunner assembles the full push pipeline. The Runner is the only
// consumer of the hermes client, multiplier fetcher, oracle reader/writer,
// and retrier, so it constructs them itself; only the genuinely shared
// dependencies (logger, configs, chain client, signer, secrets) come in.
func NewRunner(
	log *slog.Logger,
	cfg *config.Config,
	chain chains.Chain,
	client evm.Client,
	s signer.GasSigner,
	provider secrets.Provider,
	hm *halt.Manager,
	lm *runlock.Manager,
) (*Runner, error) {
	var h *hermes.Client
	if chains.NeedsPriceSource(chain.Assets, chains.PriceSourcePyth) {
		var err error
		h, err = hermes.New(log, cfg, provider)
		if err != nil {
			return nil, err
		}
	}
	m, err := ondo.New(log, cfg, chain, client, provider)
	if err != nil {
		return nil, err
	}
	// Halt gate is optional only when no Ondo API key is configured. If the
	// deployment opts into the key-backed gate, failing to read the key is a
	// startup error rather than silently disabling the protection.
	var hg *ondo.HaltGate
	if cfg.OndoAPIKeySecretName != "" {
		apiKey, err := provider.GetSecret(context.Background(), cfg.OndoAPIKeySecretName)
		if err != nil {
			return nil, fmt.Errorf("resolve ondo api key for halt gate: %w", err)
		}
		hg = ondo.NewHaltGate(log, cfg.OndoAPIURL, apiKey)
	}

	sc := sanity.New(log, cfg, provider)

	var cl *chainlink.Client
	if chains.NeedsPriceSource(chain.Assets, chains.PriceSourceChainlink) {
		cl, err = chainlink.New(log, cfg, provider)
		if err != nil {
			return nil, fmt.Errorf("init chainlink client: %w", err)
		}
	}

	return NewRunnerWith(log, cfg, chain, client, s, h, m,
		oracle.NewReader(log, chain, client),
		oracle.NewWriter(log, chain, client, s),
		hm,
		lm,
		hg,
		sc,
		cl,
	), nil
}

// NewRunnerWith wires a Runner from pre-built components, for tests that
// substitute pieces of the pipeline.
func NewRunnerWith(
	log *slog.Logger,
	cfg *config.Config,
	chain chains.Chain,
	client evm.Client,
	s signer.GasSigner,
	h *hermes.Client,
	m ondo.Fetcher,
	r *oracle.Reader,
	w *oracle.Writer,
	hm *halt.Manager,
	lm *runlock.Manager,
	hg *ondo.HaltGate,
	sc *sanity.Checker,
	cl *chainlink.Client,
) *Runner {
	return &Runner{
		log:      log.With(slog.String("component", "push"), slog.String("chain", chain.Name)),
		cfg:      cfg,
		chain:    chain,
		client:   client,
		signer:   s,
		hermes:   h,
		mult:     m,
		reader:   r,
		writer:   w,
		retrier:  NewRetrier(cfg, log),
		halt:     hm,
		lock:     lm,
		haltGate:  hg,
		sanity:    sc,
		chainlink: cl,
	}
}

// Run executes one push cycle with retries around the full flow. Prices are
// re-fetched on every attempt so a retry never pushes stale data.
//
// The halt latch is consulted first: while latched, every invocation
// fast-fails with an ERROR log (error_kind=halted) so log-based alerting
// fires on every scheduler tick until a human clears the latch. Run
// outcomes feed the latch: an on-chain revert trips it immediately, and a
// streak of failed runs trips it at the configured threshold.
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	start := time.Now()
	lease, err := r.lock.Acquire(ctx)
	if err != nil {
		if errors.Is(err, runlock.ErrHeld) {
			return nil, perrors.New(perrors.KindOverlap, false, err)
		}
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("acquire push run lock: %w", err))
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lease.Release(releaseCtx)
	}()

	// Fast-fail while halted. ERROR severity is deliberate: this is the
	// continuous alert stream that nags until human intervention.
	state, err := r.halt.Status(ctx)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("read halt state: %w", err))
	}
	if state.Halt != nil {
		r.log.ErrorContext(ctx, "pushes are halted: refusing to run until a human clears the latch",
			slog.String("op", "push"),
			slog.String("error_kind", "halted"),
			slog.String("halt_reason", state.Halt.Reason),
			slog.String("halt_source", state.Halt.Source),
			slog.Time("halted_at", state.Halt.At),
		)
		return nil, perrors.Newf(perrors.KindHalted, false, "halted since %s (%s): %s",
			state.Halt.At.Format(time.RFC3339), state.Halt.Source, state.Halt.Reason)
	}
	if err := r.preflight(ctx); err != nil {
		r.log.ErrorContext(ctx, "push preflight failed",
			slog.String("op", "push_preflight"),
			slog.String("error", err.Error()),
			slog.String("error_kind", string(perrors.KindOf(err))),
			slog.Duration("duration", time.Since(start)),
		)
		r.recordFailure(ctx, err)
		return nil, err
	}

	var result *Result
	err = r.retrier.Do(ctx, "push", func(ctx context.Context) error {
		res, err := r.runOnce(ctx)
		if err != nil {
			return err
		}
		result = res
		return nil
	})
	if err != nil {
		r.log.ErrorContext(ctx, "push cycle failed",
			slog.String("op", "push"),
			slog.String("error", err.Error()),
			slog.String("error_kind", string(perrors.KindOf(err))),
			slog.Duration("duration", time.Since(start)),
		)
		r.recordFailure(ctx, err)
		return nil, err
	}
	if err := r.halt.RecordSuccess(ctx); err != nil {
		r.log.WarnContext(ctx, "failed to reset halt failure streak",
			slog.String("op", "push"), slog.String("error", err.Error()))
	}
	result.Duration = time.Since(start).String()
	r.log.InfoContext(ctx, "push cycle complete",
		slog.String("op", "push"),
		slog.String("tx_hash", result.TxHash),
		slog.Int("pushed", len(result.PushedAssets)),
		slog.Int("skipped", len(result.Skipped)),
		slog.Duration("duration", time.Since(start)),
	)
	return result, nil
}

func (r *Runner) preflight(ctx context.Context) error {
	keeper := r.signer.Address()
	onchainKeeper, err := r.reader.Keeper(ctx)
	if err != nil {
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("preflight read oracle keeper: %w", err))
	}
	if onchainKeeper != keeper {
		return perrors.Newf(perrors.KindConfig, false,
			"preflight keeper mismatch: signer %s, oracle keeper %s", keeper.Hex(), onchainKeeper.Hex())
	}

	balance, err := r.client.BalanceAt(ctx, keeper, nil)
	if err != nil {
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("preflight read keeper balance: %w", err))
	}
	minBal := r.chain.KeeperBalanceMinWei.ToBig()
	warnBal := r.chain.KeeperBalanceWarnWei.ToBig()
	attrs := []any{
		slog.String("op", "push_preflight"),
		slog.String("keeper", keeper.Hex()),
		slog.String("oracle", r.chain.OracleAddress.Hex()),
		slog.String("balance_wei", balance.String()),
		slog.String("balance_min_wei", minBal.String()),
		slog.String("balance_warn_wei", warnBal.String()),
	}
	if balance.Cmp(minBal) < 0 {
		r.log.ErrorContext(ctx, "keeper balance below minimum — refusing to push", attrs...)
		return perrors.Newf(perrors.KindInsufficientFunds, false,
			"preflight keeper %s balance %s wei is below minimum %s wei",
			keeper.Hex(), balance.String(), minBal.String())
	}
	if balance.Cmp(warnBal) < 0 {
		r.log.WarnContext(ctx, "keeper balance low — fund soon", attrs...)
	}
	r.log.InfoContext(ctx, "push preflight ok", attrs...)
	return nil
}

func (r *Runner) runOnce(ctx context.Context) (*Result, error) {
	assets := r.chain.Assets
	result := &Result{Chain: r.chain.Name, PushedAssets: []string{}}

	r.log.InfoContext(ctx, "push cycle starting",
		slog.String("op", "push"),
		slog.Int("assets", len(assets)),
		slog.String("oracle", r.chain.OracleAddress.Hex()),
	)

	// 1. Batch-fetch prices from each source that at least one asset needs.
	var err error
	var prices map[string]hermes.PriceUpdate       // Pyth path
	var clPrices map[string]chainlink.PriceUpdate   // Chainlink path

	if r.chainlink != nil && chains.NeedsPriceSource(assets, chains.PriceSourceChainlink) {
		r.log.InfoContext(ctx, "step 1/4: fetching chainlink prices", slog.String("op", "push"), slog.String("stage", "chainlink_fetch"))
		var clFeedIDs []string
		for _, a := range assets {
			if a.PriceSource == chains.PriceSourceChainlink {
				clFeedIDs = append(clFeedIDs, a.ChainlinkFeeds.AllFeedIDs()...)
			}
		}
		clPrices, err = r.chainlink.GetLatestPrices(ctx, clFeedIDs)
		if err != nil {
			return nil, err
		}
	}
	if chains.NeedsPriceSource(assets, chains.PriceSourcePyth) {
		r.log.InfoContext(ctx, "step 1/4: fetching pyth prices", slog.String("op", "push"), slog.String("stage", "hermes_fetch"))
		var pythAssets []chains.Asset
		for _, a := range assets {
			if a.PriceSource == chains.PriceSourcePyth {
				pythAssets = append(pythAssets, a)
			}
		}
		feedIDs := chains.CollectFeedIDs(pythAssets, r.cfg.Sessions)
		prices, err = r.hermes.GetLatestPrices(ctx, feedIDs)
		if err != nil {
			return nil, err
		}
	}

	// 2. Batch-read on-chain asset state.
	r.log.InfoContext(ctx, "step 2/4: reading on-chain asset state", slog.String("op", "push"), slog.String("stage", "oracle_read"))
	addrs := make([]common.Address, 0, len(assets))
	for _, a := range assets {
		addrs = append(addrs, a.Address)
	}
	states, err := r.reader.GetAssetStates(ctx, addrs)
	if err != nil {
		return nil, err
	}

	// 2b. Check Ondo halt gate — pause halted assets on-chain.
	// Track which assets are halted so step 3 excludes them from the push.
	haltGateSkipped := make(map[common.Address]bool)
	if r.haltGate != nil {
		halted := r.haltGate.HaltedAssets(ctx)
		if len(halted) > 0 {
			var toPause []common.Address
			for _, a := range assets {
				reason, isHalted := halted[a.Label]
				if !isHalted {
					continue
				}
				haltGateSkipped[a.Address] = true
				state := states[a.Address]
				if state.Paused {
					// already paused on-chain — no need to re-pause
					r.log.DebugContext(ctx, "asset already paused on-chain",
						slog.String("op", "push"), slog.String("asset", a.Label),
					)
					result.Skipped = append(result.Skipped, SkippedAsset{
						Label:  a.Label,
						Reason: fmt.Sprintf("ondo halt gate (already paused): %s", reason),
					})
					continue
				}
				toPause = append(toPause, a.Address)
				result.Skipped = append(result.Skipped, SkippedAsset{
					Label:  a.Label,
					Reason: fmt.Sprintf("ondo halt gate: %s", reason),
				})
				r.log.WarnContext(ctx, "asset halted by ondo — pausing on-chain",
					slog.String("op", "push"),
					slog.String("asset", a.Label),
					slog.String("asset_address", a.Address.Hex()),
					slog.String("halt_reason", reason),
				)
			}
			if len(toPause) > 0 {
				txHash, err := r.writer.PauseAssets(ctx, toPause)
				if err != nil {
					r.log.ErrorContext(ctx, "failed to pause halted assets on-chain",
						slog.String("op", "push"),
						slog.String("error", err.Error()),
					)
					// don't fail the entire run — skip halted assets and push the rest
				} else {
					r.log.InfoContext(ctx, "halted assets paused on-chain",
						slog.String("op", "push"),
						slog.String("tx_hash", txHash.Hex()),
						slog.Int("count", len(toPause)),
					)
				}
			}
		}
	}

	// 3. Per asset: session selection, multiplier, final price, preflight.
	r.log.InfoContext(ctx, "step 3/4: pricing and preflighting assets", slog.String("op", "push"), slog.String("stage", "pricing"))
	now := time.Now()
	var pushAddrs []common.Address
	var pushPrices []*uint256.Int
	for _, a := range assets {
		// Skip assets that were just paused (or already paused) by the halt gate.
		// These must NOT be included in the push batch — the contract would
		// revert the entire transaction with AssetPaused.
		if haltGateSkipped[a.Address] {
			continue // already added to result.Skipped in step 2b
		}

		state := states[a.Address]
		if !state.Configured {
			result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: "not configured on oracle"})
			r.logSkip(ctx, a, "asset_not_configured", "asset not configured on oracle")
			continue
		}
		// Paused assets with no seeded price (lastPrice == 0) must be
		// skipped — the contract reverts with PriceNotInitialized. But
		// paused assets that HAVE been re-seeded by admin (lastPrice != 0)
		// are included: the contract auto-unpauses them after guards pass.
		if state.Paused && (state.LastPrice == nil || state.LastPrice.IsZero()) {
			result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: "asset paused and not seeded"})
			r.logSkip(ctx, a, "asset_paused_unseeded", "asset is paused and has no seeded price — admin must call adminSetPrice first")
			continue
		}

		var final *uint256.Int

		if a.PriceSource == chains.PriceSourceChainlink {
			// Chainlink path: try reg, ext, on feeds — pick the freshest
			// one that is both fresh and not in a closed/unknown state.
			//
			// v11 24/5 US Equities marketStatus:
			//   0=unknown, 1=premarket, 2=regular, 3=post, 4=overnight, 5=closed
			// v8 marketStatus:
			//   0=unknown, 1=closed, 2=open
			//
			// We skip 0 (unknown) and 5 (closed/weekends). For v8 feeds
			// (NFLX), status 1 means closed — but the freshness check
			// handles that since v8 feeds stop updating when closed.
			clFeeds := a.ChainlinkFeeds
			var clUpdate *chainlink.PriceUpdate
			for _, feedID := range []string{clFeeds.Reg, clFeeds.Ext, clFeeds.On} {
				if feedID == "" {
					continue
				}
				u, ok := clPrices[chainlink.NormalizeFeedID(feedID)]
				if !ok {
					continue
				}
				if !u.MarketOpen() {
					continue // session closed, unknown, or weekend
				}
				age := now.Unix() - u.ObservationsTimestamp
				if age > int64(r.cfg.FeedFreshness.Seconds()) {
					continue
				}
				if clUpdate == nil || u.ObservationsTimestamp > clUpdate.ObservationsTimestamp {
					clUpdate = &u
				}
			}
			if clUpdate == nil {
				result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: "no fresh chainlink price"})
				r.logSkip(ctx, a, "no_chainlink_price", "no chainlink feed has a fresh and open-market price")
				continue
			}
			// midPrice is already 18-decimal stock price. Apply Ondo multiplier.
			mult, err := r.mult.GetMultiplier(ctx, a)
			if err != nil {
				return nil, err
			}
			// final = midPrice * multiplier / 1e18
			product := new(uint256.Int).Mul(clUpdate.MidPrice, mult)
			final = new(uint256.Int).Div(product, new(uint256.Int).SetUint64(1e18))
			if final.IsZero() {
				result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: "computed price is zero"})
				r.logSkip(ctx, a, "zero_price", "chainlink midPrice * multiplier resulted in zero")
				continue
			}
		} else if a.PriceSource == chains.PriceSourcePyth {
			// Pyth path: session selection + ComputePrice.
			sp, live := ondo.SelectFreshest(a.Feeds, r.cfg.Sessions, prices, now, r.cfg.FeedFreshness)
			if !live {
				result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: "no live session price"})
				r.logSkip(ctx, a, "no_fresh_session", "no enabled session has a live pyth price",
					slog.Any("sessions", r.cfg.Sessions),
					slog.Duration("feed_freshness", r.cfg.FeedFreshness),
				)
				continue
			}
			update := sp.Update

			mult, err := r.mult.GetMultiplier(ctx, a)
			if err != nil {
				return nil, err
			}
			final, err = ondo.ComputePrice(update, mult)
			if err != nil {
				return nil, err
			}
		}

		pf := oracle.CheckGuards(state, final)
		if !pf.OK {
			reason := fmt.Sprintf("%s: per-push %d bps (cap %s), cumulative %d bps (cap %s)",
				pf.Reason, pf.PerPushDeviationBps, fmt.Sprintf("%d", state.CircuitBreakerThreshold),
				pf.CumulativeDeviationBps, fmt.Sprintf("%d", state.CumulativeDeviationCap))
			result.Skipped = append(result.Skipped, SkippedAsset{Label: a.Label, Reason: reason})
			r.logSkip(ctx, a, "guard_skip", reason,
				slog.Uint64("per_push_deviation_bps", pf.PerPushDeviationBps),
				slog.String("per_push_threshold_bps", fmt.Sprintf("%d", state.CircuitBreakerThreshold)),
				slog.Uint64("cumulative_deviation_bps", pf.CumulativeDeviationBps),
				slog.String("cumulative_cap_bps", fmt.Sprintf("%d", state.CumulativeDeviationCap)),
				slog.String("last_price", state.LastPrice.Dec()),
				slog.String("anchor_price", state.AnchorPrice.Dec()),
				slog.String("new_price", final.Dec()),
			)
			continue
		}

		pushAddrs = append(pushAddrs, a.Address)
		pushPrices = append(pushPrices, final)
		result.PushedAssets = append(result.PushedAssets, a.Label)
		r.log.DebugContext(ctx, "asset priced",
			slog.String("op", "push"),
			slog.String("asset", a.Label),
			slog.String("asset_address", a.Address.Hex()),
			slog.String("source", string(a.PriceSource)),
			slog.String("price_18dec", final.Dec()),
			slog.String("last_price", state.LastPrice.Dec()),
			slog.Uint64("per_push_deviation_bps", pf.PerPushDeviationBps),
			slog.Uint64("cumulative_deviation_bps", pf.CumulativeDeviationBps),
		)
	}

	// 3b. Sanity check — compare our prices against independent sources.
	// Non-blocking: logs errors on deviation but never prevents the push.
	if r.sanity != nil && len(pushPrices) > 0 {
		assetPrices := make(map[string]*uint256.Int, len(pushAddrs))
		for i, addr := range pushAddrs {
			for _, a := range assets {
				if a.Address == addr {
					assetPrices[a.Label] = pushPrices[i]
					break
				}
			}
		}
		r.sanity.Check(ctx, assets, assetPrices)
	}

	// 4. Submit.
	if len(pushAddrs) == 0 {
		r.log.WarnContext(ctx, "no assets to push", slog.String("op", "push"))
		return result, nil
	}
	r.log.InfoContext(ctx, "step 4/4: submitting transaction",
		slog.String("op", "push"),
		slog.String("stage", "submit"),
		slog.Int("assets", len(pushAddrs)),
	)
	txHash, err := r.writer.PushPrices(ctx, pushAddrs, pushPrices)
	if err != nil {
		if perrors.KindOf(err) != perrors.KindTxRevert || len(pushAddrs) <= 1 {
			return nil, err
		}
		// Batch reverted — try to extract the failing asset address from
		// the revert data (contract errors embed it) and retry the batch
		// without it. We retry at most once to avoid burning gas.
		culprit := extractRevertAddress(err.Error())
		if culprit == (common.Address{}) {
			r.log.ErrorContext(ctx, "batch reverted but could not identify failing asset — not retrying",
				slog.String("op", "push"),
				slog.String("error", err.Error()),
			)
			return nil, err
		}

		culpritLabel := ""
		var retryAddrs []common.Address
		var retryPrices []*uint256.Int
		for i, addr := range pushAddrs {
			if addr == culprit {
				for _, a := range assets {
					if a.Address == addr {
						culpritLabel = a.Label
						break
					}
				}
				continue
			}
			retryAddrs = append(retryAddrs, addr)
			retryPrices = append(retryPrices, pushPrices[i])
		}

		r.log.WarnContext(ctx, "batch reverted — retrying without failing asset",
			slog.String("op", "push"),
			slog.String("culprit", culpritLabel),
			slog.String("culprit_address", culprit.Hex()),
			slog.String("batch_error", err.Error()),
			slog.Int("retry_assets", len(retryAddrs)),
		)

		// Remove culprit from result and mark as skipped.
		filtered := result.PushedAssets[:0]
		for _, label := range result.PushedAssets {
			if label != culpritLabel {
				filtered = append(filtered, label)
			}
		}
		result.PushedAssets = filtered
		result.Skipped = append(result.Skipped, SkippedAsset{
			Label:  culpritLabel,
			Reason: fmt.Sprintf("caused batch revert: %s", err.Error()),
		})

		if len(retryAddrs) == 0 {
			return nil, err
		}

		txHash, err = r.writer.PushPrices(ctx, retryAddrs, retryPrices)
		if err != nil {
			return nil, err
		}
	}
	result.TxHash = txHash.Hex()
	return result, nil
}

// recordFailure feeds a failed run into the halt latch. All failures
// increment the consecutive-failure streak and trip only after
// HaltFailureStreak (default 3) consecutive runs. No failure type
// trips immediately — a single bad run should not block the keeper.
func (r *Runner) recordFailure(ctx context.Context, runErr error) {
	if _, err := r.halt.RecordFailure(ctx, "push/"+r.chain.Name, runErr.Error(), false); err != nil {
		r.log.ErrorContext(ctx, "failed to record run failure in halt state",
			slog.String("op", "push"),
			slog.String("error_kind", "halt_record_failed"),
			slog.String("error", err.Error()),
		)
	}
}

// extractRevertAddress parses a contract revert error string for an
// embedded address. The contract's custom errors (AssetPaused, AssetNotConfigured,
// CircuitBreakerTriggered, CumulativeDeviationExceeded) all include the
// failing asset address as the first parameter, ABI-encoded as a 32-byte
// word at bytes 4..36 of the revert data.
//
// Example revert hex: 0x26e4b25d0000000000000000000000006a708ead771238919d85930b5a0f10454e1c331a
//
//	selector (4 bytes) + address padded to 32 bytes
func extractRevertAddress(errMsg string) common.Address {
	// Find hex revert data in the error message.
	idx := strings.Index(errMsg, "0x")
	if idx < 0 {
		return common.Address{}
	}
	hex := errMsg[idx:]
	// Trim any trailing non-hex characters.
	end := len(hex)
	for i := 2; i < len(hex); i++ {
		c := hex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			end = i
			break
		}
	}
	hex = hex[:end]

	// Need at least 4-byte selector + 32-byte address = 72 hex chars + "0x" prefix = 74
	if len(hex) < 74 {
		return common.Address{}
	}
	// Address is at bytes 4..36 of the data, but ABI-encoded as 32 bytes
	// (left-padded with zeros). The last 20 bytes of the 32-byte word are
	// the address. In hex: chars 10..74 (skip "0x" + 8 selector chars),
	// then take the last 40 hex chars.
	word := hex[10:74] // 32-byte word as 64 hex chars
	addrHex := word[24:]     // last 20 bytes = 40 hex chars
	return common.HexToAddress(addrHex)
}

func (r *Runner) logSkip(ctx context.Context, a chains.Asset, kind, reason string, extra ...slog.Attr) {
	attrs := []any{
		slog.String("op", "push"),
		slog.String("asset", a.Label),
		slog.String("asset_address", a.Address.Hex()),
		slog.String("error_kind", kind),
		slog.String("reason", reason),
	}
	for _, attr := range extra {
		attrs = append(attrs, attr)
	}
	r.log.WarnContext(ctx, "asset skipped", attrs...)
}
