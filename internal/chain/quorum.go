package chain

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"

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

// TakeHealth returns and resets the quorum's dissent and failures.
func (c *Client) TakeHealth() Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.health
	c.health = Health{Dissent: map[string]string{}, Failed: map[string]int{}}
	return h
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

// vote runs call on every read endpoint and returns the answer (value or
// revert) a strict majority of the configured read endpoints gave, keyed by
// key. With one endpoint it is a plain call. Endpoints outside the majority
// are recorded as dissent; failures are counted.
func vote[T any](ctx context.Context, c *Client, method string, key func(T) string, call func(context.Context, *rpc.Client) (T, error)) (T, error) {
	if len(c.reads) == 1 {
		return call(ctx, c.reads[0].rpc)
	}
	type answer struct {
		v   T
		err error
		key string // "" : did not vote
	}
	ans := make([]answer, len(c.reads))
	var wg sync.WaitGroup
	for i, ep := range c.reads {
		wg.Go(func() {
			if err := ep.check(ctx, c.chainID, c.profile); err != nil {
				ans[i].err = err
				return
			}
			v, err := call(ctx, ep.rpc)
			ans[i] = answer{v: v, err: err, key: voteKey(err)}
			if err == nil {
				ans[i].key = key(v)
			}
		})
	}
	wg.Wait()
	count := map[string]int{}
	for _, a := range ans {
		if a.key != "" {
			count[a.key]++
		}
	}
	win := ""
	for k, n := range count {
		if n >= c.quorum {
			win = k
		}
	}
	c.mu.Lock()
	var errs []string
	for i, a := range ans {
		name := c.reads[i].name
		switch {
		case errors.Is(a.err, errWrongChain):
			c.health.Dissent[name] = a.err.Error()
		case a.key == "":
			c.health.Failed[name]++
			errs = append(errs, a.err.Error())
		case win != "" && a.key != win && a.key != notFound && win != notFound:
			c.health.Dissent[name] = fmt.Sprintf("%s: answer differs from %d of %d endpoints", method, count[win], len(c.reads))
		}
	}
	c.mu.Unlock()
	if win == "" {
		var zero T
		best := slices.Max(append(slices.Collect(maps.Values(count)), 0))
		return zero, fmt.Errorf("rpc: %s: %w: at most %d of %d endpoints agree, %d needed (errors: %s)",
			method, ErrNoQuorum, best, len(c.reads), c.quorum, strings.Join(errs, "; "))
	}
	for _, a := range ans {
		if a.key == win {
			return a.v, a.err
		}
	}
	panic("unreachable")
}
