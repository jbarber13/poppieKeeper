package chain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// FollowInterval is the follower's poll period.
const FollowInterval = 2 * time.Second

// ErrReorg is returned by Run when the cursor block's hash changed.
var ErrReorg = errors.New("reorg: cursor block hash changed")

// ErrLogMismatch is a scan whose log endpoint disagrees with the read quorum
// on the range end's hash (a failed poll: the cursor does not advance).
var ErrLogMismatch = errors.New("log endpoint disagrees with the read quorum")

// Batch is one step of the follower. A log batch covers blocks From..Block
// (inclusive); Block carries the hash the next poll checks. Synced reports
// that Block is the safe block: an idle poll sends an empty synced batch for
// the cursor block (From = Block + 1). Reorg reports that the block in Block
// is no longer canonical (the follower has stopped). Err reports a failed
// poll (the follower retries).
type Batch struct {
	From   uint64
	Block  issuer.Block
	Logs   []types.Log
	Synced bool
	Reorg  bool
	Err    error
}

// Follower follows the oracle's and issuers' logs up to the safe block.
type Follower struct {
	c        *Client
	addrs    []common.Address
	topics   []common.Hash
	start    uint64
	lookback uint64
	rng      uint64
	depth    uint64
	poll     time.Duration
	union    bool
}

// Monitor follows up to head minus depth (not the profile's pin depth),
// polls every poll, and reads logs from every endpoint (Client.LogsUnion).
func (f *Follower) Monitor(depth uint64, poll time.Duration) {
	f.depth, f.poll, f.union = depth, poll, true
}

// NewFollower follows every filter (the union of addresses and topics in one
// eth_getLogs; consumers check the emitter).
func NewFollower(c *Client, p *profile.Profile, filters ...issuer.Filter) *Follower {
	f := &Follower{c: c, start: p.Follower.StartBlock, lookback: p.Follower.InitialLookbackBlocks,
		rng: p.Follower.MaxRangeBlocks, depth: p.Follower.PinDepth, poll: FollowInterval}
	seenA, seenT := map[common.Address]bool{}, map[common.Hash]bool{}
	for _, fl := range filters {
		for _, a := range fl.Addresses {
			if !seenA[a] {
				seenA[a] = true
				f.addrs = append(f.addrs, a)
			}
		}
		for _, t := range fl.Topics {
			if !seenT[t] {
				seenT[t] = true
				f.topics = append(f.topics, t)
			}
		}
	}
	return f
}

// Run sends batches from cursor (exclusive) until ctx ends (ctx.Err()) or
// the cursor block is reorged out (ErrReorg, after a Reorg batch). A zero
// cursor starts at the profile's start block, or the safe block minus the
// initial lookback.
func (f *Follower) Run(ctx context.Context, cursor state.Cursor, out chan<- Batch) error {
	cur := cursor
	for {
		b, more, err := f.step(ctx, cur)
		if errors.Is(err, ErrReorg) {
			if serr := send(ctx, out, Batch{Block: issuer.Block{Number: cur.Number, Hash: cur.Hash}, Reorg: true}); serr != nil {
				return serr
			}
			return ErrReorg
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err != nil:
			b = &Batch{Err: err}
		case b != nil:
			cur = state.Cursor{Number: b.Block.Number, Hash: b.Block.Hash}
		}
		if b != nil {
			if err := send(ctx, out, *b); err != nil {
				return err
			}
		}
		if more {
			continue
		}
		if err := sleep(ctx, f.poll); err != nil {
			return err
		}
	}
}

