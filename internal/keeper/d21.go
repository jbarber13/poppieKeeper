package keeper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/state"
)

const (
	// pauseWindow is the D21 rate-limit window.
	pauseWindow = time.Hour
	// pauseAttempts bounds sends of one pause that fails.
	pauseAttempts = 3
	// HoldD21 is the hold code of an asset paused after a forced price.
	HoldD21 = "d21_freeze"
)

// subject tells queued pauses apart: the trigger's transaction and log index.
func subject(r state.PendingPause) string { return fmt.Sprintf("%s:%d", r.Trigger.Hex(), r.Index) }

func (k *Keeper) labelOf(a common.Address) string {
	if x, ok := k.byAddr[a]; ok {
		return x.Label
	}
	return a.Hex()
}

// trigger evaluates one AdminPriceForced (D21): an asset that was not
// paused at the event's block is queued for pauseAssets. With no intent
// registry, every such event is unexpected.
func (k *Keeper) trigger(ctx context.Context, e chain.Event) {
	l := e.Log
	req := state.PendingPause{Asset: e.Asset, Trigger: l.TxHash, Index: l.Index, Block: l.BlockNumber}
	log := k.log.With("event", "d21_trigger", "asset", k.labelOf(e.Asset), "asset_address", e.Asset.Hex(), "tx_hash", l.TxHash.Hex(),
		"block", l.BlockNumber, "price", e.Price.String())
	if l.BlockNumber <= k.st.D21.Since {
		log.Info("AdminPriceForced predates the keeper: not acted on", "since", k.st.D21.Since)
		return
	}
	for _, f := range k.st.D21.Frozen {
		if f.Trigger == l.TxHash && f.Asset == e.Asset {
			log.Info("AdminPriceForced already handled")
			return
		}
	}
	for _, q := range k.st.D21.Pending {
		if subject(q) == subject(req) {
			return
		}
	}
	cfg, err := k.oracle.Configs(ctx, issuer.Block{Number: l.BlockNumber, Hash: l.BlockHash}, []common.Address{e.Asset})
	switch {
	case err != nil:
		// Tighten-only: a pause on an asset whose state we cannot read.
		log.Warn("asset config at the event block unreadable; pausing", "error", err.Error())
	case cfg[e.Asset].Paused:
		log.Info("AdminPriceForced on a paused asset (a re-seed): no pause")
		return
	}
	log.Warn("AdminPriceForced on an unpaused asset: pause queued")
	k.st.D21.Pending = append(k.st.D21.Pending, req)
}

// pauseHold is why a decided push must not go out after the pause queue ran
// ("" when it may): the name was paused and held, or its pause is still queued.
func (k *Keeper) pauseHold(d decide.Decision) string {
	if h := k.st.Name(d.Label).Hold; h != nil && !h.Released {
		return h.Code + ": " + h.Reason
	}
	if slices.ContainsFunc(k.st.D21.Pending, func(r state.PendingPause) bool { return r.Asset == d.Asset }) {
		return HoldD21 + ": a D21 pause is queued"
	}
	return ""
}

// holdForced holds a profile asset paused after a forced price until an
// operator releases it.
func (k *Keeper) holdForced(req state.PendingPause, now time.Time) {
	if a, ok := k.byAddr[req.Asset]; ok {
		k.st.Name(a.Label).Hold = &state.Hold{Code: HoldD21, Since: now,
			Reason: fmt.Sprintf("D21 emergency pause after AdminPriceForced (tx %s); review, then `poppie state release`", req.Trigger.Hex())}
	}
}

// alreadyPaused settles a queued pause whose asset is already paused: a
// push decided before that pause would undo it, so the name is held here and
// not by the next cycle. A name held for a pause was paged then.
func (k *Keeper) alreadyPaused(req state.PendingPause, now time.Time) {
	a, ok := k.byAddr[req.Asset]
	if !ok {
		return
	}
	if h := k.st.Name(a.Label).Hold; h != nil && !h.Released && h.Code != "manual" {
		return
	}
	k.holdForced(req, now)
	k.route(alert.Alert{Code: decide.CodeOperatorHoldSet, Asset: a.Label, Address: req.Asset, Block: req.Block, Tx: req.Trigger, Subject: subject(req),
		Detail: "AdminPriceForced on an unpaused asset, since paused by someone else or by an unconfirmed keeper pause; review, re-seed, then `poppie state release`"}, now)
}

