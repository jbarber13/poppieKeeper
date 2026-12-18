// Package gates holds the v2 keeper's blocking checks (D11). Each gate is
// a pure function of its inputs so the policy can be unit-tested and
// replayed against recorded data.
package gates

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/oku-trade/poppie/pkg/quotes"
)

// Session is the market session of the primary (Data Streams) price.
type Session string

const (
	SessionRegular   Session = "regular"
	SessionExtended  Session = "extended" // pre + post
	SessionOvernight Session = "overnight"
)

// Codes are stable identifiers emitted as error_kind in logs.
const (
	CodeOK                   = "ok"
	CodeSecondSourceDisagree = "second_source_disagrees"
	CodeNoFreshSecondSource  = "no_fresh_second_source"
	CodeNoSecondSourceConfig = "no_second_source_for_session"
	CodeInvalidPrimary       = "invalid_primary_price"
)

// Covers reports whether the gate is configured for a session, i.e.
// whether the keeper prices that session at all.
func (c StockConfig) Covers(s Session) bool {
	_, ok1 := c.Tolerance[s]
	_, ok2 := c.MaxQuoteAge[s]
	return ok1 && ok2
}

// StockConfig sets the stock-price gate per session.
type StockConfig struct {
	// Tolerance is the max |second - primary| / primary that counts as
	// agreement (e.g. 0.01 = 1%).
	Tolerance map[Session]float64
	// MaxQuoteAge is the max age of a second-source quote, by its own
	// timestamp, at gate time.
	MaxQuoteAge map[Session]time.Duration
}

// DefaultStockConfig holds placeholder tolerances until they are
// calibrated from shadow recordings of the chosen vendors (KEEP-18). The
// first research data supports about 2% in regular hours; extended-hours
// tolerances should eventually depend on each name's liquidity.
//
// The overnight session has no entry: no configured second source quotes
// overnight (Alpha Vantage covers 04:00-20:00 ET), so overnight is a
// session the keeper does not price. The gate returns
// CodeNoSecondSourceConfig, which the runner treats as a planned skip.
// Add an overnight entry only together with a source that covers it.
func DefaultStockConfig() StockConfig {
	return StockConfig{
		Tolerance: map[Session]float64{
			SessionRegular: 0.02, SessionExtended: 0.03,
		},
		MaxQuoteAge: map[Session]time.Duration{
			SessionRegular: 5 * time.Minute, SessionExtended: 15 * time.Minute,
		},
	}
}

// StockInput is everything the gate looks at for one name.
type StockInput struct {
	Ticker  string
	Primary float64 // Data Streams stock price, before any multiplier
	Session Session
	Now     time.Time
	// Quotes per source name; a source absent from the map had no quote.
	Quotes map[string]quotes.Quote
	// Sources lists every configured source, so "no data" is explicit.
	Sources []string
}

// Verdict is a gate result.
type Verdict struct {
	Pass   bool
	Code   string
	Detail string
	// Per-source outcome, for logs: agree, disagree, stale, missing.
	Outcome map[string]string
}

// Stock applies the stock-price gate: pass if at least one fresh second
// source agrees within tolerance and no fresh source disagrees. Stale or
// missing quotes are "no data"; with no fresh data the gate fails closed.
// The second source's price is never used for pricing.
func Stock(cfg StockConfig, in StockInput) Verdict {
	tol, ok1 := cfg.Tolerance[in.Session]
	maxAge, ok2 := cfg.MaxQuoteAge[in.Session]
	if !ok1 || !ok2 || len(in.Sources) == 0 {
		return Verdict{Code: CodeNoSecondSourceConfig, Detail: fmt.Sprintf("no second source configured for %s session", in.Session)}
	}
	if !(in.Primary > 0) || math.IsInf(in.Primary, 0) {
		// The runner rejects a zero mid first; never divide by it here.
		return Verdict{Code: CodeInvalidPrimary, Detail: fmt.Sprintf("%s primary %v is not a positive price", in.Ticker, in.Primary)}
	}
	v := Verdict{Outcome: map[string]string{}}
	var agree, disagree []string
	for _, src := range in.Sources {
		q, ok := in.Quotes[src]
		switch {
		case !ok:
			v.Outcome[src] = "missing"
		case in.Now.Sub(q.Time) > maxAge:
			v.Outcome[src] = fmt.Sprintf("stale(%s)", in.Now.Sub(q.Time).Round(time.Second))
		default:
			dev := math.Abs(q.Price-in.Primary) / in.Primary
			if dev > tol {
				v.Outcome[src] = fmt.Sprintf("disagree(%.3f%% vs %.3f%%)", dev*100, tol*100)
				disagree = append(disagree, src)
			} else {
				v.Outcome[src] = fmt.Sprintf("agree(%.3f%%)", dev*100)
				agree = append(agree, src)
			}
		}
	}
	switch {
	case len(disagree) > 0:
		v.Code = CodeSecondSourceDisagree
		v.Detail = fmt.Sprintf("%s primary %.4f: %s", in.Ticker, in.Primary, fmtOutcome(v.Outcome))
	case len(agree) == 0:
		v.Code = CodeNoFreshSecondSource
		v.Detail = fmt.Sprintf("%s: %s", in.Ticker, fmtOutcome(v.Outcome))
	default:
		v.Pass, v.Code = true, CodeOK
	}
	return v
}

func fmtOutcome(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, " ")
}
