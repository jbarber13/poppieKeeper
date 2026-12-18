// Package pushv2 is the v2 (Arbitrum, multi-issuer) push cycle. It reuses
// the BSC keeper's building blocks (Data Streams client, oracle
// reader/writer, guard preflight, halt latch, run lock, KMS signer) and
// adds what the v2 spec needs:
//
//   - per-name isolation: any per-name source failure skips that name;
//     only infrastructure failures fail the run (and feed the halt latch);
//   - the multiplier is read on-chain at one pinned block and gated by
//     the asset's issuer module (pkg/issuers/*; the chain lists which)
//     against the issuer's own records and the corporate-action calendar
//     (D11);
//   - the Data Streams stock price is gated against timestamped second
//     sources before the multiplier, failing closed (D11);
//   - issuer pauses skip the name; the oracle is never paused for them;
//   - sessions with no configured second source are not priced (planned
//     skip; overnight today);
//   - an L2 sequencer gate; chunked pushes; per-name skip streaks.
//
// It follows the zero-contract design: it pushes straight to the oracle's
// keeperPushPrices from the keeper key and calls no other contract.
package pushv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/issuer"
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/oracle"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/quotes"
	"github.com/oku-trade/poppie/pkg/runlock"
	"github.com/oku-trade/poppie/pkg/signer"
)

// Primary is the Data Streams fetcher.
type Primary interface {
	GetLatestPricesConcurrent(ctx context.Context, feedIDs []string, workers int) map[string]chainlink.PriceUpdate
}

// Deps are the runner's components.
type Deps struct {
	Log      *slog.Logger
	Cfg      *config.Config
	Chain    chains.Chain
	Client   evm.Client
	Signer   signer.GasSigner
	Primary  Primary
	Quotes   []quotes.Source
	Calendar corpactions.Calendar
	State    keeperstate.Store
	Halt     *halt.Manager
	Lock     *runlock.Manager
	StockCfg gates.StockConfig
	Now      func() time.Time // wall clock (defaults to time.Now)
	OReader  *oracle.Reader
	OWriter  *oracle.Writer
	// Issuers price the chain's names. Default: issuer.Build for the
	// modules the chain lists (Chain.Issuers).
	Issuers []issuer.Issuer
}

// Runner runs v2 push cycles. Runs never overlap (run lock), so per-run
// values are kept on the Runner.
type Runner struct {
	d            Deps
	policy       chainlink.Policy // Data Streams input checks, from Cfg
	anchorWindow uint64           // read once per run
}

func New(d Deps) (*Runner, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.OReader == nil {
		d.OReader = oracle.NewReader(d.Log, d.Chain, d.Client)
	}
	if d.OWriter == nil {
		d.OWriter = oracle.NewWriter(d.Log, d.Chain, d.Client, d.Signer)
	}
	d.Log = d.Log.With(slog.String("component", "pushv2"), slog.String("chain", d.Chain.Name))
	if d.Issuers == nil {
		is, err := issuer.Build(issuer.Deps{Log: d.Log, Cfg: d.Cfg, Chain: d.Chain, Client: d.Client, Calendar: d.Calendar})
		if err != nil {
			return nil, err
		}
		d.Issuers = is
	}
	return &Runner{d: d, policy: chainlink.PolicyFrom(d.Cfg.DataStreamsPolicy())}, nil
}

// issuerOf returns the index of the issuer that prices a, or -1.
func (r *Runner) issuerOf(a chains.Asset) int {
	for i, is := range r.d.Issuers {
		if is.Handles(a) {
			return i
		}
	}
	return -1
}

