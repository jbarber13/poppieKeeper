package chain

import (
	"context"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// quorumOf dials a read quorum over nodes (and logs, when set) with pin
// depth 10.
func quorumOf(t *testing.T, logs *fakeNode, nodes ...*fakeNode) (*Client, *profile.Profile, error) {
	t.Helper()
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.Follower.PinDepth = 10
	serve := func(f *fakeNode) string {
		if f.chainID == 0 {
			f.chainID = p.ChainID
		}
		f.stable = true
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		return srv.URL + "/v2/" + secretKey
	}
	var e Endpoints
	for _, f := range nodes {
		e.Reads = append(e.Reads, serve(f))
	}
	if logs != nil {
		e.Logs = serve(logs)
	}
	c, err := Dial(context.Background(), e, p)
	if err == nil {
		t.Cleanup(c.Close)
	}
	return c, p, err
}

func mustQuorum(t *testing.T, nodes ...*fakeNode) *Client {
	t.Helper()
	c, _, err := quorumOf(t, nil, nodes...)
	require.NoError(t, err)
	return c
}

var oracleAddr = common.HexToAddress("0x0aac1e")

func callAt(c *Client) ([]byte, error) {
	return c.CallAt(context.Background(), ethereum.CallMsg{To: &oracleAddr, Data: []byte{1}}, blockHash(5))
}

// Two honest endpoints outvote a third that lies; the liar is dissent.
func TestQuorumMajorityOutvotesLiar(t *testing.T) {
	c := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x02"})
	out, err := callAt(c)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, out)
	h := c.TakeHealth()
	require.Equal(t, map[string]string{"rpc2": "eth_call: answer differs from 2 of 3 endpoints"}, h.Dissent)
	require.Empty(t, h.Failed)
	require.Empty(t, c.TakeHealth().Dissent, "taken once")

	// A revert votes like a value: a majority revert is the answer.
	c = mustQuorum(t, &fakeNode{head: 100, revert: "0x08c379a0"}, &fakeNode{head: 100, revert: "0x08c379a0"}, &fakeNode{head: 100, call: "0x01"})
	_, err = callAt(c)
	var rev *RevertError
	require.ErrorAs(t, err, &rev)
	require.Contains(t, c.TakeHealth().Dissent, "rpc2")
}

// One endpoint of three down: reads still have a quorum of two, the
// failures are counted and nothing is dissent.
func TestQuorumSurvivesOneDown(t *testing.T) {
	down := &fakeNode{head: 100, call: "0x01"}
	c := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x01"}, down)
	down.mu.Lock()
	down.down = true
	down.mu.Unlock()
	out, err := callAt(c)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, out)
	safe, err := c.Safe(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(90), safe.Number)
	h := c.TakeHealth()
	require.Empty(t, h.Dissent)
	require.Equal(t, map[string]int{"rpc2": 2}, h.Failed, "the call and the pinned header; the head poll is not a vote")

	// Two endpoints need both: one down is no quorum.
	two := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, down)
	_, err = callAt(two)
	require.ErrorIs(t, err, ErrNoQuorum)
}

// A hung endpoint does not hold a read: it returns as soon as two agree.
// With no majority possible it fails at once; with one still possible it
// waits at most the per-endpoint deadline.
func TestQuorumHungEndpoint(t *testing.T) {
	hung := &fakeNode{head: 100, call: "0x01", delay: time.Minute}
	c := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, hung, &fakeNode{head: 100, call: "0x01"})
	start := time.Now()
	out, err := callAt(c)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, out)
	_, err = c.Safe(context.Background())
	require.NoError(t, err)
	require.Less(t, time.Since(start), 2*time.Second)

	down := &fakeNode{head: 100, call: "0x01"}
	c = mustQuorum(t, &fakeNode{head: 100, call: "0x02"}, &fakeNode{head: 100, call: "0x01", delay: time.Minute}, down)
	down.mu.Lock()
	down.down = true
	down.mu.Unlock()
	c.SetReadTimeout(300 * time.Millisecond)
	start = time.Now()
	_, err = callAt(c)
	require.ErrorIs(t, err, ErrNoQuorum)
	require.Less(t, time.Since(start), 2*time.Second, "bounded by the per-endpoint deadline")

	d1, d2 := &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x01"}
	c = mustQuorum(t, d1, d2, &fakeNode{head: 100, call: "0x01", delay: time.Minute})
	for _, d := range []*fakeNode{d1, d2} {
		d.mu.Lock()
		d.down = true
		d.mu.Unlock()
	}
	start = time.Now()
	_, err = callAt(c)
	require.ErrorIs(t, err, ErrNoQuorum)
	require.Less(t, time.Since(start), 2*time.Second, "two down: no majority possible, the hung one is not awaited")
}