// processPauses sends queued pauses in order. It stops (leaving the rest
// queued) while the sequencer is down or a read fails.
func (k *Keeper) processPauses(ctx context.Context) {
	pop := func() { k.st.D21.Pending = k.st.D21.Pending[1:] }
	for len(k.st.D21.Pending) > 0 {
		req := &k.st.D21.Pending[0]
		label := k.labelOf(req.Asset)
		log := k.log.With("event", "d21_pause", "asset", label, "asset_address", req.Asset.Hex(), "trigger", req.Trigger.Hex())
		head, err := k.d.Client.Head(ctx)
		if err != nil {
			log.Warn("pause waits: head unreadable", "error", err.Error())
			return
		}
		seq, err := k.oracle.Sequencer(ctx, head)
		if err != nil {
			log.Warn("pause waits: sequencer feed unreadable", "error", err.Error())
			return
		}
		if seq.Down || seq.StartedAt.IsZero() {
			if s := subject(*req); k.waiting != s {
				k.waiting = s
				log.Warn("pause queued until the sequencer is up")
			}
			return
		}
		cfg, err := k.oracle.Configs(ctx, head, []common.Address{req.Asset})
		if err != nil {
			log.Warn("pause waits: asset config unreadable", "error", err.Error())
			return
		}
		now := k.now()
		if cfg[req.Asset].Paused {
			log.Info("asset already paused: nothing to send")
			k.alreadyPaused(*req, now)
			pop()
			continue
		}
		recent := k.st.D21.Pauses[:0]
		for _, t := range k.st.D21.Pauses {
			if now.Sub(t) < pauseWindow {
				recent = append(recent, t)
			}
		}
		k.st.D21.Pauses = recent
		if len(recent) >= k.p.D21.MaxPausesPerHour {
			k.route(alert.Alert{Code: CodePauseRateLimit, Asset: label, Address: req.Asset, Block: req.Block, Tx: req.Trigger, Subject: subject(*req),
				Detail: fmt.Sprintf("AdminPriceForced on an unpaused asset, but %d pauses were sent in the last hour (limit %d): not paused", len(recent), k.p.D21.MaxPausesPerHour)}, now)
			pop()
			continue
		}
		data, err := chain.EncodePauseAssets([]common.Address{req.Asset})
		var r *chain.Receipt
		if err == nil {
			r, err = k.sender.Submit(ctx, chain.Call{To: k.p.Oracle, Data: data})
		}
		now = k.now()
		if rev := (*chain.RevertError)(nil); errors.As(err, &rev) && rev.Name == "AssetAlreadyPaused" {
			log.Info("asset already paused at send: nothing sent")
			k.alreadyPaused(*req, now)
			pop()
			continue
		}
		if err == nil && !slices.Contains(r.Paused, req.Asset) {
			err = fmt.Errorf("tx %s landed without AssetPaused", r.Hash.Hex())
		}
		if err != nil && ctx.Err() != nil {
			// Shutting down: not an attempt; the next start sends it, or
			// finds it landed.
			log.Info("pause send stopped at shutdown: still queued", "error", err.Error())
			return
		}
		if err != nil {
			req.Attempts++
			k.route(alert.Alert{Code: CodePauseFailed, Asset: label, Address: req.Asset, Block: req.Block, Tx: req.Trigger, Subject: subject(*req),
				Detail: fmt.Sprintf("pauseAssets attempt %d of %d failed: %v", req.Attempts, pauseAttempts, err)}, now)
			if req.Attempts >= pauseAttempts {
				pop()
				continue
			}
			return
		}
		k.st.D21.Pauses = append(k.st.D21.Pauses, now)
		k.st.D21.Frozen[label] = state.Frozen{Asset: req.Asset, At: now, Tx: r.Hash, Trigger: req.Trigger}
		k.holdForced(*req, now)
		k.route(alert.Alert{Code: CodePauseSent, Asset: label, Address: req.Asset, Block: r.Block, Tx: r.Hash, Subject: subject(*req),
			Detail: fmt.Sprintf("paused after AdminPriceForced in tx %s (block %d)", req.Trigger.Hex(), req.Block)}, now)
		pop()
	}
}
