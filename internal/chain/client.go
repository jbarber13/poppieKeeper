// Package chain is the keeper's view of the chain: one RPC client with
// block-hash pinned reads (by strict-majority quorum over the read
// endpoints), the oracle binding, the log follower, the sender (sole nonce
// owner) and the transaction signers.
package chain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gfx-labs/ghost/utility/multicall"

	"github.com/oku-trade/poppie/internal/httpx"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
)

// rpcTimeout bounds one RPC request.
const rpcTimeout = 20 * time.Second

// headGrace is how long the head poll waits for the other endpoints once a
// strict majority has answered (a higher head among them counts).
const headGrace = 250 * time.Millisecond

// placeholder is the URL the rpc client is built on; the redacting transport
// sends every request to the real endpoint.
const placeholder = "http://rpc.invalid/"

// Endpoints are the RPC URLs (secrets: they may carry API keys).
type Endpoints struct {
	// Reads is the read quorum (K-71): pinned reads and receipts need a
	// strict majority of identical answers. Transactions go to all of
	// them; node-local queries (nonce, gas, base fee) to the first that
	// answers, in order.
	Reads []string
	// Logs serves eth_getLogs (K-72; "": Reads[0]).
	Logs string
}

// Client is the one RPC client.
type Client struct {
	reads     []*endpoint
	logs      *endpoint
	quorum    int
	chainID   *big.Int
	profile   string
	depth     uint64
	maxLag    time.Duration
	multicall common.Address
	maxCalls  int
	// readTimeout bounds one endpoint's answer to a read (0: rpcTimeout).
	readTimeout time.Duration
	log         *slog.Logger
	// base ends with Close: reads still running after their answer was
	// decided stop then at the latest.
	base context.Context
	stop context.CancelFunc

	mu     sync.Mutex
	health Health
	late   []chan struct{} // reads whose late answers are being recorded
}

// SetReadTimeout bounds each endpoint's answer to a read, so a hung
// endpoint costs at most d (the monitor and freeze path).
func (c *Client) SetReadTimeout(d time.Duration) { c.readTimeout = d }

// SetLog logs the follower's step timings at debug level.
func (c *Client) SetLog(l *slog.Logger) { c.log = l }

func (c *Client) debug(msg string, args ...any) {
	if c.log != nil {
		c.log.Debug(msg, args...)
	}
}

func dial(ctx context.Context, rawURL, name string) (*endpoint, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("rpc: endpoint must be an http(s) URL")
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	hc := &http.Client{Timeout: rpcTimeout, Transport: &httpx.Transport{Label: name, Base: base, Target: u}}
	rc, err := rpc.DialOptions(ctx, placeholder, rpc.WithHTTPClient(hc))
	if err != nil {
		return nil, fmt.Errorf("rpc: %s: dial: %w", name, err)
	}
	return &endpoint{name: name, rpc: rc}, nil
}

// Dial connects to the endpoints and checks their chain ID against the
// profile: any endpoint on another chain fails, and a strict majority of the
// read endpoints must answer (one that does not is checked before its first
// use). No error it returns, now or later, contains a URL.
func Dial(ctx context.Context, e Endpoints, p *profile.Profile) (*Client, error) {
	if len(e.Reads) == 0 {
		return nil, errors.New("rpc: no endpoint")
	}
	c := &Client{quorum: len(e.Reads)/2 + 1, chainID: new(big.Int).SetUint64(p.ChainID), profile: p.Name, depth: p.Follower.PinDepth,
		maxLag: p.Keeper.MaxHeadLag.Duration, multicall: p.Multicall, maxCalls: p.MulticallMaxCalls,
		health: Health{Dissent: map[string]string{}, Failed: map[string]int{}}}
	c.base, c.stop = context.WithCancel(context.Background())
	for i, u := range e.Reads {
		if slices.Index(e.Reads, u) != i {
			c.Close()
			return nil, fmt.Errorf("rpc: read endpoint %d repeats endpoint %d", i, slices.Index(e.Reads, u))
		}
		ep, err := dial(ctx, u, fmt.Sprintf("rpc%d", i))
		if err != nil {
			c.Close()
			return nil, err
		}
		c.reads = append(c.reads, ep)
	}
	c.logs = c.reads[0]
	if i := slices.Index(e.Reads, e.Logs); e.Logs != "" && i >= 0 {
		c.logs = c.reads[i]
	} else if e.Logs != "" {
		ep, err := dial(ctx, e.Logs, "rpclogs")
		if err != nil {
			c.Close()
			return nil, err
		}
		c.logs = ep
	}
	all := c.reads
	if !slices.Contains(all, c.logs) {
		all = append(slices.Clone(all), c.logs)
	}
	errs := make([]error, len(all))
	var wg sync.WaitGroup
	for i, ep := range all {
		wg.Go(func() { errs[i] = ep.check(ctx, c.chainID, c.profile) })
	}
	wg.Wait()
	ok := 0
	for i, err := range errs {
		if errors.Is(err, errWrongChain) {
			c.Close()
			return nil, err
		}
		if err == nil && i < len(c.reads) {
			ok++
		}
	}
	if ok < c.quorum {
		c.Close()
		return nil, fmt.Errorf("rpc: %d of %d read endpoints answered, %d needed: %w", ok, len(c.reads), c.quorum, errors.Join(errs...))
	}
	return c, nil
}

