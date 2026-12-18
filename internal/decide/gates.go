package decide

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
)

// Stock-gate codes.
const (
	CodeSecondSourceDisagree = "second_source_disagrees"
	CodeNoFreshSecondSource  = "no_fresh_second_source"
	CodeNoSecondSourceConfig = "no_second_source_for_session"
	CodeInvalidPrimary       = "invalid_primary_price"
)

// GateSession maps a Data Streams session to a stock-gate session name.
func GateSession(s datastreams.Session) string {
	switch s {
	case datastreams.SessionPremarket, datastreams.SessionPost:
		return "extended"
	case datastreams.SessionOvernight:
		return "overnight"
	}
	return "regular"
}

// StockInput is one name at the stock gate.
type StockInput struct {
	Ticker  string
	Primary float64 // Data Streams stock price, before any multiplier
	Session string
	Now     time.Time
	// MaxSkew: quotes dated further ahead of Now are rejected.
	MaxSkew time.Duration
	// Quotes per source; a missing source had no quote.
	Quotes map[string]quotes.Quote
	// Sources lists every configured source.
	Sources []string
}

// Stock passes if at least one fresh source agrees within the session
// tolerance and no fresh source disagrees. Stale, future-dated or missing
// quotes are no data; with none the gate fails closed. The second source's
// price is never used for pricing.
func Stock(cfg profile.StockGate, in StockInput) (code, detail string) {
	sc, ok := cfg.Sessions[in.Session]
	if !ok || len(in.Sources) == 0 {
		return CodeNoSecondSourceConfig, fmt.Sprintf("no second source configured for %s session", in.Session)
	}
	if !(in.Primary > 0) || math.IsInf(in.Primary, 0) {
		return CodeInvalidPrimary, fmt.Sprintf("%s primary %v is not a positive price", in.Ticker, in.Primary)
	}
	outcome := map[string]string{}
	var agree, disagree int
	for _, src := range in.Sources {
		q, ok := in.Quotes[src]
		switch {
		case !ok:
			outcome[src] = "missing"
		case q.Time.After(in.Now.Add(in.MaxSkew)):
			outcome[src] = fmt.Sprintf("future(%s)", q.Time.Sub(in.Now).Round(time.Second))
		case in.Now.Sub(q.Time) > sc.MaxQuoteAge.Duration:
			outcome[src] = fmt.Sprintf("stale(%s)", in.Now.Sub(q.Time).Round(time.Second))
		default:
			dev := math.Abs(q.Price-in.Primary) / in.Primary
			if dev > sc.Tolerance {
				outcome[src] = fmt.Sprintf("disagree(%.3f%% vs %.3f%%)", dev*100, sc.Tolerance*100)
				disagree++
			} else {
				outcome[src] = fmt.Sprintf("agree(%.3f%%)", dev*100)
				agree++
			}
		}
	}
	switch {
	case disagree > 0:
		return CodeSecondSourceDisagree, fmt.Sprintf("%s primary %.4f: %s", in.Ticker, in.Primary, fmtOutcome(outcome))
	case agree == 0:
		return CodeNoFreshSecondSource, fmt.Sprintf("%s: %s", in.Ticker, fmtOutcome(outcome))
	}
	return "", ""
}

func fmtOutcome(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// OracleAsset mirrors the oracle's AssetConfig at the pinned block.
type OracleAsset struct {
	Configured, Paused bool
	BreakerBps         uint64
	CumulativeCapBps   uint64
	LastPriceTime      uint64
	AnchorTime         uint64
	LastPrice          *uint256.Int // 18 dp; 0 = unseeded or paused
	AnchorPrice        *uint256.Int
}

// Guard is the off-chain mirror of both on-chain guards.
type Guard struct {
	PerPushBps, CumulativeBps uint64
	OK                        bool
	Reason                    string
}

var bps10000 = uint256.NewInt(10_000)

// CheckGuards mirrors the per-push breaker and the cumulative cap.
func CheckGuards(a OracleAsset, price *uint256.Int) Guard {
	var g Guard
	if a.LastPrice != nil && !a.LastPrice.IsZero() && a.BreakerBps > 0 {
		dev := deviationBps(price, a.LastPrice)
		g.PerPushBps = clampU64(dev)
		if dev.Cmp(uint256.NewInt(a.BreakerBps)) > 0 {
			g.Reason = "circuit breaker"
			return g
		}
	}
	if a.AnchorPrice != nil && !a.AnchorPrice.IsZero() && a.CumulativeCapBps > 0 {
		dev := deviationBps(price, a.AnchorPrice)
		g.CumulativeBps = clampU64(dev)
		if dev.Cmp(uint256.NewInt(a.CumulativeCapBps)) > 0 {
			g.Reason = "cumulative deviation"
			return g
		}
	}
	g.OK = true
	return g
}

// CheckGuardsAt is CheckGuards with the contract's anchor rotation: an
// anchor older than anchorWindow at ts is first replaced by the new price.
func CheckGuardsAt(a OracleAsset, price *uint256.Int, anchorWindow, ts uint64) Guard {
	if anchorWindow != 0 && a.AnchorPrice != nil && !a.AnchorPrice.IsZero() && ts > a.AnchorTime && ts-a.AnchorTime > anchorWindow {
		a.AnchorPrice = price
	}
	return CheckGuards(a, price)
}

// deviationBps is |a - b| * 10000 / b, truncated like the contract.
func deviationBps(a, b *uint256.Int) *uint256.Int {
	if b == nil || b.IsZero() {
		return new(uint256.Int)
	}
	diff := new(uint256.Int)
	if a.Cmp(b) >= 0 {
		diff.Sub(a, b)
	} else {
		diff.Sub(b, a)
	}
	out, _ := new(uint256.Int).MulDivOverflow(diff, bps10000, b)
	return out
}

func clampU64(v *uint256.Int) uint64 {
	if v.IsUint64() {
		return v.Uint64()
	}
	return ^uint64(0)
}
