package reality

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

var (
	soxxTok = common.HexToAddress("0x8E4Ad4Ee23d909AEfcC50A93fF367C36881C6fc0")
	aaplTok = common.HexToAddress("0xaBa5e0C80e9f58E391214689fB342049C0d31892")
	one     = uint256.NewInt(1_000_000_000_000_000_000)
	three   = new(uint256.Int).Mul(one, uint256.NewInt(3))
	eff     = time.Date(2026, 11, 5, 7, 0, 0, 0, time.UTC)
	cal3    = []state.CalendarEvent{{Ticker: "SOXX", Type: state.Split, ExDate: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), Ratio: 3}}
)

// fakeCaller answers the reader's multicall from token states.
type fakeCaller struct {
	impl   common.Address
	states map[common.Address]TokenState
	err    error
	calls  int
}

func wordOf(v *uint256.Int) []byte { b := v.Bytes32(); return b[:] }
func boolWord(b bool) []byte {
	if b {
		return wordOf(uint256.NewInt(1))
	}
	return wordOf(new(uint256.Int))
}

func (f *fakeCaller) Aggregate(_ context.Context, calls []multicall.Call3, _ issuer.Block) ([]*multicall.CallResult, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := make([]*multicall.CallResult, len(calls))
	for i, c := range calls {
		ok := func(b []byte) { out[i] = &multicall.CallResult{Success: true, Data: b} }
		if i == 0 {
			ok(common.LeftPadBytes(f.impl.Bytes(), 32))
			continue
		}
		st, found := f.states[c.Target]
		if !found {
			out[i] = &multicall.CallResult{Success: false}
			continue
		}
		switch {
		case bytes.Equal(c.Data, sigUIMultiplier.Fn()):
			ok(wordOf(st.UIMultiplier))
		case bytes.Equal(c.Data, sigPaused.Fn()):
			ok(boolWord(st.Paused))
		case bytes.Equal(c.Data, sigRebaseIndex.Fn()):
			ok(wordOf(st.RebaseIndex))
		case bytes.Equal(c.Data, callSupportsScaledUI):
			ok(boolWord(st.ScaledUI))
		case bytes.Equal(c.Data, selActionRegistry):
			ok(common.LeftPadBytes(st.Registry.Bytes(), 32))
		case bytes.Equal(c.Data, selIsDelisted):
			ok(boolWord(st.Delisted))
		default:
			panic("unexpected call")
		}
	}
	return out, nil
}

func tokstate(m *uint256.Int) TokenState {
	return TokenState{UIMultiplier: m, RebaseIndex: one, ScaledUI: true, Registry: registry}
}

type env struct {
	t      *testing.T
	x      *Issuer
	reg    *issuer.Registry
	p      *profile.Profile
	rd     *fakeCaller
	st     *state.State
	logs   []types.Log
	block  uint64
	now    time.Time
	alerts []issuer.Alert // Apply alerts of the last run
}

func newEnv(t *testing.T) *env {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	aapl, ok := p.Asset("rAAPL")
	require.True(t, ok)
	soxx := profile.Asset{Label: "rSOXX", Symbol: "rSOXX", Ticker: "SOXX", Address: soxxTok, Issuer: Name, Feeds: aapl.Feeds}
	p.Assets = []profile.Asset{soxx, aapl}
	e := &env{t: t, p: p, block: 1000, now: eff.Add(2 * time.Hour),
		rd: &fakeCaller{impl: p.Reality.Implementation, states: map[common.Address]TokenState{soxxTok: tokstate(one), aaplTok: tokstate(one)}},
		st: state.New("arbitrum-c", state.Init{}),
	}
	e.st.Calendar = append(e.st.Calendar, cal3...)
	e.st.Follower = state.Cursor{Number: 900}
	e.x = New(p)
	e.reg, err = issuer.NewRegistry(e.x)
	require.NoError(t, err)
	return e
}

func (e *env) asset(label string) profile.Asset {
	a, ok := e.p.Asset(label)
	require.True(e.t, ok)
	return a
}

