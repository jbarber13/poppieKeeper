// Package keeper is the service: one main loop that owns the state, the
// signer and the nonce, fed by the log follower, the operator log and the
// push ticker; the push cycle; the D21 emergency asset freeze; /status and
// /healthz.
package keeper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/state"
)

// Codes raised by the service.
const (
	CodeStateConflict  = "state_conflict"
	CodeStateSaveFail  = "state_save_failed"
	CodeReorg          = "reorg_detected"
	CodeLogMismatch    = "rpc_log_mismatch"
	CodePauseSent      = "emergency_pause_sent"
	CodePauseFailed    = "emergency_pause_failed"
	CodePauseRateLimit = "emergency_pause_rate_limited"
)

const (
	// OperatorPoll is how often the operator log is read.
	OperatorPoll = 2 * time.Second
	// saveEvery bounds how long follower progress stays unsaved.
	saveEvery = time.Minute
	// followerPage: consecutive failed follower polls before the rpc page.
	followerPage = 15
)

// Deps are the service's parts, built by the caller.
type Deps struct {
	Profile *profile.Profile
	Client  *chain.Client
	Signer  chain.Signer
	Store   state.Backend
	Streams *datastreams.Client
	Quotes  []quotes.Source // D11 second sources; none with the stock gate off
	Issuers *issuer.Registry
	Alerts  *alert.Router
	Log     *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
	// Listen is the HTTP address ("" serves nothing).
	Listen string
}

// Keeper is the service. Its methods are not safe for concurrent use: the
// main loop (Run) is the only caller; tests drive Sync and Cycle directly.
type Keeper struct {
	d      Deps
	p      *profile.Profile
	log    *slog.Logger
	now    func() time.Time
	oracle *chain.Oracle
	don    *chain.DON // nil: DON signatures not verified (test tier only)
	sender *chain.Sender
	st     *state.State
	labels []string
	byAddr map[common.Address]profile.Asset

	batches    chan chain.Batch
	follow     context.Context // the follower's context (Start)
	synced     bool            // the last batch reached the safe block
	block      issuer.Block    // the last applied batch's block
	pending    bool            // a push cycle waits for the follower
	stopped    bool            // the follower stopped (a reorg it could not rewind)
	held       string          // why the last poll held issuer state (log endpoint mismatch)
	followErrs int
	waiting    string // the queued pause logged as waiting for the sequencer (its subject)
	lastSave   time.Time
	fatal      error

	health health
	snap   atomic.Pointer[snapshot]
}

// New loads the state (fail closed), runs the startup checks (chain id in
// Dial; the oracle has code; the signer is the profile's keeper or a standby,
// and oracle.keeper()) and takes the nonce.
func New(ctx context.Context, d Deps) (*Keeper, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	p := d.Profile
	k := &Keeper{d: d, p: p, log: d.Log, now: d.Now, oracle: chain.NewOracle(d.Client, p), byAddr: map[common.Address]profile.Asset{}}
	for _, a := range p.Assets {
		k.labels = append(k.labels, a.Label)
		k.byAddr[a.Address] = a
	}
	if p.DataStreams.UnverifiedReports {
		k.log.Warn("Data Streams DON report signatures are not verified", "event", "report_verification", "method", "off")
	} else {
		k.don = chain.NewDON(d.Client, p.DataStreams.VerifierProxy)
		k.log.Info("Data Streams DON report signatures verified off-chain against the Verifier's signer set",
			"event", "report_verification", "method", "offchain_ecdsa", "verifier_proxy", p.DataStreams.VerifierProxy.Hex())
	}
	if err := d.Issuers.Check(p.Assets); err != nil {
		return nil, err
	}
	st, err := d.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	k.st = st
	st.Checkpoint(p.Follower.ReorgDepth) // the loaded cursor is a rewind point
	head, err := d.Client.Safe(ctx)
	if err != nil {
		return nil, err
	}
	if err := k.oracle.HasCode(ctx, head); err != nil {
		return nil, err
	}
	r, err := k.oracle.Read(ctx, head, d.Signer.Address(), nil)
	if err != nil {
		return nil, err
	}
	if s := d.Signer.Address(); !p.AllowsKeeper(s) || r.Keeper != s {
		return nil, fmt.Errorf("keeper mismatch: signer %s, profile keeper %s (standby %v), oracle keeper() %s", s.Hex(), p.ExpectedKeeper.Hex(), p.StandbyKeepers, r.Keeper.Hex())
	}
	if k.sender, err = chain.NewBroadcastSender(ctx, d.Client, d.Signer, p); err != nil {
		return nil, err
	}
	now := k.now()
	if st.D21.Since == 0 {
		st.D21.Since = max(head.Number, st.Follower.Number)
		k.log.Info("D21 watches AdminPriceForced from this block on; earlier ones predate the keeper", "event", "d21_since", "block", st.D21.Since)
		if err := d.Store.Save(st, now); err != nil {
			return nil, fmt.Errorf("save state: %w", err)
		}
	}
	k.pending = true // the first cycle runs once the follower is synced
	k.lastSave = now
	k.health = health{start: now, lastCycle: now, lastOK: now}
	k.log.Info("keeper started", "event", "start", "profile", p.Name, "profile_sha256", p.SHA256, "tier", string(p.Tier),
		"signer", d.Signer.Address().Hex(), "oracle", p.Oracle.Hex(), "state_generation", st.Generation,
		"cursor", st.Follower.Number, "halted", st.Halt.Tripped, "nonce", k.sender.Nonce())
	k.publish()
	return k, nil
}

