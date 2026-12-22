package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/oku-trade/poppie/internal/profile"
)

const (
	// sendAttempts bounds broadcasts of one nonce (first send plus resends).
	sendAttempts = 3
	// pendingWait bounds the startup wait for an earlier pending transaction.
	pendingWait = 2 * time.Minute
	// localTimeout bounds one endpoint's answer to a node-local query: a
	// send makes three in turn, and a D21 pause must land within seconds.
	// A slow estimate on a lone endpoint must still fit.
	localTimeout = 5 * time.Second
	// lagWait is how long a nonce below the confirmed one is polled again
	// before it is taken as a reorg.
	lagWait = 3 * time.Second
)

// Call is one transaction to the oracle.
type Call struct {
	To   common.Address
	Data []byte
}

// Receipt is a transaction that landed successfully.
type Receipt struct {
	Hash      common.Hash
	Block     uint64
	BlockHash common.Hash
	GasUsed   uint64
	// Priced are the assets with a PriceUpdated log; Paused those with an
	// AssetPaused log (emitted by the oracle, in log order).
	Priced []common.Address
	Paused []common.Address
}

// FailedError is a transaction mined with status 0.
type FailedError struct {
	Hash    common.Hash
	Block   uint64
	GasUsed uint64
}

func (e *FailedError) Error() string {
	return fmt.Sprintf("tx %s failed on-chain in block %d (gas used %d)", e.Hash.Hex(), e.Block, e.GasUsed)
}

// UnconfirmedError is a transaction with no receipt after every attempt. It
// may still land; the next Submit re-reads the nonce.
type UnconfirmedError struct {
	Nonce  uint64
	Hashes []common.Hash
}

func (e *UnconfirmedError) Error() string {
	return fmt.Sprintf("nonce %d: no receipt after %d broadcasts (last %s)", e.Nonce, len(e.Hashes), e.Hashes[len(e.Hashes)-1].Hex())
}

// Sender signs and sends the keeper's transactions. It is the only owner of
// the keeper nonce and is not safe for concurrent use.
type Sender struct {
	c      *Client
	signer Signer
	cfg    profile.Sender
	oracle common.Address
	nonce  uint64 // the chain's next nonce as last confirmed
	poll   time.Duration
}

// NewBroadcastSender is a sender that broadcasts every transaction to every
// read endpoint and does not depend on the first one (Monitor.md 2.2). It
// reads the signer's nonce. If a transaction is pending (pending nonce above
// latest) it waits a bounded time for it to land, then fails.
func NewBroadcastSender(ctx context.Context, c *Client, s Signer, p *profile.Profile) (*Sender, error) {
	return newSender(ctx, c, s, p, pendingWait, time.Second)
}

func newSender(ctx context.Context, c *Client, s Signer, p *profile.Profile, wait, poll time.Duration) (*Sender, error) {
	x := &Sender{c: c, signer: s, cfg: p.Sender, oracle: p.Oracle, poll: poll}
	deadline := time.Now().Add(wait)
	for {
		latest, err := x.nonceAt(ctx, "latest", 0)
		if err != nil {
			return nil, err
		}
		pending, err := x.nonceAt(ctx, "pending", 0)
		if err != nil {
			return nil, err
		}
		if pending <= latest {
			x.nonce = latest
			return x, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("sender: %s has %d pending transaction(s) (nonce %d, pending %d) that did not land within %s; resolve them before starting",
				s.Address().Hex(), pending-latest, latest, pending, wait)
		}
		if err := sleep(ctx, poll); err != nil {
			return nil, err
		}
	}
}

// Address is the signer's address.
func (x *Sender) Address() common.Address { return x.signer.Address() }

// Nonce is the next nonce the sender will use.
func (x *Sender) Nonce() uint64 { return x.nonce }

// Submit estimates, signs, sends and waits for call. A revert at estimate is
// a *RevertError (nothing is sent). A mined failure is a *FailedError; no
// receipt after every attempt is an *UnconfirmedError.
func (x *Sender) Submit(ctx context.Context, call Call) (*Receipt, error) {
	if err := x.sync(ctx); err != nil {
		return nil, err
	}
	est, err := x.estimate(ctx, call)
	if err != nil {
		return nil, err
	}
	gas, err := GasLimit(est, x.cfg.GasLimitBufferBps, x.cfg.MaxGasLimit)
	if err != nil {
		return nil, err
	}
	nonce := x.nonce
	var sent []*types.Transaction
	for attempt := 1; attempt <= sendAttempts; attempt++ {
		tx, err := x.broadcast(ctx, call, nonce, gas, last(sent))
		if err != nil {
			if len(sent) == 0 {
				return nil, err
			}
		} else if tx != last(sent) {
			sent = append(sent, tx)
		}
		r, err := x.wait(ctx, sent)
		if failed := (*FailedError)(nil); r != nil || errors.As(err, &failed) {
			x.nonce = nonce + 1 // confirmed: mined, with either status
		}
		if r != nil || err != nil {
			return r, err
		}
		// No receipt in time. If the nonce moved past ours, one of our
		// transactions (or another sender's) used it.
		latest, nerr := x.nonceAt(ctx, "latest", 0)
		if nerr != nil {
			return nil, nerr
		}
		if latest > nonce {
			x.nonce = latest
			if r, err := x.receipt(ctx, sent); r != nil || err != nil {
				return r, err
			}
			return nil, fmt.Errorf("nonce %d used by a transaction this sender did not send", nonce)
		}
	}
	return nil, &UnconfirmedError{Nonce: nonce, Hashes: hashes(sent)}
}

