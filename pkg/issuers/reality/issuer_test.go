package reality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/issuer"
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/oracle"
)

var (
	dep   = ArbitrumDeployment
	soxx  = chains.Asset{Label: "rSOXX", Symbol: "rSOXX", Ticker: "SOXX", Address: common.HexToAddress("0x8E4Ad4Ee23d909AEfcC50A93fF367C36881C6fc0"), Multiplier: chains.Multiplier{Type: Type}}
	aapl  = chains.Asset{Label: "rAAPL", Symbol: "rAAPL", Ticker: "AAPL", Address: common.HexToAddress("0xaBa5e0C80e9f58E391214689fB342049C0d31892"), Multiplier: chains.Multiplier{Type: Type}}
	one   = uint256.NewInt(1_000_000_000_000_000_000)
	three = new(uint256.Int).Mul(one, uint256.NewInt(3))
	eff   = time.Date(2026, 11, 5, 7, 0, 0, 0, time.UTC)
)

type fakeReader struct {
	impl   common.Address
	states map[common.Address]State
	err    error
}

func (f *fakeReader) Read(_ context.Context, _ common.Address, tokens []common.Address, _ *big.Int) (Snapshot, error) {
	if f.err != nil {
		return Snapshot{}, f.err
	}
	s := Snapshot{Implementation: f.impl, States: map[common.Address]State{}, Errs: map[common.Address]error{}}
	for _, t := range tokens {
		if st, ok := f.states[t]; ok {
			s.States[t] = st
		} else {
			s.Errs[t] = errors.New("uiMultiplier reverted")
		}
	}
	return s, nil
}

type issuerScanner struct {
	events []Event
	err    error
}

func (f *issuerScanner) Scan(_ context.Context, from, to uint64) ([]Event, uint64, error) {
	if f.err != nil {
		return nil, from - 1, f.err
	}
	var out []Event
	for _, e := range f.events {
		if e.Block >= from && e.Block <= to {
			out = append(out, e)
		}
	}
	return out, to, nil
}

type env struct {
	t      *testing.T
	x      *Issuer
	rd     *fakeReader
	sc     *issuerScanner
	st     *keeperstate.State
	logs   *bytes.Buffer
	block  uint64
	now    time.Time
	oracle oracle.AssetState
}

func newEnv(t *testing.T, cal corpactions.Calendar) *env {
	logs := &bytes.Buffer{}
	e := &env{t: t, logs: logs, block: 1000, now: eff.Add(2 * time.Hour),
		rd: &fakeReader{impl: dep.Implementation, states: map[common.Address]State{
			soxx.Address: tokstate(one), aapl.Address: tokstate(one),
		}},
		sc:     &issuerScanner{},
		st:     &keeperstate.State{},
		oracle: oracle.AssetState{Configured: true, CircuitBreakerThreshold: 2000, LastPrice: p18(300)},
	}
	e.x = &Issuer{Log: slog.New(slog.NewJSONHandler(logs, nil)), Reader: e.rd, Scanner: e.sc, Deployment: dep,
		Calendar: cal, Cfg: DefaultRealityConfig(), Scan: ScanConfig{StartBlock: 900}}
	return e
}

func tokstate(m *uint256.Int) State {
	return State{UIMultiplier: m, RebaseIndex: one, ScaledUI: true, Registry: dep.Registry}
}

// run prepares a run and gates each asset at the given equity prices;
// passing names are "pushed" (state updated as the runner would).
func (e *env) run(equity map[string]float64, assets ...chains.Asset) map[string]issuer.Verdict {
	e.t.Helper()
	e.logs.Reset()
	ctx := context.Background()
	r, err := e.x.Prepare(ctx, issuer.RunInput{Assets: assets, Block: new(big.Int).SetUint64(e.block), BlockTime: e.now, Now: e.now, State: e.st})
	require.NoError(e.t, err)
	out := map[string]issuer.Verdict{}
	for _, a := range assets {
		ns := e.st.Get(a.Symbol)
		v := r.Gate(ctx, issuer.GateInput{Asset: a, Name: ns, Oracle: e.oracle, Equity: p18(equity[a.Ticker]), Now: e.now, BlockTime: e.now})
		out[a.Label] = v
		if v.Pass {
			ns.LastMultiplier, ns.LastPushTime, ns.LastPushBlock = v.Multiplier.Dec(), e.now, e.block
			r.Pushed(a, v.Multiplier)
		}
	}
	r.Close(ctx, e.st)
	e.block += 100
	return out
}