// Start starts the log follower from the state cursor. Batches wait until
// the main loop (or Sync) reads them.
func (k *Keeper) Start(ctx context.Context) {
	k.batches, k.follow = make(chan chain.Batch, 4), ctx
	k.startFollower()
}

// startFollower runs a follower from the state cursor.
func (k *Keeper) startFollower() {
	filters := []issuer.Filter{k.oracle.Filter()}
	for _, is := range k.d.Issuers.All() {
		filters = append(filters, is.Filter())
	}
	f := chain.NewFollower(k.d.Client, k.p, filters...)
	ctx, cursor := k.follow, k.st.Follower
	go func() {
		if err := f.Run(ctx, cursor, k.batches); err != nil && ctx.Err() == nil {
			k.log.Warn("log follower stopped", "event", "follower_stopped", "error", err.Error())
		}
	}()
}

// Run is the main loop: it starts the follower and the HTTP server and runs
// until ctx ends (nil) or the state store reports a second writer.
func (k *Keeper) Run(ctx context.Context) error {
	k.Start(ctx)
	if k.d.Listen != "" {
		srv := &http.Server{Addr: k.d.Listen, Handler: k.Handler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				k.log.Error("http server failed", "event", "http_failed", "error", err.Error())
			}
		}()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
	}
	ops := time.NewTicker(OperatorPoll)
	defer ops.Stop()
	push := time.NewTimer(k.p.Cadence.Duration)
	defer push.Stop()
	for k.fatal == nil {
		select {
		case <-ctx.Done():
			k.save()
			k.log.Info("keeper stopped", "event", "stop")
			return nil
		case b := <-k.batches:
			k.handleBatch(ctx, b)
			if k.pending && k.synced {
				k.Cycle(ctx)
			}
		case <-ops.C:
			k.ApplyOperator()
		case <-push.C:
			k.Cycle(ctx)
			push.Reset(k.p.Cadence.Duration)
		}
	}
	return k.fatal
}

// ErrStopped is Sync on a follower that stopped (a reorg deeper than its
// checkpoints).
var ErrStopped = errors.New("log follower stopped")

// Sync applies follower batches until one is synced to the safe block as of
// the call (tests, and anything that needs a caught-up book).
func (k *Keeper) Sync(ctx context.Context) error {
	safe, err := k.d.Client.Safe(ctx)
	if err != nil {
		return err
	}
	for {
		if k.stopped {
			return ErrStopped
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b := <-k.batches:
			k.handleBatch(ctx, b)
			if b.Synced && b.Block.Number >= safe.Number {
				return k.fatal
			}
		}
	}
}

// State returns a copy of the state.
func (k *Keeper) State() *state.State { return k.st.Clone() }

// Err is the fatal error that stops Run (a second state writer).
func (k *Keeper) Err() error { return k.fatal }

// handleBatch applies one follower batch: issuer logs into the state,
// oracle logs into D21, then the pause queue.
func (k *Keeper) handleBatch(ctx context.Context, b chain.Batch) {
	now := k.now()
	switch {
	case errors.Is(b.Err, chain.ErrLogMismatch):
		// K-72: the scan is not trusted; the cursor stays and names hold.
		k.synced, k.held = false, b.Err.Error()
		k.route(alert.Alert{Code: CodeLogMismatch, Detail: b.Err.Error(), Subject: "follower"}, now)
		return
	case b.Err != nil:
		k.followErrs++
		k.log.Warn("log follower poll failed", "event", "follower_error", "error", b.Err.Error(), "streak", k.followErrs)
		if k.followErrs >= followerPage {
			k.route(alert.Alert{Code: "rpc", Detail: fmt.Sprintf("log follower: %d consecutive failed polls; last: %v", k.followErrs, b.Err), Subject: "follower"}, now)
		}
		return
	case b.Reorg:
		k.rewind(ctx, b.Block, now)
		return
	}
	k.followErrs, k.held = 0, ""
	changed := len(b.Logs) > 0
	for _, al := range k.d.Issuers.Apply(k.st, b.Logs, b.Block) {
		changed = true
		k.route(alert.Alert{Code: al.Code, Asset: al.Asset, Detail: al.Detail, Block: b.Block.Number,
			Subject: fmt.Sprintf("%s@%d", al.Asset, b.Block.Number)}, now)
	}
	k.st.Checkpoint(k.p.Follower.ReorgDepth)
	k.block, k.synced = b.Block, b.Synced
	for _, l := range b.Logs {
		if e, ok := chain.DecodeEvent(k.p.Oracle, l); ok && e.Name == "AdminPriceForced" {
			k.trigger(ctx, e)
		}
	}
	if len(k.st.D21.Pending) > 0 {
		k.processPauses(ctx)
		changed = true
	}
	if changed || now.Sub(k.lastSave) >= saveEvery {
		k.save()
	}
}

