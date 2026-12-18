package reality

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/issuer"
	"github.com/oku-trade/poppie/pkg/keeperstate"
)

// Issuer prices Reality rTokens directly: price = equity x uiMultiplier
// at the pinned block. Every multiplier step must match one executed
// registry action and a calendar split, and is priced only once the
// equity source is on the same side of the split (RE-2, RE-4, RE-5).
// Beacon upgrades and registry replacements halt names (RE-7, RE-2).
type Issuer struct {
	Log        *slog.Logger
	Reader     SnapshotReader
	Scanner    Scanner
	Deployment Deployment
	Calendar   corpactions.Calendar
	Cfg        RealityConfig
	Scan       ScanConfig
	// PruneAfter drops actions whose effective time is older than this
	// from the state (default 125 days: longer than the registry's
	// 120-day execution window).
	PruneAfter time.Duration
}

// NewIssuer wires the on-chain reader and log scanner for a chain's
// Reality assets.
func NewIssuer(log *slog.Logger, client LogClient, reader SnapshotReader, chain chains.Chain, dep Deployment, cal corpactions.Calendar) *Issuer {
	var tokens []common.Address
	for _, a := range chain.Assets {
		if a.Multiplier.Type == Type {
			tokens = append(tokens, a.Address)
		}
	}
	scan := DefaultScanConfig()
	scan.StartBlock = dep.StartBlock
	return &Issuer{
		Log: log, Reader: reader, Deployment: dep, Calendar: cal,
		Scanner: &LogScanner{Client: client, Registry: dep.Registry, Beacon: dep.Beacon, Tokens: tokens},
		Cfg:     DefaultRealityConfig(), Scan: scan,
	}
}

// newFromDeps is the issuer.Module constructor.
func newFromDeps(d issuer.Deps) (issuer.Issuer, error) {
	dep, ok := Deployments[d.Chain.Name]
	if !ok {
		return nil, fmt.Errorf("reality: no deployment for chain %s", d.Chain.Name)
	}
	if d.Cfg != nil && d.Cfg.DevRealityStartBlock != 0 {
		dep.StartBlock = d.Cfg.DevRealityStartBlock
	}
	x := NewIssuer(d.Log, d.Client, NewReader(d.Client, d.Chain.MulticallAddress), d.Chain, dep, d.Calendar)
	if d.Cfg != nil {
		if d.Cfg.RealityScanChunk != 0 {
			if ls, ok := x.Scanner.(*LogScanner); ok {
				ls.Chunk = d.Cfg.RealityScanChunk
			}
		}
		if d.Cfg.RealityScanMaxBlocks != 0 {
			x.Scan.MaxBlocksPerRun = d.Cfg.RealityScanMaxBlocks
		}
	}
	return x, nil
}

func (x *Issuer) Name() string { return Name }

func (x *Issuer) Handles(a chains.Asset) bool { return a.Multiplier.Type == Type }

type realityRun struct {
	x    *Issuer
	book *Book
	snap Snapshot
	now  time.Time
	// halt applies to every name this run.
	haltCode, haltDetail string
	haltPage             bool
	// tripped tokens (registry replaced).
	tripped map[common.Address]string
	pending map[common.Address]RealityVerdict
	skip    bool // no names: nothing read, state untouched
}