// Close closes the connections.
func (c *Client) Close() {
	c.stop()
	for _, ep := range c.reads {
		ep.rpc.Close()
	}
	if c.logs != nil && !slices.Contains(c.reads, c.logs) {
		c.logs.rpc.Close()
	}
}

// ChainID is the checked chain ID.
func (c *Client) ChainID() *big.Int { return new(big.Int).Set(c.chainID) }

// Quorum reports the read endpoint count and the agreement a read needs.
func (c *Client) Quorum() (endpoints, needed int) { return len(c.reads), c.quorum }

// primary is the first read endpoint.
func (c *Client) primary() *rpc.Client { return c.reads[0].rpc }

// header is the part of a block the keeper uses, with the hash as the node
// reports it (not recomputed).
type header struct {
	Number  hexutil.Uint64 `json:"number"`
	Hash    common.Hash    `json:"hash"`
	Time    hexutil.Uint64 `json:"timestamp"`
	BaseFee *hexutil.Big   `json:"baseFeePerGas"`
}

func (h header) block() issuer.Block {
	return issuer.Block{Number: uint64(h.Number), Hash: h.Hash, Time: time.Unix(int64(h.Time), 0).UTC()}
}

// ErrNoBlock is a block the node does not have.
var ErrNoBlock = errors.New("block not found")

// getHeader reads a block header by tag (number or "latest") or hash.
func getHeader(ctx context.Context, rc *rpc.Client, method string, arg any) (header, error) {
	var h *header
	if err := rc.CallContext(ctx, &h, method, arg, false); err != nil {
		return header{}, fmt.Errorf("rpc: block %v: %w", arg, err)
	}
	if h == nil {
		return header{}, fmt.Errorf("rpc: block %v: %w", arg, ErrNoBlock)
	}
	return *h, nil
}

func headerKey(h header) string { return h.Hash.Hex() + fmt.Sprint(uint64(h.Number), uint64(h.Time)) }

// voteHeader reads a header by quorum.
func (c *Client) voteHeader(ctx context.Context, method string, arg any) (issuer.Block, error) {
	h, err := vote(ctx, c, method, headerKey, func(ctx context.Context, rc *rpc.Client) (header, error) {
		return getHeader(ctx, rc, method, arg)
	})
	return h.block(), err
}