// rewind answers a reorg of the cursor block: the cursor goes back to the
// newest checkpoint still canonical, the Reality effects of the logs after
// it are undone, reorg_detected pages and the follower rescans from there
// (names hold until it is synced again). A reorg deeper than every
// checkpoint, or one whose checkpoints cannot be read, halts and stops the
// follower.
func (k *Keeper) rewind(ctx context.Context, lost issuer.Block, now time.Time) {
	k.synced = false
	from := k.st.Follower.Number
	to, err := k.canonical(ctx)
	if err != nil {
		k.stopped = true
		reason := fmt.Sprintf("reorg_detected: block %d (%s) is no longer canonical and %v; the log follower stopped", lost.Number, lost.Hash.Hex(), err)
		k.st.Halt.Tripped, k.st.Halt.Reason, k.st.Halt.At = true, reason, now
		k.route(alert.Alert{Code: CodeReorg, Block: lost.Number, Detail: reason, Subject: lost.Hash.Hex()}, now)
		k.save()
		return
	}
	undone := k.st.Rewind(to)
	k.route(alert.Alert{Code: CodeReorg, Block: lost.Number, Subject: lost.Hash.Hex(),
		Detail: fmt.Sprintf("block %d (%s) is no longer canonical: log cursor rewound from %d to %d, %d Reality log(s) undone, rescanning",
			lost.Number, lost.Hash.Hex(), from, to.Number, undone)}, now)
	k.save()
	k.startFollower()
}

// canonical is the newest checkpoint whose block is still canonical.
func (k *Keeper) canonical(ctx context.Context) (state.Cursor, error) {
	for i := len(k.st.Checkpoints) - 1; i >= 0; i-- {
		cp := k.st.Checkpoints[i]
		b, err := k.d.Client.BlockAt(ctx, cp.Number)
		if err != nil {
			return state.Cursor{}, fmt.Errorf("checkpoint %d is unreadable: %w", cp.Number, err)
		}
		if b.Hash == cp.Hash {
			return cp, nil
		}
	}
	return state.Cursor{}, fmt.Errorf("no checkpoint within follower.reorg_depth (%d blocks) is canonical", k.p.Follower.ReorgDepth)
}

// ApplyOperator applies new operator-log entries in order and saves.
func (k *Keeper) ApplyOperator() {
	now := k.now()
	entries, err := k.d.Store.ReadOps(k.st.Operator.Offset)
	if errors.Is(err, state.ErrOplogTruncated) {
		k.route(alert.Alert{Code: state.CodeOplogTruncated, Detail: err.Error()}, now)
		return
	}
	if err != nil {
		k.log.Warn("operator log read failed", "event", "operator_log_error", "error", err.Error())
		return
	}
	applied := state.ApplyOps(k.st, entries, k.labels)
	for _, a := range applied {
		if a.Code != "" {
			k.route(alert.Alert{Code: a.Code, Asset: a.Args["label"], Detail: fmt.Sprintf("%s by %s: %s", a.Op.Op, a.Operator, a.Error),
				Subject: fmt.Sprint(a.Offset)}, now)
			continue
		}
		k.log.Info("operator command applied", "event", "operator_command", "op", a.Op.Op, "args", a.Args,
			"operator", a.Operator, "reason", a.Reason)
	}
	if len(applied) > 0 {
		k.save()
	}
}

// route sends one event alert.
func (k *Keeper) route(a alert.Alert, now time.Time) { k.d.Alerts.Route(k.st, a, now) }

// save writes the state. A conflict (a second writer) pages and stops the
// process; any other failure pages and is retried at the next save.
func (k *Keeper) save() {
	now := k.now()
	err := k.d.Store.Save(k.st, now)
	switch {
	case errors.Is(err, state.ErrConflict):
		k.route(alert.Alert{Code: CodeStateConflict, Detail: err.Error()}, now)
		k.fatal = err
	case err != nil:
		k.route(alert.Alert{Code: CodeStateSaveFail, Detail: err.Error()}, now)
	default:
		k.lastSave = now
	}
	k.publish()
}