// A liar slower than the majority is still reported once it answers.
func TestQuorumSlowLiarReported(t *testing.T) {
	c := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x02", delay: 300 * time.Millisecond})
	out, err := callAt(c)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, out)
	require.Equal(t, map[string]string{"rpc2": "eth_call: answer differs from 2 of 3 endpoints"}, c.TakeHealth().Dissent)
}

// Three different answers: no quorum, the read fails as such and its text
// names neither URL nor key.
func TestQuorumTwoOfThreeDisagree(t *testing.T) {
	c := mustQuorum(t, &fakeNode{head: 100, call: "0x01"}, &fakeNode{head: 100, call: "0x02"}, &fakeNode{head: 100, call: "0x03"})
	_, err := callAt(c)
	require.ErrorIs(t, err, ErrNoQuorum)
	require.EqualError(t, err, "rpc: eth_call: no quorum: at most 1 of 3 endpoints agree, 2 needed (errors: )")
	require.Empty(t, c.TakeHealth().Dissent, "no majority to dissent from: the failure is the page")
}

// Every endpoint's chain ID is checked at start; one on another chain fails
// even with a healthy majority. A duplicated endpoint is refused (it would
// count twice).
func TestQuorumStartChecks(t *testing.T) {
	_, _, err := quorumOf(t, nil, &fakeNode{head: 1}, &fakeNode{head: 1, chainID: 1}, &fakeNode{head: 1})
	require.EqualError(t, err, "rpc: rpc1: wrong chain: chain id 1, profile arbitrum-c expects 42161")
	_, _, err = quorumOf(t, &fakeNode{head: 1, chainID: 10}, &fakeNode{head: 1}, &fakeNode{head: 1})
	require.EqualError(t, err, "rpc: rpclogs: wrong chain: chain id 10, profile arbitrum-c expects 42161")

	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	_, err = Dial(context.Background(), Endpoints{Reads: []string{"https://a.invalid/k", "https://b.invalid/k", "https://a.invalid/k"}}, p)
	require.EqualError(t, err, "rpc: read endpoint 2 repeats endpoint 0")
	_, err = Dial(context.Background(), Endpoints{}, p)
	require.EqualError(t, err, "rpc: no endpoint")

	// A majority must answer at start; a minority that is unreachable is
	// checked before its first use.
	dead := httptest.NewServer(&fakeNode{})
	deadURL := dead.URL + "/v2/" + secretKey
	dead.Close()
	f1, f2 := &fakeNode{head: 1, chainID: p.ChainID}, &fakeNode{head: 1, chainID: p.ChainID}
	s1, s2 := httptest.NewServer(f1), httptest.NewServer(f2)
	defer s1.Close()
	defer s2.Close()
	c, err := Dial(context.Background(), Endpoints{Reads: []string{s1.URL, s2.URL, deadURL}}, p)
	require.NoError(t, err)
	c.Close()
	_, err = Dial(context.Background(), Endpoints{Reads: []string{s1.URL, deadURL, deadURL + "x"}}, p)
	require.ErrorContains(t, err, "rpc: 1 of 3 read endpoints answered, 2 needed")
	require.NotContains(t, err.Error(), secretKey)
}

// The pin is the majority head minus the pin depth, at the hash the
// agreeing endpoints serve: a lagging endpoint that lacks the block is not
// dissent, one on another fork is.
func TestQuorumPin(t *testing.T) {
	c := mustQuorum(t, &fakeNode{head: 50}, &fakeNode{head: 110}, &fakeNode{head: 120})
	safe, err := c.Safe(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(100), safe.Number, "second highest head (110) minus 10")
	require.Equal(t, blockHash(100), safe.Hash)
	require.Empty(t, c.TakeHealth().Dissent, "the lagging node has no block 100: not dissent")

	c = mustQuorum(t, &fakeNode{head: 120}, &fakeNode{head: 120, salt: "fork"}, &fakeNode{head: 120})
	head, err := c.Head(context.Background())
	require.NoError(t, err)
	require.Equal(t, blockHash(120), head.Hash)
	require.Contains(t, c.TakeHealth().Dissent, "rpc1")

	c = mustQuorum(t, &fakeNode{head: 120}, &fakeNode{head: 120, salt: "a"}, &fakeNode{head: 120, salt: "b"})
	_, err = c.Safe(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
}

// Receipts by quorum: one not yet mined on a lagging endpoint is not dissent.
func TestQuorumReceipt(t *testing.T) {
	tx := common.Hash{0xaa}
	r := map[string]any{"transactionHash": tx, "blockHash": blockHash(9), "blockNumber": "0x9", "status": "0x1", "gasUsed": "0x5208",
		"cumulativeGasUsed": "0x5208", "logs": []any{}, "logsBloom": "0x" + zeros(512), "transactionIndex": "0x0",
		"contractAddress": nil, "effectiveGasPrice": "0x1", "type": "0x2", "from": common.Address{1}, "to": common.Address{2}}
	c := mustQuorum(t, &fakeNode{head: 10, receipt: r}, &fakeNode{head: 10, receipt: r}, &fakeNode{head: 10})
	got, err := c.Receipt(context.Background(), tx)
	require.NoError(t, err)
	require.Equal(t, blockHash(9), got.BlockHash)
	require.Empty(t, c.TakeHealth().Dissent)

	c = mustQuorum(t, &fakeNode{head: 10, receipt: r}, &fakeNode{head: 10}, &fakeNode{head: 10})
	got, err = c.Receipt(context.Background(), tx)
	require.NoError(t, err)
	require.Nil(t, got, "a majority has not seen it yet")
}

func zeros(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = '0'
	}
	return string(b)
}

