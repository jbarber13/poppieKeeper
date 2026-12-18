package oracle

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/signer"
)

// receiptPollInterval is how often the writer polls for a receipt while
// waiting for confirmation.
const receiptPollInterval = 2 * time.Second

// Writer submits keeperPushPrices transactions.
type Writer struct {
	client  evm.Client
	signer  signer.GasSigner
	nonce   *NonceManager
	gas     *GasEstimator
	chain   chains.Chain
	chainID *big.Int
	log     *slog.Logger
}

type txPayloadAsset struct {
	Asset string `json:"asset"`
	Price string `json:"price_18dec"`
}

// NewWriter constructs a Writer for the given chain, with its own gas
// estimator and nonce manager (they serve no one else).
func NewWriter(log *slog.Logger, chain chains.Chain, client evm.Client, s signer.GasSigner) *Writer {
	return &Writer{
		client:  client,
		signer:  s,
		nonce:   NewNonceManager(log, client, s),
		gas:     NewGasEstimator(chain, client),
		chain:   chain,
		chainID: new(big.Int).SetUint64(chain.ChainID),
		log:     log.With(slog.String("component", "oracle_writer")),
	}
}

// EncodePauseAssets builds the pauseAssets(address[]) calldata.
func EncodePauseAssets(assets []common.Address) []byte {
	b := new(abi.Builder)
	arr := b.EnterDynamicArray()
	for _, a := range assets {
		arr.Address(a)
	}
	arr.Exit()
	return b.Finish(sigPauseAssets.Fn())
}

