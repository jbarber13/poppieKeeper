package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/oracle"
)

// checkHalt emits an ERROR finding on every cycle while the halt latch is
// set — the monitor side of the continuous-alerting loop (the pusher
// fast-fails with its own ERROR each tick). Both streams stop only when a
// human runs `cmd/halt clear`.
func (r *Runner) checkHalt(ctx context.Context) []Finding {
	state, err := r.halt.Status(ctx)
	if err != nil {
		return []Finding{{
			Check:    "halt",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to read halt state: %v", err),
		}}
	}
	if state.Halt != nil {
		return []Finding{{
			Check:    "halted",
			Severity: SeverityError,
			Message: fmt.Sprintf("pushes are HALTED since %s by %s: %s — clear with `halt clear` after resolving",
				state.Halt.At.Format(time.RFC3339), state.Halt.Source, state.Halt.Reason),
			Fields: HaltedFields{
				Reason:   state.Halt.Reason,
				Source:   state.Halt.Source,
				HaltedAt: state.Halt.At,
			},
		}}
	}
	if state.FailureStreak > 0 {
		return []Finding{{
			Check:    "halt",
			Severity: SeverityWarning,
			Message:  fmt.Sprintf("push failure streak at %d (halt trips at %d)", state.FailureStreak, r.cfg.HaltFailureStreak),
			Fields:   StreakFields{FailureStreak: state.FailureStreak, TripsAt: r.cfg.HaltFailureStreak},
		}}
	}
	return nil
}