func (x *Issuer) Prepare(ctx context.Context, in issuer.RunInput) (issuer.Run, error) {
	r := &realityRun{x: x, now: in.Now, tripped: map[common.Address]string{}, pending: map[common.Address]RealityVerdict{}}
	if len(in.Assets) == 0 {
		r.skip = true
		return r, nil
	}
	r.book = &Book{}
	if err := in.State.Issuer(Name, r.book); err != nil {
		// Corrupt issuer state: start over (rescan) and alert; names are
		// held until the rescan completes.
		x.Log.ErrorContext(ctx, "reality keeper state unreadable: rescanning the registry", "op", "push", "error_kind", "reality_state_corrupt", "error", err.Error())
		r.book = &Book{}
	}
	tokens := make([]common.Address, len(in.Assets))
	for i, a := range in.Assets {
		tokens[i] = a.Address
	}
	var err error
	if r.snap, err = x.Reader.Read(ctx, x.Deployment.Beacon, tokens, in.Block); err != nil {
		return nil, err
	}

	complete, notices, serr := Sync(ctx, x.Scanner, r.book, in.Block.Uint64(), x.Scan)
	for _, n := range notices {
		r.notice(ctx, n)
	}
	switch {
	case serr != nil:
		x.Log.WarnContext(ctx, "reality registry scan failed: holding Reality names", "op", "push",
			"error_kind", CodeRegistryIncomplete, "scanned_to", r.book.ScannedTo, "error", serr.Error())
		r.halt(CodeRegistryIncomplete, false, fmt.Sprintf("registry scan failed at block %d: %v", r.book.ScannedTo, serr))
	case !complete:
		x.Log.WarnContext(ctx, "reality registry scan catching up: holding Reality names", "op", "push",
			"error_kind", CodeRegistryIncomplete, "scanned_to", r.book.ScannedTo, "head", in.Block.Uint64())
		r.halt(CodeRegistryIncomplete, false, fmt.Sprintf("registry scanned to %d of %d", r.book.ScannedTo, in.Block.Uint64()))
	}

	// Beacon: every rToken runs the reviewed implementation, or none is
	// priced (RE-7).
	switch {
	case r.snap.ImplErr != nil:
		r.halt(CodeBeaconChanged, true, fmt.Sprintf("beacon.implementation(): %v", r.snap.ImplErr))
	case r.snap.Implementation != x.Deployment.Implementation:
		r.halt(CodeBeaconChanged, true, fmt.Sprintf("beacon implementation %s, reviewed %s", r.snap.Implementation.Hex(), x.Deployment.Implementation.Hex()))
	}
	for _, t := range r.book.Trips {
		if t.Token == (common.Address{}) {
			r.halt(CodeBeaconChanged, true, fmt.Sprintf("%s at block %d (tx %s); clear issuers.reality.trips in keeper state after review", t.Detail, t.Block, t.Tx.Hex()))
		} else {
			r.tripped[t.Token] = fmt.Sprintf("%s at block %d (tx %s); clear issuers.reality.trips in keeper state after review", t.Detail, t.Block, t.Tx.Hex())
		}
	}
	if r.haltCode != "" && r.haltPage {
		x.Log.ErrorContext(ctx, "Reality names halted", "op", "push", "error_kind", r.haltCode, "reason", r.haltDetail)
	}
	keep := x.PruneAfter
	if keep == 0 {
		keep = 125 * 24 * time.Hour
	}
	r.book.Prune(in.Now, keep)
	return r, nil
}

// halt keeps the first paging cause (a page outranks a hold).
func (r *realityRun) halt(code string, page bool, detail string) {
	if r.haltCode != "" && (r.haltPage || !page) {
		return
	}
	r.haltCode, r.haltPage, r.haltDetail = code, page, detail
}

func (r *realityRun) notice(ctx context.Context, n Notice) {
	log := r.x.Log
	attrs := []any{"op", "push", "error_kind", string(n.Kind), "detail", n.Detail}
	switch {
	case n.Token != (common.Address{}):
		attrs = append(attrs, "token", n.Token.Hex())
	case n.Trip == nil:
		attrs = append(attrs, "action", n.Action.ID.Hex(), "token", n.Action.Token.Hex())
	}
	switch n.Kind {
	case NoticeRegistryInitialised:
		log.InfoContext(ctx, "rToken created", "op", "push", "token", n.Token.Hex(), "detail", n.Detail)
	case NoticeExecutedUnseen:
		log.WarnContext(ctx, "registry action executed that was never seen created", attrs...)
	case NoticeExecutedEarly:
		if r.book.AlertOnce("early:"+n.Action.ID.Hex(), r.now) {
			log.ErrorContext(ctx, "registry action executed before its effective time", attrs...)
		}
	default:
		log.ErrorContext(ctx, "Reality control event", attrs...)
	}
}

func (r *realityRun) Notices(context.Context, chains.Asset) []string { return nil }