// run applies pending logs, reads and gates each asset at the given equity
// prices; passing names are pushed (state updated as the keeper would).
func (e *env) run(equity map[string]float64, labels ...string) map[string]issuer.Verdict {
	e.t.Helper()
	at := issuer.Block{Number: e.block, Time: e.now}
	e.alerts = e.reg.Apply(e.st, e.logs, at)
	var assets []profile.Asset
	for _, l := range labels {
		assets = append(assets, e.asset(l))
	}
	snap, err := e.x.Read(context.Background(), e.rd, assets, at)
	require.NoError(e.t, err)
	out := map[string]issuer.Verdict{}
	for _, a := range assets {
		v := e.x.Gate(issuer.GateInput{Asset: a, Snapshot: snap, State: e.st, LastPrice: p18(300), BreakerBps: 2000,
			Equity: p18(equity[a.Ticker]), Block: at, Now: e.now})
		out[a.Label] = v
		if v.Change != nil {
			v.Change(e.st)
		}
		if v.Pass {
			decide.Landed(e.st, decide.Decision{Label: a.Label, Price: p18(equity[a.Ticker]), Multiplier: v.Multiplier,
				Block: at.Number, OnPush: v.OnPush}, e.now)
		}
	}
	e.block += 100
	return out
}

func codes(as []issuer.Alert) []string {
	var out []string
	for _, a := range as {
		out = append(out, a.Code)
	}
	return out
}

// Log builders, in the registry's ABI layout.
func word64(v uint64) []byte { return common.LeftPadBytes(new(big.Int).SetUint64(v).Bytes(), 32) }

func actionData(eff time.Time, kind, status uint8, from, to uint64) []byte {
	var d []byte
	d = append(d, make([]byte, 32)...)           // ticker
	d = append(d, word64(uint64(eff.Unix()))...) // date
	d = append(d, make([]byte, 32)...)           // category
	d = append(d, word64(7*32)...)               // report offset
	d = append(d, word64(uint64(kind))...)       // actionType
	d = append(d, word64(uint64(status))...)     // status
	d = append(d, word64(9*32)...)               // payload offset
	d = append(d, word64(6)...)                  // report length
	d = append(d, common.RightPadBytes([]byte("Rebase"), 32)...)
	d = append(d, word64(64)...) // payload length
	d = append(d, append(word64(from), word64(to)...)...)
	return d
}

// actionLog builds a registry log; its transaction hash is distinct per
// (topic, id, block), as (tx hash, log index) is on chain.
func actionLog(topic common.Hash, id common.Hash, block uint64, at time.Time, eff time.Time, status uint8) types.Log {
	return types.Log{Address: registry, BlockNumber: block, BlockTimestamp: uint64(at.Unix()),
		TxHash: crypto.Keccak256Hash(topic[:], id[:], word64(block)),
		Topics: []common.Hash{topic, id, common.BytesToHash(soxxTok.Bytes())}, Data: actionData(eff, 0, status, 10000, 30000)}
}

func created(block uint64) types.Log {
	return actionLog(TopicActionUpdated, common.Hash{1}, block, eff.Add(-72*time.Hour), eff, StatusValid)
}

func executedLog(block uint64, at time.Time) types.Log {
	return actionLog(TopicActionExecuted, common.Hash{1}, block, at, eff, StatusExecuted)
}

func TestFilterCoversRegistryBeaconAndTokens(t *testing.T) {
	e := newEnv(t)
	f := e.x.Filter()
	require.ElementsMatch(t, []common.Address{registry, beacon, soxxTok, aaplTok}, f.Addresses)
	require.Contains(t, f.Topics, TopicActionExecuted)
	require.Contains(t, f.Topics, TopicUpgraded)
	require.Contains(t, f.Topics, TopicDelisted)
	require.NotContains(t, f.Topics, TopicUIMultiplierUpdated)
}