// The monitor's logs are the union over every endpoint that holds the range
// end at the quorum's hash: a log one provider misses is still accepted, a
// dead endpoint or one on another fork is skipped (the latter is dissent),
// and with none serving the poll fails.
func TestLogsUnion(t *testing.T) {
	tx := func(l map[string]any, h byte) map[string]any { l["transactionHash"] = common.Hash{h}; return l }
	a, b := tx(rpcLog(95, 0, 1), 1), tx(rpcLog(96, 3, 1), 2)
	dead, fork := &fakeNode{head: 100, logs: []map[string]any{a}}, &fakeNode{head: 100, salt: "x", logs: []map[string]any{tx(rpcLog(97, 0, 1), 3)}}
	c := mustQuorum(t, &fakeNode{head: 100, logs: []map[string]any{a}}, &fakeNode{head: 100, logs: []map[string]any{b, a}}, dead, fork)
	dead.mu.Lock()
	dead.down = true
	dead.mu.Unlock()
	got, err := c.LogsUnion(context.Background(), 90, 100, blockHash(100), nil, nil)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, []common.Hash{{1}, {2}}, []common.Hash{got[0].TxHash, got[1].TxHash})
	require.Contains(t, c.TakeHealth().Dissent, "rpc3")

	c = mustQuorum(t, dead, fork)
	_, err = c.LogsUnion(context.Background(), 90, 100, blockHash(100), nil, nil)
	require.ErrorIs(t, err, ErrLogMismatch)
}

// With no endpoint serving, a disagreement on the range end fails the
// monitor's step (M-86) even when another endpoint refused the range.
func TestFollowerUnionMismatchIsNotARangeLimit(t *testing.T) {
	c, p, err := quorumOf(t, nil, &fakeNode{head: 105, limit: 5}, &fakeNode{head: 105, logsErr: "upstream timeout"}, &fakeNode{head: 105, salt: "x"})
	require.NoError(t, err)
	p.Follower.StartBlock = 1
	fl := NewFollower(c, p)
	fl.Monitor(10, time.Millisecond)
	_, _, err = fl.step(context.Background(), state.Cursor{})
	require.ErrorIs(t, err, ErrLogMismatch)
}

// limitedQuorum is the live instance-C shape: rpc0 accepts at most 10
// blocks a getLogs, rpc1 serves anything, rpc2 refuses a filter of more
// than 10 addresses; the monitor's follower filters 12 addresses.
func limitedQuorum(t *testing.T) (*Follower, []*fakeNode) {
	t.Helper()
	nodes := []*fakeNode{{head: 1610, limit: 10}, {head: 1610}, {head: 1610, maxAddrs: 10}}
	c, p, err := quorumOf(t, nil, nodes...)
	require.NoError(t, err)
	addrs := make([]common.Address, 12)
	for i := range addrs {
		addrs[i] = common.BigToAddress(big.NewInt(int64(i + 1)))
	}
	fl := NewFollower(c, p, issuer.Filter{Addresses: addrs, Topics: []common.Hash{{1}}})
	fl.Monitor(10, time.Millisecond)
	return fl, nodes
}

func getLogs(nodes []*fakeNode) (calls, rejected []int) {
	for _, n := range nodes {
		n.mu.Lock()
		r := 0
		for _, g := range n.ranges {
			if (n.limit > 0 && g[1]-g[0]+1 > n.limit) || n.maxAddrs > 0 {
				r++
			}
		}
		calls, rejected = append(calls, len(n.ranges)), append(rejected, r)
		n.mu.Unlock()
	}
	return calls, rejected
}

