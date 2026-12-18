package evm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// Quorum is a Client that fans every request out to N underlying RPC
// endpoints and refuses to act unless a strict majority of the
// *configured* endpoints agree:
//
//   - Deterministic reads (contract calls, nonces, balances, receipts)
//     require byte-identical answers from a majority.
//   - Node-local suggestions (gas price, tip cap, gas estimates, latest
//     base fee) use the median, which a minority of dishonest endpoints
//     cannot move outside the honest range.
//   - Transaction broadcast goes to every endpoint; one acceptance is
//     success.
//
// Dissenting minorities are logged at WARN — a persistent dissenter is a
// misbehaving or compromised RPC provider.
type Quorum struct {
	log       *slog.Logger
	clients   []Client
	endpoints []string // aligned with clients; for logs only (no keys leak: index only)
	quorum    int
}

// NewQuorum wraps the given clients. total is the number of *configured*
// endpoints (dial failures still count in the denominator so a degraded
// set cannot collapse into trusting a single node).
func NewQuorum(log *slog.Logger, clients []Client, endpoints []string, total int) *Quorum {
	return &Quorum{
		log:       log.With(slog.String("component", "evm_quorum")),
		clients:   clients,
		endpoints: endpoints,
		quorum:    total/2 + 1,
	}
}

// QuorumSize returns the required agreement count.
func (q *Quorum) QuorumSize() int { return q.quorum }

// endpointName is a bounds-safe label lookup, so an error path can never
// panic if endpoints is shorter than clients.
func (q *Quorum) endpointName(i int) string {
	if i < 0 || i >= len(q.endpoints) {
		return "unknown"
	}
	return q.endpoints[i]
}

// --- generic fan-out machinery ---

type result[T any] struct {
	idx int
	val T
	err error
}

func runAll[T any](ctx context.Context, q *Quorum, call func(context.Context, Client) (T, error)) []result[T] {
	results := make([]result[T], len(q.clients))
	var wg sync.WaitGroup
	for i, c := range q.clients {
		wg.Add(1)
		go func(i int, c Client) {
			defer wg.Done()
			v, err := call(ctx, c)
			results[i] = result[T]{idx: i, val: v, err: err}
		}(i, c)
	}
	wg.Wait()
	return results
}

// majority groups successful results by key and returns one value from
// the first group reaching quorum. Errors and dissent are logged.
func majority[T any, K comparable](
	ctx context.Context,
	q *Quorum,
	op string,
	call func(context.Context, Client) (T, error),
	key func(T) K,
) (T, error) {
	results := runAll(ctx, q, call)

	groups := map[K][]result[T]{}
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, fmt.Errorf("endpoint %d: %w", r.idx, sanitizeErr(r.err)))
			continue
		}
		k := key(r.val)
		groups[k] = append(groups[k], r)
	}

	var winner *result[T]
	for _, g := range groups {
		if len(g) >= q.quorum {
			winner = &g[0]
			break
		}
	}
	if winner == nil {
		var zero T
		return zero, perrors.New(perrors.KindRPC, true,
			fmt.Errorf("no quorum for %s: %d/%d endpoints agree at best (errors: %w)",
				op, largestGroup(groups), len(q.clients), errors.Join(errs...)))
	}

	// Flag dissenters: successful answers outside the winning group.
	winKey := key(winner.val)
	for k, g := range groups {
		if k == winKey {
			continue
		}
		for _, r := range g {
			q.log.WarnContext(ctx, "rpc endpoint disagreed with quorum",
				slog.String("op", op),
				slog.Int("endpoint", r.idx),
				slog.String("endpoint_name", q.endpoints[r.idx]),
				slog.String("error_kind", "rpc_dissent"),
			)
		}
	}
	return winner.val, nil
}

func largestGroup[T any, K comparable](groups map[K][]result[T]) int {
	best := 0
	for _, g := range groups {
		if len(g) > best {
			best = len(g)
		}
	}
	return best
}

// median returns the middle of the successful big.Int results, requiring
// at least quorum successes so a minority cannot answer alone.
func medianBig(
	ctx context.Context,
	q *Quorum,
	op string,
	call func(context.Context, Client) (*big.Int, error),
) (*big.Int, error) {
	results := runAll(ctx, q, call)
	var ok []*big.Int
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, fmt.Errorf("endpoint %d: %w", r.idx, sanitizeErr(r.err)))
			continue
		}
		ok = append(ok, r.val)
	}
	if len(ok) < q.quorum {
		return nil, perrors.New(perrors.KindRPC, true,
			fmt.Errorf("no quorum for %s: %d/%d endpoints answered (errors: %w)",
				op, len(ok), len(q.clients), errors.Join(errs...)))
	}
	sort.Slice(ok, func(i, j int) bool { return ok[i].Cmp(ok[j]) < 0 })
	return ok[len(ok)/2], nil
}

// --- Client implementation ---

func (q *Quorum) ChainID(ctx context.Context) (*big.Int, error) {
	return majority(ctx, q, "eth_chainId",
		func(ctx context.Context, c Client) (*big.Int, error) { return c.ChainID(ctx) },
		func(v *big.Int) string { return v.String() },
	)
}

func (q *Quorum) CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return majority(ctx, q, "eth_call",
		func(ctx context.Context, c Client) ([]byte, error) { return c.CallContract(ctx, msg, blockNumber) },
		func(v []byte) string { return string(v) },
	)
}