// errLagging is an endpoint whose nonce is below the one asked for.
var errLagging = errors.New("behind the confirmed nonce")

// sync moves the nonce to the chain's latest when they differ (a reorg, or
// a transaction from elsewhere). A lower one is taken only once every
// endpoint has reported it for lagWait: until then it is a lagging endpoint.
func (x *Sender) sync(ctx context.Context) error {
	deadline := time.Now().Add(lagWait)
	for {
		latest, err := x.nonceAt(ctx, "latest", x.nonce)
		if errors.Is(err, errLagging) {
			if time.Now().Before(deadline) {
				if err := sleep(ctx, x.poll); err != nil {
					return err
				}
				continue
			}
			latest, err = x.nonceAt(ctx, "latest", 0)
		}
		if err != nil {
			return err
		}
		x.nonce = latest
		return nil
	}
}

// local runs a node-local query on the first endpoint that answers (a revert
// is an answer).
func (x *Sender) local(ctx context.Context, f func(context.Context, *rpc.Client) error) error {
	var errs []error
	for _, ep := range x.c.reads {
		ectx, done := x.c.endpointCtx(ctx)
		lctx, cancel := context.WithTimeout(ectx, localTimeout)
		err := ep.check(lctx, x.c.chainID, x.c.profile)
		if err == nil {
			err = f(lctx, ep.rpc)
		}
		cancel()
		done()
		if err == nil || revertOf(err) != nil {
			return err
		}
		errs = append(errs, fmt.Errorf("%s: %w", ep.name, err))
	}
	return errors.Join(errs...)
}