func TestRealityIssuerSplitLifecycle(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	v := e.run(px, "rSOXX", "rAAPL")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Equal(t, AlertBootstrap, v["rSOXX"].Alerts[0].Code)

	// The action is created: before its effective time the name still prices.
	e.logs = append(e.logs, created(e.block-10))
	v = e.run(px, "rSOXX", "rAAPL")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)

	// From the effective time until executed: held (planned).
	e.now = eff.Add(10 * time.Minute)
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeSplitPending, v["rSOXX"].Code)
	require.Equal(t, decide.Info, decide.ClassOf(v["rSOXX"].Code))
	require.True(t, v["rAAPL"].Pass)

	// Executed at 08:30, multiplier 3, equity still pre-split: regime pending.
	e.now = eff.Add(90 * time.Minute)
	e.logs = append(e.logs, executedLog(e.block-10, e.now.Add(-time.Minute)))
	e.rd.states[soxxTok] = tokstate(three)
	v = e.run(px, "rSOXX")
	require.Equal(t, CodeSplitRegimePending, v["rSOXX"].Code, v["rSOXX"].Detail)

	// Post-split equity: accepted at multiplier 3; the action is consumed.
	px["SOXX"] = 100
	v = e.run(px, "rSOXX")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.NotEmpty(t, v["rSOXX"].Explained)
	require.Contains(t, e.st.Reality.Consumed, common.Hash{1})
	require.Len(t, e.st.Reality.CalendarUsed, 1)

	// Steady state.
	v = e.run(px, "rSOXX")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Empty(t, v["rSOXX"].Explained)
}

func TestRealityIssuerUnexplainedAndEarly(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-48 * time.Hour)
	px := map[string]float64{"SOXX": 300}
	e.run(px, "rSOXX")

	// Executed 5 hours early (RE-2): alert once, non-blocking by itself.
	e.logs = append(e.logs, created(e.block-20), executedLog(e.block-10, eff.Add(-5*time.Hour)))
	e.now = eff.Add(-5 * time.Hour)
	e.rd.states[soxxTok] = tokstate(three)
	e.run(px, "rSOXX")
	require.Contains(t, codes(e.alerts), AlertActionExecutedEarly)
	require.Equal(t, "rSOXX", e.alerts[len(e.alerts)-1].Asset)
	e.run(px, "rSOXX")
	require.NotContains(t, codes(e.alerts), AlertActionExecutedEarly, "alerted once")

	// A x3 step with no action: unexplained, paged.
	e2 := newEnv(t)
	e2.run(map[string]float64{"SOXX": 300}, "rSOXX")
	e2.rd.states[soxxTok] = tokstate(three)
	v := e2.run(map[string]float64{"SOXX": 100}, "rSOXX")
	require.Equal(t, CodeUnexplainedChange, v["rSOXX"].Code)
	require.Equal(t, decide.Page, decide.ClassOf(v["rSOXX"].Code))
}