func (r *realityRun) Gate(ctx context.Context, g issuer.GateInput) issuer.Verdict {
	a := g.Asset
	if r.haltCode != "" {
		return issuer.Verdict{Code: r.haltCode, Detail: r.haltDetail, Page: r.haltPage}
	}
	if why, ok := r.tripped[a.Address]; ok {
		return issuer.Verdict{Code: CodeRegistryReplaced, Detail: why, Page: true}
	}
	st, ok := r.snap.States[a.Address]
	if !ok {
		return issuer.Verdict{Code: "issuer_read_failed", Detail: fmt.Sprintf("%v", r.snap.Errs[a.Address]), Page: true}
	}
	// Delisted (RE-18, RE-20): the token is worthless once flagged, so stop
	// pricing it and page; the Oracle Safe pauses the asset and the name is
	// wound down. Sticky: a relist holds the name until a human deletes it
	// from issuers.reality.delisted in keeper state.
	if st.Delisted {
		if _, seen := r.book.Delisted[a.Address]; !seen {
			r.book.Delisted[a.Address] = g.Now
		}
		return issuer.Verdict{Code: CodeDelisted, Page: true,
			Detail: fmt.Sprintf("%s: isDelisted() is true since %s", a.Symbol, r.book.Delisted[a.Address].UTC().Format(time.RFC3339))}
	}
	if at, seen := r.book.Delisted[a.Address]; seen {
		return issuer.Verdict{Code: CodeRelisted, Page: true,
			Detail: fmt.Sprintf("%s: delisted at %s, now relisted; review, then clear issuers.reality.delisted in keeper state", a.Symbol, at.UTC().Format(time.RFC3339))}
	}
	var alerts []issuer.Alert
	for _, d := range DuplicateOpen(r.x.Cfg, r.book.TokenActions(a.Address), g.Now) {
		if r.book.AlertOnce("duplicate_open:"+d.ID.Hex(), g.Now) {
			// Detail only; the runner logs the paging alert (one Error line).
			r.x.Log.InfoContext(ctx, "open registry action repeats an executed ratio", "op", "push", "asset", a.Label,
				"alert", AlertDuplicateOpen, "action", d.String())
			alerts = append(alerts, issuer.Alert{Code: AlertDuplicateOpen, Page: true})
		}
	}
	// Dividends never touch the multiplier: the ex-date drop goes through
	// the stock gate and breaker preflight. Warn ahead of a drop the
	// breaker would block.
	if g.Equity != nil {
		eq := toF(g.Equity)
		warns, err := RealityDividendWarnings(ctx, r.x.Calendar, a.Ticker, g.Now, r.x.Cfg.DividendLookahead, eq, g.Oracle.CircuitBreakerThreshold)
		if err != nil {
			r.x.Log.WarnContext(ctx, "dividend check: calendar unavailable", "op", "push", "asset", a.Label, "error", err.Error())
		}
		for _, w := range warns {
			r.x.Log.WarnContext(ctx, "dividend larger than the breaker: the ex-date push will be skipped by the guards", "op", "push",
				"asset", a.Label, "error_kind", AlertDividendOverBreak, "detail", w)
			alerts = append(alerts, issuer.Alert{Code: AlertDividendOverBreak})
		}
	}
	rv := Gate(ctx, r.x.Cfg, r.x.Calendar, RealityInput{
		Symbol: a.Symbol, Ticker: a.Ticker, Now: g.Now, OnChain: st, Registry: r.x.Deployment.Registry,
		Prev: g.Name.LastMultiplierValue(), PrevTime: g.Name.LastPushTime, PrevBlock: g.Name.LastPushBlock,
		Equity: g.Equity, LastPrice: g.Oracle.LastPrice,
		Actions: r.book.TokenActions(a.Address), Consumed: r.book.Consumed, CalendarUsed: r.book.CalendarUsed,
	})
	for _, u := range rv.Unexecuted {
		if r.book.AlertOnce("unexecuted:"+u.ID.Hex(), g.Now) {
			r.x.Log.InfoContext(ctx, "registry action past its effective time and unexecuted", "op", "push", "asset", a.Label,
				"alert", AlertActionUnexecuted, "action", u.String())
			alerts = append(alerts, issuer.Alert{Code: AlertActionUnexecuted, Page: true})
		}
	}
	for _, al := range rv.Alerts {
		alerts = append(alerts, issuer.Alert{Code: al})
	}
	v := issuer.Verdict{Pass: rv.Pass, Code: rv.Code, Detail: rv.Detail, Multiplier: rv.Multiplier, Current: st.UIMultiplier,
		Explained: rv.Explained, Alerts: alerts, Planned: rv.Planned, Page: rv.Page}
	if rv.Pass {
		r.pending[a.Address] = rv
	}
	return v
}

// Pushed marks the actions and calendar entry the push accounted for.
func (r *realityRun) Pushed(a chains.Asset, _ *uint256.Int) {
	rv, ok := r.pending[a.Address]
	if !ok || r.book == nil {
		return
	}
	for _, id := range rv.Consume {
		r.book.Consumed[id] = r.now
	}
	if rv.CalendarKey != "" && len(rv.Consume) > 0 {
		r.book.CalendarUsed[rv.CalendarKey] = rv.Consume[0]
	}
}

func (r *realityRun) Close(ctx context.Context, st *keeperstate.State) {
	if r.skip || r.book == nil {
		return
	}
	if err := st.SetIssuer(Name, r.book); err != nil {
		r.x.Log.ErrorContext(ctx, "failed to store Reality state", "error_kind", "state_save_failed", "error", err.Error())
	}
}

func toF(v *uint256.Int) float64 {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(v.ToBig()), big.NewFloat(1e18)).Float64()
	return f
}