// headNumber is the highest block a strict majority of the read endpoints
// has reached: the lowest of the first strict majority to answer.
func (c *Client) headNumber(ctx context.Context) (uint64, error) {
	if len(c.reads) == 1 {
		ectx, done := c.endpointCtx(ctx)
		defer done()
		h, err := getHeader(ectx, c.primary(), "eth_getBlockByNumber", "latest")
		return uint64(h.Number), err
	}
	type answer struct {
		n   uint64
		err error
	}
	ch := make(chan answer, len(c.reads))
	for _, ep := range c.reads {
		go func() {
			ectx, done := c.endpointCtx(ctx)
			defer done()
			var a answer
			if a.err = ep.check(ectx, c.chainID, c.profile); a.err == nil {
				var n hexutil.Uint64
				a.err = ep.rpc.CallContext(ectx, &n, "eth_blockNumber")
				a.n = uint64(n)
			}
			ch <- a
		}()
	}
	var got []uint64
	var errs []error
	var grace <-chan time.Time // started when a majority has answered
wait:
	for pending := len(c.reads); pending > 0 && len(got)+pending >= c.quorum; pending-- {
		select {
		case <-grace:
			break wait
		case a := <-ch:
			if a.err != nil {
				errs = append(errs, a.err)
			} else if got = append(got, a.n); len(got) == c.quorum {
				grace = time.After(headGrace)
			}
		}
	}
	if len(got) < c.quorum {
		return 0, fmt.Errorf("rpc: eth_blockNumber: %w: %d of %d endpoints answered, %d needed: %w", ErrNoQuorum, len(got), len(c.reads), c.quorum, errors.Join(errs...))
	}
	slices.Sort(got)
	return got[len(got)-c.quorum], nil
}

// Head returns the latest block a strict majority of the read endpoints has.
func (c *Client) Head(ctx context.Context) (issuer.Block, error) {
	if len(c.reads) == 1 {
		ectx, done := c.endpointCtx(ctx)
		defer done()
		h, err := getHeader(ectx, c.primary(), "eth_getBlockByNumber", "latest")
		return h.block(), err
	}
	n, err := c.headNumber(ctx)
	if err != nil {
		return issuer.Block{}, err
	}
	return c.BlockAt(ctx, n)
}

// BlockAt returns block n.
func (c *Client) BlockAt(ctx context.Context, n uint64) (issuer.Block, error) {
	return c.voteHeader(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(n))
}

// BlockByHash returns the block with hash h.
func (c *Client) BlockByHash(ctx context.Context, h common.Hash) (issuer.Block, error) {
	return c.voteHeader(ctx, "eth_getBlockByHash", h)
}

// LogsBlockAt is block n as the log endpoint reports it.
func (c *Client) LogsBlockAt(ctx context.Context, n uint64) (issuer.Block, error) {
	if err := c.logs.check(ctx, c.chainID, c.profile); err != nil {
		return issuer.Block{}, err
	}
	h, err := getHeader(ctx, c.logs.rpc, "eth_getBlockByNumber", hexutil.EncodeUint64(n))
	return h.block(), err
}

// SharedLogs reports that the log endpoint is the only read endpoint (no
// second provider to cross-check the scan against).
func (c *Client) SharedLogs() bool { return len(c.reads) == 1 && c.logs == c.reads[0] }

// Safe returns the newest block the keeper treats as settled: the majority
// head minus the profile's pin depth, a block every agreeing endpoint has.
func (c *Client) Safe(ctx context.Context) (issuer.Block, error) { return c.SafeAt(ctx, c.depth) }

// SafeAt is the majority head minus depth.
func (c *Client) SafeAt(ctx context.Context, depth uint64) (issuer.Block, error) {
	n, err := c.headNumber(ctx)
	if err != nil {
		return issuer.Block{}, err
	}
	return c.BlockAt(ctx, n-min(n, depth))
}

// Pin returns the block every read of a cycle is made at (head minus the pin
// depth). It fails if that block's time trails wall clock by more than the
// profile's max head lag.
func (c *Client) Pin(ctx context.Context) (issuer.Block, error) {
	b, err := c.Safe(ctx)
	if err != nil {
		return b, err
	}
	if lag := time.Since(b.Time); lag > c.maxLag {
		return b, fmt.Errorf("rpc: pinned block %d is %s behind wall clock (limit %s)", b.Number, lag.Round(time.Second), c.maxLag)
	}
	return b, nil
}

// at is the EIP-1898 block parameter for a block hash.
func at(h common.Hash) map[string]any {
	return map[string]any{"blockHash": h, "requireCanonical": true}
}

func bytesKey(b hexutil.Bytes) string { return b.String() }