// pages lists a verdict's paging alert codes (the runner logs them at Error).
func pages(v issuer.Verdict) []string {
	var out []string
	for _, a := range v.Alerts {
		if a.Page {
			out = append(out, a.Code)
		}
	}
	return out
}

func (e *env) errorKinds() []string {
	var out []string
	for _, line := range strings.Split(e.logs.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["level"] == "ERROR" {
			k, _ := m["error_kind"].(string)
			out = append(out, k)
		}
	}
	return out
}

func splitAction(block uint64) Event {
	return Event{Type: EventActionCreated, Emitter: dep.Registry, Block: block, Action: Action{
		ID: common.Hash{1}, Token: soxx.Address, Kind: KindRebase, TypeName: "Rebase", FromBps: 10000, ToBps: 30000, EffectiveAt: eff, CreatedBlock: block}}
}

func execEvent(block uint64, at time.Time) Event {
	ev := splitAction(block)
	ev.Type = EventActionExecuted
	ev.Action.CreatedBlock, ev.Action.ExecutedBlock, ev.Action.ExecutedAt = 0, block, at
	return ev
}

var cal = corpactions.Static{{Ticker: "SOXX", Type: corpactions.Split, ExDate: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), Ratio: 3}}

func TestRealityIssuerSplitLifecycle(t *testing.T) {
	e := newEnv(t, cal)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	v := e.run(px, soxx, aapl)
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Equal(t, gates.AlertBootstrap, v["rSOXX"].Alerts[0].Code)

	// The action is created: before its effective time the pair is
	// consistent, so the name still prices.
	e.sc.events = append(e.sc.events, splitAction(e.block-10))
	v = e.run(px, soxx, aapl)
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)

	// From the effective time until executed: held (planned).
	e.now = eff.Add(10 * time.Minute)
	v = e.run(px, soxx, aapl)
	require.Equal(t, gates.CodeSplitPending, v["rSOXX"].Code)
	require.True(t, v["rSOXX"].Planned)
	require.True(t, v["rAAPL"].Pass)
	require.Empty(t, e.errorKinds())

	// Executed at 08:30 (after effective): multiplier 3, equity still
	// pre-split: regime pending, planned.
	e.now = eff.Add(90 * time.Minute)
	e.sc.events = append(e.sc.events, execEvent(e.block-10, e.now.Add(-time.Minute)))
	e.rd.states[soxx.Address] = tokstate(three)
	v = e.run(px, soxx)
	require.Equal(t, CodeSplitRegimePending, v["rSOXX"].Code, v["rSOXX"].Detail)
	require.True(t, v["rSOXX"].Planned)
	require.False(t, v["rSOXX"].Page)

	// Post-split equity: accepted at multiplier 3; the action is consumed.
	px["SOXX"] = 100
	v = e.run(px, soxx)
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.NotEmpty(t, v["rSOXX"].Explained)
	var b Book
	require.NoError(t, e.st.Issuer(Name, &b))
	require.Contains(t, b.Consumed, common.Hash{1})
	require.Len(t, b.CalendarUsed, 1)

	// Steady state.
	v = e.run(px, soxx)
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Empty(t, v["rSOXX"].Explained)
}

func TestRealityIssuerUnexplainedAndEarly(t *testing.T) {
	e := newEnv(t, cal)
	e.now = eff.Add(-48 * time.Hour)
	px := map[string]float64{"SOXX": 300}
	e.run(px, soxx)

	// Executed 5 hours early (RE-2): alert once, non-blocking by itself.
	e.sc.events = append(e.sc.events, splitAction(e.block-20), execEvent(e.block-10, eff.Add(-5*time.Hour)))
	e.now = eff.Add(-5 * time.Hour)
	e.rd.states[soxx.Address] = tokstate(three)
	e.run(px, soxx)
	require.Contains(t, e.errorKinds(), string(NoticeExecutedEarly))
	e.run(px, soxx)
	require.NotContains(t, e.errorKinds(), string(NoticeExecutedEarly), "alerted once")

	// A second x3 step with no new action: unexplained, paged.
	e2 := newEnv(t, cal)
	e2.run(map[string]float64{"SOXX": 300}, soxx)
	e2.rd.states[soxx.Address] = tokstate(three)
	v := e2.run(map[string]float64{"SOXX": 100}, soxx)
	require.Equal(t, gates.CodeUnexplainedChange, v["rSOXX"].Code)
	require.True(t, v["rSOXX"].Page)
}

