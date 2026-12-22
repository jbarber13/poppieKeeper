package keeper

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/reality"
	"github.com/oku-trade/poppie/internal/state"
)

// cycle collects one push cycle's outcome.
type cycle struct {
	run       state.Run
	alerts    []decide.Alert
	failure   *decide.Failure
	priced    int  // names sent to the oracle
	landed    int  // chunks that landed
	inSession bool // the cycle had a name to price (a priced session)
}

// Cycle runs one push cycle at the follower's synced block, records its
// summary in the state, saves and publishes /status. With the follower still
// catching up, every name is held (planned) and the cycle runs as soon as
// the follower is synced.
func (k *Keeper) Cycle(ctx context.Context) state.Run {
	start := k.now()
	c := &cycle{run: state.Run{ID: start.UTC().Format("20060102T150405.000Z"), At: start.UTC(), Pushed: []string{},
		Skipped: []state.Skip{}, Txs: []state.Tx{}, Errors: []state.RunError{}}}
	switch {
	case k.st.Halt.Tripped:
		k.pending = false
		out := decide.Run(decide.Input{Profile: k.p, Issuers: k.d.Issuers, State: k.st, Now: start})
		c.alerts, c.failure = out.Alerts, out.Failure
	case !k.synced:
		k.pending = true
		code, why := decide.CodeCatchingUp, fmt.Sprintf("log follower at block %d, not yet at the safe block: issuer state incomplete", k.block.Number)
		if k.held != "" {
			code, why = reality.CodeRegistryIncomplete, "log scan not trusted: "+k.held
		}
		for _, a := range k.p.Assets {
			c.run.Skipped = append(c.run.Skipped, state.Skip{Label: a.Label, Code: code, Reason: why})
		}
		c.alerts = append(c.alerts, decide.Alert{Code: code, Class: decide.ClassOf(code), Detail: why})
	default:
		k.pending = false
		k.push(ctx, c)
	}
	return k.finish(c, start)
}

// push gathers, decides and submits.
func (k *Keeper) push(ctx context.Context, c *cycle) {
	cctx, cancel := context.WithTimeout(ctx, k.p.Keeper.RunTimeout.Duration)
	defer cancel()
	b := k.block
	snap, err := k.gather(cctx, b)
	now := k.now()
	if err != nil {
		code := decide.CodeRPC
		if errors.Is(err, chain.ErrNoQuorum) {
			code = decide.CodeRPCNoQuorum
		}
		f := &decide.Failure{Code: code, Reason: fmt.Sprintf("reads at block %d: %v", b.Number, err)}
		c.failure = f
		c.alerts = append(c.alerts, decide.Alert{Code: f.Code, Class: decide.Page, Detail: f.Reason})
		if k.st.RecordFailure(f.Code+": "+f.Reason, now, k.p.Keeper.HaltFailureStreak) {
			c.alerts = append(c.alerts, decide.Alert{Code: decide.CodeHaltTripped, Class: decide.Page, Detail: k.st.Halt.Reason})
		}
		return
	}
	out := decide.Run(decide.Input{Profile: k.p, Issuers: k.d.Issuers, Snapshot: snap, State: k.st, Now: now})
	k.st = out.State
	c.alerts, c.failure = out.Alerts, out.Failure
	pushes := out.Pushes()
	for _, d := range out.Decisions {
		if d.Push || d.Class != decide.Info {
			c.inSession = true
		}
		if !d.Push {
			c.run.Skipped = append(c.run.Skipped, state.Skip{Label: d.Label, Code: d.Code, Reason: d.Reason})
		}
	}
	if c.failure != nil || len(pushes) == 0 {
		if c.failure == nil {
			_, al := decide.Settle(k.st, k.p, 0, 0, now)
			c.alerts = append(c.alerts, al...)
		}
		return
	}
	k.submit(ctx, cctx, c, pushes)
	if ctx.Err() != nil {
		k.log.Info("push cycle abandoned at shutdown", "event", "cycle_abandoned", "landed_chunks", c.landed)
		return
	}
	f, al := decide.Settle(k.st, k.p, c.priced, c.landed, k.now())
	c.failure = f
	c.alerts = append(c.alerts, al...)
}