func TestRealityIssuerHalts(t *testing.T) {
	px := map[string]float64{"SOXX": 300, "AAPL": 300}

	// Beacon implementation differs from the reviewed one: every name.
	e := newEnv(t)
	e.rd.impl = common.HexToAddress("0xbad")
	v := e.run(px, "rSOXX", "rAAPL")
	for _, l := range []string{"rSOXX", "rAAPL"} {
		require.Equal(t, CodeBeaconChanged, v[l].Code)
	}

	// Beacon Upgraded to an unreviewed implementation: tripped until an
	// operator clears it, even once the live implementation is the reviewed
	// one again (A -> B -> A).
	e = newEnv(t)
	e.run(px, "rSOXX", "rAAPL")
	e.logs = append(e.logs, types.Log{Address: beacon, BlockNumber: e.block - 1,
		Topics: []common.Hash{TopicUpgraded, common.BytesToHash(common.HexToAddress("0xbad").Bytes())}})
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeBeaconChanged, v["rAAPL"].Code)
	require.Contains(t, codes(e.alerts), string(NoticeTrip))
	e.logs = append(e.logs, types.Log{Address: beacon, BlockNumber: e.block - 1,
		Topics: []common.Hash{TopicUpgraded, common.BytesToHash(e.p.Reality.Implementation.Bytes())}})
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeBeaconChanged, v["rAAPL"].Code, "persisted")
	require.Empty(t, state.ApplyOps(e.st, nil, nil))
	state.ApplyOps(e.st, []state.Entry{{Op: state.Op{Op: state.OpClearTrip, Args: map[string]string{"token": "beacon"}, Operator: "o", Reason: "r"}, End: 1}}, nil)
	v = e.run(px, "rSOXX", "rAAPL")
	require.True(t, v["rAAPL"].Pass, v["rAAPL"].Detail)

	// Upgraded to the reviewed implementation: logged, no trip.
	e = newEnv(t)
	e.run(px, "rSOXX", "rAAPL")
	e.logs = append(e.logs, types.Log{Address: beacon, BlockNumber: e.block - 1,
		Topics: []common.Hash{TopicUpgraded, common.BytesToHash(e.p.Reality.Implementation.Bytes())}})
	v = e.run(px, "rSOXX", "rAAPL")
	require.True(t, v["rAAPL"].Pass, v["rAAPL"].Detail)
	require.Equal(t, []string{CodeBeaconUpgraded}, codes(e.alerts))

	// Upgraded to an unreviewed implementation before state init (a fresh
	// bootstrap replaying history): logged, no trip. After init it trips.
	for _, c := range []struct {
		name string
		at   time.Duration // log time relative to init
		trip bool
	}{{"before init", -time.Hour, false}, {"after init", time.Second, true}} {
		e = newEnv(t)
		e.st.Init.At = e.now.Add(-24 * time.Hour)
		e.run(px, "rSOXX", "rAAPL")
		e.logs = append(e.logs, types.Log{Address: beacon, BlockNumber: e.block - 1,
			BlockTimestamp: uint64(e.st.Init.At.Add(c.at).Unix()),
			Topics:         []common.Hash{TopicUpgraded, common.BytesToHash(common.HexToAddress("0xbad").Bytes())}})
		v = e.run(px, "rSOXX", "rAAPL")
		if c.trip {
			require.Equal(t, CodeBeaconChanged, v["rAAPL"].Code, c.name)
		} else {
			require.True(t, v["rAAPL"].Pass, c.name+": "+v["rAAPL"].Detail)
			require.Equal(t, []string{CodeBeaconUpgraded}, codes(e.alerts), c.name)
		}
	}

	// Registry replaced on one token: that token only.
	e = newEnv(t)
	e.run(px, "rSOXX", "rAAPL")
	e.logs = append(e.logs, types.Log{Address: soxxTok, BlockNumber: e.block - 1,
		Topics: []common.Hash{TopicRegistryReplaced, common.BytesToHash(registry.Bytes()), common.HexToHash("0xd0d0")}})
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeRegistryReplaced, v["rSOXX"].Code)
	require.True(t, v["rAAPL"].Pass)
	// And the read check catches a replaced registry even without the event.
	e = newEnv(t)
	st := tokstate(one)
	st.Registry = common.HexToAddress("0xd0d0")
	e.rd.states[aaplTok] = st
	v = e.run(px, "rAAPL")
	require.Equal(t, CodeRegistryReplaced, v["rAAPL"].Code)

	// A registry log from another address, or a token event from an unlisted token, is ignored.
	e = newEnv(t)
	e.run(px, "rSOXX")
	stray := created(e.block - 5)
	stray.Address = common.HexToAddress("0xfeed")
	other := types.Log{Address: common.HexToAddress("0xbeef"), BlockNumber: e.block - 5,
		Topics: []common.Hash{TopicRegistryReplaced, common.BytesToHash(registry.Bytes()), common.HexToHash("0xd0d0")}}
	e.logs = append(e.logs, stray, other)
	v = e.run(px, "rSOXX")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Empty(t, e.st.Reality.Actions)
	require.Empty(t, e.st.Reality.Trips)

	// A watched log that does not decode trips every Reality name.
	e = newEnv(t)
	bad := created(e.block - 1)
	bad.Data = bad.Data[:100]
	e.logs = append(e.logs, bad)
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeLogUndecodable, v["rAAPL"].Code)
	require.Contains(t, codes(e.alerts), CodeLogUndecodable)

	// Book behind the pinned block: held (warn, pages via streak).
	e = newEnv(t)
	e.st.Follower = state.Cursor{}
	at := issuer.Block{Number: 1000, Time: e.now}
	snap, err := e.x.Read(context.Background(), e.rd, []profile.Asset{e.asset("rSOXX")}, at)
	require.NoError(t, err)
	vv := e.x.Gate(issuer.GateInput{Asset: e.asset("rSOXX"), Snapshot: snap, State: e.st, Block: at, Now: e.now, Equity: p18(300)})
	require.Equal(t, CodeRegistryIncomplete, vv.Code)
	require.Equal(t, decide.Warn, decide.ClassOf(vv.Code))

	// A token read failure skips that token.
	e = newEnv(t)
	delete(e.rd.states, aaplTok)
	v = e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeIssuerReadFailed, v["rAAPL"].Code)
	require.True(t, v["rSOXX"].Pass)

	// The multicall itself failing is an error.
	e = newEnv(t)
	e.rd.err = errors.New("rpc")
	_, err = e.x.Read(context.Background(), e.rd, []profile.Asset{e.asset("rSOXX")}, issuer.Block{Number: 1})
	require.Error(t, err)
}