// checkAssets covers, per asset: configured-on-oracle, price staleness
// relative to maxPriceAge, and circuit-breaker proximity against the
// current Chainlink price. Pyth-configured assets are checked on-chain only.
func (r *Runner) checkAssets(ctx context.Context) []Finding {
	assets := r.chain.Assets

	maxAge, err := r.reader.MaxPriceAge(ctx)
	if err != nil {
		return []Finding{{
			Check:    "oracle_read",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to read maxPriceAge: %v", err),
		}}
	}

	addrs := make([]common.Address, 0, len(assets))
	for _, a := range assets {
		addrs = append(addrs, a.Address)
	}
	states, err := r.reader.GetAssetStates(ctx, addrs)
	if err != nil {
		return []Finding{{
			Check:    "oracle_read",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to read asset states: %v", err),
		}}
	}

	var feedIDs []string
	for _, a := range assets {
		if a.PriceSource == chains.PriceSourceChainlink {
			feedIDs = append(feedIDs, a.ChainlinkFeeds.AllFeedIDs()...)
		}
	}
	var prices map[string]chainlink.PriceUpdate
	var chainlinkErr error
	if r.chainlink != nil && len(feedIDs) > 0 {
		prices, chainlinkErr = r.chainlink.GetLatestPrices(ctx, feedIDs)
	}

	var findings []Finding
	if chainlinkErr != nil {
		findings = append(findings, Finding{
			Check:    "chainlink_fetch",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to fetch chainlink prices: %v", chainlinkErr),
		})
	}

	timeNow := time.Now()
	now := timeNow.Unix()
	for _, a := range assets {
		state := states[a.Address]
		assetFindings := []Finding{}
		age := int64(0)
		sessionLive := false

		// asset_not_configured
		if !state.Configured {
			assetFindings = append(assetFindings, Finding{
				Check:    "asset_not_configured",
				Severity: SeverityError,
				Asset:    a.Label,
				Message:  fmt.Sprintf("asset %s is not configured on the oracle", a.Label),
				Fields:   AddressFields{AssetAddress: a.Address.Hex()},
			})
			findings = append(findings, assetFindings...)
			r.logMarketStatus(ctx, a, state, maxAge, age, sessionLive, assetFindings)
			continue
		}

		var update *chainlink.PriceUpdate
		feedAvailable := true
		if a.PriceSource == chains.PriceSourceChainlink && chainlinkErr == nil {
			update, feedAvailable = freshestChainlinkUpdate(a, prices, timeNow, r.cfg.FeedFreshness)
			sessionLive = update != nil
			if !feedAvailable {
				assetFindings = append(assetFindings, Finding{
					Check:    "chainlink_fetch",
					Severity: SeverityError,
					Asset:    a.Label,
					Message:  fmt.Sprintf("asset %s: no configured chainlink feed was returned", a.Label),
				})
			}
		}

		// price_stale — only ERROR when a Chainlink session is currently live
		// AND the asset is not paused. Off-hours staleness is expected (the
		// oracle intentionally freezes when markets are closed), and a paused
		// asset is intentionally not being pushed, so neither indicates a
		// keeper failure. Ondo halt gates pause assets during live sessions,
		// which previously raised "keeper may be failing" for a system that
		// was working as designed.
		keeperExpectedToPush := keeperShouldBePushing(sessionLive, state.Paused)
		if state.LastPrice == nil || state.LastPrice.IsZero() {
			sev := SeverityWarning
			msg := fmt.Sprintf("asset %s has no price yet", a.Label)
			switch {
			case keeperExpectedToPush:
				sev = SeverityError
				msg = fmt.Sprintf("asset %s has no price yet but a session is live — keeper may be failing", a.Label)
			case sessionLive && state.Paused:
				msg = fmt.Sprintf("asset %s has no price yet; session is live but asset is paused on-chain (expected)", a.Label)
			}
			assetFindings = append(assetFindings, Finding{
				Check:    "price_stale",
				Severity: sev,
				Asset:    a.Label,
				Message:  msg,
			})
		} else if maxAge > 0 {
			age = now - int64(state.LastPriceTimestamp)
			if age > int64(maxAge) {
				sev := SeverityWarning
				msg := fmt.Sprintf("asset %s price is stale: age %ds exceeds maxPriceAge %ds (off-hours, expected)", a.Label, age, maxAge)
				switch {
				case keeperExpectedToPush:
					sev = SeverityError
					msg = fmt.Sprintf("asset %s price is stale: age %ds exceeds maxPriceAge %ds — session is live but keeper is not pushing", a.Label, age, maxAge)
				case sessionLive && state.Paused:
					msg = fmt.Sprintf("asset %s price is stale: age %ds exceeds maxPriceAge %ds; session is live but asset is paused on-chain (expected)", a.Label, age, maxAge)
				}
				assetFindings = append(assetFindings, Finding{
					Check:    "price_stale",
					Severity: sev,
					Asset:    a.Label,
					Message:  msg,
					Fields:   StaleFields{AssetAddress: a.Address.Hex(), AgeSeconds: age, MaxPriceAge: maxAge},
				})
			} else {
				warnAt := int64(float64(maxAge) * r.cfg.StaleWarnFraction)
				if age > warnAt {
					assetFindings = append(assetFindings, Finding{
						Check:    "price_stale",
						Severity: SeverityWarning,
						Asset:    a.Label,
						Message:  fmt.Sprintf("asset %s price age %ds is past %.0f%% of maxPriceAge %ds", a.Label, age, r.cfg.StaleWarnFraction*100, maxAge),
						Fields:   StaleFields{AssetAddress: a.Address.Hex(), AgeSeconds: age, MaxPriceAge: maxAge},
					})
				}
			}
		}

		// circuit_breaker_proximity
		if update != nil {
			f := r.checkBreakerProximity(ctx, a, state, update)
			if f != nil {
				assetFindings = append(assetFindings, *f)
			}
		} else if chainlinkErr != nil && a.PriceSource == chains.PriceSourceChainlink {
			assetFindings = append(assetFindings, Finding{
				Check:    "chainlink_fetch",
				Severity: SeverityError,
				Asset:    a.Label,
				Message:  fmt.Sprintf("asset %s: chainlink price fetch unavailable: %v", a.Label, chainlinkErr),
			})
		}
		findings = append(findings, assetFindings...)
		r.logMarketStatus(ctx, a, state, maxAge, age, sessionLive, assetFindings)
	}
	return findings
}