func TestRealityIssuerHalts(t *testing.T) {
	px := map[string]float64{"SOXX": 300, "AAPL": 300}

	// Beacon implementation differs from the reviewed one: every name.
	e := newEnv(t, cal)
	e.rd.impl = common.HexToAddress("0xbad")
	v := e.run(px, soxx, aapl)
	for _, l := range []string{"rSOXX", "rAAPL"} {
		require.Equal(t, CodeBeaconChanged, v[l].Code)
		require.True(t, v[l].Page)
	}
	require.Contains(t, e.errorKinds(), CodeBeaconChanged)

	// Beacon Upgraded event: tripped until a human clears it, even if the
	// implementation is back.
	e = newEnv(t, cal)
	e.run(px, soxx, aapl)
	e.sc.events = append(e.sc.events, Event{Type: EventBeaconUpgraded, Emitter: dep.Beacon, Block: e.block - 1, New: dep.Implementation})
	v = e.run(px, soxx, aapl)
	require.Equal(t, CodeBeaconChanged, v["rAAPL"].Code)
	v = e.run(px, soxx, aapl)
	require.Equal(t, CodeBeaconChanged, v["rAAPL"].Code, "persisted")
	var b Book
	require.NoError(t, e.st.Issuer(Name, &b))
	b.Trips = nil // the human clears it
	require.NoError(t, e.st.SetIssuer(Name, &b))
	v = e.run(px, soxx, aapl)
	require.True(t, v["rAAPL"].Pass, v["rAAPL"].Detail)

	// Registry replaced on one token: that token only.
	e = newEnv(t, cal)
	e.run(px, soxx, aapl)
	e.sc.events = append(e.sc.events, Event{Type: EventRegistryReplaced, Emitter: soxx.Address, Block: e.block - 1, Old: dep.Registry, New: common.HexToAddress("0xd0d0")})
	v = e.run(px, soxx, aapl)
	require.Equal(t, CodeRegistryReplaced, v["rSOXX"].Code)
	require.True(t, v["rSOXX"].Page)
	require.True(t, v["rAAPL"].Pass)
	// And the read check catches a replaced registry even without the event.
	e = newEnv(t, cal)
	st := tokstate(one)
	st.Registry = common.HexToAddress("0xd0d0")
	e.rd.states[aapl.Address] = st
	v = e.run(px, aapl)
	require.Equal(t, CodeRegistryReplaced, v["rAAPL"].Code)

	// Scan failure: held without an immediate page (streak pages).
	e = newEnv(t, cal)
	e.sc.err = errors.New("rpc down")
	v = e.run(px, soxx)
	require.Equal(t, CodeRegistryIncomplete, v["rSOXX"].Code)
	require.False(t, v["rSOXX"].Page)
	require.False(t, v["rSOXX"].Planned)

	// Catching up (scan capped below head).
	e = newEnv(t, cal)
	e.x.Scan.MaxBlocksPerRun = 10
	v = e.run(px, soxx)
	require.Equal(t, CodeRegistryIncomplete, v["rSOXX"].Code)

	// A token read failure skips that token.
	e = newEnv(t, cal)
	delete(e.rd.states, aapl.Address)
	v = e.run(px, soxx, aapl)
	require.Equal(t, "issuer_read_failed", v["rAAPL"].Code)
	require.True(t, v["rSOXX"].Pass)

	// The multicall itself failing fails the run.
	e = newEnv(t, cal)
	e.rd.err = errors.New("rpc")
	_, err := e.x.Prepare(context.Background(), issuer.RunInput{Assets: []chains.Asset{soxx}, Block: big.NewInt(1), State: e.st})
	require.Error(t, err)

	// No configured names: nothing read, state untouched.
	e = newEnv(t, cal)
	e.rd.err = errors.New("must not be called")
	r, err := e.x.Prepare(context.Background(), issuer.RunInput{Block: big.NewInt(1), State: e.st})
	require.NoError(t, err)
	r.Close(context.Background(), e.st)
	require.Empty(t, e.st.Issuers)
}

