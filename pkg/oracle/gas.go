// Package gas prices transactions: EIP-1559 dynamic fees on chains that
// support it, legacy gas price elsewhere, both with a configurable buffer.
package oracle

import (
	"context"
	"fmt"
	"math/big"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// Fees is the priced fee set for one transaction. Exactly one of
// (GasPrice) or (TipCap, FeeCap) is populated depending on the chain.
type Fees struct {
	// GasPrice for legacy transactions (nil on EIP-1559 chains).
	GasPrice *big.Int
	// TipCap is maxPriorityFeePerGas (nil on legacy chains).
	TipCap *big.Int
	// FeeCap is maxFeePerGas (nil on legacy chains).
	FeeCap *big.Int
}

// EIP1559 reports whether the fee set is dynamic.
func (f *Fees) EIP1559() bool { return f.FeeCap != nil }

// GasEstimator prices transactions for the configured chain.
type GasEstimator struct {
	client    evm.Client
	eip1559   bool
	bufferBps uint64
}

// NewGasEstimator constructs the GasEstimator.
func NewGasEstimator(chain chains.Chain, client evm.Client) *GasEstimator {
	return &GasEstimator{
		client:    client,
		eip1559:   chain.EIP1559,
		bufferBps: chain.GasBufferBps,
	}
}

// Fees suggests buffered fees for the next transaction.
func (e *GasEstimator) Fees(ctx context.Context) (*Fees, error) {
	if !e.eip1559 {
		price, err := e.client.SuggestGasPrice(ctx)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("suggest gas price: %w", err))
		}
		return &Fees{GasPrice: e.buffer(price)}, nil
	}

	tip, err := e.client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("suggest tip cap: %w", err))
	}
	head, err := e.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("latest header: %w", err))
	}
	if head.BaseFee == nil {
		return nil, perrors.Newf(perrors.KindRPC, false, "chain configured as EIP-1559 but header has no base fee")
	}
	tip = e.buffer(tip)
	// feeCap = 2*baseFee + tip: survives ~6 consecutive max base-fee
	// increases within the confirmation window.
	feeCap := new(big.Int).Mul(head.BaseFee, big.NewInt(2))
	feeCap.Add(feeCap, tip)
	return &Fees{TipCap: tip, FeeCap: feeCap}, nil
}

// bufferGasLimit applies the configured gas-limit buffer.
func bufferGasLimit(limit uint64, bufferBps uint64) uint64 {
	return limit + limit*bufferBps/10_000
}

func (e *GasEstimator) buffer(v *big.Int) *big.Int {
	out := new(big.Int).Mul(v, big.NewInt(int64(10_000+e.bufferBps)))
	return out.Div(out, big.NewInt(10_000))
}