// submit sends the pushes in chunks of the profile's max batch. A chunk
// whose estimate reverts with an error naming one of its assets drops that
// name (batch_revert) and is estimated again; any other failure fails the
// chunk. Before every chunk the pause queue goes first (K-61), and names it
// paused or still holds, or that are paused at the head by now, are dropped:
// a push would unpause them (K-64).
// parent is the process context: pauses are not bound by the run timeout,
// and on shutdown the remaining chunks are abandoned.
func (k *Keeper) submit(parent, ctx context.Context, c *cycle, pushes []decide.Decision) {
	c.priced = len(pushes)
	for i := 0; i < len(pushes); i += k.p.Sender.MaxBatch {
		chunk := slices.Clone(pushes[i:min(i+k.p.Sender.MaxBatch, len(pushes))])
		k.preempt(parent)
		if parent.Err() != nil || k.st.Halt.Tripped {
			why := "cycle stopped: shutting down"
			if parent.Err() == nil {
				why = "cycle stopped: halted (" + k.st.Halt.Reason + ")"
			}
			for _, d := range pushes[i:] {
				c.run.Skipped = append(c.run.Skipped, state.Skip{Label: d.Label, Code: decide.CodeChunkFailed, Reason: why})
			}
			return
		}
		chunk = slices.DeleteFunc(chunk, func(d decide.Decision) bool {
			why := k.pauseHold(d)
			if why != "" {
				c.priced--
				k.skip(c, d, decide.CodeOperatorHold, why, k.now())
			}
			return why != ""
		})
		chunk, err := k.dropPaused(ctx, c, chunk)
		if err != nil {
			k.failChunk(parent, c, chunk, err)
			continue
		}
		k.sendChunk(parent, ctx, c, chunk)
	}
}

// dropPaused drops the names paused since the cycle's pinned block (one
// paused at that block is only pushed with its hold released): a push would
// undo the pause. The next cycle sees the pause and holds the name. A failed
// read fails the chunk like a failed send, halt streak included.
func (k *Keeper) dropPaused(ctx context.Context, c *cycle, chunk []decide.Decision) ([]decide.Decision, error) {
	if len(chunk) == 0 {
		return nil, nil
	}
	addrs := make([]common.Address, len(chunk))
	for i, d := range chunk {
		addrs[i] = d.Asset
	}
	head, err := k.d.Client.Head(ctx)
	if err != nil {
		return chunk, fmt.Errorf("paused re-read: %w", err)
	}
	cfg, err := k.oracle.Configs(ctx, head, addrs)
	if err != nil {
		return chunk, fmt.Errorf("paused re-read: %w", err)
	}
	return slices.DeleteFunc(chunk, func(d decide.Decision) bool {
		if h := k.st.Name(d.Label).Hold; !cfg[d.Asset].Paused || (h != nil && h.Released) {
			return false
		}
		c.priced--
		k.skip(c, d, decide.CodeOperatorHold, fmt.Sprintf("paused on the oracle after block %d", d.Block), k.now())
		return true
	}), nil
}

// failChunk records a chunk that did not land.
func (k *Keeper) failChunk(parent context.Context, c *cycle, chunk []decide.Decision, err error) {
	if parent.Err() != nil {
		// Shutting down: the chunk is abandoned, not failed (it may
		// still land; the next start reads the nonce and the oracle).
		for _, d := range chunk {
			c.run.Skipped = append(c.run.Skipped, state.Skip{Label: d.Label, Code: decide.CodeChunkFailed, Reason: "abandoned at shutdown: " + err.Error()})
		}
		return
	}
	k.log.Error("push chunk failed", "event", "chunk_failed", "size", len(chunk), "error", err.Error())
	now := k.now()
	for _, d := range chunk {
		k.skip(c, d, decide.CodeChunkFailed, err.Error(), now)
	}
}

