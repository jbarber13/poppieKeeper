package evm

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// stub is a controllable Client for quorum tests.
type stub struct {
	callResult []byte
	code       []byte
	callErr    error
	nonce      uint64
	gasPrice   *big.Int
	balance    *big.Int
	sendErr    error
	sent       bool
	receipt    *types.Receipt
	receiptErr error
	estimate   uint64
	baseFee    *big.Int
	chainID    *big.Int
	tipCap     *big.Int
	logs       []types.Log
	logsErr    error
}

func (s *stub) ChainID(context.Context) (*big.Int, error) { return s.chainID, nil }
func (s *stub) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return s.callResult, s.callErr
}
func (s *stub) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return &types.Header{BaseFee: s.baseFee, Number: big.NewInt(1)}, nil
}
func (s *stub) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return s.nonce, nil
}
func (s *stub) SuggestGasPrice(context.Context) (*big.Int, error)  { return s.gasPrice, nil }
func (s *stub) SuggestGasTipCap(context.Context) (*big.Int, error) { return s.tipCap, nil }
func (s *stub) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	return s.estimate, nil
}
func (s *stub) SendTransaction(context.Context, *types.Transaction) error {
	s.sent = true
	return s.sendErr
}
func (s *stub) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return s.receipt, s.receiptErr
}
func (s *stub) BalanceAt(context.Context, common.Address, *big.Int) (*big.Int, error) {
	return s.balance, nil
}
func (s *stub) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return s.code, nil
}
func (s *stub) FilterLogs(_ context.Context, _ ethereum.FilterQuery) ([]types.Log, error) {
	return s.logs, s.logsErr
}

func quorumOf(stubs ...*stub) *Quorum {
	clients := make([]Client, len(stubs))
	endpoints := make([]string, len(stubs))
	for i, s := range stubs {
		clients[i] = s
		endpoints[i] = "test"
	}
	return NewQuorum(slog.Default(), clients, endpoints, len(stubs))
}

var ctx = context.Background()

func TestQuorumCallContractMajorityWins(t *testing.T) {
	honest := []byte{0xaa, 0xbb}
	q := quorumOf(
		&stub{callResult: honest},
		&stub{callResult: honest},
		&stub{callResult: []byte{0xde, 0xad}}, // liar
	)
	got, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.NoError(t, err)
	assert.Equal(t, honest, got)
}

func TestQuorumCallContractNoMajority(t *testing.T) {
	q := quorumOf(
		&stub{callResult: []byte{1}},
		&stub{callResult: []byte{2}},
		&stub{callResult: []byte{3}},
	)
	_, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no quorum")
	assert.True(t, perrors.IsRetryable(err))
}

func TestQuorumCallContractErrorsCountAgainstQuorum(t *testing.T) {
	// 1 healthy of 3 cannot reach quorum (2), even though it is the only
	// answer.
	q := quorumOf(
		&stub{callResult: []byte{1}},
		&stub{callErr: errors.New("down")},
		&stub{callErr: errors.New("down")},
	)
	_, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.Error(t, err)
}

func TestQuorumTwoEndpointsRequireUnanimity(t *testing.T) {
	q := quorumOf(&stub{callResult: []byte{1}}, &stub{callResult: []byte{2}})
	_, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.Error(t, err, "N=2 means both must agree")

	q = quorumOf(&stub{callResult: []byte{1}}, &stub{callResult: []byte{1}})
	got, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []byte{1}, got)
}

func TestQuorumCodeAtMajorityWins(t *testing.T) {
	code := []byte{0x60, 0x80}
	q := quorumOf(&stub{code: code}, &stub{code: code}, &stub{code: nil}) // one endpoint reports no code
	got, err := q.CodeAt(ctx, common.Address{}, nil)
	require.NoError(t, err)
	assert.Equal(t, code, got)
}

func TestQuorumGasPriceMedian(t *testing.T) {
	q := quorumOf(
		&stub{gasPrice: big.NewInt(100)},
		&stub{gasPrice: big.NewInt(110)},
		&stub{gasPrice: big.NewInt(99999999)}, // outlier cannot drag the median
	)
	got, err := q.SuggestGasPrice(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(110), got.Int64())
}

func TestQuorumHeaderMedianBaseFee(t *testing.T) {
	q := quorumOf(
		&stub{baseFee: big.NewInt(10)},
		&stub{baseFee: big.NewInt(12)},
		&stub{baseFee: big.NewInt(5000)},
	)
	h, err := q.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(12), h.BaseFee.Int64())
}

