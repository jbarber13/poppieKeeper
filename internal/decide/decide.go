// Package decide is the pure decision core: one immutable snapshot of a
// cycle's inputs, the keeper state and the time in; per-name decisions, the
// new state, alerts and any run-level failure out.
package decide

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/state"
)

// Run-level and runner codes.
const (
	CodeNotConfigured    = "not_configured"
	CodeUnseeded         = "unseeded"
	CodePausedUnseeded   = "paused_unseeded"
	CodeOperatorHold     = "operator_hold"
	CodeOperatorHoldSet  = "operator_hold_set"
	CodeNoIssuer         = "no_issuer"
	CodeZeroPrice        = "zero_price"
	CodeGuardSkip        = "guard_skip"
	CodeBatchRevert      = "batch_revert"
	CodeChunkFailed      = "chunk_failed"
	CodeSequencerGate    = "sequencer_gate"
	CodeSequencerGrace   = "sequencer_grace"
	CodeBootstrapped     = "multiplier_bootstrapped"
	CodeChangeAccepted   = "multiplier_change_accepted"
	CodeBalanceLow       = "keeper_balance_low"
	CodeInsufficientFund = "insufficient_funds"
	CodeKeeperMismatch   = "keeper_mismatch"
	CodeStaleHead        = "stale_head"
	CodeHalted           = "halted"
	CodeHaltTripped      = "halt_tripped"
	CodeSourcesDown      = "second_sources_unavailable"
	CodeSourceFailed     = "second_source_failed"
	CodeFeedNotEntitled  = "feed_not_entitled"
	CodeNoSecondSources  = "no_second_sources"
	CodeStockGateOff     = "stock_gate_off"
	// CodeCatchingUp: the log follower has not reached the safe block, so
	// issuer state is incomplete; names are held (planned).
	CodeCatchingUp = "follower_catching_up"
	// CodeRPC is a run-level read that came back incomplete.
	CodeRPC = "rpc"
	// CodeRPCNoQuorum: no strict majority of the read endpoints agreed on a
	// read (K-71); the cycle fails as an rpc error.
	CodeRPCNoQuorum = "rpc_no_quorum"
	// CodeRPCDissent: a read endpoint answered differently from the
	// majority (paged once per cycle).
	CodeRPCDissent = "rpc_dissent"
)

var one18 = uint256.NewInt(1_000_000_000_000_000_000)

// Sequencer is the L2 sequencer uptime feed's latest round.
type Sequencer struct {
	Down      bool      // answer != 0
	StartedAt time.Time // zero: round not started
}

// Snapshot is everything read for one cycle, at one pinned block.
type Snapshot struct {
	Block        issuer.Block
	Signer       common.Address // the keeper's signing address
	Keeper       common.Address // oracle.keeper()
	Balance      *big.Int       // signer balance (wei)
	Sequencer    Sequencer
	AnchorWindow uint64 // oracle anchorWindow (s)
	// Oracle holds getAssetConfig per profile asset address; an asset
	// missing from it is a failed read.
	Oracle map[common.Address]OracleAsset
	// Issuers holds each issuer's Read result, by issuer name.
	Issuers map[string]any
	// Streams holds the Data Streams result per requested feed ID; a feed
	// missing from it is a failed fetch.
	Streams map[string]datastreams.Result
	// Quotes per source and ticker; Sources lists every configured source,
	// SourcesDown those that failed as a whole.
	Quotes      map[string]map[string]quotes.Quote
	Sources     []string
	SourcesDown []string
}

// Input is one cycle's input. State is not modified.
type Input struct {
	Profile  *profile.Profile
	Issuers  *issuer.Registry
	Snapshot Snapshot
	State    *state.State
	// Now is taken after every read of the cycle completed.
	Now time.Time
}

// Decision is one name's outcome.
type Decision struct {
	Label      string
	Asset      common.Address
	Push       bool
	Price      *uint256.Int // 18 dp, on Push
	Multiplier *uint256.Int // on Push
	Code       string       // skip code
	Reason     string
	Class      Class
	// Block is the pinned block the push was decided at.
	Block uint64
	// OnPush records issuer state once the push lands.
	OnPush func(*state.State)
}