func (k *Keeper) sendChunk(parent, ctx context.Context, c *cycle, chunk []decide.Decision) {
	for len(chunk) > 0 {
		addrs := make([]common.Address, len(chunk))
		prices := make([]*uint256.Int, len(chunk))
		for j, d := range chunk {
			addrs[j], prices[j] = d.Asset, d.Price
		}
		data, err := chain.EncodePushPrices(addrs, prices)
		var r *chain.Receipt
		if err == nil {
			r, err = k.sender.Submit(ctx, chain.Call{To: k.p.Oracle, Data: data})
		}
		now := k.now()
		var rev *chain.RevertError
		if errors.As(err, &rev) && rev.HasAsset() {
			if j := slices.IndexFunc(chunk, func(d decide.Decision) bool { return d.Asset == rev.Asset }); j >= 0 {
				k.skip(c, chunk[j], decide.CodeBatchRevert, rev.Error(), now)
				chunk = slices.Delete(chunk, j, j+1)
				continue
			}
		}
		if err != nil {
			k.failChunk(parent, c, chunk, err)
			return
		}
		c.landed++
		c.run.Txs = append(c.run.Txs, state.Tx{Hash: r.Hash.Hex(), Block: r.Block})
		for _, d := range chunk {
			if !slices.Contains(r.Priced, d.Asset) {
				k.skip(c, d, decide.CodeChunkFailed, fmt.Sprintf("tx %s landed without PriceUpdated for this asset", r.Hash.Hex()), now)
				continue
			}
			decide.Landed(k.st, d, now)
			c.run.Pushed = append(c.run.Pushed, d.Label)
		}
		return
	}
}

func (k *Keeper) skip(c *cycle, d decide.Decision, code, reason string, now time.Time) {
	c.run.Skipped = append(c.run.Skipped, state.Skip{Label: d.Label, Code: code, Reason: reason})
	c.alerts = append(c.alerts, decide.SubmitSkip(k.st, k.p, d, code, reason, now)...)
}

// preempt applies waiting follower batches and sends queued pauses.
func (k *Keeper) preempt(ctx context.Context) {
	for {
		select {
		case b := <-k.batches:
			k.handleBatch(ctx, b)
		default:
			if len(k.st.D21.Pending) > 0 {
				k.processPauses(ctx)
				k.save()
			}
			return
		}
	}
}

// finish routes the cycle's alerts, records its summary, saves and
// publishes.
func (k *Keeper) finish(c *cycle, start time.Time) state.Run {
	now := k.now()
	k.quorumHealth(c)
	var alerts []alert.Alert
	for _, a := range c.alerts {
		alerts = append(alerts, alert.Alert{Code: a.Code, Asset: a.Asset, Address: a.Address, Detail: a.Detail, Streak: a.Streak})
		if a.Class != decide.Info {
			c.run.Errors = append(c.run.Errors, state.RunError{Sev: string(a.Class), Kind: a.Code, Message: a.Detail, Asset: a.Asset})
		}
	}
	k.d.Alerts.Cycle(k.st, alerts, now)
	slices.Sort(c.run.Pushed)
	c.run.Duration = now.Sub(start).Round(time.Millisecond).String()
	k.st.AddRun(c.run)
	k.health.lastCycle = now
	k.health.priced = c.inSession
	if c.failure == nil && !isCatchingUp(c.run) {
		k.health.lastOK = now
	}
	k.log.Info("push cycle", "event", "cycle", "run", c.run.ID, "block", k.block.Number, "pushed", len(c.run.Pushed),
		"skipped", len(c.run.Skipped), "txs", len(c.run.Txs), "failure", failureCode(c.failure), "duration", c.run.Duration)
	k.save()
	return c.run
}