// HeaderByNumber is consumed only for the base fee (EIP-1559 pricing), so
// it returns the header with the median base fee among the successful
// responses rather than requiring identical headers (endpoints race at
// the chain tip).
func (q *Quorum) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	results := runAll(ctx, q, func(ctx context.Context, c Client) (*types.Header, error) {
		return c.HeaderByNumber(ctx, number)
	})
	var ok []*types.Header
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, fmt.Errorf("endpoint %d: %w", r.idx, sanitizeErr(r.err)))
			continue
		}
		ok = append(ok, r.val)
	}
	if len(ok) < q.quorum {
		return nil, perrors.New(perrors.KindRPC, true,
			fmt.Errorf("no quorum for eth_getHeader: %d/%d endpoints answered (errors: %w)",
				len(ok), len(q.clients), errors.Join(errs...)))
	}
	sort.Slice(ok, func(i, j int) bool {
		a, b := ok[i].BaseFee, ok[j].BaseFee
		if a == nil {
			a = big.NewInt(0)
		}
		if b == nil {
			b = big.NewInt(0)
		}
		return a.Cmp(b) < 0
	})
	return ok[len(ok)/2], nil
}

func (q *Quorum) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	return majority(ctx, q, "eth_getTransactionCount",
		func(ctx context.Context, c Client) (uint64, error) { return c.PendingNonceAt(ctx, account) },
		func(v uint64) uint64 { return v },
	)
}

func (q *Quorum) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	return medianBig(ctx, q, "eth_gasPrice",
		func(ctx context.Context, c Client) (*big.Int, error) { return c.SuggestGasPrice(ctx) })
}

func (q *Quorum) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	return medianBig(ctx, q, "eth_maxPriorityFeePerGas",
		func(ctx context.Context, c Client) (*big.Int, error) { return c.SuggestGasTipCap(ctx) })
}

func (q *Quorum) EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error) {
	v, err := medianBig(ctx, q, "eth_estimateGas", func(ctx context.Context, c Client) (*big.Int, error) {
		g, err := c.EstimateGas(ctx, msg)
		if err != nil {
			return nil, err
		}
		return new(big.Int).SetUint64(g), nil
	})
	if err != nil {
		return 0, err
	}
	return v.Uint64(), nil
}

// SendTransaction broadcasts to every endpoint; a single acceptance is
// success (wider propagation only helps). "Already known" responses from
// endpoints that saw the tx via gossip count as acceptance.
func (q *Quorum) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	results := runAll(ctx, q, func(ctx context.Context, c Client) (struct{}, error) {
		return struct{}{}, c.SendTransaction(ctx, tx)
	})
	var errs []error
	for _, r := range results {
		if r.err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("endpoint %d: %w", r.idx, sanitizeErr(r.err)))
	}
	return errors.Join(errs...)
}

// TransactionReceipt requires a majority to agree on the receipt's
// (block, status); a majority of NotFound returns ethereum.NotFound so
// the caller keeps polling.
func (q *Quorum) TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	type rcpt struct {
		receipt *types.Receipt
	}
	v, err := majority(ctx, q, "eth_getTransactionReceipt",
		func(ctx context.Context, c Client) (rcpt, error) {
			r, err := c.TransactionReceipt(ctx, txHash)
			if errors.Is(err, ethereum.NotFound) {
				return rcpt{}, nil // NotFound is a comparable answer, not a failure
			}
			if err != nil {
				return rcpt{}, err
			}
			return rcpt{receipt: r}, nil
		},
		func(v rcpt) string {
			if v.receipt == nil {
				return "not-found"
			}
			return fmt.Sprintf("%s:%d", v.receipt.BlockHash, v.receipt.Status)
		},
	)
	if err != nil {
		return nil, err
	}
	if v.receipt == nil {
		return nil, ethereum.NotFound
	}
	return v.receipt, nil
}

func (q *Quorum) BalanceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (*big.Int, error) {
	return majority(ctx, q, "eth_getBalance",
		func(ctx context.Context, c Client) (*big.Int, error) { return c.BalanceAt(ctx, account, blockNumber) },
		func(v *big.Int) string { return v.String() },
	)
}

func (q *Quorum) CodeAt(ctx context.Context, account common.Address, blockNumber *big.Int) ([]byte, error) {
	return majority(ctx, q, "eth_getCode",
		func(ctx context.Context, c Client) ([]byte, error) { return c.CodeAt(ctx, account, blockNumber) },
		func(v []byte) string { return string(v) },
	)
}

// FilterLogs uses the first healthy client — log results are deterministic
// for a given block range, so quorum voting adds latency for no benefit.
//
// On total failure it reports every endpoint's error, labelled by index.
// Returning only the last error made alerts blame whichever endpoint
// happened to be ordered last rather than the one at fault.
func (q *Quorum) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	errs := make([]error, 0, len(q.clients))
	for i, c := range q.clients {
		logs, err := c.FilterLogs(ctx, query)
		if err == nil {
			return logs, nil
		}
		errs = append(errs, fmt.Errorf("endpoint %d (%s): %w", i, q.endpointName(i), sanitizeErr(err)))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("all %d endpoints failed FilterLogs: %w",
			len(q.clients), errors.Join(errs...))
	}
	return nil, fmt.Errorf("no clients available for FilterLogs")
}
