package xstocks

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/issuer"
	"github.com/oku-trade/poppie/pkg/keeperstate"
)

// BackedAPI is Backed's API.
type BackedAPI interface {
	Multiplier(ctx context.Context, symbol string) (APIMultiplier, error)
	Statuses(ctx context.Context) (map[string]Status, error)
}

// Issuer prices xStocks V2 wrappers: multiplier read on-chain at the
// pinned block, checked against Backed's API (only when something
// changed, KEEP-6) and the corporate-action calendar (D11).
type Issuer struct {
	Log      *slog.Logger
	Reader   *Reader
	API      BackedAPI
	Calendar corpactions.Calendar
	Cfg      MultiplierConfig
	// FetchConcurrency bounds concurrent Backed multiplier calls.
	FetchConcurrency int
}

func (x *Issuer) Name() string { return Name }

func (x *Issuer) Handles(a chains.Asset) bool { return a.Multiplier.Type == Type }

type xstocksRun struct {
	x        *Issuer
	states   map[common.Address]State
	errs     map[common.Address]error
	apiMult  map[string]APIMultiplier
	apiErrs  map[string]error
	statuses map[string]Status
}

func (x *Issuer) Prepare(ctx context.Context, in issuer.RunInput) (issuer.Run, error) {
	xs, xerrs, err := x.Reader.Read(ctx, in.Assets, in.Block)
	if err != nil {
		return nil, err
	}
	// Backed's multiplier API is ~1 s per call, so it is called only for
	// names whose multiplier changed or has a schedule pending (KEEP-6).
	var needAPI []chains.Asset
	for _, a := range in.Assets {
		s, ok := xs[a.Address]
		if !ok {
			continue
		}
		if NeedsAPI(s, in.State.Get(a.Symbol).LastMultiplierValue(), uint64(in.BlockTime.Unix())) {
			needAPI = append(needAPI, a)
		}
	}
	apiMult, apiErrs := x.fetchAPIMultipliers(ctx, needAPI)
	// Backed's status catalogue has no per-symbol query (~15 pages); skip it
	// when no xStocks name is configured on the oracle.
	var statuses map[string]Status
	if len(in.Assets) > 0 {
		var stErr error
		if statuses, stErr = x.API.Statuses(ctx); stErr != nil {
			x.Log.WarnContext(ctx, "issuer status API unavailable", "op", "push", "error_kind", "issuer_status_unavailable", "error", stErr.Error())
		}
	}
	return &xstocksRun{x: x, states: xs, errs: xerrs, apiMult: apiMult, apiErrs: apiErrs, statuses: statuses}, nil
}

// Notices: Backed's wind-down status is an alert, not a skip. It is
// checked before the session test so it also fires while closed.
func (r *xstocksRun) Notices(ctx context.Context, a chains.Asset) []string {
	s, ok := r.statuses[a.Symbol]
	if !ok || !s.WindDown() {
		return nil
	}
	r.x.Log.ErrorContext(ctx, "issuer wind-down signal", "op", "push", "asset", a.Label,
		"error_kind", AlertWindDown, "halted", s.Halted, "allowed_operations", strings.Join(s.AllowedOperations, ","))
	return []string{AlertWindDown}
}

func (r *xstocksRun) Gate(ctx context.Context, g issuer.GateInput) issuer.Verdict {
	a, ns := g.Asset, g.Name
	xst, ok := r.states[a.Address]
	if !ok {
		return issuer.Verdict{Code: "issuer_read_failed", Detail: fmt.Sprintf("%v", r.errs[a.Address]), Page: true}
	}
	in := MultiplierInput{Symbol: a.Symbol, Ticker: a.Ticker, BlockTime: g.BlockTime, OnChain: xst,
		PrevTime: ns.LastPushTime, Seen: ns.Seen, Prev: ns.LastMultiplierValue()}
	if m, ok := r.apiMult[a.Symbol]; ok {
		in.API = &m
		// Record Backed's reason for the schedule pending on-chain (the API
		// shows it only while pending). Keyed by the exact on-chain value,
		// which is what the multiplier will equal once it activates. A
		// schedule the API shows but the chain doesn't yet is recorded on a
		// later run, once it is on-chain.
		if m.New != 0 && m.Reason != "" && xst.HasPending(uint64(g.BlockTime.Unix())) &&
			m.Activation.Equal(time.Unix(int64(xst.ActivationTime), 0)) {
			if ns.RecordSeen(keeperstate.SeenSchedule{New: xst.Pending.Dec(), Activation: m.Activation, Reason: m.Reason, FirstSeen: g.Now}) {
				r.x.Log.InfoContext(ctx, "multiplier schedule observed", "op", "push", "asset", a.Label,
					"new", xst.Pending.Dec(), "activation", m.Activation, "reason", m.Reason)
			}
			in.Seen = ns.Seen
		}
	} else {
		in.APIErr = r.apiErrs[a.Symbol]
	}
	mv := Multiplier(ctx, r.x.Cfg, r.x.Calendar, in)
	v := issuer.Verdict{Pass: mv.Pass, Code: mv.Code, Detail: mv.Detail, Multiplier: mv.Multiplier, Current: xst.Current, Explained: mv.Explained}
	for _, al := range mv.Alerts {
		v.Alerts = append(v.Alerts, issuer.Alert{Code: al, Page: al == AlertAdministrativePending})
	}
	if !v.Pass {
		switch v.Code {
		case gates.CodeSplitPending, CodeActivationImminent:
			v.Planned = true
		case gates.CodeUnexplainedChange, CodeAPIMismatch, CodeWrapperTokenMismatch, CodeScheduleNotInAPI:
			v.Page = true
		}
	}
	return v
}

func (r *xstocksRun) Pushed(chains.Asset, *uint256.Int)         {}
func (r *xstocksRun) Close(context.Context, *keeperstate.State) {}

func (x *Issuer) fetchAPIMultipliers(ctx context.Context, assets []chains.Asset) (map[string]APIMultiplier, map[string]error) {
	out := map[string]APIMultiplier{}
	errs := map[string]error{}
	var mu sync.Mutex
	sem := make(chan struct{}, max(1, x.FetchConcurrency))
	var wg sync.WaitGroup
	for _, a := range assets {
		wg.Add(1)
		sem <- struct{}{}
		go func(sym string) {
			defer wg.Done()
			defer func() { <-sem }()
			m, err := x.API.Multiplier(ctx, sym)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[sym] = err
				return
			}
			out[sym] = m
		}(a.Symbol)
	}
	wg.Wait()
	return out, errs
}