func TestRealityIssuerUnexecutedAndDividend(t *testing.T) {
	cal := append(corpactions.Static{}, cal...)
	e := newEnv(t, nil)
	e.now = eff.Add(-48 * time.Hour)
	cal = append(cal, corpactions.Event{Ticker: "AAPL", Type: corpactions.Dividend, ExDate: eff.Add(10 * time.Hour), Amount: 90})
	e.x.Calendar = cal
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	e.run(px, soxx, aapl)
	e.sc.events = append(e.sc.events, splitAction(e.block-20))

	// Past effective + grace, unexecuted, equity unmoved: pushed, paged once.
	e.now = eff.Add(5 * time.Hour)
	v := e.run(px, soxx, aapl)
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Contains(t, pages(v["rSOXX"]), AlertActionUnexecuted)
	v2 := e.run(px, soxx)
	require.NotContains(t, pages(v2["rSOXX"]), AlertActionUnexecuted)

	// AAPL dividend of 90 on 300 (3000 bps) > breaker 2000: a warning,
	// not a skip.
	require.True(t, v["rAAPL"].Pass)
	require.Equal(t, AlertDividendOverBreak, v["rAAPL"].Alerts[0].Code)
	require.False(t, v["rAAPL"].Alerts[0].Page)
}

// Delisted (RE-18, RE-20): stop pricing and page; a relist keeps the name
// held until a human clears it from keeper state.
func TestRealityDelistedIsStickyUntilCleared(t *testing.T) {
	e := newEnv(t, cal)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	require.True(t, e.run(px, soxx, aapl)["rSOXX"].Pass)

	st := tokstate(one)
	st.Delisted = true
	e.rd.states[soxx.Address] = st
	v := e.run(px, soxx, aapl)
	require.Equal(t, CodeDelisted, v["rSOXX"].Code)
	require.True(t, v["rSOXX"].Page)
	require.True(t, v["rAAPL"].Pass, "other names are unaffected")

	e.rd.states[soxx.Address] = tokstate(one) // relist()
	v = e.run(px, soxx)
	require.Equal(t, CodeRelisted, v["rSOXX"].Code)
	require.True(t, v["rSOXX"].Page)

	var b Book
	require.NoError(t, e.st.Issuer(Name, &b))
	delete(b.Delisted, soxx.Address) // the human review step
	require.NoError(t, e.st.SetIssuer(Name, &b))
	require.True(t, e.run(px, soxx)["rSOXX"].Pass)
}

// An open action that repeats an executed ratio pages once, at creation.
func TestRealityDuplicateOpenActionPagesOnce(t *testing.T) {
	e := newEnv(t, cal)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300}
	executed := execEvent(910, eff.Add(-30*24*time.Hour))
	executed.Action.ID = common.Hash{9}
	executed.Action.EffectiveAt = eff.Add(-30 * 24 * time.Hour)
	e.sc.events = append(e.sc.events, executed)
	require.True(t, e.run(px, soxx)["rSOXX"].Pass)

	dup := splitAction(e.block - 10)
	dup.Action.EffectiveAt = eff.Add(10 * 24 * time.Hour)
	e.sc.events = append(e.sc.events, dup)
	v := e.run(px, soxx)
	require.True(t, v["rSOXX"].Pass, "an open action before its date does not hold the name")
	require.Contains(t, pages(v["rSOXX"]), AlertDuplicateOpen)
	v = e.run(px, soxx)
	require.NotContains(t, pages(v["rSOXX"]), AlertDuplicateOpen)
}

func TestRealityConfigOpenRespectsExecutionWindow(t *testing.T) {
	c := DefaultRealityConfig()
	a := Action{EffectiveAt: eff}
	require.True(t, c.Open(a, eff.Add(119*24*time.Hour)))
	require.False(t, c.Open(a, eff.Add(121*24*time.Hour)))
	a.ExecutedBlock = 1
	require.False(t, c.Open(a, eff))
}

// A fresh book must see actions created long before (the 120-day window),
// and Prune must not drop an open action that can still execute.
func TestRealityScanAndPruneCoverExecutionWindow(t *testing.T) {
	require.GreaterOrEqual(t, DefaultScanConfig().InitialLookback, uint64(121*BlocksPerDay))
	var b Book
	b.init()
	now := eff.Add(100 * 24 * time.Hour)
	b.Actions[common.Hash{1}] = &Action{ID: common.Hash{1}, EffectiveAt: eff}                                             // open, 100 d old
	b.Actions[common.Hash{2}] = &Action{ID: common.Hash{2}, EffectiveAt: eff.Add(-30 * 24 * time.Hour), ExecutedBlock: 5} // settled, 130 d old
	b.Prune(now, 125*24*time.Hour)
	require.Contains(t, b.Actions, common.Hash{1})
	require.NotContains(t, b.Actions, common.Hash{2})
}
