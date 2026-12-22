package chain

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// ErrNoQuorum is a read no strict majority of the read endpoints agreed on.
var ErrNoQuorum = errors.New("no quorum")

// errWrongChain marks an endpoint that answered another chain ID.
var errWrongChain = errors.New("wrong chain")

// endpoint is one RPC endpoint. Its chain ID is checked before it is used.
type endpoint struct {
	name string // rpc0, rpc1, ... (never the URL)
	rpc  *rpc.Client
	mu   sync.Mutex
	ok   bool  // chain ID checked
	bad  error // wrong chain: never used again
	// fails counts the reads in a row it failed or did not answer in time.
	fails atomic.Int64
	// logRange is the widest getLogs range it may accept (0: none refused
	// yet); noLogs: it refused the log filter itself (LogsUnion skips it).
	logRange atomic.Uint64
	noLogs   atomic.Bool
}

// limitRange lowers logRange to n.
func (ep *endpoint) limitRange(n uint64) {
	n = max(n, 1)
	for {
		old := ep.logRange.Load()
		if (old != 0 && old <= n) || ep.logRange.CompareAndSwap(old, n) {
			return
		}
	}
}

func (ep *endpoint) note(ok bool) {
	if ok {
		ep.fails.Store(0)
	} else {
		ep.fails.Add(1)
	}
}

// check verifies the endpoint's chain ID once.
func (ep *endpoint) check(ctx context.Context, want *big.Int, profile string) error {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	switch {
	case ep.bad != nil:
		return ep.bad
	case ep.ok:
		return nil
	}
	var id hexutil.Big
	if err := ep.rpc.CallContext(ctx, &id, "eth_chainId"); err != nil {
		return fmt.Errorf("rpc: %s: chain id: %w", ep.name, err)
	}
	if id.ToInt().Cmp(want) != 0 {
		ep.bad = fmt.Errorf("rpc: %s: %w: chain id %s, profile %s expects %s", ep.name, errWrongChain, id.ToInt(), profile, want)
		return ep.bad
	}
	ep.ok = true
	return nil
}

// Health is what the read quorum saw since the last TakeHealth.
type Health struct {
	// Dissent: endpoint name -> its last answer that differed from the
	// majority (or its wrong chain).
	Dissent map[string]string
	// Failed: endpoint name -> failed requests.
	Failed map[string]int
}

// TakeHealth returns and resets the quorum's dissent and failures, once
// the late answers of the reads made so far are in (each bounded by the
// read timeout).
func (c *Client) TakeHealth() Health {
	c.mu.Lock()
	late := slices.Clone(c.late)
	c.mu.Unlock()
	for _, d := range late {
		<-d
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.health
	c.health = Health{Dissent: map[string]string{}, Failed: map[string]int{}}
	return h
}

// Dead are the read endpoints whose last n reads or more failed or went
// unanswered within the read timeout.
func (c *Client) Dead(n int64) []string {
	var out []string
	for _, ep := range c.reads {
		if ep.fails.Load() >= n {
			out = append(out, ep.name)
		}
	}
	return out
}

// notFound is the vote key of an answer that has no such block or receipt:
// it counts toward a majority but never as dissent (a lagging endpoint).
const notFound = "not found"

// voteKey is the key an error votes with ("" for an error that does not
// vote): a revert votes by its data, a missing block as not found.
func voteKey(err error) string {
	var rv *RevertError
	if errors.As(err, &rv) {
		return "revert:" + hex.EncodeToString(rv.Data)
	}
	if errors.Is(err, ErrNoBlock) {
		return notFound
	}
	return ""
}

// endpointCtx bounds one endpoint's call: the read timeout, the caller's
// ctx and Close.
func (c *Client) endpointCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := c.readTimeout
	if d == 0 {
		d = rpcTimeout
	}
	ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	s1, s2 := context.AfterFunc(ctx, cancel), context.AfterFunc(c.base, cancel)
	return ectx, func() { s1(); s2(); cancel() }
}

type answer[T any] struct {
	ep  int
	v   T
	err error
	key string // "": did not vote
}

// vote runs call on every read endpoint and returns the answer (value or
// revert) a strict majority of the configured read endpoints gave, keyed by
// key, as soon as it has it (or as soon as no majority is possible). With
// one endpoint it is a plain call. Endpoints outside the majority are
// recorded as dissent and failures counted, those that answer later too
// (each endpoint bounded by its read timeout).
func vote[T any](ctx context.Context, c *Client, method string, key func(T) string, call func(context.Context, *rpc.Client) (T, error)) (T, error) {
	if len(c.reads) == 1 {
		ectx, done := c.endpointCtx(ctx)
		defer done()
		v, err := call(ectx, c.reads[0].rpc)
		if ctx.Err() == nil {
			c.reads[0].note(err == nil || voteKey(err) != "")
		}
		return v, err
	}
	ch := make(chan answer[T], len(c.reads))
	for i, ep := range c.reads {
		go func() {
			ectx, done := c.endpointCtx(ctx)
			defer done()
			a := answer[T]{ep: i}
			if a.err = ep.check(ectx, c.chainID, c.profile); a.err == nil {
				a.v, a.err = call(ectx, ep.rpc)
				a.key = voteKey(a.err)
				if a.err == nil {
					a.key = key(a.v)
				}
			}
			ch <- a
		}()
	}
	count := map[string]int{}
	var got []answer[T]
	win, best := "", 0
	for len(got) < len(c.reads) && win == "" && best+len(c.reads)-len(got) >= c.quorum {
		a := <-ch
		got = append(got, a)
		if a.key != "" {
			count[a.key]++
			best = max(best, count[a.key])
			if count[a.key] >= c.quorum {
				win = a.key
			}
		}
	}
	errs := record(ctx, c, method, got, win, count[win])
	if rest := len(c.reads) - len(got); rest > 0 {
		n, done := count[win], make(chan struct{})
		c.mu.Lock()
		c.late = append(c.late, done)
		c.mu.Unlock()
		go func() {
			late := make([]answer[T], rest)
			for i := range late {
				late[i] = <-ch
			}
			record(ctx, c, method, late, win, n)
			c.mu.Lock()
			c.late = slices.DeleteFunc(c.late, func(d chan struct{}) bool { return d == done })
			c.mu.Unlock()
			close(done)
		}()
	}
	if win == "" {
		var zero T
		return zero, fmt.Errorf("rpc: %s: %w: at most %d of %d endpoints agree, %d needed (errors: %s)",
			method, ErrNoQuorum, best, len(c.reads), c.quorum, strings.Join(errs, "; "))
	}
	for _, a := range got {
		if a.key == win {
			return a.v, a.err
		}
	}
	panic("unreachable")
}

// record notes the answers' dissent from win (agreed by n) and their
// failures, and returns the failures' texts. A failure after the caller
// gave up is not the endpoint's.
func record[T any](ctx context.Context, c *Client, method string, as []answer[T], win string, n int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []string
	for _, a := range as {
		ep := c.reads[a.ep]
		if a.key == "" && ctx.Err() != nil {
			continue
		}
		ep.note(a.key != "")
		switch {
		case errors.Is(a.err, errWrongChain):
			c.health.Dissent[ep.name] = a.err.Error()
		case a.key == "":
			c.health.Failed[ep.name]++
			errs = append(errs, a.err.Error())
		case win != "" && a.key != win && a.key != notFound && win != notFound:
			c.health.Dissent[ep.name] = fmt.Sprintf("%s: answer differs from %d of %d endpoints", method, n, len(c.reads))
		}
	}
	return errs
}