// CallAt runs eth_call at the block with hash h. A revert is a *RevertError.
func (c *Client) CallAt(ctx context.Context, msg ethereum.CallMsg, h common.Hash) ([]byte, error) {
	arg := map[string]any{"to": msg.To, "data": hexutil.Bytes(msg.Data)}
	if msg.From != (common.Address{}) {
		arg["from"] = msg.From
	}
	return vote(ctx, c, "eth_call", bytesKey, func(ctx context.Context, rc *rpc.Client) (hexutil.Bytes, error) {
		var out hexutil.Bytes
		if err := rc.CallContext(ctx, &out, "eth_call", arg, at(h)); err != nil {
			if rev := revertOf(err); rev != nil {
				return nil, rev
			}
			return nil, fmt.Errorf("rpc: eth_call: %w", err)
		}
		return out, nil
	})
}

// BalanceAt is addr's balance at the block with hash h.
func (c *Client) BalanceAt(ctx context.Context, addr common.Address, h common.Hash) (*big.Int, error) {
	v, err := vote(ctx, c, "eth_getBalance", func(v *big.Int) string { return v.String() }, func(ctx context.Context, rc *rpc.Client) (*big.Int, error) {
		var v hexutil.Big
		if err := rc.CallContext(ctx, &v, "eth_getBalance", addr, at(h)); err != nil {
			return nil, fmt.Errorf("rpc: balance: %w", err)
		}
		return (*big.Int)(&v), nil
	})
	return v, err
}

// NonceAt is addr's nonce at a block tag ("latest", "pending") on the
// primary endpoint (node-local).
func (c *Client) NonceAt(ctx context.Context, addr common.Address, tag string) (uint64, error) {
	var v hexutil.Uint64
	if err := c.primary().CallContext(ctx, &v, "eth_getTransactionCount", addr, tag); err != nil {
		return 0, fmt.Errorf("rpc: nonce (%s): %w", tag, err)
	}
	return uint64(v), nil
}

// CodeAt is the code at addr at the block with hash h.
func (c *Client) CodeAt(ctx context.Context, addr common.Address, h common.Hash) ([]byte, error) {
	return vote(ctx, c, "eth_getCode", bytesKey, func(ctx context.Context, rc *rpc.Client) (hexutil.Bytes, error) {
		var v hexutil.Bytes
		if err := rc.CallContext(ctx, &v, "eth_getCode", addr, at(h)); err != nil {
			return nil, fmt.Errorf("rpc: code: %w", err)
		}
		return v, nil
	})
}

// StorageAt is the storage word at slot of addr at the block with hash h.
func (c *Client) StorageAt(ctx context.Context, addr common.Address, slot, h common.Hash) (common.Hash, error) {
	return vote(ctx, c, "eth_getStorageAt", common.Hash.Hex, func(ctx context.Context, rc *rpc.Client) (common.Hash, error) {
		var v hexutil.Bytes
		if err := rc.CallContext(ctx, &v, "eth_getStorageAt", addr, slot, at(h)); err != nil {
			return common.Hash{}, fmt.Errorf("rpc: storage: %w", err)
		}
		if len(v) > 32 {
			return common.Hash{}, fmt.Errorf("rpc: storage: %d bytes", len(v))
		}
		return common.BytesToHash(v), nil
	})
}

// receiptKey is what the keeper uses of a receipt.
func receiptKey(r *types.Receipt) string {
	if r == nil {
		return notFound
	}
	k := fmt.Sprint(r.Status, r.BlockHash.Hex(), r.BlockNumber, r.GasUsed, r.TxHash.Hex())
	for _, l := range r.Logs {
		k += fmt.Sprint(l.Address.Hex(), l.Topics, hexutil.Bytes(l.Data), l.Index)
	}
	return k
}

// Receipt is the receipt of tx (nil, nil: not mined yet), by quorum.
func (c *Client) Receipt(ctx context.Context, tx common.Hash) (*types.Receipt, error) {
	return vote(ctx, c, "eth_getTransactionReceipt", receiptKey, func(ctx context.Context, rc *rpc.Client) (*types.Receipt, error) {
		var r *types.Receipt
		if err := rc.CallContext(ctx, &r, "eth_getTransactionReceipt", tx); err != nil {
			return nil, fmt.Errorf("rpc: receipt: %w", err)
		}
		return r, nil
	})
}