// quorumHealth logs the read endpoints' failures since the last cycle and
// pages their dissent once (K-71).
func (k *Keeper) quorumHealth(c *cycle) {
	h := k.d.Client.TakeHealth()
	for _, name := range slices.Sorted(maps.Keys(h.Failed)) {
		k.log.Warn("rpc endpoint failed requests", "event", "rpc_endpoint_failed", "endpoint", name, "failures", h.Failed[name])
	}
	if len(h.Dissent) == 0 {
		return
	}
	names := slices.Sorted(maps.Keys(h.Dissent))
	var parts []string
	for _, n := range names {
		parts = append(parts, n+": "+h.Dissent[n])
	}
	c.alerts = append(c.alerts, decide.Alert{Code: decide.CodeRPCDissent, Class: decide.ClassOf(decide.CodeRPCDissent),
		Asset: strings.Join(names, ","), Detail: strings.Join(parts, "; ")})
}

func isCatchingUp(r state.Run) bool {
	return len(r.Skipped) > 0 && r.Skipped[0].Code == decide.CodeCatchingUp
}

func failureCode(f *decide.Failure) string {
	if f == nil {
		return ""
	}
	return f.Code
}

// gather reads every input of a cycle at block b (by hash), then Data
// Streams (DON signatures checked against the signer sets at b) and the
// second sources.
func (k *Keeper) gather(ctx context.Context, b issuer.Block) (decide.Snapshot, error) {
	addrs := make([]common.Address, len(k.p.Assets))
	for i, a := range k.p.Assets {
		addrs[i] = a.Address
	}
	r, err := k.oracle.Read(ctx, b, k.d.Signer.Address(), addrs)
	if err != nil {
		return decide.Snapshot{}, err
	}
	snap := decide.Snapshot{Block: b, Signer: k.d.Signer.Address(), Keeper: r.Keeper, Balance: r.Balance, Sequencer: r.Sequencer,
		AnchorWindow: r.AnchorWindow, Oracle: r.Assets, Issuers: map[string]any{}}
	var configured []profile.Asset
	var feeds []string
	for _, a := range k.p.Assets {
		if r.Assets[a.Address].Configured {
			configured = append(configured, a)
			feeds = append(feeds, a.Feeds.All()...)
		}
	}
	for _, is := range k.d.Issuers.All() {
		var mine []profile.Asset
		for _, a := range configured {
			if a.Issuer == is.Name() {
				mine = append(mine, a)
			}
		}
		if len(mine) == 0 {
			continue
		}
		v, err := is.Read(ctx, k.d.Client, mine, b)
		if err != nil {
			k.log.Warn("issuer read failed", "event", "issuer_read_failed", "issuer", is.Name(), "error", err.Error())
			continue
		}
		snap.Issuers[is.Name()] = v
	}
	if len(feeds) > 0 {
		snap.Streams = k.d.Streams.Fetch(ctx, feeds)
		if k.don != nil {
			datastreams.Verify(ctx, snap.Streams, k.don, b.Hash)
		}
	}
	if !k.p.StockGate.Off {
		snap.Quotes, snap.Sources, snap.SourcesDown = k.fetchQuotes(ctx, configured)
	}
	return snap, nil
}

func (k *Keeper) fetchQuotes(ctx context.Context, assets []profile.Asset) (map[string]map[string]quotes.Quote, []string, []string) {
	var tickers []string
	for _, a := range assets {
		if t := strings.ToUpper(a.Ticker); !slices.Contains(tickers, t) {
			tickers = append(tickers, t)
		}
	}
	res := make([]map[string]quotes.Quote, len(k.d.Quotes))
	errs := make([]error, len(k.d.Quotes))
	var wg sync.WaitGroup
	for i, s := range k.d.Quotes {
		wg.Go(func() { res[i], errs[i] = s.Quotes(ctx, tickers) })
	}
	wg.Wait()
	out := map[string]map[string]quotes.Quote{}
	var names, down []string
	for i, s := range k.d.Quotes {
		names = append(names, s.Name())
		if errs[i] != nil {
			down = append(down, s.Name())
			k.log.Warn("second source failed", "event", "second_source_failed", "source", s.Name(), "error", errs[i].Error())
			continue
		}
		out[s.Name()] = res[i]
	}
	return out, names, down
}