// nonceAt is the signer's nonce on the first endpoint that has at least
// floor (errLagging: one answered, none has).
func (x *Sender) nonceAt(ctx context.Context, tag string, floor uint64) (uint64, error) {
	var v hexutil.Uint64
	err := x.local(ctx, func(ctx context.Context, rc *rpc.Client) error {
		err := rc.CallContext(ctx, &v, "eth_getTransactionCount", x.signer.Address(), tag)
		if err == nil && uint64(v) < floor {
			err = fmt.Errorf("nonce %d: %w %d", uint64(v), errLagging, floor)
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("rpc: nonce (%s): %w", tag, err)
	}
	return uint64(v), nil
}

func (x *Sender) estimate(ctx context.Context, call Call) (uint64, error) {
	var v hexutil.Uint64
	arg := map[string]any{"from": x.signer.Address(), "to": call.To, "data": hexutil.Bytes(call.Data)}
	if err := x.local(ctx, func(ctx context.Context, rc *rpc.Client) error {
		return rc.CallContext(ctx, &v, "eth_estimateGas", arg)
	}); err != nil {
		if rev := revertOf(err); rev != nil {
			return 0, rev
		}
		return 0, fmt.Errorf("rpc: estimate gas: %w", err)
	}
	return uint64(v), nil
}

// broadcast prices, signs and sends one transaction at nonce. With prev set,
// it resends prev unless the recomputed fee is higher.
func (x *Sender) broadcast(ctx context.Context, call Call, nonce, gas uint64, prev *types.Transaction) (*types.Transaction, error) {
	var h header
	if err := x.local(ctx, func(ctx context.Context, rc *rpc.Client) (err error) {
		h, err = getHeader(ctx, rc, "eth_getBlockByNumber", "latest")
		return err
	}); err != nil {
		return nil, err
	}
	if h.BaseFee == nil {
		return nil, fmt.Errorf("rpc: latest block has no base fee")
	}
	// Arbitrum orders transactions first come, first served and ignores
	// priority fees, so the tip is always zero.
	tip := new(big.Int)
	feeCap, err := Fees(h.BaseFee.ToInt(), tip, x.cfg.MaxFeePerGasWei.Int)
	if err != nil {
		return nil, err
	}
	tx := prev
	if prev == nil || feeCap.Cmp(prev.GasFeeCap()) > 0 {
		unsigned := types.NewTx(&types.DynamicFeeTx{ChainID: x.c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap,
			Gas: gas, To: &call.To, Data: call.Data})
		if tx, err = x.signer.SignTx(ctx, unsigned, x.c.chainID); err != nil {
			return nil, fmt.Errorf("sign: %w", err)
		}
		if from, err := types.Sender(types.LatestSignerForChainID(x.c.chainID), tx); err != nil || from != x.signer.Address() {
			return nil, fmt.Errorf("sign: signature does not recover to %s", x.signer.Address().Hex())
		}
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	if err := x.send(ctx, raw); err != nil {
		return nil, fmt.Errorf("rpc: send: %w", err)
	}
	return tx, nil
}

// send sends raw on every read endpoint and returns once one accepts it (or
// already knows it): a hung endpoint does not delay the receipt poll.
func (x *Sender) send(ctx context.Context, raw []byte) error {
	ch := make(chan error, len(x.c.reads))
	for _, ep := range x.c.reads {
		go func() {
			ectx, done := x.c.endpointCtx(ctx)
			defer done()
			var hash common.Hash
			err := ep.rpc.CallContext(ectx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))
			if err != nil && !alreadyKnown(err) {
				ch <- fmt.Errorf("%s: %w", ep.name, err)
				return
			}
			ch <- nil
		}()
	}
	var errs []error
	for range x.c.reads {
		err := <-ch
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func alreadyKnown(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "already known") || strings.Contains(m, "already imported")
}

// wait polls for a receipt of any sent transaction until the confirm timeout.
func (x *Sender) wait(ctx context.Context, sent []*types.Transaction) (*Receipt, error) {
	deadline := time.Now().Add(x.cfg.ConfirmTimeout.Duration)
	for {
		if r, err := x.receipt(ctx, sent); r != nil || err != nil {
			return r, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, nil
		}
		if err := sleep(ctx, min(x.poll, left)); err != nil {
			return nil, err
		}
	}
}

// receipt returns the receipt of whichever sent transaction landed. Lookup
// errors read as "not yet"; a lookup gets localTimeout, so a poll the
// endpoints split on does not wait out a hung one.
func (x *Sender) receipt(ctx context.Context, sent []*types.Transaction) (*Receipt, error) {
	for _, tx := range sent {
		rctx, cancel := context.WithTimeout(ctx, localTimeout)
		r, err := x.c.Receipt(rctx, tx.Hash())
		cancel()
		if err != nil || r == nil {
			continue
		}
		if r.Status != types.ReceiptStatusSuccessful {
			return nil, &FailedError{Hash: r.TxHash, Block: r.BlockNumber.Uint64(), GasUsed: r.GasUsed}
		}
		out := &Receipt{Hash: r.TxHash, Block: r.BlockNumber.Uint64(), BlockHash: r.BlockHash, GasUsed: r.GasUsed}
		for _, l := range r.Logs {
			e, ok := DecodeEvent(x.oracle, *l)
			switch {
			case !ok:
			case e.Name == "PriceUpdated":
				out.Priced = append(out.Priced, e.Asset)
			case e.Name == "AssetPaused":
				out.Paused = append(out.Paused, e.Asset)
			}
		}
		return out, nil
	}
	return nil, nil
}

// GasLimit buffers an estimate by bufferBps and caps it at max. An estimate
// above max is an error.
func GasLimit(est, bufferBps, max uint64) (uint64, error) {
	if est > max {
		return 0, fmt.Errorf("gas estimate %d above cap %d", est, max)
	}
	return min(est+est*bufferBps/10_000, max), nil
}

// Fees is the fee cap of a dynamic-fee transaction: twice the base fee plus
// the tip, clamped to maxFee. It fails when the base fee plus the tip
// already exceeds maxFee.
func Fees(baseFee, tip, maxFee *big.Int) (*big.Int, error) {
	if floor := new(big.Int).Add(baseFee, tip); floor.Cmp(maxFee) > 0 {
		return nil, fmt.Errorf("base fee %s + tip %s wei above max fee per gas %s", baseFee, tip, maxFee)
	}
	feeCap := new(big.Int).Mul(baseFee, big.NewInt(2))
	feeCap.Add(feeCap, tip)
	if feeCap.Cmp(maxFee) > 0 {
		feeCap = new(big.Int).Set(maxFee)
	}
	return feeCap, nil
}

func last(txs []*types.Transaction) *types.Transaction {
	if len(txs) == 0 {
		return nil
	}
	return txs[len(txs)-1]
}

func hashes(txs []*types.Transaction) []common.Hash {
	out := make([]common.Hash, len(txs))
	for i, tx := range txs {
		out[i] = tx.Hash()
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