func TestRealityIssuerUnexecutedAndDividend(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-48 * time.Hour)
	e.st.Calendar = append(e.st.Calendar, state.CalendarEvent{Ticker: "AAPL", Type: state.Dividend, ExDate: eff.Add(10 * time.Hour), Amount: 90})
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	e.run(px, "rSOXX", "rAAPL")
	e.logs = append(e.logs, created(e.block-20))

	// Past effective + grace, unexecuted, equity unmoved: pushed, paged once.
	e.now = eff.Add(5 * time.Hour)
	v := e.run(px, "rSOXX", "rAAPL")
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Contains(t, codes(v["rSOXX"].Alerts), AlertActionUnexecuted)
	v2 := e.run(px, "rSOXX")
	require.NotContains(t, codes(v2["rSOXX"].Alerts), AlertActionUnexecuted)

	// AAPL dividend of 90 on 300 (3000 bps) > breaker 2000: a warning, not a skip.
	require.True(t, v["rAAPL"].Pass)
	require.Equal(t, []string{AlertDividendOverBreak}, codes(v["rAAPL"].Alerts))
	require.Equal(t, decide.Warn, decide.ClassOf(AlertDividendOverBreak))
	// Once per dividend, not every cycle; a second dividend still warns.
	require.Empty(t, e.run(px, "rAAPL")["rAAPL"].Alerts)
	e.st.Calendar = append(e.st.Calendar, state.CalendarEvent{Ticker: "AAPL", Type: state.Dividend, ExDate: eff.Add(14 * time.Hour), Amount: 95})
	require.Equal(t, []string{AlertDividendOverBreak}, codes(e.run(px, "rAAPL")["rAAPL"].Alerts))
}

// Delisted (RE-18, RE-20): stop pricing and page; a relist keeps the name
// held until an operator clears it.
func TestRealityDelistedIsStickyUntilCleared(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	require.True(t, e.run(px, "rSOXX", "rAAPL")["rSOXX"].Pass)

	st := tokstate(one)
	st.Delisted = true
	e.rd.states[soxxTok] = st
	v := e.run(px, "rSOXX", "rAAPL")
	require.Equal(t, CodeDelisted, v["rSOXX"].Code)
	require.True(t, v["rAAPL"].Pass, "other names are unaffected")
	require.Contains(t, e.st.Reality.Delisted, soxxTok)

	e.rd.states[soxxTok] = tokstate(one) // relist()
	v = e.run(px, "rSOXX")
	require.Equal(t, CodeRelisted, v["rSOXX"].Code)
	require.Equal(t, decide.Page, decide.ClassOf(CodeRelisted))

	state.ApplyOps(e.st, []state.Entry{{Op: state.Op{Op: state.OpClearDelisted, Args: map[string]string{"token": soxxTok.Hex()}, Operator: "o", Reason: "r"}, End: 1}}, nil)
	require.True(t, e.run(px, "rSOXX")["rSOXX"].Pass)
}