func (r *Runner) logMarketStatus(ctx context.Context, a chains.Asset, state oracle.AssetState, maxAge uint64, age int64, sessionLive bool, findings []Finding) {
	status := SeverityOK
	check := "ok"
	reason := "market ok"
	for _, f := range findings {
		if severityRank(f.Severity) > severityRank(status) {
			status = f.Severity
			check = f.Check
			reason = f.Message
		}
	}
	attrs := []any{
		slog.String("op", "market_status"),
		slog.String("check", "market_status"),
		slog.String("asset", a.Label),
		slog.String("asset_address", a.Address.Hex()),
		slog.String("status", string(status)),
		slog.String("status_check", check),
		slog.String("reason", reason),
		slog.Bool("configured", state.Configured),
		slog.Bool("paused", state.Paused),
		slog.Bool("session_live", sessionLive),
		slog.Int64("age_seconds", age),
		slog.Uint64("max_price_age", maxAge),
	}
	switch status {
	case SeverityError:
		r.log.ErrorContext(ctx, "market status error", attrs...)
	case SeverityWarning:
		r.log.WarnContext(ctx, "market status warning", attrs...)
	default:
		r.log.InfoContext(ctx, "market status ok", attrs...)
	}
}

// keeperShouldBePushing reports whether the keeper is obligated to be
// pushing prices for an asset right now. A missing or stale price only
// indicates a keeper failure under these conditions.
//
// A paused asset is excluded: Ondo halt gates pause assets on-chain, and
// the keeper deliberately skips them, so "session live + no price" on a
// paused asset is correct behavior rather than a fault.
func keeperShouldBePushing(sessionLive, paused bool) bool {
	return sessionLive && !paused
}

func severityRank(s Severity) int {
	switch s {
	case SeverityError:
		return 2
	case SeverityWarning:
		return 1
	default:
		return 0
	}
}

func freshestChainlinkUpdate(a chains.Asset, prices map[string]chainlink.PriceUpdate, now time.Time, freshness time.Duration) (*chainlink.PriceUpdate, bool) {
	var best *chainlink.PriceUpdate
	found := false
	for _, feedID := range a.ChainlinkFeeds.AllFeedIDs() {
		u, ok := prices[chainlink.NormalizeFeedID(feedID)]
		if !ok {
			continue
		}
		found = true
		if !u.MarketOpen() || now.Unix()-u.ObservationsTimestamp > int64(freshness.Seconds()) {
			continue
		}
		if best == nil || u.ObservationsTimestamp > best.ObservationsTimestamp {
			update := u
			best = &update
		}
	}
	return best, found
}

