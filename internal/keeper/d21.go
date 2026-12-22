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
	// HoldD21 is the hold code of an asset the keeper paused.
	HoldD21 = "d21_freeze"
)

// pauseReq is one queued D21 pause.
type pauseReq struct {
	asset    common.Address
	label    string
	trigger  common.Hash // AdminPriceForced tx
	index    uint        // its log index
	block    uint64
	attempts int
	waiting  bool // logged as waiting for the sequencer
}

func (r pauseReq) subject() string { return fmt.Sprintf("%s:%d", r.trigger.Hex(), r.index) }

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
	req := pauseReq{asset: e.Asset, label: k.labelOf(e.Asset), trigger: l.TxHash, index: l.Index, block: l.BlockNumber}
	log := k.log.With("event", "d21_trigger", "asset", req.label, "asset_address", e.Asset.Hex(), "tx_hash", l.TxHash.Hex(),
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
	for _, q := range k.pauses {
		if q.subject() == req.subject() {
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
	k.pauses = append(k.pauses, req)
}

// pauseHold is why a decided push must not go out after the pause queue ran
// ("" when it may): the name was paused and held, or its pause is still queued.
func (k *Keeper) pauseHold(d decide.Decision) string {
	if h := k.st.Name(d.Label).Hold; h != nil && !h.Released {
		return h.Code + ": " + h.Reason
	}
	if slices.ContainsFunc(k.pauses, func(r pauseReq) bool { return r.asset == d.Asset }) {
		return HoldD21 + ": a D21 pause is queued"
	}
	return ""
}

// processPauses sends queued pauses in order. It stops (leaving the rest
// queued) while the sequencer is down or a read fails.
func (k *Keeper) processPauses(ctx context.Context) {
	for len(k.pauses) > 0 {
		req := &k.pauses[0]
		log := k.log.With("event", "d21_pause", "asset", req.label, "asset_address", req.asset.Hex(), "trigger", req.trigger.Hex())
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
			if !req.waiting {
				req.waiting = true
				log.Warn("pause queued until the sequencer is up")
			}
			return
		}
		cfg, err := k.oracle.Configs(ctx, head, []common.Address{req.asset})
		if err != nil {
			log.Warn("pause waits: asset config unreadable", "error", err.Error())
			return
		}
		now := k.now()
		if cfg[req.asset].Paused {
			log.Info("asset already paused: nothing to send")
			k.pauses = k.pauses[1:]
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
			k.route(alert.Alert{Code: CodePauseRateLimit, Asset: req.label, Address: req.asset, Block: req.block, Tx: req.trigger, Subject: req.subject(),
				Detail: fmt.Sprintf("AdminPriceForced on an unpaused asset, but %d pauses were sent in the last hour (limit %d): not paused", len(recent), k.p.D21.MaxPausesPerHour)}, now)
			k.pauses = k.pauses[1:]
			continue
		}
		data, err := chain.EncodePauseAssets([]common.Address{req.asset})
		var r *chain.Receipt
		if err == nil {
			r, err = k.sender.Submit(ctx, chain.Call{To: k.p.Oracle, Data: data})
		}
		now = k.now()
		if rev := (*chain.RevertError)(nil); errors.As(err, &rev) && rev.Name == "AssetAlreadyPaused" {
			log.Info("asset already paused at send: nothing sent")
			k.pauses = k.pauses[1:]
			continue
		}
		if err == nil && !slices.Contains(r.Paused, req.asset) {
			err = fmt.Errorf("tx %s landed without AssetPaused", r.Hash.Hex())
		}
		if err != nil {
			req.attempts++
			k.route(alert.Alert{Code: CodePauseFailed, Asset: req.label, Address: req.asset, Block: req.block, Tx: req.trigger, Subject: req.subject(),
				Detail: fmt.Sprintf("pauseAssets attempt %d of %d failed: %v", req.attempts, pauseAttempts, err)}, now)
			if req.attempts >= pauseAttempts {
				k.pauses = k.pauses[1:]
				continue
			}
			return
		}
		k.st.D21.Pauses = append(k.st.D21.Pauses, now)
		k.st.D21.Frozen[req.label] = state.Frozen{Asset: req.asset, At: now, Tx: r.Hash, Trigger: req.trigger}
		if _, ok := k.byAddr[req.asset]; ok {
			k.st.Name(req.label).Hold = &state.Hold{Code: HoldD21, Since: now,
				Reason: fmt.Sprintf("D21 emergency pause after AdminPriceForced (tx %s); review, then `poppie state release`", req.trigger.Hex())}
		}
		k.route(alert.Alert{Code: CodePauseSent, Asset: req.label, Address: req.asset, Block: r.Block, Tx: r.Hash, Subject: req.subject(),
			Detail: fmt.Sprintf("paused after AdminPriceForced in tx %s (block %d)", req.trigger.Hex(), req.block)}, now)
		k.pauses = k.pauses[1:]
	}
}
