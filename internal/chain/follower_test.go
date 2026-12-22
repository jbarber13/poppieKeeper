package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// fakeNode is a JSON-RPC endpoint with a head and an eth_getLogs range limit.
type fakeNode struct {
	mu       sync.Mutex
	chainID  uint64
	head     uint64
	limit    uint64 // widest accepted getLogs range (0: none)
	maxAddrs int    // most addresses accepted in a getLogs filter (0: any)
	ranges   [][2]uint64
	logsErr  string
	lastPath string
	// logs are returned by eth_getLogs when inside the range; byHash counts
	// eth_getBlockByHash calls.
	logs   []map[string]any
	byHash int
	// Quorum tests: salt changes every block hash (a node on another
	// fork); stable dates headers blockTime(n) instead of now, so nodes
	// agree; call answers eth_call (revert: a revert with that data);
	// receipt answers eth_getTransactionReceipt (nil: not mined); down
	// fails every request but eth_chainId with HTTP 500.
	salt    string
	stable  bool
	call    string
	revert  string
	receipt map[string]any
	down    bool
	// delay holds every answer but eth_chainId (a slow or hung endpoint).
	delay time.Duration
}

func (f *fakeNode) hash(n uint64) common.Hash {
	if f.salt == "" {
		return blockHash(n)
	}
	return crypto.Keccak256Hash([]byte(f.salt + fmt.Sprint(n)))
}

// blockTime is the timestamp eth_getBlockByHash reports for block n.
func blockTime(n uint64) uint64 { return 1_700_000_000 + n }

func blockHash(n uint64) common.Hash { return crypto.Keccak256Hash([]byte(fmt.Sprint(n))) }