func TestQuorumNonceMajority(t *testing.T) {
	q := quorumOf(&stub{nonce: 7}, &stub{nonce: 7}, &stub{nonce: 3})
	n, err := q.PendingNonceAt(ctx, common.Address{})
	require.NoError(t, err)
	assert.Equal(t, uint64(7), n)
}

func TestQuorumSendTransactionAnySuccess(t *testing.T) {
	a := &stub{sendErr: errors.New("nonce too low")}
	b := &stub{}
	c := &stub{sendErr: errors.New("down")}
	q := quorumOf(a, b, c)
	err := q.SendTransaction(ctx, types.NewTx(&types.LegacyTx{}))
	require.NoError(t, err)
	assert.True(t, a.sent && b.sent && c.sent, "broadcast must reach every endpoint")
}

func TestQuorumSendTransactionAllFail(t *testing.T) {
	q := quorumOf(
		&stub{sendErr: errors.New("nonce too low")},
		&stub{sendErr: errors.New("nonce too low")},
	)
	err := q.SendTransaction(ctx, types.NewTx(&types.LegacyTx{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonce too low", "writer error classification reads the message")
}

func TestQuorumReceiptMajorityNotFound(t *testing.T) {
	found := &types.Receipt{Status: types.ReceiptStatusSuccessful, BlockHash: common.HexToHash("0x01"), BlockNumber: big.NewInt(1)}
	q := quorumOf(
		&stub{receiptErr: ethereum.NotFound},
		&stub{receiptErr: ethereum.NotFound},
		&stub{receipt: found}, // one node ahead of the pack
	)
	_, err := q.TransactionReceipt(ctx, common.Hash{})
	assert.ErrorIs(t, err, ethereum.NotFound, "majority NotFound keeps the poller polling")

	q = quorumOf(
		&stub{receipt: found},
		&stub{receipt: found},
		&stub{receiptErr: ethereum.NotFound},
	)
	r, err := q.TransactionReceipt(ctx, common.Hash{})
	require.NoError(t, err)
	assert.Equal(t, found.BlockHash, r.BlockHash)
}

func TestSplitURLs(t *testing.T) {
	urls := SplitURLs("https://a.example,https://b.example\nhttps://c.example\n")
	assert.Equal(t, []string{"https://a.example", "https://b.example", "https://c.example"}, urls)
	assert.Empty(t, SplitURLs(" \n,"))
}

// When every endpoint fails, the error must name all of them. Previously
// only the last error was returned, so prod alerts blamed whichever
// provider happened to be ordered last rather than the real cause.
func TestQuorumFilterLogsReportsAllEndpointErrors(t *testing.T) {
	first := errors.New("ankr timeout")
	last := errors.New("alchemy timeout")
	q := quorumOf(
		&stub{logsErr: first},
		&stub{logsErr: errors.New("quicknode timeout")},
		&stub{logsErr: last},
	)

	_, err := q.FilterLogs(ctx, ethereum.FilterQuery{})
	require.Error(t, err)

	// every endpoint is attributed, not just the last one
	assert.ErrorIs(t, err, first)
	assert.ErrorIs(t, err, last)
	assert.Contains(t, err.Error(), "ankr timeout")
	assert.Contains(t, err.Error(), "quicknode timeout")
	assert.Contains(t, err.Error(), "alchemy timeout")
	assert.Contains(t, err.Error(), "endpoint 0")
	assert.Contains(t, err.Error(), "endpoint 2")
}

// A later endpoint succeeding must still return logs (fallback intact).
func TestQuorumFilterLogsFallsBackToHealthyEndpoint(t *testing.T) {
	want := []types.Log{{BlockNumber: 42}}
	q := quorumOf(
		&stub{logsErr: errors.New("down")},
		&stub{logs: want},
	)

	got, err := q.FilterLogs(ctx, ethereum.FilterQuery{})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// endpointName must not panic when labels are shorter than clients.
func TestQuorumEndpointNameOutOfRange(t *testing.T) {
	q := &Quorum{endpoints: []string{"a"}}
	assert.Equal(t, "a", q.endpointName(0))
	assert.Equal(t, "unknown", q.endpointName(1))
	assert.Equal(t, "unknown", q.endpointName(-1))
}
