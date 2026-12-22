package freeze

import "math/big"

// MaxSane is EVK's MAX_SANE_AMOUNT (type(uint112).max): raw 0 resolves to it
// (unlimited) and a borrow cap above it reverts.
var MaxSane = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 112), big.NewInt(1))

// Resolve decodes an EVK AmountCap: 10^(raw & 63) * (raw >> 6) / 100; raw 0 is unlimited.
func Resolve(raw uint16) *big.Int {
	if raw == 0 {
		return new(big.Int).Set(MaxSane)
	}
	v := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(raw&63)), nil)
	v.Mul(v, big.NewInt(int64(raw>>6)))
	return v.Div(v, big.NewInt(100))
}

// FreezeCap is the largest finite encoding whose resolved value is at or
// below borrows (rounded down; raw 1, zero, when nothing else fits). It is
// never raw 0 and never above MaxSane.
func FreezeCap(borrows *big.Int) uint16 {
	best, bestV := uint16(1), new(big.Int)
	if borrows.Cmp(MaxSane) > 0 {
		borrows = MaxSane
	}
	hundred := new(big.Int).Mul(borrows, big.NewInt(100))
	for e := int64(0); e < 64; e++ {
		p := new(big.Int).Exp(big.NewInt(10), big.NewInt(e), nil)
		m := new(big.Int).Div(hundred, p)
		if m.Cmp(big.NewInt(1023)) > 0 {
			m.SetInt64(1023)
		}
		raw := uint16(m.Int64()<<6 | e)
		if raw == 0 {
			continue
		}
		if v := Resolve(raw); v.Cmp(bestV) > 0 {
			best, bestV = raw, v
		}
	}
	return best
}