// PauseAssets submits a pauseAssets transaction. Callable by keeper or admin.
func (w *Writer) PauseAssets(ctx context.Context, assets []common.Address) (common.Hash, error) {
	if len(assets) == 0 {
		return common.Hash{}, nil
	}
	labels := make([]string, len(assets))
	for i, a := range assets {
		labels[i] = a.Hex()
	}
	w.log.InfoContext(ctx, "pausing assets on-chain",
		slog.String("op", "pause_assets"),
		slog.Int("count", len(assets)),
		slog.Any("assets", labels),
	)
	calldata := EncodePauseAssets(assets)
	from := w.signer.Address()

	// estimate gas
	estimated, err := w.client.EstimateGas(ctx, ethereum.CallMsg{
		From: from, To: &w.chain.OracleAddress, Data: calldata,
	})
	if err != nil {
		return common.Hash{}, classifyEstimateError(err)
	}
	gasLimit := bufferGasLimit(estimated, w.chain.GasLimitBufferBps)

	fees, err := w.gas.Fees(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	n, err := w.nonce.Next(ctx)
	if err != nil {
		return common.Hash{}, err
	}

	var tx *types.Transaction
	if fees.EIP1559() {
		tx = types.NewTx(&types.DynamicFeeTx{
			ChainID: w.chainID, Nonce: n, GasTipCap: fees.TipCap,
			GasFeeCap: fees.FeeCap, Gas: gasLimit,
			To: &w.chain.OracleAddress, Data: calldata,
		})
	} else {
		tx = types.NewTx(&types.LegacyTx{
			Nonce: n, GasPrice: fees.GasPrice, Gas: gasLimit,
			To: &w.chain.OracleAddress, Data: calldata,
		})
	}

	signed, err := w.signer.SignTx(ctx, tx, w.chainID)
	if err != nil {
		return common.Hash{}, err
	}
	if err := w.client.SendTransaction(ctx, signed); err != nil {
		w.nonce.Reset()
		return signed.Hash(), classifySendError(err)
	}
	w.nonce.OnSent()
	w.log.InfoContext(ctx, "pause transaction submitted",
		slog.String("op", "pause_assets"),
		slog.String("tx_hash", signed.Hash().Hex()),
		slog.Uint64("nonce", n),
	)

	if err := w.waitMined(ctx, signed.Hash(), n, gasLimit); err != nil {
		return signed.Hash(), err
	}
	w.log.InfoContext(ctx, "assets paused on-chain",
		slog.String("op", "pause_assets"),
		slog.String("tx_hash", signed.Hash().Hex()),
		slog.Int("count", len(assets)),
	)
	return signed.Hash(), nil
}

// EncodePushPrices builds the keeperPushPrices(address[],uint128[]) calldata.
// uint128 is ABI-encoded as a 32-byte word (same as uint256), so we use
// the Uint256 encoder for values validated to fit in 128 bits.
func EncodePushPrices(assets []common.Address, prices []*uint256.Int) []byte {
	b := new(abi.Builder)
	arr := b.EnterDynamicArray()
	for _, a := range assets {
		arr.Address(a)
	}
	arr.Exit()
	arr = b.EnterDynamicArray()
	for _, p := range prices {
		arr.Uint256(p)
	}
	arr.Exit()
	return b.Finish(sigKeeperPushPrices.Fn())
}

// PushPrices submits one keeperPushPrices transaction and waits for its
// receipt. If the transaction runs out of gas on-chain, it automatically
// retries once with gasLimit = 2 × gasUsed from the failed receipt.
func (w *Writer) PushPrices(ctx context.Context, assets []common.Address, prices []*uint256.Int) (common.Hash, error) {
	if len(assets) == 0 || len(assets) != len(prices) {
		return common.Hash{}, perrors.Newf(perrors.KindConfig, false, "push: %d assets / %d prices", len(assets), len(prices))
	}
	calldata := EncodePushPrices(assets, prices)
	from := w.signer.Address()
	payload := make([]txPayloadAsset, 0, len(assets))
	for i, asset := range assets {
		payload = append(payload, txPayloadAsset{Asset: asset.Hex(), Price: prices[i].Dec()})
	}

	w.log.InfoContext(ctx, "preparing push transaction",
		slog.String("op", "push_prices"),
		slog.Uint64("chain_id", w.chain.ChainID),
		slog.String("from", from.Hex()),
		slog.String("to", w.chain.OracleAddress.Hex()),
		slog.Int("assets", len(assets)),
		slog.Int("calldata_bytes", len(calldata)),
		slog.String("calldata", "0x"+hex.EncodeToString(calldata)),
	)
	w.log.DebugContext(ctx, "push transaction payload",
		slog.String("op", "push_prices"),
		slog.Any("payload", payload),
		slog.String("calldata", "0x"+hex.EncodeToString(calldata)),
	)

	// Estimate gas; a revert here surfaces the contract's reason before
	// any gas is spent.
	estimated, err := w.client.EstimateGas(ctx, ethereum.CallMsg{
		From: from,
		To:   &w.chain.OracleAddress,
		Data: calldata,
	})
	if err != nil {
		return common.Hash{}, classifyEstimateError(err)
	}
	gasLimit := bufferGasLimit(estimated, w.chain.GasLimitBufferBps)

	hash, err := w.signSendWait(ctx, calldata, gasLimit, len(assets))
	if err == nil {
		return hash, nil
	}

	// If the transaction ran out of gas, retry once with 2× the gas that
	// was actually consumed. OOG means no state changed on-chain, so the
	// retry is safe.
	var oog *oogError
	if !errors.As(err, &oog) {
		return hash, err
	}
	retryGas := oog.GasUsed * 2
	w.log.WarnContext(ctx, "retrying push with higher gas limit after out-of-gas",
		slog.String("op", "push_prices"),
		slog.String("failed_tx", oog.TxHash.Hex()),
		slog.Uint64("failed_gas_used", oog.GasUsed),
		slog.Uint64("retry_gas_limit", retryGas),
	)
	retryHash, retryErr := w.signSendWait(ctx, calldata, retryGas, len(assets))
	if retryErr != nil {
		// Wrap OOG retry failure as a classified error so the halt
		// latch and retry layer handle it properly.
		var retryOOG *oogError
		if errors.As(retryErr, &retryOOG) {
			return retryHash, perrors.Newf(perrors.KindTxOutOfGas, false,
				"out of gas after retry (used %d with limit %d)", retryOOG.GasUsed, retryGas)
		}
		return retryHash, retryErr
	}
	return retryHash, nil
}

// signSendWait signs a push transaction with the given gas limit, broadcasts
// it, and waits for the receipt. It manages the nonce lifecycle.
func (w *Writer) signSendWait(ctx context.Context, calldata []byte, gasLimit uint64, assetCount int) (common.Hash, error) {
	from := w.signer.Address()
	fees, err := w.gas.Fees(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	n, err := w.nonce.Next(ctx)
	if err != nil {
		return common.Hash{}, err
	}
	feeAttrs := []any{
		slog.String("op", "push_prices"),
		slog.Uint64("chain_id", w.chain.ChainID),
		slog.String("from", from.Hex()),
		slog.String("to", w.chain.OracleAddress.Hex()),
		slog.Uint64("gas_limit", gasLimit),
		slog.Uint64("nonce", n),
		slog.Bool("eip1559", fees.EIP1559()),
	}
	if fees.EIP1559() {
		feeAttrs = append(feeAttrs,
			slog.String("max_fee_per_gas", fees.FeeCap.String()),
			slog.String("max_priority_fee_per_gas", fees.TipCap.String()),
		)
	} else {
		feeAttrs = append(feeAttrs, slog.String("gas_price", fees.GasPrice.String()))
	}
	w.log.InfoContext(ctx, "transaction priced", feeAttrs...)

	var tx *types.Transaction
	if fees.EIP1559() {
		tx = types.NewTx(&types.DynamicFeeTx{
			ChainID:   w.chainID,
			Nonce:     n,
			GasTipCap: fees.TipCap,
			GasFeeCap: fees.FeeCap,
			Gas:       gasLimit,
			To:        &w.chain.OracleAddress,
			Data:      calldata,
		})
	} else {
		tx = types.NewTx(&types.LegacyTx{
			Nonce:    n,
			GasPrice: fees.GasPrice,
			Gas:      gasLimit,
			To:       &w.chain.OracleAddress,
			Data:     calldata,
		})
	}

	signStart := time.Now()
	signed, err := w.signer.SignTx(ctx, tx, w.chainID)
	if err != nil {
		return common.Hash{}, err
	}
	w.log.InfoContext(ctx, "transaction ready to broadcast",
		slog.String("op", "push_prices"),
		slog.String("tx_hash", signed.Hash().Hex()),
		slog.Int("assets", assetCount),
		slog.Uint64("gas_limit", gasLimit),
		slog.Duration("sign_duration", time.Since(signStart)),
	)

	if err := w.client.SendTransaction(ctx, signed); err != nil {
		w.nonce.Reset()
		w.log.ErrorContext(ctx, "transaction broadcast failed",
			slog.String("op", "push_prices"),
			slog.String("tx_hash", signed.Hash().Hex()),
			slog.Uint64("nonce", n),
			slog.String("error", err.Error()),
			slog.String("error_kind", string(perrors.KindOf(classifySendError(err)))),
		)
		return signed.Hash(), classifySendError(err)
	}
	w.nonce.OnSent()
	w.log.InfoContext(ctx, "transaction submitted",
		slog.String("op", "push_prices"),
		slog.String("tx_hash", signed.Hash().Hex()),
		slog.Uint64("nonce", n),
		slog.Uint64("gas_limit", gasLimit),
		slog.Int("assets", assetCount),
	)

	if err := w.waitMined(ctx, signed.Hash(), n, gasLimit); err != nil {
		return signed.Hash(), err
	}
	return signed.Hash(), nil
}

// oogError is returned by waitMined when the transaction ran out of gas.
// It carries the gas consumed so the caller can retry with a higher limit.
type oogError struct {
	GasUsed uint64
	TxHash  common.Hash
}

func (e *oogError) Error() string {
	return fmt.Sprintf("tx %s ran out of gas (used %d)", e.TxHash, e.GasUsed)
}

// waitMined polls for the receipt until the confirm timeout.
func (w *Writer) waitMined(ctx context.Context, txHash common.Hash, nonce, gasLimit uint64) error {
	start := time.Now()
	deadline := time.NewTimer(w.chain.ConfirmTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(receiptPollInterval)
	defer tick.Stop()

	for {
		receipt, err := w.client.TransactionReceipt(ctx, txHash)
		if err == nil && receipt != nil {
			if receipt.Status == types.ReceiptStatusFailed {
				// Distinguish out-of-gas from contract revert: if all gas
				// was consumed, the tx ran out of gas — no state changed,
				// safe to retry with a higher limit.
				oog := receipt.GasUsed >= gasLimit
				label := "transaction reverted on-chain"
				if oog {
					label = "transaction ran out of gas"
				}
				w.log.ErrorContext(ctx, label,
					slog.String("op", "push_prices"),
					slog.String("tx_hash", txHash.Hex()),
					slog.Uint64("nonce", nonce),
					slog.Uint64("block", receipt.BlockNumber.Uint64()),
					slog.Uint64("gas_used", receipt.GasUsed),
					slog.Uint64("gas_limit", gasLimit),
					slog.Bool("out_of_gas", oog),
				)
				if oog {
					return &oogError{GasUsed: receipt.GasUsed, TxHash: txHash}
				}
				return perrors.Newf(perrors.KindTxRevert, false, "tx %s reverted on-chain", txHash)
			}
			w.log.InfoContext(ctx, "transaction confirmed",
				slog.String("op", "push_prices"),
				slog.String("tx_hash", txHash.Hex()),
				slog.Uint64("nonce", nonce),
				slog.Uint64("block", receipt.BlockNumber.Uint64()),
				slog.Uint64("gas_used", receipt.GasUsed),
				slog.Int("logs", len(receipt.Logs)),
				slog.Duration("confirm_duration", time.Since(start)),
			)
			return nil
		}
		if err != nil && !errors.Is(err, ethereum.NotFound) {
			// Transient receipt lookup failure; keep polling until the
			// deadline.
			w.log.DebugContext(ctx, "receipt lookup failed, retrying",
				slog.String("op", "push_prices"),
				slog.String("tx_hash", txHash.Hex()),
				slog.String("error", err.Error()),
			)
		}
		select {
		case <-ctx.Done():
			w.log.WarnContext(ctx, "transaction confirmation cancelled",
				slog.String("op", "push_prices"),
				slog.String("tx_hash", txHash.Hex()),
				slog.Uint64("nonce", nonce),
				slog.Duration("wait_duration", time.Since(start)),
				slog.String("error", ctx.Err().Error()),
			)
			return perrors.New(perrors.KindTxTimeout, true, fmt.Errorf("waiting for tx %s: %w", txHash, ctx.Err()))
		case <-deadline.C:
			w.log.WarnContext(ctx, "transaction confirmation timed out",
				slog.String("op", "push_prices"),
				slog.String("tx_hash", txHash.Hex()),
				slog.Uint64("nonce", nonce),
				slog.Duration("confirm_timeout", w.chain.ConfirmTimeout),
			)
			return perrors.Newf(perrors.KindTxTimeout, true, "tx %s not mined within %s", txHash, w.chain.ConfirmTimeout)
		case <-tick.C:
		}
	}
}

// Custom error selectors from the contract (first 4 bytes of keccak256).
// Used to classify revert data from eth_estimateGas.
var (
	// CircuitBreakerTriggered(address,uint256,uint256)
	selCircuitBreaker = abi.SIG("CircuitBreakerTriggered", abi.ADDRESS, abi.UINT256, abi.UINT256).Selector()
	// CumulativeDeviationExceeded(address,uint256,uint256)
	selCumulativeDev = abi.SIG("CumulativeDeviationExceeded", abi.ADDRESS, abi.UINT256, abi.UINT256).Selector()
	// AssetNotConfigured(address)
	selNotConfigured = abi.SIG("AssetNotConfigured", abi.ADDRESS).Selector()
	// OnlyKeeper()
	selOnlyKeeper = abi.SIG("OnlyKeeper").Selector()
	// InvalidPrice()
	selInvalidPrice = abi.SIG("InvalidPrice").Selector()
)

// classifyEstimateError maps an eth_estimateGas failure to an error kind.
// The contract uses custom errors (ABI-encoded 4-byte selectors), but
// go-ethereum wraps them as string messages. We match both the selector
// hex and common string patterns for portability across RPC providers.
func classifyEstimateError(err error) error {
	msg := strings.ToLower(err.Error())
	switch {
	case containsSelector(msg, selCircuitBreaker):
		return perrors.New(perrors.KindCircuitBreaker, false, err)
	case containsSelector(msg, selCumulativeDev):
		return perrors.New(perrors.KindCircuitBreaker, false, err)
	case containsSelector(msg, selNotConfigured):
		return perrors.New(perrors.KindNotConfigured, false, err)
	case containsSelector(msg, selOnlyKeeper):
		return perrors.New(perrors.KindTxRevert, false, err)
	case containsSelector(msg, selInvalidPrice):
		return perrors.New(perrors.KindTxRevert, false, err)
	case strings.Contains(msg, "execution reverted"):
		return perrors.New(perrors.KindTxRevert, false, err)
	case strings.Contains(msg, "insufficient funds"):
		return perrors.New(perrors.KindInsufficientFunds, false, err)
	default:
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("estimate gas: %w", err))
	}
}

// containsSelector checks if an error message contains a 4-byte selector
// as hex (various RPC providers format revert data differently).
func containsSelector(msg string, sel [4]byte) bool {
	hex := fmt.Sprintf("%x", sel)
	return strings.Contains(msg, hex)
}

// classifySendError maps an eth_sendRawTransaction failure to an error kind.
func classifySendError(err error) error {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "insufficient funds"):
		return perrors.New(perrors.KindInsufficientFunds, false, err)
	case strings.Contains(msg, "nonce too low"), strings.Contains(msg, "nonce too high"),
		strings.Contains(msg, "replacement transaction underpriced"):
		return perrors.New(perrors.KindNonce, true, err)
	default:
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("send transaction: %w", err))
	}
}
