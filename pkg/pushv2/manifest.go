package pushv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/issuers/reality"
	"github.com/oku-trade/poppie/pkg/manifest"
	"github.com/oku-trade/poppie/pkg/oracle"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// checkManifestCode refuses to run when the manifest's oracle or a hub has
// no contract code on the chain.
func (r *Runner) checkManifestCode(ctx context.Context) error {
	m := r.d.Chain.Manifest
	if m == nil {
		return nil
	}
	addrs := []common.Address{m.Oracle.Address}
	for _, h := range m.Hubs {
		addrs = append(addrs, h.Address)
	}
	for i, addr := range addrs {
		code, err := r.d.Client.CodeAt(ctx, addr, nil)
		if err != nil {
			return perrors.New(perrors.KindRPC, true, fmt.Errorf("manifest check: code at %s: %w", addr.Hex(), err))
		}
		if len(code) == 0 {
			what := "hub"
			if i == 0 {
				what = "oracle"
			}
			return perrors.Newf(perrors.KindConfig, false, "manifest %s %s has no contract code on chain %s", what, addr.Hex(), r.d.Chain.Name)
		}
	}
	return nil
}

// checkManifestDrift compares the chain to the manifest and reports
// changes in the drift set. It never blocks the push.
func (r *Runner) checkManifestDrift(ctx context.Context) {
	m := r.d.Chain.Manifest
	if m == nil {
		return
	}
	v, err := r.readOracle(ctx, m)
	if err != nil {
		r.d.Log.WarnContext(ctx, "manifest drift check skipped", "op", "manifest", "error_kind", "manifest_check_failed", "error", err.Error())
		return
	}
	r.recordDrift(ctx, driftItems(m, v, r.d.Chain.Assets))
}

// recordDrift pages when the drift set differs from the last run's (its
// hash is kept in the keeper state), warns while it is unchanged, and logs
// once when it clears.
func (r *Runner) recordDrift(ctx context.Context, items []string) {
	log := r.d.Log.With("op", "manifest", "count", len(items))
	st, err := r.d.State.Load()
	if err != nil {
		log.WarnContext(ctx, "manifest drift not recorded", "error_kind", "manifest_check_failed", "error", err.Error())
		return
	}
	prev, hash := st.ManifestDrift, ""
	switch {
	case len(items) == 0 && prev != "":
		log.InfoContext(ctx, "manifest drift cleared", "error_kind", "manifest_drift_cleared")
	case len(items) > 0:
		sum := sha256.Sum256([]byte(strings.Join(items, "\n")))
		hash = hex.EncodeToString(sum[:])
		lvl, kind := slog.LevelError, "manifest_drift"
		if hash == prev {
			lvl, kind = slog.LevelWarn, "manifest_drift_unchanged"
		}
		log.Log(ctx, lvl, "chain differs from the deployment manifest", "error_kind", kind, "drift", strings.Join(items, "; "))
	}
	if hash == prev {
		return
	}
	st.ManifestDrift = hash
	if err := r.d.State.Save(st); err != nil {
		log.ErrorContext(ctx, "failed to save keeper state", "error_kind", "state_save_failed", "error", err.Error())
	}
}

// oracleView is the oracle state the drift check compares.
type oracleView struct {
	MaxPriceAge, AnchorWindow uint64
	Keeper                    common.Address
	States                    map[common.Address]oracle.AssetState
}

func (r *Runner) readOracle(ctx context.Context, m *manifest.Manifest) (v oracleView, err error) {
	var assets []common.Address
	for _, h := range m.Hubs {
		for _, c := range h.Collateral {
			if c.Retired == "" {
				assets = append(assets, c.Asset)
			}
		}
	}
	rd := r.d.OReader
	if v.MaxPriceAge, err = rd.MaxPriceAge(ctx); err != nil {
		return v, err
	}
	if v.AnchorWindow, err = rd.AnchorWindow(ctx); err != nil {
		return v, err
	}
	if v.Keeper, err = rd.Keeper(ctx); err != nil {
		return v, err
	}
	v.States, err = rd.GetAssetStates(ctx, assets)
	return v, err
}

// driftItems lists, sorted, where the oracle differs from the manifest and
// where the manifest's Reality names differ from the keeper's compiled
// list. Hub settings are not the keeper's to check.
func driftItems(m *manifest.Manifest, v oracleView, compiled []chains.Asset) []string {
	var out []string
	diff := func(key string, want, got any) {
		out = append(out, fmt.Sprintf("%s: expected %v, actual %v", key, want, got))
	}
	if w := m.Oracle.MaxPriceAge; w != nil && *w != v.MaxPriceAge {
		diff("oracle.maxPriceAge", *w, v.MaxPriceAge)
	}
	if w := m.Oracle.AnchorWindow; w != nil && *w != v.AnchorWindow {
		diff("oracle.anchorWindow", *w, v.AnchorWindow)
	}
	if w := m.Roles.OracleKeeper; w != nil && *w != v.Keeper {
		diff("oracle.keeper", w.Hex(), v.Keeper.Hex())
	}

	wanted := map[common.Address]string{} // live Reality tokens in the manifest
	for _, h := range m.Hubs {
		for _, c := range h.Collateral {
			if c.Retired != "" {
				continue
			}
			if c.Issuer == string(reality.Type) {
				wanted[c.Token] = c.Symbol
			}
			st := v.States[c.Asset]
			if !st.Configured {
				diff(c.Symbol+".configured", true, false)
				continue
			}
			if c.Seeded && st.Paused {
				diff(c.Symbol+".paused", false, true)
			}
			b := m.Bands[c.EffectiveBand(h)]
			if w := b.BreakerBps; w != nil && *w != st.CircuitBreakerThreshold {
				diff(c.Symbol+".breakerBps", *w, st.CircuitBreakerThreshold)
			}
			if w := b.CumCapBps; w != nil && *w != st.CumulativeDeviationCap {
				diff(c.Symbol+".cumCapBps", *w, st.CumulativeDeviationCap)
			}
		}
	}

	listed := map[common.Address]bool{}
	for _, a := range compiled {
		if a.Multiplier.Type != reality.Type {
			continue
		}
		listed[a.Token] = true
		if _, ok := wanted[a.Token]; !ok {
			out = append(out, fmt.Sprintf("asset %s %s: expected in the manifest, actual absent", a.Label, a.Token.Hex()))
		}
	}
	for tok, sym := range wanted {
		if !listed[tok] {
			out = append(out, fmt.Sprintf("asset %s %s: expected in the keeper list, actual absent", sym, tok.Hex()))
		}
	}
	sort.Strings(out)
	return out
}