// Alert is one routed alert.
type Alert struct {
	Code    string
	Class   Class
	Asset   string // label (or an address)
	Detail  string
	Streak  int
	Address common.Address
}

// Failure is a run-level failure; it counts toward the halt latch unless
// Code is halted.
type Failure struct {
	Code   string
	Reason string
}

// Output is one cycle's decisions.
type Output struct {
	Decisions []Decision
	State     *state.State
	Alerts    []Alert
	Failure   *Failure
}

// Pushes returns the decisions to push, in profile order.
func (o Output) Pushes() []Decision {
	var out []Decision
	for _, d := range o.Decisions {
		if d.Push {
			out = append(out, d)
		}
	}
	return out
}

// Run decides one cycle. A run-level failure (Output.Failure) other than
// halted is already counted in the returned state's halt streak. Otherwise
// the caller submits the pushes and closes the cycle with Settle.
func Run(in Input) Output {
	p, snap, now := in.Profile, in.Snapshot, in.Now
	out := Output{State: in.State.Clone()}
	st := out.State
	alert := func(code, asset, detail string) {
		out.Alerts = append(out.Alerts, Alert{Code: code, Class: ClassOf(code), Asset: asset, Detail: detail})
	}
	fail := func(code, reason string) Output {
		out.Failure = &Failure{Code: code, Reason: reason}
		out.Alerts = append(out.Alerts, Alert{Code: code, Class: Page, Detail: reason}) // run failures always page
		if st.RecordFailure(code+": "+reason, now, p.Keeper.HaltFailureStreak) {
			alert(CodeHaltTripped, "", st.Halt.Reason)
		}
		return out
	}

	if st.Halt.Tripped {
		out.Failure = &Failure{Code: CodeHalted, Reason: st.Halt.Reason}
		alert(CodeHalted, "", st.Halt.Reason)
		return out
	}
	if !p.AllowsKeeper(snap.Signer) || snap.Keeper != snap.Signer {
		return fail(CodeKeeperMismatch, fmt.Sprintf("signer %s, profile keeper %s (standby %v), oracle keeper %s", snap.Signer.Hex(), p.ExpectedKeeper.Hex(), p.StandbyKeepers, snap.Keeper.Hex()))
	}
	if snap.Balance == nil || snap.Balance.Cmp(p.Keeper.BalanceFloorWei.Int) < 0 {
		return fail(CodeInsufficientFund, fmt.Sprintf("keeper balance %v wei below floor %s", snap.Balance, p.Keeper.BalanceFloorWei))
	}
	if snap.Balance.Cmp(p.Keeper.BalanceWarnWei.Int) < 0 {
		alert(CodeBalanceLow, "", fmt.Sprintf("keeper balance %s wei below %s", snap.Balance, p.Keeper.BalanceWarnWei))
	}
	if p.StockGate.Off {
		alert(CodeStockGateOff, "", "stock gate off: D11 is not enforced, names are priced on Data Streams alone with no second-source check, in every session")
	} else if len(snap.Sources) == 0 {
		return fail(CodeNoSecondSources, "no second price source configured and the stock gate is on (D11)")
	}
	var missing []string
	for _, a := range p.Assets {
		if _, ok := snap.Oracle[a.Address]; !ok {
			missing = append(missing, a.Label)
		}
	}
	if len(missing) > 0 {
		return fail(CodeRPC, "oracle read returned no config for "+strings.Join(missing, ","))
	}

	// A stale head (no new blocks, for example a sequencer outage) and the
	// sequencer gate price nothing and touch no streak; neither is a run failure.
	if lag := now.Sub(snap.Block.Time); lag > p.Keeper.MaxHeadLag.Duration {
		return gated(out, p, CodeStaleHead, fmt.Sprintf("block %d is %s behind wall clock (limit %s)", snap.Block.Number, lag.Round(time.Second), p.Keeper.MaxHeadLag))
	}
	if why, code := sequencer(snap.Sequencer, now, p.Keeper.SequencerGrace.Duration); code != "" {
		return gated(out, p, code, why)
	}

	if bad := unverified(snap.Streams); bad != "" {
		alert(CodeReportUnverified, "", bad)
	}
	if f := primaryDown(p.Assets, snap.Oracle, snap.Streams); f != "" {
		return fail(CodePrimaryUnavailable, f)
	}
	if n := countStatus(snap.Streams, datastreams.StatusNotEntitled); n > 0 {
		alert(CodeFeedNotEntitled, "", fmt.Sprintf("%d of %d Data Streams feeds not entitled", n, len(snap.Streams)))
	}

	policy := PolicyFrom(p)
	priceable := 0
	var boot []string
	for _, a := range p.Assets {
		d, alerts := decideName(in, st, a, policy)
		for _, al := range alerts {
			if al.Code == CodeBootstrapped {
				boot = append(boot, a.Label)
				continue
			}
			out.Alerts = append(out.Alerts, al)
		}
		if !d.Push {
			out.Alerts = append(out.Alerts, recordSkip(st, p, &d, now)...)
			if d.Class != Info {
				priceable++
			}
		}
		out.Decisions = append(out.Decisions, d)
	}
	if len(boot) > 0 {
		sort.Strings(boot)
		alert(CodeBootstrapped, "", "multipliers accepted without a reference; check them against the issuer: "+strings.Join(boot, ","))
	}
	for _, s := range snap.SourcesDown {
		alert(CodeSourceFailed, "", s)
	}
	if len(snap.Sources) > 0 && len(snap.SourcesDown) == len(snap.Sources) && priceable > 0 {
		alert(CodeSourcesDown, "", "every second source failed: "+strings.Join(snap.SourcesDown, ","))
	}
	return out
}