func send(ctx context.Context, out chan<- Batch, b Batch) error {
	select {
	case out <- b:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// step covers at most one range past cur. more is true when the safe block
// is not reached yet (or the range was just narrowed).
func (f *Follower) step(ctx context.Context, cur state.Cursor) (b *Batch, more bool, err error) {
	from := cur.Number + 1
	t, timing := time.Now(), []any{}
	lap := func(name string) { timing = append(timing, name+"_ms", time.Since(t).Milliseconds()); t = time.Now() }
	defer func() {
		f.c.debug("follower step", append(timing, "from", from, "rng", f.rng, "err", fmt.Sprint(err))...)
	}()
	var at issuer.Block
	if cur.Hash != (common.Hash{}) {
		blk, err := f.c.BlockAt(ctx, cur.Number)
		lap("cursor")
		if err != nil {
			return nil, false, err
		}
		if blk.Hash != cur.Hash {
			return nil, false, ErrReorg
		}
		at = blk
	}
	safe, err := f.c.SafeAt(ctx, f.depth)
	lap("safe")
	if err != nil {
		return nil, false, err
	}
	if cur == (state.Cursor{}) {
		from = f.start
		if from == 0 && safe.Number > f.lookback {
			from = safe.Number - f.lookback
		}
	}
	if from > safe.Number {
		if at.Hash == (common.Hash{}) {
			return nil, false, nil
		}
		return &Batch{From: from, Block: at, Synced: true}, false, nil
	}
	to := min(from+f.rng-1, safe.Number)
	end, err := f.c.BlockAt(ctx, to)
	lap("end")
	if err != nil {
		return nil, false, err
	}
	var logs []types.Log
	if f.union {
		logs, err = f.c.LogsUnion(ctx, from, to, end.Hash, f.addrs, f.topics)
	} else {
		logs, err = f.c.Logs(ctx, from, to, f.addrs, f.topics)
	}
	lap("logs")
	if err != nil {
		// LogsUnion has classified its endpoints' refusals.
		if (errors.Is(err, errRangeLimit) || !f.union && rangeLimited(err)) && f.rng > 1 {
			f.rng /= 2
			return nil, true, nil
		}
		return nil, false, err
	}
	if !f.union {
		// The range end must not have changed while the logs were read, and
		// the log endpoint must hold the block the read quorum agreed on (K-72).
		again, err := f.c.LogsBlockAt(ctx, to)
		switch {
		case err != nil:
			return nil, true, err
		case again.Hash != end.Hash && f.c.SharedLogs():
			return nil, true, nil
		case again.Hash != end.Hash:
			return nil, false, fmt.Errorf("%w: block %d is %s on the log endpoint, %s by the read quorum", ErrLogMismatch, to, again.Hash.Hex(), end.Hash.Hex())
		}
	}
	kept := logs[:0]
	for _, l := range logs {
		if !l.Removed {
			kept = append(kept, l)
		}
	}
	err = f.fillTimes(ctx, kept)
	lap("times")
	if err != nil {
		return nil, false, err
	}
	return &Batch{From: from, Block: end, Logs: kept, Synced: to == safe.Number}, to < safe.Number, nil
}

// fillTimes sets the block timestamp of logs the node returned without one
// (it is optional in eth_getLogs), from each block's header, read once.
func (f *Follower) fillTimes(ctx context.Context, logs []types.Log) error {
	times := map[common.Hash]uint64{}
	for i := range logs {
		l := &logs[i]
		if l.BlockTimestamp != 0 {
			continue
		}
		t, ok := times[l.BlockHash]
		if !ok {
			b, err := f.c.BlockByHash(ctx, l.BlockHash)
			if err != nil {
				return err
			}
			if b.Number != l.BlockNumber {
				return fmt.Errorf("rpc: block %s is number %d, log says %d", l.BlockHash.Hex(), b.Number, l.BlockNumber)
			}
			t = uint64(b.Time.Unix())
			times[l.BlockHash] = t
		}
		l.BlockTimestamp = t
	}
	return nil
}

// rangeLimited reports an eth_getLogs error that asks for a narrower range
// or fewer results (not a rate limit, nor a node behind the range end).
func rangeLimited(err error) bool {
	m := strings.ToLower(err.Error())
	if strings.Contains(m, "rate limit") || strings.Contains(m, "429") || strings.Contains(m, "beyond current head") {
		return false
	}
	for _, s := range []string{"range", "exceed", "more than", "too many", "too large", "response size"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// filterLimited reports an eth_getLogs error refusing the number of
// addresses in the filter.
func filterLimited(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "addresses") && (strings.Contains(m, "maximum") || strings.Contains(m, "too many") || strings.Contains(m, "limit"))
}
