package oracle

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/evm"
)

// filterStub records FilterLogs ranges and can fail from a chosen call.
type filterStub struct {
	evm.Client
	head       uint64
	ranges     [][2]uint64
	failFrom   int // 1-based call index that starts failing; 0 = never
	failWith   error
	callNumber int
	deadlines  []time.Duration
}

func (s *filterStub) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return &types.Header{Number: new(big.Int).SetUint64(s.head)}, nil
}

func (s *filterStub) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	s.callNumber++
	if dl, ok := ctx.Deadline(); ok {
		s.deadlines = append(s.deadlines, time.Until(dl))
	}
	s.ranges = append(s.ranges, [2]uint64{q.FromBlock.Uint64(), q.ToBlock.Uint64()})
	if s.failFrom > 0 && s.callNumber >= s.failFrom {
		return nil, s.failWith
	}
	return nil, nil
}

func readerWith(s *filterStub) *Reader {
	return &Reader{
		client: s,
		oracle: common.HexToAddress("0x1"),
		log:    slog.Default(),
	}
}

// A large gap must be split into bounded requests. One unbounded
// eth_getLogs over thousands of blocks was exceeding the run deadline.
func TestGetRecentEventsChunksLargeRange(t *testing.T) {
	const head = 10_000
	const from = 8_000 // inclusive range of 2001 blocks => 5 chunks of <=500
	s := &filterStub{head: head}

	_, scanned, err := readerWith(s).GetRecentEvents(context.Background(), from)
	require.NoError(t, err)
	assert.Equal(t, uint64(head), scanned)

	require.Len(t, s.ranges, 5)
	for _, r := range s.ranges {
		span := r[1] - r[0] + 1
		assert.LessOrEqual(t, span, uint64(chunkSize), "chunk [%d,%d] exceeds chunkSize", r[0], r[1])
	}
	// contiguous, no gaps or overlap
	assert.Equal(t, uint64(from), s.ranges[0][0])
	assert.Equal(t, uint64(head), s.ranges[len(s.ranges)-1][1])
	for i := 1; i < len(s.ranges); i++ {
		assert.Equal(t, s.ranges[i-1][1]+1, s.ranges[i][0], "gap between chunks")
	}
}

// A mid-scan failure must still report the blocks already scanned, so the
// caller can advance its cursor. Returning 0 made every failed run rescan
// the same range, growing it each interval until it always timed out.
func TestGetRecentEventsReturnsPartialProgressOnFailure(t *testing.T) {
	const head = 10_000
	const from = 8_000
	s := &filterStub{head: head, failFrom: 3, failWith: errors.New("context deadline exceeded")}

	_, scanned, err := readerWith(s).GetRecentEvents(context.Background(), from)
	require.Error(t, err)

	// two chunks succeeded: [8000,8499] and [8500,8999]
	assert.Equal(t, uint64(8999), scanned)
	assert.Greater(t, scanned, uint64(from), "must report forward progress")
	assert.Less(t, scanned, uint64(head), "must not claim full scan")
	// error names the failing range, not just a bare URL
	assert.Contains(t, err.Error(), "9000")
}

// Failing on the very first chunk means no progress was made.
func TestGetRecentEventsFirstChunkFailureReportsNoProgress(t *testing.T) {
	const from = 8_000
	s := &filterStub{head: 10_000, failFrom: 1, failWith: errors.New("boom")}

	_, scanned, err := readerWith(s).GetRecentEvents(context.Background(), from)
	require.Error(t, err)
	assert.Equal(t, uint64(from-1), scanned, "cursor must not advance past unscanned blocks")
}

// fromBlock==0 uses the default lookback and must not underflow.
func TestGetRecentEventsDefaultLookbackNoUnderflow(t *testing.T) {
	s := &filterStub{head: 100} // shorter than defaultLookback
	_, scanned, err := readerWith(s).GetRecentEvents(context.Background(), 0)
	require.NoError(t, err)
	assert.Equal(t, uint64(100), scanned)
	require.NotEmpty(t, s.ranges)
	assert.Equal(t, uint64(0), s.ranges[0][0])
}

// With little budget left the scan must stop and report progress rather
// than consuming the whole run deadline. The monitor saves the cursor
// after this returns, so burning the budget here loses the progress.
func TestGetRecentEventsStopsEarlyNearDeadline(t *testing.T) {
	s := &filterStub{head: 100_000}

	// deadline below the headroom: should stop before any request
	ctx, cancel := context.WithTimeout(context.Background(), deadlineHeadroom/2)
	defer cancel()

	_, scanned, err := readerWith(s).GetRecentEvents(ctx, 1)
	require.NoError(t, err, "early stop is not an error")
	assert.Empty(t, s.ranges, "must not issue requests with no budget left")
	assert.Equal(t, uint64(0), scanned, "no blocks scanned")
}

// A run with ample budget scans the whole range (early stop must not
// fire spuriously and stall cursor progress).
func TestGetRecentEventsCompletesWithAmpleBudget(t *testing.T) {
	s := &filterStub{head: 2_000}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	_, scanned, err := readerWith(s).GetRecentEvents(ctx, 1_000)
	require.NoError(t, err)
	assert.Equal(t, uint64(2_000), scanned, "should scan through head")
}

// Each chunk must get its own bounded context, so one stuck endpoint
// cannot consume the entire run budget.
func TestGetRecentEventsBoundsEachChunk(t *testing.T) {
	s := &filterStub{head: 2_000}
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	_, _, err := readerWith(s).GetRecentEvents(parent, 1_000)
	require.NoError(t, err)
	require.NotEmpty(t, s.deadlines)
	for _, d := range s.deadlines {
		assert.LessOrEqual(t, d, chunkTimeout, "chunk deadline must be bounded by chunkTimeout")
	}
}
