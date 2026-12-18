// Package pricing composes a Pyth price and a shares multiplier into the
// final 18-decimal price pushed to the oracle. All arithmetic is integer
// uint256 math; floats never appear.
package ondo

import (
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/hermes"
	"github.com/oku-trade/poppie/pkg/perrors"
)

var (
	oneE18 = uint256.NewInt(1_000_000_000_000_000_000)
	ten    = uint256.NewInt(10)
	// maxInt256 = 2^255 - 1; the contract stores prices as int256.
	maxInt256 = func() *uint256.Int {
		v := new(uint256.Int).Lsh(uint256.NewInt(1), 255)
		return v.SubUint64(v, 1)
	}()
)

// ComputePrice returns the final 18-decimal price:
//
//	price = pythPrice * 10^(18 + expo) * multiplier / 1e18
//
// where multiplier is 18-decimal (1e18 == 1.0). The result is validated to
// be positive and to fit in int256 (the contract's storage type).
func ComputePrice(update hermes.PriceUpdate, multiplier *uint256.Int) (*uint256.Int, error) {
	if update.Price == nil || update.Price.IsZero() {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: zero pyth price", update.FeedID)
	}
	if multiplier == nil || multiplier.IsZero() {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: zero multiplier", update.FeedID)
	}

	scaled, err := scaleTo18(update.Price, update.Expo)
	if err != nil {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: %v", update.FeedID, err)
	}

	// final = scaled * multiplier / 1e18, with 512-bit intermediate.
	final, overflow := new(uint256.Int).MulDivOverflow(scaled, multiplier, oneE18)
	if overflow {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: price overflow applying multiplier", update.FeedID)
	}
	if final.IsZero() {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: final price rounds to zero", update.FeedID)
	}
	if final.Cmp(maxInt256) > 0 {
		return nil, perrors.Newf(perrors.KindPricing, false, "feed %s: final price exceeds int256", update.FeedID)
	}
	return final, nil
}

// scaleTo18 converts a raw Pyth (price, expo) pair into an 18-decimal
// integer: price * 10^(18+expo).
func scaleTo18(price *uint256.Int, expo int32) (*uint256.Int, error) {
	shift := int64(18) + int64(expo)
	switch {
	case shift > 77: // 10^78 > 2^256; anything near this is nonsense.
		return nil, errShift(shift)
	case shift >= 0:
		factor := new(uint256.Int).Exp(ten, uint256.NewInt(uint64(shift)))
		out, overflow := new(uint256.Int).MulOverflow(price, factor)
		if overflow {
			return nil, errShift(shift)
		}
		return out, nil
	case shift >= -77:
		factor := new(uint256.Int).Exp(ten, uint256.NewInt(uint64(-shift)))
		return new(uint256.Int).Div(price, factor), nil
	default:
		return nil, errShift(shift)
	}
}

type shiftError int64

func (e shiftError) Error() string { return "unreasonable pyth exponent (shift out of range)" }

func errShift(shift int64) error { return shiftError(shift) }