func (r *Runner) checkBreakerProximity(ctx context.Context, a chains.Asset, state oracle.AssetState, update *chainlink.PriceUpdate) *Finding {
	if state.LastPrice == nil || state.LastPrice.IsZero() {
		return nil
	}
	// both guards disabled — nothing to check
	cbOff := state.CircuitBreakerThreshold == 0
	cumOff := state.CumulativeDeviationCap == 0
	if cbOff && cumOff {
		return nil
	}
	mult, err := r.mult.GetMultiplier(ctx, a)
	if err != nil {
		return &Finding{
			Check:    "multiplier_fetch",
			Severity: SeverityError,
			Asset:    a.Label,
			Message:  fmt.Sprintf("asset %s: failed to fetch multiplier: %v", a.Label, err),
		}
	}
	product := new(uint256.Int).Mul(update.MidPrice, mult)
	final := new(uint256.Int).Div(product, new(uint256.Int).SetUint64(1e18))
	if final.IsZero() {
		return &Finding{Check: "pricing", Severity: SeverityError, Asset: a.Label, Message: fmt.Sprintf("asset %s: computed chainlink price is zero", a.Label)}
	}

	pf := oracle.CheckGuards(state, final)

	// check per-push breaker proximity
	if !cbOff {
		threshold := state.CircuitBreakerThreshold
		warnAt := uint64(float64(threshold) * r.cfg.BreakerWarnFraction)
		if !pf.OK && pf.Reason == "circuit breaker" {
			return &Finding{
				Check:    "guard_proximity",
				Severity: SeverityError,
				Asset:    a.Label,
				Message: fmt.Sprintf("asset %s: per-push deviation %d bps exceeds %d bps breaker — keeper cannot push",
					a.Label, pf.PerPushDeviationBps, threshold),
				Fields: BreakerFields{DeviationBps: pf.PerPushDeviationBps, ThresholdBps: threshold},
			}
		}
		if pf.PerPushDeviationBps > warnAt {
			return &Finding{
				Check:    "guard_proximity",
				Severity: SeverityWarning,
				Asset:    a.Label,
				Message: fmt.Sprintf("asset %s: per-push deviation %d bps is past %.0f%% of %d bps breaker",
					a.Label, pf.PerPushDeviationBps, r.cfg.BreakerWarnFraction*100, threshold),
				Fields: BreakerFields{DeviationBps: pf.PerPushDeviationBps, ThresholdBps: threshold},
			}
		}
	}

	// check cumulative cap proximity
	if !cumOff {
		cap := state.CumulativeDeviationCap
		warnAt := uint64(float64(cap) * r.cfg.BreakerWarnFraction)
		if !pf.OK && pf.Reason == "cumulative deviation" {
			return &Finding{
				Check:    "guard_proximity",
				Severity: SeverityError,
				Asset:    a.Label,
				Message: fmt.Sprintf("asset %s: cumulative deviation %d bps exceeds %d bps cap — keeper cannot push",
					a.Label, pf.CumulativeDeviationBps, cap),
				Fields: BreakerFields{DeviationBps: pf.CumulativeDeviationBps, ThresholdBps: cap},
			}
		}
		if pf.CumulativeDeviationBps > warnAt {
			return &Finding{
				Check:    "guard_proximity",
				Severity: SeverityWarning,
				Asset:    a.Label,
				Message: fmt.Sprintf("asset %s: cumulative deviation %d bps is past %.0f%% of %d bps cap",
					a.Label, pf.CumulativeDeviationBps, r.cfg.BreakerWarnFraction*100, cap),
				Fields: BreakerFields{DeviationBps: pf.CumulativeDeviationBps, ThresholdBps: cap},
			}
		}
	}

	return nil
}

// checkKeeperBalance warns when the on-chain keeper account is running low
// on gas funds. The keeper address is read from the oracle contract so the
// monitor needs no signer.
func (r *Runner) checkKeeperBalance(ctx context.Context) []Finding {
	keeper, err := r.reader.Keeper(ctx)
	if err != nil {
		return []Finding{{
			Check:    "keeper_balance",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to read keeper address: %v", err),
		}}
	}
	balance, err := r.client.BalanceAt(ctx, keeper, nil)
	if err != nil {
		return []Finding{{
			Check:    "keeper_balance",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to read keeper balance: %v", err),
		}}
	}
	minBal := r.chain.KeeperBalanceMinWei.ToBig()
	warnBal := r.chain.KeeperBalanceWarnWei.ToBig()
	if balance.Cmp(minBal) < 0 {
		return []Finding{{
			Check:    "keeper_balance_critical",
			Severity: SeverityError,
			Message:  fmt.Sprintf("PUSHES BLOCKED — keeper balance too low. Send %s funds to %s (balance: %s wei, minimum: %s wei)", r.chain.Name, keeper, balance, minBal),
			Fields: BalanceFields{
				Keeper:       keeper.Hex(),
				BalanceWei:   balance.String(),
				ThresholdWei: minBal.String(),
			},
		}}
	}
	if balance.Cmp(warnBal) < 0 {
		return []Finding{{
			Check:    "keeper_balance_low",
			Severity: SeverityError,
			Message:  fmt.Sprintf("Keeper balance low — send %s funds to %s (balance: %s wei, warn threshold: %s wei)", r.chain.Name, keeper, balance, warnBal),
			Fields: BalanceFields{
				Keeper:       keeper.Hex(),
				BalanceWei:   balance.String(),
				ThresholdWei: warnBal.String(),
			},
		}}
	}
	return nil
}