// gated skips every name with code and alerts once.
func gated(out Output, p *profile.Profile, code, why string) Output {
	out.Alerts = append(out.Alerts, Alert{Code: code, Class: ClassOf(code), Detail: why})
	for _, a := range p.Assets {
		out.Decisions = append(out.Decisions, Decision{Label: a.Label, Asset: a.Address, Code: code, Reason: why, Class: ClassOf(code)})
	}
	return out
}

// Settle closes a cycle Run did not fail (K-44): it fails only when names
// were priced and no chunk landed; otherwise (nothing priced, or at least
// one chunk landed) it resets the halt streak.
func Settle(st *state.State, p *profile.Profile, priced, landed int, now time.Time) (*Failure, []Alert) {
	if priced == 0 || landed > 0 {
		st.RecordSuccess()
		return nil, nil
	}
	f := &Failure{Code: CodeChunkFailed, Reason: fmt.Sprintf("no chunk landed (%d names priced)", priced)}
	alerts := []Alert{{Code: f.Code, Class: Page, Detail: f.Reason}}
	if st.RecordFailure(f.Code+": "+f.Reason, now, p.Keeper.HaltFailureStreak) {
		alerts = append(alerts, Alert{Code: CodeHaltTripped, Class: ClassOf(CodeHaltTripped), Detail: st.Halt.Reason})
	}
	return f, alerts
}

func sequencer(s Sequencer, now time.Time, grace time.Duration) (why, code string) {
	switch {
	case s.Down:
		return "sequencer reported down", CodeSequencerGate
	case s.StartedAt.IsZero():
		return "sequencer feed round not started (startedAt = 0)", CodeSequencerGate
	}
	if up := now.Sub(s.StartedAt); up < grace {
		return fmt.Sprintf("sequencer up for %s, grace %s", up.Round(time.Second), grace), CodeSequencerGrace
	}
	return "", ""
}

// primaryDown describes a cycle where no feed of any configured asset has a
// report: every fetch failed, or the results are missing.
func primaryDown(assets []profile.Asset, oracle map[common.Address]OracleAsset, res map[string]datastreams.Result) string {
	by := map[string]int{}
	for _, a := range assets {
		if !oracle[a.Address].Configured {
			continue
		}
		for _, id := range a.Feeds.All() {
			r, ok := res[datastreams.Normalize(id)]
			switch {
			case !ok || r.Status == "":
				by["missing"]++
			case r.Status == datastreams.StatusOK:
				return ""
			default:
				by[string(r.Status)]++
			}
		}
	}
	if len(by) == 0 {
		return ""
	}
	var parts []string
	for s, n := range by {
		parts = append(parts, fmt.Sprintf("%s=%d", s, n))
	}
	sort.Strings(parts)
	return "every Data Streams fetch failed: " + strings.Join(parts, " ")
}