// An open action that repeats an executed ratio pages once.
func TestRealityDuplicateOpenActionPagesOnce(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300}
	old := actionLog(TopicActionExecuted, common.Hash{9}, 910, eff.Add(-30*24*time.Hour), eff.Add(-30*24*time.Hour), StatusExecuted)
	e.st.Follower = state.Cursor{}
	e.logs = append(e.logs, old)
	require.True(t, e.run(px, "rSOXX")["rSOXX"].Pass)

	dup := actionLog(TopicActionUpdated, common.Hash{1}, e.block-10, eff, eff.Add(10*24*time.Hour), StatusValid)
	e.logs = append(e.logs, dup)
	v := e.run(px, "rSOXX")
	require.True(t, v["rSOXX"].Pass, "an open action before its date does not hold the name")
	require.Contains(t, codes(v["rSOXX"].Alerts), AlertDuplicateOpen)
	v = e.run(px, "rSOXX")
	require.NotContains(t, codes(v["rSOXX"].Alerts), AlertDuplicateOpen)
}

func TestApplyIsIdempotentAndAdvancesCursor(t *testing.T) {
	e := newEnv(t)
	logs := []types.Log{created(950), executedLog(960, eff.Add(90*time.Minute))}
	e.reg.Apply(e.st, logs, issuer.Block{Number: 970, Time: eff})
	require.Equal(t, uint64(970), e.st.Follower.Number)
	a := e.st.Reality.Actions[common.Hash{1}]
	require.True(t, a.Executed())
	require.Equal(t, eff.Add(90*time.Minute), a.ExecutedAt, "execution time from the log's block timestamp")
	require.Equal(t, uint64(950), a.CreatedBlock)
	// Replayed logs at or below the cursor are ignored (no duplicate-execution notice).
	require.Empty(t, e.reg.Apply(e.st, logs, issuer.Block{Number: 980, Time: eff}))
	require.Equal(t, uint64(980), e.st.Follower.Number)
	// Logs past the target block wait.
	late := created(990)
	late.Topics[1] = common.Hash{5}
	e.reg.Apply(e.st, []types.Log{late}, issuer.Block{Number: 985, Time: eff})
	require.NotContains(t, e.st.Reality.Actions, common.Hash{5})
}

func TestRealityConfigOpenRespectsExecutionWindow(t *testing.T) {
	c := testConfig(t)
	a := Action{EffectiveAt: eff}
	require.True(t, c.Open(a, eff.Add(119*24*time.Hour)))
	require.False(t, c.Open(a, eff.Add(121*24*time.Hour)))
	a.ExecutedBlock = 1
	require.False(t, c.Open(a, eff))
}

// Prune must not drop an open action that can still execute.
func TestRealityPruneCoversExecutionWindow(t *testing.T) {
	c := testConfig(t)
	var b Book
	b.init()
	now := eff.Add(100 * 24 * time.Hour)
	b.Actions[common.Hash{1}] = &Action{ID: common.Hash{1}, EffectiveAt: eff}
	b.Actions[common.Hash{2}] = &Action{ID: common.Hash{2}, EffectiveAt: eff.Add(-30 * 24 * time.Hour), ExecutedBlock: 5}
	b.Prune(now, c.PruneAfter)
	require.Contains(t, b.Actions, common.Hash{1})
	require.NotContains(t, b.Actions, common.Hash{2})
}