// Tx is the part of a transaction the monitor attributes events with.
type Tx struct {
	From  common.Address `json:"from"`
	Input hexutil.Bytes  `json:"input"`
}

// TxByHash is transaction h's sender and input, by quorum (ErrNoBlock: unknown).
func (c *Client) TxByHash(ctx context.Context, h common.Hash) (Tx, error) {
	return vote(ctx, c, "eth_getTransactionByHash", func(t Tx) string { return t.From.Hex() + t.Input.String() },
		func(ctx context.Context, rc *rpc.Client) (Tx, error) {
			var t *Tx
			if err := rc.CallContext(ctx, &t, "eth_getTransactionByHash", h); err != nil {
				return Tx{}, fmt.Errorf("rpc: transaction: %w", err)
			}
			if t == nil {
				return Tx{}, fmt.Errorf("rpc: transaction %s: %w", h.Hex(), ErrNoBlock)
			}
			return *t, nil
		})
}

// Logs runs eth_getLogs over [from, to] on the log endpoint.
func (c *Client) Logs(ctx context.Context, from, to uint64, addrs []common.Address, topics []common.Hash) ([]types.Log, error) {
	if err := c.logs.check(ctx, c.chainID, c.profile); err != nil {
		return nil, err
	}
	q := ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(from), ToBlock: new(big.Int).SetUint64(to), Addresses: addrs}
	if len(topics) > 0 {
		q.Topics = [][]common.Hash{topics}
	}
	logs, err := ethclient.NewClient(c.logs.rpc).FilterLogs(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("rpc: logs [%d,%d]: %w", from, to, err)
	}
	return logs, nil
}

// LogsUnion runs eth_getLogs over [from, to] on every endpoint and returns
// the union (by transaction and log index) of the endpoints that also hold
// block to at hash end: a log is accepted once any of them returns it
// (Monitor.md 2.2). An endpoint that refused a range is asked in chunks of
// half the refused size from then on, at most maxChunks of them (wider
// ranges skip it); one that refused the filter is not asked again. It fails
// when none served the range: with errRangeLimit when a range limit kept
// any from serving and none disagreed on the range end.
func (c *Client) LogsUnion(ctx context.Context, from, to uint64, end common.Hash, addrs []common.Address, topics []common.Hash) ([]types.Log, error) {
	eps := c.reads
	if !slices.Contains(eps, c.logs) {
		eps = append(slices.Clone(eps), c.logs)
	}
	type result struct {
		logs []types.Log
		err  error
		skip bool
	}
	res := make([]result, len(eps))
	limited := false
	var wg sync.WaitGroup
	for i, ep := range eps {
		r := &res[i]
		if lim := ep.logRange.Load(); ep.noLogs.Load() || (lim > 0 && to-from+1 > lim*maxChunks) {
			r.skip, limited = true, limited || !ep.noLogs.Load()
			continue
		}
		wg.Go(func() {
			ectx, done := c.endpointCtx(ctx)
			defer done()
			t0 := time.Now()
			defer func() {
				c.debug("logs", "endpoint", ep.name, "from", from, "to", to, "ms", time.Since(t0).Milliseconds(), "n", len(r.logs), "err", fmt.Sprint(r.err))
			}()
			if r.err = ep.check(ectx, c.chainID, c.profile); r.err != nil {
				return
			}
			if r.logs, r.err = c.chunkedLogs(ectx, ep, from, to, addrs, topics); r.err != nil {
				return
			}
			h, err := getHeader(ectx, ep.rpc, "eth_getBlockByNumber", hexutil.EncodeUint64(to))
			if err == nil && h.Hash != end {
				err = fmt.Errorf("%w: block %d is %s on %s, %s by the read quorum", ErrLogMismatch, to, h.Hash.Hex(), ep.name, end.Hex())
			}
			r.err = err
		})
	}
	wg.Wait()
	var out []types.Log
	var errs []error
	seen := map[string]bool{}
	served, mismatch := false, false
	for i, r := range res {
		if r.skip {
			continue
		}
		if r.err != nil && (rangeLimited(r.err) || filterLimited(r.err)) {
			limited = limited || rangeLimited(r.err)
			errs = append(errs, r.err)
			continue
		}
		if ctx.Err() == nil {
			eps[i].note(r.err == nil)
		}
		if r.err != nil {
			if errors.Is(r.err, ErrLogMismatch) {
				mismatch = true
				c.mu.Lock()
				c.health.Dissent[eps[i].name] = r.err.Error()
				c.mu.Unlock()
			}
			errs = append(errs, r.err)
			continue
		}
		served = true
		for _, l := range r.logs {
			if k := fmt.Sprint(l.TxHash.Hex(), l.Index); !seen[k] {
				seen[k] = true
				out = append(out, l)
			}
		}
	}
	switch {
	case served:
	case limited && !mismatch:
		return nil, errors.Join(append([]error{fmt.Errorf("rpc: logs [%d,%d]: %w", from, to, errRangeLimit)}, errs...)...)
	default:
		return nil, errors.Join(errs...)
	}
	slices.SortFunc(out, func(a, b types.Log) int {
		return cmp.Or(cmp.Compare(a.BlockNumber, b.BlockNumber), cmp.Compare(a.Index, b.Index))
	})
	return out, nil
}