func (f *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	d := f.delay
	f.mu.Unlock()
	if d > 0 && req.Method != "eth_chainId" {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPath = r.URL.Path
	if f.down && req.Method != "eth_chainId" {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	var result any
	var rerr map[string]any
	switch req.Method {
	case "eth_chainId":
		result = hexutil.Uint64(f.chainID)
	case "eth_getBlockByNumber":
		var tag string
		_ = json.Unmarshal(req.Params[0], &tag)
		n := f.head
		if tag != "latest" {
			v, _ := hexutil.DecodeUint64(tag)
			n = v
		}
		if n > f.head {
			result = nil
			break
		}
		ts := uint64(time.Now().Unix())
		if f.stable {
			ts = blockTime(n)
		}
		result = map[string]any{"number": hexutil.Uint64(n), "hash": f.hash(n), "timestamp": hexutil.Uint64(ts)}
	case "eth_blockNumber":
		result = hexutil.Uint64(f.head)
	case "eth_call":
		result = f.call
		if f.revert != "" {
			rerr = map[string]any{"code": 3, "message": "execution reverted", "data": f.revert}
		}
	case "eth_getTransactionReceipt":
		result = f.receipt
	case "eth_getBlockByHash":
		f.byHash++
		var h common.Hash
		_ = json.Unmarshal(req.Params[0], &h)
		for n := uint64(0); n <= f.head; n++ {
			if f.hash(n) == h {
				result = map[string]any{"number": hexutil.Uint64(n), "hash": h, "timestamp": hexutil.Uint64(blockTime(n))}
			}
		}
	case "eth_getLogs":
		var q struct {
			FromBlock, ToBlock hexutil.Uint64
			Address            []common.Address
		}
		_ = json.Unmarshal(req.Params[0], &q)
		f.ranges = append(f.ranges, [2]uint64{uint64(q.FromBlock), uint64(q.ToBlock)})
		switch {
		case f.logsErr != "":
			rerr = map[string]any{"code": -32000, "message": f.logsErr}
		case f.maxAddrs > 0 && len(q.Address) > f.maxAddrs:
			rerr = map[string]any{"code": -32602, "message": fmt.Sprintf("A maximum of %d addresses is allowed.", f.maxAddrs)}
		case f.limit > 0 && uint64(q.ToBlock-q.FromBlock)+1 > f.limit:
			rerr = map[string]any{"code": -32602, "message": fmt.Sprintf("query exceeds max block range %d", f.limit)}
		default:
			out := []any{}
			for _, l := range f.logs {
				if n := uint64(l["blockNumber"].(hexutil.Uint64)); n >= uint64(q.FromBlock) && n <= uint64(q.ToBlock) {
					out = append(out, l)
				}
			}
			result = out
		}
	default:
		rerr = map[string]any{"code": -32601, "message": "method not found"}
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = result
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func fakeClient(t *testing.T, f *fakeNode, mut func(*profile.Profile)) (*Client, *profile.Profile) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	f.chainID = p.ChainID
	if mut != nil {
		mut(p)
	}
	c, err := Dial(context.Background(), Endpoints{Reads: []string{srv.URL + "/v2/" + secretKey}}, p)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c, p
}

// The follower starts at the widest range and halves it on a range-limit
// error until the node accepts it, then keeps the narrower range.
func TestFollowerHalvesRangeOnLimit(t *testing.T) {
	f := &fakeNode{head: 10_100, limit: 1500}
	c, p := fakeClient(t, f, func(p *profile.Profile) {
		p.Follower.PinDepth, p.Follower.MaxRangeBlocks, p.Follower.StartBlock = 100, 10_000, 1
	})
	fl := NewFollower(c, p)
	fl.poll = time.Millisecond
	out := make(chan Batch, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { _ = fl.Run(ctx, state.Cursor{}, out); close(done) }()

	next := uint64(1)
	for next <= 10_000 {
		b := <-out
		require.NoError(t, b.Err)
		require.Equal(t, next, b.From)
		require.Equal(t, blockHash(b.Block.Number), b.Block.Hash)
		next = b.Block.Number + 1
	}
	require.EqualValues(t, 10_001, next, "stops at head minus pin depth")
	cancel()
	<-done

	f.mu.Lock()
	defer f.mu.Unlock()
	want := [][2]uint64{{1, 10_000}, {1, 5_000}, {1, 2_500}, {1, 1_250}, {1_251, 2_500}}
	require.Equal(t, want, f.ranges[:len(want)])
	require.Equal(t, uint64(1_250), fl.rng)
}

func TestFollowerBootstrapLookbackAndErrors(t *testing.T) {
	f := &fakeNode{head: 5000, logsErr: "upstream rate limit exceeded (429)"}
	c, p := fakeClient(t, f, func(p *profile.Profile) {
		p.Follower.PinDepth, p.Follower.InitialLookbackBlocks, p.Follower.MaxRangeBlocks, p.Follower.StartBlock = 10, 3000, 1000, 0
	})
	fl := NewFollower(c, p)
	fl.poll = time.Millisecond
	out := make(chan Batch, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = fl.Run(ctx, state.Cursor{}, out) }()

	// A rate limit is a failed poll, not a narrower range.
	b := <-out
	require.ErrorContains(t, b.Err, "rate limit")
	require.NotContains(t, b.Err.Error(), secretKey)
	b = <-out
	require.Error(t, b.Err)

	f.mu.Lock()
	f.logsErr = ""
	f.mu.Unlock()
	for b = <-out; b.Err != nil; b = <-out {
	}
	require.EqualValues(t, 4990-3000, b.From, "safe block minus the lookback")
	require.EqualValues(t, 4990-3000+999, b.Block.Number)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.ranges {
		require.Equal(t, [2]uint64{1990, 2989}, r)
	}
}

// Only the batch that reaches the safe block is synced; an idle poll sends
// an empty synced batch for the cursor block.
func TestFollowerSyncedAndIdle(t *testing.T) {
	f := &fakeNode{head: 30}
	c, p := fakeClient(t, f, func(p *profile.Profile) {
		p.Follower.PinDepth, p.Follower.MaxRangeBlocks, p.Follower.StartBlock = 5, 10, 1
	})
	fl := NewFollower(c, p)
	fl.poll = time.Millisecond
	out := make(chan Batch, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = fl.Run(ctx, state.Cursor{}, out) }()

	for _, want := range []struct {
		from, to uint64
		synced   bool
	}{{1, 10, false}, {11, 20, false}, {21, 25, true}, {26, 25, true}} {
		b := <-out
		require.NoError(t, b.Err)
		require.Equal(t, want.from, b.From)
		require.Equal(t, want.to, b.Block.Number)
		require.Equal(t, blockHash(want.to), b.Block.Hash)
		require.Equal(t, want.synced, b.Synced, "batch %d..%d", want.from, want.to)
		if want.from > want.to {
			require.Empty(t, b.Logs)
		}
	}
}

func TestFollowerReorgAtCursor(t *testing.T) {
	f := &fakeNode{head: 50}
	c, p := fakeClient(t, f, func(p *profile.Profile) { p.Follower.PinDepth = 0 })
	fl := NewFollower(c, p)
	out := make(chan Batch, 1)
	err := fl.Run(context.Background(), state.Cursor{Number: 40, Hash: common.Hash{7}}, out)
	require.ErrorIs(t, err, ErrReorg)
	b := <-out
	require.True(t, b.Reorg)
	require.Equal(t, uint64(40), b.Block.Number)
	require.Equal(t, common.Hash{7}, b.Block.Hash)
}

func rpcLog(n uint64, idx uint, ts uint64) map[string]any {
	l := map[string]any{"address": common.HexToAddress("0xd01f"), "topics": []common.Hash{{1}}, "data": "0x",
		"blockNumber": hexutil.Uint64(n), "blockHash": blockHash(n), "transactionHash": common.Hash{9}, "logIndex": hexutil.Uint(idx),
		"transactionIndex": "0x0", "removed": false}
	if ts != 0 {
		l["blockTimestamp"] = hexutil.Uint64(ts)
	}
	return l
}

// A log the node returns without blockTimestamp gets its block's header
// time, read once per block; a log that has one keeps it.
func TestFollowerFillsMissingBlockTimestamps(t *testing.T) {
	f := &fakeNode{head: 30, logs: []map[string]any{rpcLog(10, 0, 0), rpcLog(10, 1, 0), rpcLog(12, 0, 0), rpcLog(14, 0, 42)}}
	c, p := fakeClient(t, f, func(p *profile.Profile) { p.Follower.PinDepth, p.Follower.StartBlock = 0, 1 })
	fl := NewFollower(c, p)
	b, _, err := fl.step(context.Background(), state.Cursor{})
	require.NoError(t, err)
	require.Len(t, b.Logs, 4)
	want := []uint64{blockTime(10), blockTime(10), blockTime(12), 42}
	for i, l := range b.Logs {
		require.Equal(t, want[i], l.BlockTimestamp, i)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, 2, f.byHash, "one header per block")
}

func TestRangeLimited(t *testing.T) {
	for msg, want := range map[string]bool{
		"query exceeds max block range 10000":                                                       true,
		"Log response size exceeded. You can make eth_getLogs requests with up to a 2K block range": true,
		"query returned more than 10000 results":                                                    true,
		"eth_getLogs is limited to a 10,000 range":                                                  true,
		"Under the Free tier plan, you can make eth_getLogs requests with up to a 10 block range":   true,
		"too many requests, rate limit exceeded":                                                    false,
		"429 Too Many Requests":                                                                     false,
		"rpc: timeout":                                                                              false,
		"block range extends beyond current head block":                                             false,
	} {
		require.Equal(t, want, rangeLimited(errors.New(msg)), msg)
	}
}

const secretKey = "SECRETKEY123abc"

// No error from the client may carry the endpoint URL or its key.
func TestClientErrorsNeverContainURL(t *testing.T) {
	f := &fakeNode{head: 5}
	_, p := fakeClient(t, f, nil)
	f.mu.Lock()
	require.Equal(t, "/v2/"+secretKey, f.lastPath, "requests go to the real endpoint")
	f.mu.Unlock()

	// A dead endpoint, a wrong chain and an HTTP error status.
	dead := httptest.NewServer(f)
	deadURL := dead.URL
	dead.Close()
	_, err := Dial(context.Background(), Endpoints{Reads: []string{deadURL + "/v2/" + secretKey}}, p)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secretKey)
	require.NotContains(t, err.Error(), strings.TrimPrefix(deadURL, "http://"))

	wrong := httptest.NewServer(&fakeNode{chainID: 1})
	defer wrong.Close()
	_, err = Dial(context.Background(), Endpoints{Reads: []string{wrong.URL + "/v2/" + secretKey}}, p)
	require.ErrorContains(t, err, "chain id 1, profile arbitrum-c expects 42161")
	require.NotContains(t, err.Error(), secretKey)

	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer status.Close()
	_, err = Dial(context.Background(), Endpoints{Reads: []string{status.URL + "/v2/" + secretKey}}, p)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secretKey)
	require.NotContains(t, err.Error(), strings.TrimPrefix(status.URL, "http://"))

	_, err = Dial(context.Background(), Endpoints{Reads: []string{"ws://example.invalid/" + secretKey}}, p)
	require.EqualError(t, err, "rpc: endpoint must be an http(s) URL")
}