// Logs are applied in chain order whatever order they arrive in: an
// execution delivered before its creation is not "executed unseen".
func TestApplySortsLogsByBlockAndIndex(t *testing.T) {
	e := newEnv(t)
	c := created(950)
	c.Index = 3
	x := executedLog(950, eff.Add(90*time.Minute))
	x.Index = 7
	al := e.reg.Apply(e.st, []types.Log{x, c}, issuer.Block{Number: 970, Time: eff})
	require.NotContains(t, codes(al), string(NoticeExecutedUnseen))
	a := e.st.Reality.Actions[common.Hash{1}]
	require.True(t, a.Executed())
	require.Equal(t, uint64(950), a.CreatedBlock)
}

// An execution log without a block timestamp is undecodable: it trips every
// Reality name and never records an execution at time zero, so the split it
// carries is not accepted.
func TestExecutedLogWithoutTimestampTrips(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300, "AAPL": 300}
	e.run(px, "rSOXX", "rAAPL")
	e.logs = append(e.logs, created(e.block-20))
	e.run(px, "rSOXX", "rAAPL")

	e.now = eff.Add(90 * time.Minute)
	x := executedLog(e.block-10, e.now.Add(-time.Minute))
	x.BlockTimestamp = 0
	e.logs = append(e.logs, x)
	e.rd.states[soxxTok] = tokstate(three)
	px["SOXX"] = 100
	v := e.run(px, "rSOXX", "rAAPL")
	require.Contains(t, codes(e.alerts), CodeLogUndecodable)
	require.Equal(t, CodeLogUndecodable, v["rSOXX"].Code)
	require.Equal(t, CodeLogUndecodable, v["rAAPL"].Code)
	require.False(t, e.st.Reality.Actions[common.Hash{1}].Executed())
	require.Empty(t, e.st.Reality.Consumed)
	require.Equal(t, one.Dec(), e.st.Names["rSOXX"].LastMultiplier, "the x3 step is not accepted")
}

// The push block is the pinned block: an execution after the pin but before
// the push landed is still after the push, so the next step is explained.
func TestExecutionBetweenPinAndLandingIsExplained(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(-20 * time.Hour)
	px := map[string]float64{"SOXX": 300}
	e.run(px, "rSOXX")
	e.logs = append(e.logs, created(e.block-50))
	e.now = eff.Add(-time.Hour)
	pin := e.block
	require.True(t, e.run(px, "rSOXX")["rSOXX"].Pass)
	require.Equal(t, pin, e.st.Names["rSOXX"].LastPushBlock)

	// Executed at pin+5, while the push (landing around pin+10) was in flight.
	e.logs = append(e.logs, executedLog(pin+5, eff.Add(30*time.Minute)))
	e.now = eff.Add(90 * time.Minute)
	e.rd.states[soxxTok] = tokstate(three)
	px["SOXX"] = 100
	v := e.run(px, "rSOXX")["rSOXX"]
	require.NotEqual(t, CodeUnexplainedChange, v.Code)
	require.True(t, v.Pass, v.Detail)
	require.NotEmpty(t, v.Explained)
}