// unverified describes the reports that failed DON signature verification
// ("" when none): a tampered report or an unreadable signer set pages even
// when the name is priced from another feed.
func unverified(res map[string]datastreams.Result) string {
	var parts []string
	for id, r := range res {
		if r.Status == datastreams.StatusUnverified {
			parts = append(parts, id+": "+r.Detail)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	n := len(parts)
	if n > 3 {
		parts = append(parts[:3], fmt.Sprintf("+%d more", n-3))
	}
	return fmt.Sprintf("%d of %d Data Streams reports failed DON signature verification: %s", n, len(res), strings.Join(parts, "; "))
}

func countStatus(res map[string]datastreams.Result, s datastreams.Status) int {
	n := 0
	for _, r := range res {
		if r.Status == s {
			n++
		}
	}
	return n
}

// decideName runs the per-name rules; st is the working state.
func decideName(in Input, st *state.State, a profile.Asset, policy Policy) (Decision, []Alert) {
	p, snap, now := in.Profile, in.Snapshot, in.Now
	d := Decision{Label: a.Label, Asset: a.Address}
	var alerts []Alert
	skip := func(code, reason string) (Decision, []Alert) {
		d.Code, d.Reason, d.Class = code, reason, ClassOf(code)
		return d, alerts
	}
	os := snap.Oracle[a.Address] // Run checked every asset was read
	if !os.Configured {
		return skip(CodeNotConfigured, "asset not configured on the oracle")
	}
	// An oracle pause (D21 or admin) holds the name until an operator
	// releases it; a released hold is dropped once the asset is unpaused.
	n := st.Name(a.Label)
	switch {
	case os.Paused && n.Hold == nil:
		n.Hold = &state.Hold{Code: "oracle_paused", Since: now, Reason: "asset paused on the oracle; review, re-seed, then `poppie state release`"}
		alerts = append(alerts, Alert{Code: CodeOperatorHoldSet, Class: ClassOf(CodeOperatorHoldSet), Asset: a.Label, Address: a.Address, Detail: n.Hold.Reason})
	case !os.Paused && n.Hold != nil && n.Hold.Released:
		n.Hold = nil
	}
	if n.Hold != nil && !n.Hold.Released {
		return skip(CodeOperatorHold, fmt.Sprintf("%s since %s: %s", n.Hold.Code, n.Hold.Since.UTC().Format(time.RFC3339), n.Hold.Reason))
	}
	if os.LastPrice == nil || os.LastPrice.IsZero() {
		if os.Paused {
			return skip(CodePausedUnseeded, "oracle-paused and not re-seeded (adminSetPrice first)")
		}
		return skip(CodeUnseeded, "configured but not seeded (adminSetPrice first)")
	}
	is, ok := in.Issuers.For(a)
	if !ok {
		return skip(CodeNoIssuer, fmt.Sprintf("no issuer %q", a.Issuer))
	}

	best, sel := Select(a.Feeds, snap.Streams, now, policy)
	if sel.Code != "" {
		// A session the keeper does not price: the planned skip wins over
		// a failed check or a failed fetch of that session's feed.
		if sel.Session != "" && (sel.InSession() || sel.Code == CodePrimaryUnavailable) && !p.StockGate.Prices(GateSession(sel.Session)) {
			return skip(CodeNoSecondSourceConfig, fmt.Sprintf("no second source configured for %s session (Data Streams: %s: %s)", GateSession(sel.Session), sel.Code, sel.Reason))
		}
		return skip(sel.Code, sel.Reason)
	}
	session := GateSession(best.Session)

	if !p.StockGate.Off {
		sq := map[string]quotes.Quote{}
		for src, m := range snap.Quotes {
			if q, ok := m[strings.ToUpper(a.Ticker)]; ok {
				sq[src] = q
			}
		}
		if code, why := Stock(p.StockGate, StockInput{Ticker: a.Ticker, Primary: datastreams.Float18(best.Mid), Session: session, Now: now,
			MaxSkew: p.Keeper.MaxFutureSkew.Duration, Quotes: sq, Sources: snap.Sources}); code != "" {
			return skip(code, fmt.Sprintf("%s [%s session, %s]", why, session, best.Session))
		}
	}

	v := is.Gate(issuer.GateInput{Asset: a, Snapshot: snap.Issuers[is.Name()], State: st, LastPrice: os.LastPrice,
		BreakerBps: os.BreakerBps, Equity: best.Mid, Block: snap.Block, Now: now})
	if v.Change != nil {
		v.Change(st)
	}
	for _, al := range v.Alerts {
		alerts = append(alerts, Alert{Code: al.Code, Class: ClassOf(al.Code), Asset: a.Label, Address: a.Address, Detail: al.Detail})
	}
	if !v.Pass {
		return skip(v.Code, v.Detail)
	}
	if v.Explained != "" {
		alerts = append(alerts, Alert{Code: CodeChangeAccepted, Class: ClassOf(CodeChangeAccepted), Asset: a.Label, Address: a.Address,
			Detail: fmt.Sprintf("%s -> %s: %s", n.LastMultiplier, v.Multiplier.Dec(), v.Explained)})
	}

	price := new(uint256.Int).Mul(best.Mid, v.Multiplier)
	price.Div(price, one18)
	if price.IsZero() {
		return skip(CodeZeroPrice, "computed price is zero")
	}
	if g := CheckGuardsAt(os, price, snap.AnchorWindow, uint64(snap.Block.Time.Unix())); !g.OK {
		return skip(CodeGuardSkip, fmt.Sprintf("%s: per-push %d bps (cap %d), cumulative %d bps (cap %d); last %s new %s",
			g.Reason, g.PerPushBps, os.BreakerBps, g.CumulativeBps, os.CumulativeCapBps, os.LastPrice.Dec(), price.Dec()))
	}
	d.Push, d.Price, d.Multiplier, d.OnPush, d.Block = true, price, v.Multiplier, v.OnPush, snap.Block.Number
	return d, alerts
}

// recordSkip updates the name's streak for a skip and returns its alert:
// none for info, the code for page, warn until the streak reaches the page
// streak, then consecutive_skips/<code> (page). Sequencer skips touch nothing.
func recordSkip(st *state.State, p *profile.Profile, d *Decision, now time.Time) []Alert {
	n := st.Name(d.Label)
	if d.Class == Info {
		n.SkipStreak = 0
		return nil
	}
	n.SkipStreak++
	n.LastSkipCode, n.LastSkipAt = d.Code, now
	al := Alert{Code: d.Code, Class: d.Class, Asset: d.Label, Address: d.Asset, Detail: d.Reason, Streak: n.SkipStreak}
	if d.Class == Warn && n.SkipStreak >= p.Keeper.SkipPageStreak {
		al.Code, al.Class = StreakPrefix+d.Code, Page
	}
	return []Alert{al}
}

// Landed records a push that landed. The push block is the pinned block the
// multiplier was read at (d.Block), not the landing block: an execution
// between the two must still count as after the push.
func Landed(st *state.State, d Decision, now time.Time) {
	n := st.Name(d.Label)
	n.LastMultiplier, n.LastPushTime, n.LastPushPrice, n.LastPushBlock = d.Multiplier.Dec(), now, d.Price.Dec(), d.Block
	n.SkipStreak, n.LastSkipCode = 0, ""
	if d.OnPush != nil {
		d.OnPush(st)
	}
}

// SubmitSkip records a name dropped at submit (batch_revert, chunk_failed).
func SubmitSkip(st *state.State, p *profile.Profile, d Decision, code, reason string, now time.Time) []Alert {
	d.Push, d.Code, d.Reason, d.Class = false, code, reason, ClassOf(code)
	return recordSkip(st, p, &d, now)
}