// maxChunks is the most getLogs calls LogsUnion makes to one endpoint for
// one range.
const maxChunks = 4

// errRangeLimit is a range no endpoint served for its range limits.
var errRangeLimit = errors.New("eth_getLogs range limit")

// chunkedLogs runs eth_getLogs over [from, to] on ep, concurrently in
// chunks of its known range limit. A refused range lowers the limit; a
// refused filter stops LogsUnion from asking ep again.
func (c *Client) chunkedLogs(ctx context.Context, ep *endpoint, from, to uint64, addrs []common.Address, topics []common.Hash) ([]types.Log, error) {
	size := to - from + 1
	if lim := ep.logRange.Load(); lim > 0 {
		size = lim
	}
	var parts [][]types.Log
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for lo := from; lo <= to; lo += size {
		hi := min(lo+size-1, to)
		wg.Go(func() {
			q := ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(lo), ToBlock: new(big.Int).SetUint64(hi), Addresses: addrs}
			if len(topics) > 0 {
				q.Topics = [][]common.Hash{topics}
			}
			logs, err := ethclient.NewClient(ep.rpc).FilterLogs(ctx, q)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				switch err = fmt.Errorf("rpc: %s: logs [%d,%d]: %w", ep.name, lo, hi, err); {
				case rangeLimited(err):
					ep.limitRange((hi - lo + 1) / 2)
				case filterLimited(err) && !ep.noLogs.Swap(true) && c.log != nil:
					c.log.Warn("endpoint refuses the log filter: no longer asked for logs", "event", "logs_filter_refused", "endpoint", ep.name, "error", err.Error())
				}
				errs = append(errs, err)
				return
			}
			parts = append(parts, logs)
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, errs[0]
	}
	return slices.Concat(parts...), nil
}

// Aggregate runs Multicall3 aggregate3 at the pinned block, in batches of at
// most the profile's multicall_max_calls. It implements issuer.Caller.
func (c *Client) Aggregate(ctx context.Context, calls []multicall.Call3, b issuer.Block) ([]*multicall.CallResult, error) {
	out := make([]*multicall.CallResult, 0, len(calls))
	for start := 0; start < len(calls); start += c.maxCalls {
		part := calls[start:min(start+c.maxCalls, len(calls))]
		raw, err := c.CallAt(ctx, ethereum.CallMsg{To: &c.multicall, Data: multicall.EncodeAggregate3(part)}, b.Hash)
		if err != nil {
			return nil, fmt.Errorf("multicall at block %d: %w", b.Number, err)
		}
		res, err := multicall.DecodeResult(raw)
		if err != nil {
			return nil, fmt.Errorf("multicall at block %d: decode: %w", b.Number, err)
		}
		if len(res) != len(part) {
			return nil, fmt.Errorf("multicall at block %d: %d results for %d calls", b.Number, len(res), len(part))
		}
		out = append(out, res...)
	}
	return out, nil
}

var _ issuer.Caller = (*Client)(nil)