// POP-99: an ActionUpdated that changes a tracked action pages
// reality_action_changed with the old and new values, and the gate works
// from the new values at the next cycle.
func TestActionUpdatedChangesTrackedAction(t *testing.T) {
	e := newEnv(t)
	e.now = eff.Add(30 * time.Minute)
	px := map[string]float64{"SOXX": 300}
	// First seen as an update of an action never seen: new, no change page.
	c := created(e.block - 10)
	e.logs = append(e.logs, c)
	v := e.run(px, "rSOXX")
	require.Equal(t, CodeSplitPending, v["rSOXX"].Code, "effective, not executed: held")
	require.NotContains(t, codes(e.alerts), string(NoticeActionChanged))

	// Re-emitted unchanged (an update that changes nothing): no page.
	same := c
	same.BlockNumber, same.TxHash = e.block-10, common.Hash{0x51}
	e.logs = append(e.logs, same)
	e.run(px, "rSOXX")
	require.Empty(t, e.alerts)

	// Moved a day later at 10000->20000: paged with old and new values; the
	// hold is re-evaluated (before the new effective time the name prices).
	later := eff.Add(24 * time.Hour)
	up := actionLog(TopicActionUpdated, common.Hash{1}, e.block-10, e.now, later, StatusValid)
	up.Data = actionData(later, 0, StatusValid, 10000, 20000)
	e.logs = append(e.logs, up)
	v = e.run(px, "rSOXX")
	require.Equal(t, []issuer.Alert{{Code: "reality_action_changed", Asset: "rSOXX",
		Detail: "action " + common.Hash{1}.Hex() + " (open) updated at block " + fmt.Sprint(up.BlockNumber) + " (tx " + up.TxHash.Hex() +
			"): ratio 10000->30000 => 10000->20000; effective 2026-11-05T07:00:00Z => 2026-11-06T07:00:00Z"}}, e.alerts)
	require.Equal(t, decide.Page, decide.ClassOf(e.alerts[0].Code))
	require.True(t, v["rSOXX"].Pass, v["rSOXX"].Detail)
	require.Equal(t, uint64(20000), e.st.Reality.Actions[common.Hash{1}].ToBps)

	// Executed, then updated: still pages, and the execution is kept.
	e.now = later.Add(time.Hour)
	e.logs = append(e.logs, actionLog(TopicActionExecuted, common.Hash{1}, e.block-20, e.now, later, StatusExecuted))
	e.run(px, "rSOXX")
	post := actionLog(TopicActionUpdated, common.Hash{1}, e.block-10, e.now, later.Add(time.Hour), StatusValid)
	e.logs = append(e.logs, post)
	e.run(px, "rSOXX")
	require.Len(t, e.alerts, 1)
	require.Equal(t, "reality_action_changed", e.alerts[0].Code)
	require.Contains(t, e.alerts[0].Detail, "(executed at block ")
	require.True(t, e.st.Reality.Actions[common.Hash{1}].Executed())
}

// An update to an action of a token the profile does not list is logged
// (info), not paged; one that turns a tracked rebase into another kind
// cancels it and pages.
func TestActionUpdatedUnlistedAndKindChange(t *testing.T) {
	e := newEnv(t)
	other := common.HexToAddress("0x00000000000000000000000000000000000000cc")
	mk := func(id common.Hash, tok common.Address, block uint64, kind uint8, to uint64) types.Log {
		l := actionLog(TopicActionUpdated, id, block, eff.Add(-time.Hour), eff, StatusValid)
		l.Topics[2] = common.BytesToHash(tok.Bytes())
		l.Data = actionData(eff, kind, StatusValid, 10000, to)
		return l
	}
	e.reg.Apply(e.st, []types.Log{mk(common.Hash{2}, other, 950, 0, 30000), mk(common.Hash{3}, soxxTok, 951, 0, 30000)}, issuer.Block{Number: 960, Time: eff})
	al := e.reg.Apply(e.st, []types.Log{mk(common.Hash{2}, other, 965, 0, 40000)}, issuer.Block{Number: 970, Time: eff})
	require.Len(t, al, 1)
	require.Equal(t, CodeActionChangedUnlisted, al[0].Code)
	require.Equal(t, other.Hex(), al[0].Asset)
	require.Equal(t, decide.Info, decide.ClassOf(al[0].Code))

	al = e.reg.Apply(e.st, []types.Log{mk(common.Hash{3}, soxxTok, 975, 2, 30000)}, issuer.Block{Number: 980, Time: eff})
	require.Len(t, al, 1)
	require.Equal(t, "reality_action_changed", al[0].Code)
	require.Equal(t, "rSOXX", al[0].Asset)
	require.Contains(t, al[0].Detail, "type 0 \"Rebase\" => 2 \"Rebase\"")
	require.True(t, e.st.Reality.Actions[common.Hash{3}].Cancelled(), "no longer explains a multiplier step")
}