// 600 blocks behind, the monitor reaches the safe block in one step: an
// endpoint that refuses the range or the filter does not hold the union
// back while another serves it.
func TestFollowerUnionCatchesUpPastLimitedEndpoints(t *testing.T) {
	fl, nodes := limitedQuorum(t)
	cur := state.Cursor{Number: 1000, Hash: blockHash(1000)}
	steps := 0
	for ; cur.Number < 1600 && steps < 20; steps++ {
		b, _, err := fl.step(context.Background(), cur)
		require.NoError(t, err)
		if b != nil {
			cur = state.Cursor{Number: b.Block.Number, Hash: b.Block.Hash}
		}
	}
	require.EqualValues(t, 1600, cur.Number)
	require.Equal(t, 1, steps)
	b, _, err := fl.step(context.Background(), cur)
	require.NoError(t, err)
	require.True(t, b.Synced)
	calls, _ := getLogs(nodes)
	require.Equal(t, []int{1, 1, 1}, calls, "the idle step reads no logs")
}

// Tracking the head 20 blocks a step, an endpoint that refused 20 blocks
// is asked in chunks within the range it accepts (never again at a size it
// refused), and the logs only it returns are still in the union.
func TestFollowerUnionRemembersEndpointRange(t *testing.T) {
	fl, nodes := limitedQuorum(t)
	only := rpcLog(1755, 0, 1)
	only["transactionHash"] = common.Hash{7}
	nodes[0].logs = []map[string]any{only}
	cur := state.Cursor{Number: 1600, Hash: blockHash(1600)}
	var logs []types.Log
	for range 10 {
		for _, n := range nodes {
			n.mu.Lock()
			n.head += 20
			n.mu.Unlock()
		}
		b, _, err := fl.step(context.Background(), cur)
		require.NoError(t, err)
		require.Equal(t, cur.Number+20, b.Block.Number, "the whole range each step")
		cur = state.Cursor{Number: b.Block.Number, Hash: b.Block.Hash}
		logs = append(logs, b.Logs...)
	}
	require.Len(t, logs, 1)
	require.Equal(t, common.Hash{7}, logs[0].TxHash)
	calls, rejected := getLogs(nodes)
	require.Equal(t, []int{1, 0, 1}, rejected, "rpc0 refused 20 blocks once; rpc2 refused the filter once")
	require.Equal(t, []int{1 + 2*9, 10, 1}, calls)

	// 100 blocks behind with rpc1 down: no more than maxChunks calls a range
	// to rpc0, so the range narrows until it serves.
	for _, n := range nodes {
		n.mu.Lock()
		n.head += 100
		n.down = n == nodes[1]
		n.mu.Unlock()
	}
	batches := 0
	for steps := 0; cur.Number < 1900 && steps < 30; steps++ {
		b, _, err := fl.step(context.Background(), cur)
		require.NoError(t, err)
		if b != nil {
			cur, batches = state.Cursor{Number: b.Block.Number, Hash: b.Block.Hash}, batches+1
		}
	}
	require.EqualValues(t, 1900, cur.Number)
	after, rejectedAfter := getLogs(nodes)
	require.Equal(t, rejected, rejectedAfter)
	require.LessOrEqual(t, after[0]-calls[0], maxChunks*batches)
}

// K-72: the log endpoint must hold the block the read quorum agreed on as
// the range end; otherwise the poll fails with ErrLogMismatch and the
// cursor does not move.
func TestFollowerCrossChecksLogEndpoint(t *testing.T) {
	logs := &fakeNode{head: 100, salt: "other"}
	c, p, err := quorumOf(t, logs, &fakeNode{head: 100}, &fakeNode{head: 100}, &fakeNode{head: 100})
	require.NoError(t, err)
	p.Follower.StartBlock = 1
	fl := NewFollower(c, p)
	_, _, err = fl.step(context.Background(), state.Cursor{})
	require.ErrorIs(t, err, ErrLogMismatch)
	require.EqualError(t, err, "log endpoint disagrees with the read quorum: block 90 is "+logs.hash(90).Hex()+" on the log endpoint, "+blockHash(90).Hex()+" by the read quorum")

	logs.mu.Lock()
	logs.salt = ""
	logs.mu.Unlock()
	b, _, err := fl.step(context.Background(), state.Cursor{})
	require.NoError(t, err)
	require.Equal(t, blockHash(90), b.Block.Hash)
	logs.mu.Lock()
	defer logs.mu.Unlock()
	require.NotEmpty(t, logs.ranges, "logs come from the log endpoint")
}