// Skip is one name not pushed this run.
type Skip struct {
	Label  string `json:"label"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// Result summarises one cycle.
type Result struct {
	Chain    string            `json:"chain"`
	Block    uint64            `json:"block"`
	TxHashes []string          `json:"tx_hashes,omitempty"`
	Pushed   []string          `json:"pushed"`
	Skipped  []Skip            `json:"skipped,omitempty"`
	Alerts   map[string]string `json:"alerts,omitempty"`
	Halted   bool              `json:"halted_by_gate,omitempty"`
	Duration string            `json:"duration"`
}

func (r *Result) skip(label, code, reason string) {
	r.Skipped = append(r.Skipped, Skip{Label: label, Code: code, Reason: reason})
}

// Run executes one cycle.
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	start := r.d.Now()
	lease, err := r.d.Lock.Acquire(ctx)
	if err != nil {
		if errors.Is(err, runlock.ErrHeld) {
			return nil, perrors.New(perrors.KindOverlap, false, err)
		}
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("acquire push run lock: %w", err))
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lease.Release(c)
	}()
	hs, err := r.d.Halt.Status(ctx)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("read halt state: %w", err))
	}
	if hs.Halt != nil {
		r.d.Log.ErrorContext(ctx, "pushes are halted: refusing to run until a human clears the latch",
			"op", "push", "error_kind", "halted", "halt_reason", hs.Halt.Reason)
		return nil, perrors.Newf(perrors.KindHalted, false, "halted: %s", hs.Halt.Reason)
	}

	res, err := r.runOnce(ctx)
	if err != nil {
		r.d.Log.ErrorContext(ctx, "push cycle failed", "op", "push", "error", err.Error(),
			"error_kind", string(perrors.KindOf(err)), "duration", r.d.Now().Sub(start))
		if _, herr := r.d.Halt.RecordFailure(ctx, "pushv2/"+r.d.Chain.Name, err.Error(), false); herr != nil {
			r.d.Log.ErrorContext(ctx, "failed to record run failure", "error_kind", "halt_record_failed", "error", herr.Error())
		}
		return res, err
	}
	if err := r.d.Halt.RecordSuccess(ctx); err != nil {
		r.d.Log.WarnContext(ctx, "failed to reset halt failure streak", "error", err.Error())
	}
	res.Duration = r.d.Now().Sub(start).String()
	r.d.Log.InfoContext(ctx, "push cycle complete", "op", "push", "pushed", len(res.Pushed),
		"skipped", len(res.Skipped), "txs", len(res.TxHashes), "duration", res.Duration)
	return res, nil
}

type priced struct {
	asset chains.Asset
	price *uint256.Int
	mult  *uint256.Int
	run   issuer.Run
}

func (r *Runner) runOnce(ctx context.Context) (*Result, error) {
	d := r.d
	res := &Result{Chain: d.Chain.Name, Pushed: []string{}, Alerts: map[string]string{}}

	if err := r.preflight(ctx); err != nil {
		return res, err
	}
	r.checkManifestDrift(ctx)

	// 0. Sequencer gate (L2).
	if ok, why, err := r.sequencerUp(ctx); err != nil {
		return res, err
	} else if !ok {
		lvl := slog.LevelError
		if strings.HasPrefix(why, "sequencer up for") {
			// Planned wait after a restart (KEEP-17): the downtime
			// itself already paged.
			lvl = slog.LevelWarn
		}
		d.Log.Log(ctx, lvl, "sequencer gate: not pushing", "op", "push", "error_kind", "sequencer_gate", "reason", why)
		res.Halted = true
		for _, a := range d.Chain.Assets {
			res.skip(a.Label, "sequencer_gate", why)
		}
		return res, nil
	}

	// 1. Pin a block: every on-chain multiplier is read at it.
	head, err := d.Client.HeaderByNumber(ctx, nil)
	if err != nil {
		return res, perrors.New(perrors.KindRPC, true, fmt.Errorf("read head: %w", err))
	}
	res.Block = head.Number.Uint64()
	blockTime := time.Unix(int64(head.Time), 0)
	now := d.Now()

	assets := d.Chain.Assets
	addrs := make([]common.Address, len(assets))
	for i, a := range assets {
		addrs[i] = a.Address
	}

	// 2. Reads. Infrastructure (RPC) failures fail the run; per-name
	// failures skip the name.
	states, err := d.OReader.GetAssetStatesAt(ctx, addrs, head.Number)
	if err != nil {
		return res, err
	}
	if r.anchorWindow, err = d.OReader.AnchorWindow(ctx); err != nil {
		return res, err
	}
	// Vendor work (Data Streams, second sources, issuer reads) covers only
	// the names configured on the oracle; the rest are skipped as
	// not_configured before any of it is used (decide).
	configured := configuredAssets(assets, states)
	var feedIDs []string
	for _, a := range configured {
		feedIDs = append(feedIDs, a.ChainlinkFeeds.AllFeedIDs()...)
	}
	primary := d.Primary.GetLatestPricesConcurrent(ctx, feedIDs, d.Cfg.FetchConcurrency)

	st, err := d.State.Load()
	if err != nil {
		return res, perrors.New(perrors.KindConfig, false, fmt.Errorf("load keeper state: %w", err))
	}

	// Issuer reads at the pinned block, for the names configured on the
	// oracle (the others are skipped before any issuer check).
	runs := make([]issuer.Run, len(d.Issuers))
	for i, is := range d.Issuers {
		var mine []chains.Asset
		for _, a := range configured {
			if r.issuerOf(a) == i {
				mine = append(mine, a)
			}
		}
		if runs[i], err = is.Prepare(ctx, issuer.RunInput{Assets: mine, Block: head.Number, BlockTime: blockTime, Now: now, State: st}); err != nil {
			return res, err
		}
	}
	q, srcNames, srcDown := r.fetchQuotes(ctx, configured)

	// 3. Per-name decisions.
	var out []priced
	priceable := 0
	for _, a := range assets {
		ns := st.Get(a.Symbol)
		var run issuer.Run
		if i := r.issuerOf(a); i >= 0 {
			run = runs[i]
		}
		sk, p := r.decide(ctx, a, states[a.Address], run, primary, q, srcNames, ns, blockTime, now, res)
		if sk.code == "" {
			out = append(out, p)
			continue
		}
		res.skip(a.Label, sk.code, sk.reason)
		if !expectedSkip(sk.code) {
			priceable++
		}
		if sk.planned {
			// Planned skips (closed market, pending split, imminent
			// activation) are not failures: they reset the streak and
			// page only when the gate says so.
			ns.SkipStreak = 0
		} else {
			ns.SkipStreak++
			ns.LastSkipCode, ns.LastSkipAt = sk.code, now
		}
		r.logSkip(ctx, a, sk, ns.SkipStreak)
	}
	// Bootstrapped names (no reference multiplier: first run, or keeper
	// state lost) accept the current multiplier unchecked against history,
	// so a rogue change during the loss would pass (KEEP-7). One ERROR per
	// run alerts; production alerts only on ERROR logs.
	var boot []string
	for label, al := range res.Alerts {
		if al == gates.AlertBootstrap {
			boot = append(boot, label)
		}
	}
	if len(boot) > 0 {
		sort.Strings(boot)
		d.Log.ErrorContext(ctx, "multipliers accepted without a reference (no keeper state): check them against the issuer",
			"op", "push", "error_kind", gates.AlertBootstrap, "count", len(boot), "assets", strings.Join(boot, ","))
	}
	if len(srcDown) == len(d.Quotes) && len(d.Quotes) > 0 && priceable > 0 {
		d.Log.ErrorContext(ctx, "every second price source is unavailable during a priced session",
			"op", "push", "error_kind", "second_sources_unavailable", "sources", strings.Join(srcDown, ","))
	}

	// 4. Submit in chunks.
	lastErr := r.submit(ctx, out, res, st, now)
	for _, run := range runs {
		run.Close(ctx, st)
	}

	if err := d.State.Save(st); err != nil {
		d.Log.ErrorContext(ctx, "failed to save keeper state", "error_kind", "state_save_failed", "error", err.Error())
	}
	if len(out) > 0 && len(res.TxHashes) == 0 {
		// Keep the cause's kind (signer, rpc, revert...) for the latch and alerts.
		return res, fmt.Errorf("no chunk landed (%d names priced): %w", len(out), lastErr)
	}
	return res, nil
}

// configuredAssets returns the assets configured and seeded on the oracle,
// in order: the only names the keeper can push (the rest are skipped as
// not_configured / unseeded before any vendor or issuer work).
func configuredAssets(assets []chains.Asset, states map[common.Address]oracle.AssetState) []chains.Asset {
	out := make([]chains.Asset, 0, len(assets))
	for _, a := range assets {
		st := states[a.Address]
		if st.Configured && st.LastPrice != nil && !st.LastPrice.IsZero() {
			out = append(out, a)
		}
	}
	return out
}

// skipInfo is why a name is not pushed: planned skips reset the streak;
// page alerts at once.
type skipInfo struct {
	code, reason  string
	planned, page bool
}

// runnerSkip classifies the runner's own skip codes.
func runnerSkip(code, reason string) skipInfo {
	return skipInfo{code: code, reason: reason, planned: expectedSkip(code), page: severity(code) == slog.LevelError}
}

func (r *Runner) decide(ctx context.Context, a chains.Asset, os oracle.AssetState, run issuer.Run,
	primary map[string]chainlink.PriceUpdate,
	q map[string]map[string]quotes.Quote, srcNames []string,
	ns *keeperstate.Name, blockTime, now time.Time, res *Result,
) (skipInfo, priced) {
	d := r.d
	if !os.Configured {
		return runnerSkip("not_configured", "asset not configured on oracle"), priced{}
	}
	// Oracle pause (D21): hold the name until a human clears it, so a
	// re-seed by a possibly compromised admin is never followed by an
	// automatic unpause. Paging is the monitor's job (AssetPaused); the
	// keeper logs the hold once.
	switch {
	case os.Paused && ns.Hold == nil:
		ns.Hold = &keeperstate.Hold{Code: "oracle_paused", Since: now,
			Reason: "asset paused on the oracle; review, re-seed, then clear with keeper-state clear-hold"}
		d.Log.ErrorContext(ctx, "asset paused on the oracle: held until cleared", "op", "push", "asset", a.Label, "error_kind", "operator_hold_set")
	case !os.Paused && ns.Hold != nil && ns.Hold.Released:
		ns.Hold = nil // released and unpaused: done
	}
	if ns.Hold != nil && !ns.Hold.Released {
		return skipInfo{code: "operator_hold", reason: fmt.Sprintf("%s since %s: %s", ns.Hold.Code, ns.Hold.Since.UTC().Format(time.RFC3339), ns.Hold.Reason), planned: true}, priced{}
	}
	if os.LastPrice == nil || os.LastPrice.IsZero() {
		if os.Paused {
			return runnerSkip("paused_unseeded", "oracle-paused and not re-seeded (adminSetPrice first)"), priced{}
		}
		// Listed but never seeded: the oracle refuses keeper pushes until
		// the admin's first adminSetPrice (PriceNotInitialized).
		return runnerSkip("unseeded", "configured but not seeded (adminSetPrice first)"), priced{}
	}
	if run == nil {
		return skipInfo{code: "no_issuer", reason: fmt.Sprintf("no issuer for multiplier type %q", a.Multiplier.Type), page: true}, priced{}
	}

	// Issuer notices (e.g. Backed wind-down) are alerts, not skips. They
	// are checked before the session test so they also fire while closed.
	for _, al := range run.Notices(ctx, a) {
		res.Alerts[a.Label] = al
	}

	// Primary: Data Streams, per Chainlink's 24/5 guide (chainlink.Select):
	// only feeds serving the current session, with a fresh report, a
	// non-zero mid that changed recently, and a spread within limits.
	best, dsSkip := chainlink.Select(a.ChainlinkFeeds, primary, now, r.policy)
	if dsSkip.Code != "" {
		if dsSkip.InSession() && !d.StockCfg.Covers(gateSession(dsSkip.Session)) {
			// A session the keeper does not price (overnight today: no
			// second source covers it): the planned skip wins, so a frozen
			// overnight mid (e.g. the 20:00-21:00 ET exchange pause) does
			// not warn on every name.
			return runnerSkip(gates.CodeNoSecondSourceConfig, fmt.Sprintf("no second source configured for %s session (Data Streams: %s)", gateSession(dsSkip.Session), dsSkip.Reason)), priced{}
		}
		return runnerSkip(dsSkip.Code, dsSkip.Reason), priced{}
	}
	session := gateSession(best.Session)

	// Stock-price gate (before the multiplier).
	primaryF, _ := new(big.Float).Quo(new(big.Float).SetInt(best.MidPrice.ToBig()), big.NewFloat(1e18)).Float64()
	sq := map[string]quotes.Quote{}
	for src, m := range q {
		if qq, ok := m[strings.ToUpper(a.Ticker)]; ok {
			sq[src] = qq
		}
	}
	sv := gates.Stock(d.StockCfg, gates.StockInput{Ticker: a.Ticker, Primary: primaryF, Session: session, Now: now, Quotes: sq, Sources: srcNames})
	if !sv.Pass {
		return runnerSkip(sv.Code, fmt.Sprintf("%s [%s session, %s]", sv.Detail, session, best.Session)), priced{}
	}

	// Multiplier gate (issuer).
	mv := run.Gate(ctx, issuer.GateInput{Asset: a, Name: ns, Oracle: os, Equity: best.MidPrice, Session: session, BlockTime: blockTime, Now: now})
	for _, al := range mv.Alerts {
		res.Alerts[a.Label] = al.Code
		lvl := slog.LevelInfo
		if al.Page {
			lvl = slog.LevelError
		}
		cur := ""
		if mv.Current != nil {
			cur = mv.Current.Dec()
		}
		d.Log.Log(ctx, lvl, "multiplier gate alert", "op", "push", "asset", a.Label, "error_kind", al.Code, "multiplier", cur)
	}
	if !mv.Pass {
		return skipInfo{code: mv.Code, reason: mv.Detail, planned: mv.Planned, page: mv.Page}, priced{}
	}
	if mv.Explained != "" {
		d.Log.WarnContext(ctx, "multiplier change accepted", "op", "push", "asset", a.Label,
			"error_kind", "multiplier_change_accepted", "explained", mv.Explained,
			"from", ns.LastMultiplier, "to", mv.Multiplier.Dec())
	}

	// Price = stock price x issuer multiplier.
	final := new(uint256.Int).Mul(best.MidPrice, mv.Multiplier)
	final.Div(final, uint256.NewInt(1_000_000_000_000_000_000))
	if final.IsZero() {
		return runnerSkip("zero_price", "computed price is zero"), priced{}
	}
	pf := oracle.CheckGuardsAt(os, final, r.anchorWindow, uint64(blockTime.Unix()))
	if !pf.OK {
		return runnerSkip("guard_skip", fmt.Sprintf("%s: per-push %d bps (cap %d), cumulative %d bps (cap %d); last %s new %s",
			pf.Reason, pf.PerPushDeviationBps, os.CircuitBreakerThreshold, pf.CumulativeDeviationBps,
			os.CumulativeDeviationCap, os.LastPrice.Dec(), final.Dec())), priced{}
	}
	return skipInfo{}, priced{asset: a, price: final, mult: mv.Multiplier, run: run}
}

// expectedSkip reports the runner's skips that are planned behaviour, not
// failures. Issuer gate skips carry their own class.
func expectedSkip(code string) bool {
	switch code {
	case chainlink.CodeMarketClosed, chainlink.CodeNoSessionFeed, chainlink.CodeRegularOpenPending,
		"not_configured", "unseeded", gates.CodeNoSecondSourceConfig:
		return true
	}
	return false
}

// gateSession maps a Data Streams session to the gate's session.
func gateSession(s chainlink.SessionStatus) gates.Session {
	switch s {
	case chainlink.SessionPremarket, chainlink.SessionPost:
		return gates.SessionExtended
	case chainlink.SessionOvernight:
		return gates.SessionOvernight
	}
	return gates.SessionRegular
}

func (r *Runner) submit(ctx context.Context, out []priced, res *Result, st *keeperstate.State, now time.Time) error {
	d := r.d
	var lastErr error
	size := d.Chain.MaxPushBatch
	if size <= 0 {
		size = len(out)
	}
	for startIdx := 0; startIdx < len(out); startIdx += size {
		chunk := out[startIdx:min(startIdx+size, len(out))]
		addrs := make([]common.Address, len(chunk))
		prices := make([]*uint256.Int, len(chunk))
		for i, p := range chunk {
			addrs[i], prices[i] = p.asset.Address, p.price
		}
		hash, err := d.OWriter.PushPrices(ctx, addrs, prices)
		if err != nil && isGuardRevert(err) && len(chunk) > 1 {
			if culprit := extractRevertAddress(err); culprit != (common.Address{}) {
				var kept []priced
				for _, p := range chunk {
					if p.asset.Address == culprit {
						// The on-chain guards rejected a name the off-chain
						// check passed: alert, and count it toward the streak.
						res.skip(p.asset.Label, "batch_revert", err.Error())
						ns := st.Get(p.asset.Symbol)
						ns.SkipStreak++
						ns.LastSkipCode, ns.LastSkipAt = "batch_revert", now
						r.logSkip(ctx, p.asset, skipInfo{code: "batch_revert", reason: err.Error(), page: true}, ns.SkipStreak)
						continue
					}
					kept = append(kept, p)
				}
				chunk = kept
				addrs, prices = addrs[:0], prices[:0]
				for _, p := range chunk {
					addrs, prices = append(addrs, p.asset.Address), append(prices, p.price)
				}
				hash, err = d.OWriter.PushPrices(ctx, addrs, prices)
			}
		}
		if err != nil {
			lastErr = err
			d.Log.ErrorContext(ctx, "push chunk failed", "op", "push", "error_kind", string(perrors.KindOf(err)),
				"chunk_start", startIdx, "chunk_size", len(chunk), "error", err.Error())
			for _, p := range chunk {
				res.skip(p.asset.Label, "chunk_failed", err.Error())
				ns := st.Get(p.asset.Symbol)
				ns.SkipStreak++
				ns.LastSkipCode, ns.LastSkipAt = "chunk_failed", now
			}
			continue
		}
		res.TxHashes = append(res.TxHashes, hash.Hex())
		for _, p := range chunk {
			res.Pushed = append(res.Pushed, p.asset.Label)
			ns := st.Get(p.asset.Symbol)
			ns.LastMultiplier, ns.LastPushTime, ns.LastPushPrice, ns.LastPushBlock = p.mult.Dec(), now, p.price.Dec(), res.Block
			ns.SkipStreak, ns.LastSkipCode = 0, ""
			p.run.Pushed(p.asset, p.mult)
		}
	}
	sort.Strings(res.Pushed)
	return lastErr
}

func (r *Runner) logSkip(ctx context.Context, a chains.Asset, sk skipInfo, streak int) {
	code := sk.code
	lvl := slog.LevelWarn
	switch {
	case sk.page:
		lvl = slog.LevelError
	case sk.planned:
		lvl = slog.LevelInfo
	case streak >= r.d.Cfg.SkipPageStreak:
		lvl = slog.LevelError
		code = "consecutive_skips/" + code
	}
	r.d.Log.Log(ctx, lvl, "asset skipped", "op", "push", "asset", a.Label, "asset_address", a.Address.Hex(),
		"error_kind", code, "reason", sk.reason, "skip_streak", streak)
}

// severity maps the runner's own skip codes to a log level. ERROR alerts
// (any ERROR log pages in production).
func severity(code string) slog.Level {
	switch code {
	case gates.CodeSecondSourceDisagree, gates.CodeInvalidPrimary, chainlink.CodeZeroMid, "paused_unseeded", "batch_revert":
		return slog.LevelError
	case chainlink.CodeMarketClosed, chainlink.CodeNoSessionFeed, chainlink.CodeRegularOpenPending,
		"not_configured", "unseeded", gates.CodeNoSecondSourceConfig:
		return slog.LevelInfo
	default:
		return slog.LevelWarn
	}
}

func (r *Runner) fetchQuotes(ctx context.Context, assets []chains.Asset) (map[string]map[string]quotes.Quote, []string, []string) {
	tickers := make([]string, 0, len(assets))
	seen := map[string]bool{}
	for _, a := range assets {
		t := strings.ToUpper(a.Ticker)
		if !seen[t] {
			seen[t] = true
			tickers = append(tickers, t)
		}
	}
	out := map[string]map[string]quotes.Quote{}
	var names, down []string
	results := make([]map[string]quotes.Quote, len(r.d.Quotes))
	errs := make([]error, len(r.d.Quotes))
	var wg sync.WaitGroup
	for i, s := range r.d.Quotes {
		names = append(names, s.Name())
		wg.Add(1)
		go func(i int, s quotes.Source) {
			defer wg.Done()
			results[i], errs[i] = s.Quotes(ctx, tickers)
		}(i, s)
	}
	wg.Wait()
	for i, s := range r.d.Quotes {
		if errs[i] != nil {
			down = append(down, s.Name())
			r.d.Log.WarnContext(ctx, "second price source failed", "op", "push", "error_kind", "second_source_failed",
				"source", s.Name(), "error", errs[i].Error())
			continue
		}
		out[s.Name()] = results[i]
	}
	return out, names, down
}

func (r *Runner) preflight(ctx context.Context) error {
	if err := r.checkManifestCode(ctx); err != nil {
		return err
	}
	keeper := r.d.Signer.Address()
	onchain, err := r.d.OReader.Keeper(ctx)
	if err != nil {
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("preflight read keeper: %w", err))
	}
	if onchain != keeper {
		return perrors.Newf(perrors.KindConfig, false, "preflight keeper mismatch: signer %s, oracle keeper %s", keeper.Hex(), onchain.Hex())
	}
	bal, err := r.d.Client.BalanceAt(ctx, keeper, nil)
	if err != nil {
		return perrors.New(perrors.KindRPC, true, fmt.Errorf("preflight balance: %w", err))
	}
	if bal.Cmp(r.d.Chain.KeeperBalanceMinWei.ToBig()) < 0 {
		r.d.Log.ErrorContext(ctx, "keeper balance below minimum — refusing to push", "error_kind", "insufficient_funds", "balance_wei", bal.String())
		return perrors.Newf(perrors.KindInsufficientFunds, false, "keeper balance %s below minimum", bal)
	}
	if bal.Cmp(r.d.Chain.KeeperBalanceWarnWei.ToBig()) < 0 {
		r.d.Log.WarnContext(ctx, "keeper balance low — fund soon", "balance_wei", bal.String())
	}
	return nil
}

var sigLatestRoundData = abi.SIG("latestRoundData")

// sequencerUp reads Chainlink's L2 sequencer uptime feed: answer 0 = up,
// 1 = down; startedAt = when the status last changed. Pushing resumes only
// SequencerGrace after the sequencer comes back.
func (r *Runner) sequencerUp(ctx context.Context) (bool, string, error) {
	feed := r.d.Chain.SequencerUptimeFeed
	if feed == (common.Address{}) {
		return true, "", nil
	}
	raw, err := r.d.Client.CallContract(ctx, ethereum.CallMsg{To: &feed, Data: sigLatestRoundData.Fn()}, nil)
	if err != nil {
		return false, "", perrors.New(perrors.KindRPC, true, fmt.Errorf("sequencer uptime feed: %w", err))
	}
	dec := abi.NewDecoder(raw)
	if _, err := dec.Uint256(); err != nil { // roundId
		return false, "", perrors.New(perrors.KindRPC, false, fmt.Errorf("decode sequencer feed: %w", err))
	}
	answer, err := dec.Uint256()
	if err != nil {
		return false, "", perrors.New(perrors.KindRPC, false, err)
	}
	startedAt, err := dec.Uint256()
	if err != nil {
		return false, "", perrors.New(perrors.KindRPC, false, err)
	}
	if !answer.IsZero() {
		return false, "sequencer reported down", nil
	}
	if startedAt.IsZero() {
		// An uninitialised round (Chainlink's guidance): treat as not up.
		return false, "sequencer feed round not started (startedAt = 0)", nil
	}
	since := r.d.Now().Sub(time.Unix(int64(startedAt.Uint64()), 0))
	if since < r.d.Cfg.SequencerGrace {
		return false, fmt.Sprintf("sequencer up for %s, grace %s", since.Round(time.Second), r.d.Cfg.SequencerGrace), nil
	}
	return true, "", nil
}

// isGuardRevert reports a revert of the push itself (the writer classifies
// the oracle's guard errors as circuit_breaker or not_configured, others as
// tx_revert), as opposed to an RPC or signer failure.
func isGuardRevert(err error) bool {
	switch perrors.KindOf(err) {
	case perrors.KindTxRevert, perrors.KindCircuitBreaker, perrors.KindNotConfigured:
		return true
	}
	return false
}

// revertWord matches a 4-byte custom-error selector followed by its first
// 32-byte argument, with or without a "0x" prefix and with an optional
// ": " between them (anvil: "custom error 0x249ffe6a: 0000…"; geth data:
// "0x249ffe6a0000…").
var revertWord = regexp.MustCompile(`(?i)(?:0x)?([0-9a-f]{8})(?::\s*|)(?:0x)?([0-9a-f]{64})`)

// extractRevertAddress returns the asset address that the oracle's custom
// errors (CircuitBreakerTriggered, CumulativeDeviationExceeded,
// AssetNotConfigured, AssetPaused) carry as their first argument. It reads
// the JSON-RPC error data when present, else the error text.
func extractRevertAddress(err error) common.Address {
	texts := []string{}
	var de rpc.DataError
	if errors.As(err, &de) {
		if d, ok := de.ErrorData().(string); ok {
			texts = append(texts, d)
		}
	}
	texts = append(texts, err.Error())
	for _, t := range texts {
		if m := revertWord.FindStringSubmatch(t); m != nil {
			w := m[2]
			if strings.Trim(w[:24], "0") != "" { // not a left-padded address
				continue
			}
			return common.HexToAddress(w[24:])
		}
	}
	return common.Address{}
}
