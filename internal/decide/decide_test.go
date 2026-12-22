package decide

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
	"github.com/oku-trade/poppie/internal/state"
)

// fakeIssuer passes every name at multiplier 1 unless a verdict is set.
type fakeIssuer struct {
	verdicts map[string]issuer.Verdict
	seen     []issuer.GateInput
}

func (f *fakeIssuer) Name() string                                                 { return profile.IssuerReality }
func (f *fakeIssuer) Filter() issuer.Filter                                        { return issuer.Filter{} }
func (f *fakeIssuer) Apply(*state.State, []types.Log, issuer.Block) []issuer.Alert { return nil }
func (f *fakeIssuer) Read(context.Context, issuer.Caller, []profile.Asset, issuer.Block) (any, error) {
	return "snap", nil
}
func (f *fakeIssuer) Gate(in issuer.GateInput) issuer.Verdict {
	f.seen = append(f.seen, in)
	if v, ok := f.verdicts[in.Asset.Label]; ok {
		return v
	}
	return issuer.Verdict{Pass: true, Code: "ok", Multiplier: e18(1)}
}

func e18(n uint64) *uint256.Int { return new(uint256.Int).Mul(uint256.NewInt(n), uint256.NewInt(1e18)) }

var (
	noon   = et(12, 0)
	signer = common.HexToAddress("0xf9E5aD9959547864bD490b849D5c312C243F3064")
)

type fixture struct {
	t  *testing.T
	p  *profile.Profile
	is *fakeIssuer
	in Input
}

// newFixture prices rAAPL and rAMD at 300 during regular hours, with the
// stock gate on and one agreeing second source.
func newFixture(t *testing.T) *fixture {
	p := testProfile(t)
	p.StockGate = gatedStock()
	var assets []profile.Asset
	for _, l := range []string{"rAAPL", "rAMD"} {
		a, ok := p.Asset(l)
		require.True(t, ok)
		assets = append(assets, a)
	}
	p.Assets = assets
	is := &fakeIssuer{verdicts: map[string]issuer.Verdict{}}
	reg, err := issuer.NewRegistry(is)
	require.NoError(t, err)
	f := &fixture{t: t, p: p, is: is}
	snap := Snapshot{
		Block:  issuer.Block{Number: 1000, Hash: common.Hash{1}, Time: noon.Add(-2 * time.Second)},
		Signer: signer, Keeper: signer, Balance: big.NewInt(1e18),
		Sequencer:    Sequencer{StartedAt: noon.Add(-48 * time.Hour)},
		AnchorWindow: 86400,
		Oracle:       map[common.Address]OracleAsset{},
		Issuers:      map[string]any{profile.IssuerReality: "snap"},
		Streams:      map[string]datastreams.Result{},
		Quotes:       map[string]map[string]quotes.Quote{"alphavantage": {}},
		Sources:      []string{"alphavantage"},
	}
	for _, a := range assets {
		snap.Oracle[a.Address] = OracleAsset{Configured: true, BreakerBps: 2000, CumulativeCapBps: 3000,
			LastPrice: e18(300), AnchorPrice: e18(300), AnchorTime: uint64(noon.Add(-time.Hour).Unix())}
		for _, id := range a.Feeds.All() {
			snap.Streams[id] = rep(a.Feeds.Reg, 300, datastreams.SessionClosed, noon, noon, 0)
		}
		snap.Streams[a.Feeds.Reg] = rep(a.Feeds.Reg, 300, datastreams.SessionRegular, noon.Add(-5*time.Second), noon.Add(-10*time.Second), 5)
		snap.Quotes["alphavantage"][a.Ticker] = quotes.Quote{Price: 300.5, Time: noon.Add(-time.Minute)}
	}
	st := state.New(p.Name, state.Init{})
	f.in = Input{Profile: p, Issuers: reg, Snapshot: snap, State: st, Now: noon}
	return f
}

func (f *fixture) asset(l string) profile.Asset {
	a, ok := f.p.Asset(l)
	require.True(f.t, ok)
	return a
}

func (f *fixture) oracle(l string, mod func(*OracleAsset)) {
	a := f.asset(l)
	o := f.in.Snapshot.Oracle[a.Address]
	mod(&o)
	f.in.Snapshot.Oracle[a.Address] = o
}

func (f *fixture) reg(l string, r datastreams.Result) {
	f.in.Snapshot.Streams[f.asset(l).Feeds.Reg] = r
}

func (f *fixture) run() Output {
	out := Run(f.in)
	f.in.State = out.State // next cycle
	return out
}

func decision(o Output, l string) Decision {
	for _, d := range o.Decisions {
		if d.Label == l {
			return d
		}
	}
	panic("no decision for " + l)
}

func alertCodes(o Output) []string {
	var out []string
	for _, a := range o.Alerts {
		out = append(out, a.Code)
	}
	return out
}

func findAlert(o Output, code string) *Alert {
	for i := range o.Alerts {
		if o.Alerts[i].Code == code {
			return &o.Alerts[i]
		}
	}
	return nil
}

func TestCleanCycle(t *testing.T) {
	f := newFixture(t)
	before, _ := json.Marshal(f.in.State)
	out := Run(f.in)
	after, _ := json.Marshal(f.in.State)
	require.JSONEq(t, string(before), string(after), "the input state is not modified")
	require.Nil(t, out.Failure)
	require.Empty(t, out.Alerts)
	pushes := out.Pushes()
	require.Len(t, pushes, 2)
	require.Equal(t, e18(300), pushes[0].Price)
	require.Equal(t, "rAAPL", pushes[0].Label)
	// The issuer saw the pinned block, the oracle values and the equity.
	in := f.is.seen[0]
	require.Equal(t, uint64(1000), in.Block.Number)
	require.Equal(t, e18(300), in.Equity)
	require.Equal(t, uint64(2000), in.BreakerBps)
	require.Equal(t, "snap", in.Snapshot)

	// Landed records the push and runs the issuer's OnPush.
	ran := false
	d := pushes[0]
	d.OnPush = func(*state.State) { ran = true }
	out.State.Name("rAAPL").SkipStreak = 3
	Landed(out.State, d, noon)
	n := out.State.Names["rAAPL"]
	require.Equal(t, e18(1).Dec(), n.LastMultiplier)
	require.Equal(t, e18(300).Dec(), n.LastPushPrice)
	require.Equal(t, uint64(1000), n.LastPushBlock, "the pinned block, not the landing block")
	require.Equal(t, 0, n.SkipStreak)
	require.True(t, ran)
}

// Every skip class: code, class, streak effect and alert.
func TestSkipClasses(t *testing.T) {
	stale := func(f *fixture) {
		f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionRegular, noon, noon.Add(-6*time.Minute), 5))
	}
	cases := []struct {
		name  string
		setup func(*fixture)
		code  string
		class Class
	}{
		{"not configured", func(f *fixture) { f.oracle("rAAPL", func(o *OracleAsset) { o.Configured = false }) }, CodeNotConfigured, Info},
		{"unseeded", func(f *fixture) { f.oracle("rAAPL", func(o *OracleAsset) { o.LastPrice = new(uint256.Int) }) }, CodeUnseeded, Info},
		{"paused unseeded after release", func(f *fixture) {
			f.oracle("rAAPL", func(o *OracleAsset) { o.Paused, o.LastPrice = true, new(uint256.Int) })
			f.in.State.Name("rAAPL").Hold = &state.Hold{Code: "oracle_paused", Released: true}
		}, CodePausedUnseeded, Page},
		{"market closed", func(f *fixture) {
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionClosed, noon, noon, 0))
		}, CodeMarketClosed, Info},
		{"no session feed", func(f *fixture) {
			a := f.asset("rAAPL")
			f.reg("rAAPL", datastreams.Result{Status: datastreams.StatusNotEntitled})
			f.in.Snapshot.Streams[a.Feeds.On] = rep(a.Feeds.On, 300, datastreams.SessionRegular, noon, et(4, 0), 0)
		}, CodeNoSessionFeed, Info},
		{"status unknown", func(f *fixture) {
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionUnknown, noon, noon, 0))
		}, CodeMarketStatusUnknown, Warn},
		{"mid stale", stale, CodeMidStale, Warn},
		{"no fresh primary", func(f *fixture) {
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionRegular, noon.Add(-11*time.Minute), noon, 5))
		}, CodeNoFreshPrimary, Warn},
		{"wide spread", func(f *fixture) {
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionRegular, noon, noon, 150))
		}, CodeWideSpread, Warn},
		{"zero mid", func(f *fixture) {
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 0, datastreams.SessionRegular, noon, noon, 0))
		}, CodeZeroMid, Page},
		{"primary unavailable for one name", func(f *fixture) {
			f.reg("rAAPL", datastreams.Result{Status: datastreams.StatusHTTPError, Detail: "data-streams: timeout"})
		}, CodePrimaryUnavailable, Warn},
		{"no fresh second source", func(f *fixture) {
			f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 300, Time: noon.Add(-10 * time.Minute)}
		}, CodeNoFreshSecondSource, Warn},
		{"future-dated second source", func(f *fixture) {
			f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 300, Time: noon.Add(5 * time.Minute)}
		}, CodeNoFreshSecondSource, Warn},
		{"second source disagrees", func(f *fixture) {
			f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 330, Time: noon.Add(-time.Minute)}
		}, CodeSecondSourceDisagree, Page},
		{"issuer planned skip", func(f *fixture) {
			f.is.verdicts["rAAPL"] = issuer.Verdict{Code: "split_pending", Detail: "x"}
		}, "split_pending", Info},
		{"issuer page", func(f *fixture) {
			f.is.verdicts["rAAPL"] = issuer.Verdict{Code: "unexplained_multiplier_change", Detail: "x"}
		}, "unexplained_multiplier_change", Page},
		{"issuer warn", func(f *fixture) {
			f.is.verdicts["rAAPL"] = issuer.Verdict{Code: "reality_registry_incomplete", Detail: "behind"}
		}, "reality_registry_incomplete", Warn},
		{"no issuer", func(f *fixture) {
			reg, err := issuer.NewRegistry()
			require.NoError(t, err)
			f.in.Issuers = reg
		}, CodeNoIssuer, Page},
		{"zero price", func(f *fixture) {
			f.is.verdicts["rAAPL"] = issuer.Verdict{Pass: true, Multiplier: uint256.NewInt(1)}
			f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 0.000001, datastreams.SessionRegular, noon, noon, 0))
			f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 0.000001, Time: noon}
		}, CodeZeroPrice, Warn},
		{"guard skip", func(f *fixture) {
			f.oracle("rAAPL", func(o *OracleAsset) { o.LastPrice = e18(200) })
		}, CodeGuardSkip, Warn},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			f.in.State.Name("rAAPL").SkipStreak = 1 // a previous unplanned skip
			out := f.run()
			require.Nil(t, out.Failure)
			d := decision(out, "rAAPL")
			require.False(t, d.Push)
			require.Equal(t, c.code, d.Code, d.Reason)
			require.Equal(t, c.class, d.Class)
			require.NotEmpty(t, d.Reason)
			n := out.State.Names["rAAPL"]
			switch c.class {
			case Info:
				require.Equal(t, 0, n.SkipStreak, "planned skips reset the streak")
				require.Nil(t, findAlert(out, c.code))
			case Warn:
				require.Equal(t, 2, n.SkipStreak)
				require.Equal(t, c.code, n.LastSkipCode)
				require.NotNil(t, findAlert(out, StreakPrefix+c.code), "second consecutive warn pages")
			case Page:
				require.Equal(t, 2, n.SkipStreak)
				a := findAlert(out, c.code)
				require.NotNil(t, a)
				require.Equal(t, Page, a.Class)
				require.Equal(t, "rAAPL", a.Asset)
			}
			require.True(t, decision(out, "rAMD").Push || c.name == "no issuer", "other names are unaffected")
		})
	}
}

// K-14: a report that failed DON verification is a page, never a quiet or
// closed-market skip, even when the name is priced from another feed.
func TestReportUnverified(t *testing.T) {
	bad := datastreams.Result{Status: datastreams.StatusUnverified, Detail: "DON signatures: duplicate signer"}

	f := newFixture(t)
	f.reg("rAAPL", bad)
	out := f.run()
	require.Nil(t, out.Failure)
	d := decision(out, "rAAPL")
	require.False(t, d.Push)
	require.Equal(t, CodeReportUnverified, d.Code)
	require.Equal(t, Page, d.Class)
	require.Contains(t, d.Reason, "duplicate signer")
	require.True(t, decision(out, "rAMD").Push)
	a := findAlert(out, CodeReportUnverified)
	require.NotNil(t, a)
	require.Equal(t, Page, a.Class)
	require.Contains(t, a.Detail, f.asset("rAAPL").Feeds.Reg+": DON signatures: duplicate signer")

	f = newFixture(t)
	f.in.Snapshot.Streams[f.asset("rAAPL").Feeds.Alt] = bad
	out = f.run()
	require.True(t, decision(out, "rAAPL").Push, "the verified regular feed still prices")
	require.Equal(t, []string{CodeReportUnverified}, alertCodes(out))
	require.Equal(t, Page, findAlert(out, CodeReportUnverified).Class)
}

func TestOvernightIsNotPriced(t *testing.T) {
	f := newFixture(t)
	now := et(22, 0)
	f.in.Now = now
	f.in.Snapshot.Block.Time = now
	for _, l := range []string{"rAAPL", "rAMD"} {
		a := f.asset(l)
		f.reg(l, rep(a.Feeds.Reg, 300, datastreams.SessionOvernight, now, now, 0))
		f.in.Snapshot.Streams[a.Feeds.On] = rep(a.Feeds.On, 300, datastreams.SessionOvernight, now, now.Add(-time.Minute), 5)
	}
	// rAMD's overnight mid is frozen (the 20:00-21:00 pause): still planned.
	amd := f.asset("rAMD")
	f.in.Snapshot.Streams[amd.Feeds.On] = rep(amd.Feeds.On, 300, datastreams.SessionOvernight, now, et(19, 0), 0)
	out := f.run()
	for _, l := range []string{"rAAPL", "rAMD"} {
		d := decision(out, l)
		require.Equal(t, CodeNoSecondSourceConfig, d.Code, l+": "+d.Reason)
		require.Equal(t, Info, d.Class)
	}
	require.Empty(t, out.Alerts)
}

// Warn skips page on the second consecutive cycle; a planned skip resets.
func TestStreakPagesOnSecondCycle(t *testing.T) {
	f := newFixture(t)
	f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 300, Time: noon.Add(-time.Hour)}
	out := f.run()
	a := findAlert(out, CodeNoFreshSecondSource)
	require.NotNil(t, a)
	require.Equal(t, Warn, a.Class)
	require.Equal(t, 1, a.Streak)

	out = f.run()
	require.Nil(t, findAlert(out, CodeNoFreshSecondSource))
	a = findAlert(out, StreakPrefix+CodeNoFreshSecondSource)
	require.NotNil(t, a)
	require.Equal(t, Page, a.Class)
	require.Equal(t, 2, a.Streak)

	// A closed market resets the streak; the next warn starts over.
	f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionClosed, noon, noon, 0))
	out = f.run()
	require.Equal(t, 0, out.State.Names["rAAPL"].SkipStreak)
	f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 300, datastreams.SessionRegular, noon, noon, 5))
	out = f.run()
	require.NotNil(t, findAlert(out, CodeNoFreshSecondSource))
	require.Equal(t, 1, out.State.Names["rAAPL"].SkipStreak)

	// A push resets it too.
	f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 300, Time: noon}
	out = f.run()
	Landed(out.State, decision(out, "rAAPL"), noon)
	require.Equal(t, 0, out.State.Names["rAAPL"].SkipStreak)
}

func TestSubmitSkip(t *testing.T) {
	f := newFixture(t)
	out := f.run()
	d := decision(out, "rAAPL")
	al := SubmitSkip(out.State, f.p, d, CodeBatchRevert, "CircuitBreakerTriggered", noon)
	require.Len(t, al, 1)
	require.Equal(t, CodeBatchRevert, al[0].Code)
	require.Equal(t, Page, al[0].Class)
	require.Equal(t, 1, out.State.Names["rAAPL"].SkipStreak)
	require.Equal(t, CodeBatchRevert, out.State.Names["rAAPL"].LastSkipCode)
}

func TestHolds(t *testing.T) {
	// An oracle pause sets a hold (paged once) and holds the name.
	f := newFixture(t)
	f.oracle("rAAPL", func(o *OracleAsset) { o.Paused = true })
	out := f.run()
	d := decision(out, "rAAPL")
	require.Equal(t, CodeOperatorHold, d.Code)
	require.Equal(t, Info, d.Class)
	require.NotNil(t, findAlert(out, CodeOperatorHoldSet))
	require.Equal(t, "oracle_paused", out.State.Names["rAAPL"].Hold.Code)

	// Still paused next cycle, admin re-seeded at market: still held, no new page.
	out = f.run()
	require.Equal(t, CodeOperatorHold, decision(out, "rAAPL").Code)
	require.Nil(t, findAlert(out, CodeOperatorHoldSet))

	// Released while paused: priced (the push unpauses); the hold stays until seen unpaused.
	out.State.Names["rAAPL"].Hold.Released = true
	out = f.run()
	require.True(t, decision(out, "rAAPL").Push)
	require.NotNil(t, out.State.Names["rAAPL"].Hold)
	f.oracle("rAAPL", func(o *OracleAsset) { o.Paused = false })
	out = f.run()
	require.True(t, decision(out, "rAAPL").Push)
	require.Nil(t, out.State.Names["rAAPL"].Hold, "released and unpaused: dropped")

	// A manual hold on an unpaused asset holds until released.
	f.in.State.Name("rAMD").Hold = &state.Hold{Code: "manual", Since: noon}
	out = f.run()
	require.Equal(t, CodeOperatorHold, decision(out, "rAMD").Code)
	out.State.Names["rAMD"].Hold.Released = true
	out = f.run()
	require.True(t, decision(out, "rAMD").Push)
	require.Nil(t, out.State.Names["rAMD"].Hold)
}

// Bootstrapped names produce one paging alert per cycle listing them.
func TestBootstrapAlertListsNames(t *testing.T) {
	f := newFixture(t)
	for _, l := range []string{"rAMD", "rAAPL"} {
		f.is.verdicts[l] = issuer.Verdict{Pass: true, Multiplier: e18(1), Alerts: []issuer.Alert{{Code: CodeBootstrapped, Asset: l}}}
	}
	out := f.run()
	require.Len(t, out.Pushes(), 2, "bootstrap still prices")
	var n int
	for _, a := range out.Alerts {
		if a.Code == CodeBootstrapped {
			n++
			require.Equal(t, Page, a.Class)
			require.Contains(t, a.Detail, "rAAPL,rAMD")
		}
	}
	require.Equal(t, 1, n)
}

// Issuer state changes apply whether or not the name pushes; accepted
// changes are alerted.
func TestIssuerChangesAndExplained(t *testing.T) {
	f := newFixture(t)
	f.in.State.Name("rAAPL").LastMultiplier = e18(1).Dec()
	f.is.verdicts["rAAPL"] = issuer.Verdict{Pass: true, Multiplier: e18(3), Explained: "x3 matches registry",
		Change: func(s *state.State) { s.Reality.Alerted["changed"] = noon }}
	f.reg("rAAPL", rep(f.asset("rAAPL").Feeds.Reg, 100, datastreams.SessionRegular, noon, noon, 5))
	f.in.Snapshot.Quotes["alphavantage"]["AAPL"] = quotes.Quote{Price: 100, Time: noon}
	f.is.verdicts["rAMD"] = issuer.Verdict{Code: "split_pending", Change: func(s *state.State) { s.Reality.Alerted["k"] = noon }}
	out := f.run()
	d := decision(out, "rAAPL")
	require.True(t, d.Push)
	require.Equal(t, e18(300), d.Price, "equity x multiplier")
	require.Contains(t, out.State.Reality.Alerted, "changed")
	require.Contains(t, out.State.Reality.Alerted, "k")
	a := findAlert(out, CodeChangeAccepted)
	require.NotNil(t, a)
	require.Contains(t, a.Detail, "x3 matches registry")
}

func TestSequencerGate(t *testing.T) {
	cases := []struct {
		name  string
		seq   Sequencer
		code  string
		class Class
	}{
		{"down", Sequencer{Down: true, StartedAt: noon.Add(-time.Hour)}, CodeSequencerGate, Page},
		{"round not started", Sequencer{}, CodeSequencerGate, Page},
		{"inside the restart grace", Sequencer{StartedAt: noon.Add(-19 * time.Minute)}, CodeSequencerGrace, Warn},
	}
	for _, c := range cases {
		f := newFixture(t)
		f.in.Snapshot.Sequencer = c.seq
		f.in.State.Name("rAAPL").SkipStreak = 1
		out := f.run()
		require.Nil(t, out.Failure, c.name)
		require.Empty(t, out.Pushes(), c.name)
		for _, d := range out.Decisions {
			require.Equal(t, c.code, d.Code, c.name)
		}
		require.Equal(t, 1, out.State.Names["rAAPL"].SkipStreak, c.name+": streaks untouched")
		require.Equal(t, 0, out.State.Halt.FailureStreak, c.name)
		require.Len(t, out.Alerts, 1, c.name+": one alert per cycle")
		require.Equal(t, c.code, out.Alerts[0].Code)
		require.Equal(t, c.class, out.Alerts[0].Class, c.name)
	}
	f := newFixture(t)
	f.in.Snapshot.Sequencer = Sequencer{StartedAt: noon.Add(-21 * time.Minute)}
	require.Len(t, f.run().Pushes(), 2, "after the grace")
}

func TestRunFailures(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fixture)
		code  string
	}{
		{"signer is not the oracle keeper", func(f *fixture) { f.in.Snapshot.Keeper = common.HexToAddress("0x1") }, CodeKeeperMismatch},
		{"signer is not the profile keeper", func(f *fixture) {
			f.in.Snapshot.Signer, f.in.Snapshot.Keeper = common.HexToAddress("0x1"), common.HexToAddress("0x1")
		}, CodeKeeperMismatch},
		{"a standby signer that is not the oracle keeper", func(f *fixture) {
			f.in.Snapshot.Signer = common.HexToAddress("0x5b")
			f.p.StandbyKeepers = []common.Address{f.in.Snapshot.Signer}
		}, CodeKeeperMismatch},
		{"balance below floor", func(f *fixture) {
			f.in.Snapshot.Balance = new(big.Int).Sub(f.p.Keeper.BalanceFloorWei.Int, big.NewInt(1))
		}, CodeInsufficientFund},
		{"no balance read", func(f *fixture) { f.in.Snapshot.Balance = nil }, CodeInsufficientFund},
		{"an asset missing from the oracle read", func(f *fixture) { delete(f.in.Snapshot.Oracle, f.asset("rAAPL").Address) }, CodeRPC},
		{"no second source with the gate on", func(f *fixture) { f.in.Snapshot.Sources, f.in.Snapshot.Quotes = nil, nil }, CodeNoSecondSources},
		{"no Data Streams results at all", func(f *fixture) { f.in.Snapshot.Streams = map[string]datastreams.Result{} }, CodePrimaryUnavailable},
		{"no result for any asset's feed", func(f *fixture) {
			f.in.Snapshot.Streams = map[string]datastreams.Result{fR: rep(fR, 300, datastreams.SessionRegular, noon, noon, 0)}
		}, CodePrimaryUnavailable},
		{"zero-value results", func(f *fixture) {
			for id := range f.in.Snapshot.Streams {
				f.in.Snapshot.Streams[id] = datastreams.Result{}
			}
		}, CodePrimaryUnavailable},
		{"every Data Streams fetch failed", func(f *fixture) {
			for id := range f.in.Snapshot.Streams {
				f.in.Snapshot.Streams[id] = datastreams.Result{Status: datastreams.StatusHTTPError}
			}
		}, CodePrimaryUnavailable},
		{"every feed refused", func(f *fixture) {
			for id := range f.in.Snapshot.Streams {
				f.in.Snapshot.Streams[id] = datastreams.Result{Status: datastreams.StatusNotEntitled}
			}
		}, CodePrimaryUnavailable},
	}
	for _, c := range cases {
		f := newFixture(t)
		c.setup(f)
		f.in.State.Name("rAAPL").SkipStreak = 1
		out := f.run()
		require.NotNil(t, out.Failure, c.name)
		require.Equal(t, c.code, out.Failure.Code, c.name)
		require.Empty(t, out.Decisions, c.name)
		require.Equal(t, 1, out.State.Halt.FailureStreak, c.name)
		require.Equal(t, 1, out.State.Names["rAAPL"].SkipStreak, c.name+": names untouched")
		a := findAlert(out, c.code)
		require.NotNil(t, a, c.name)
		require.Equal(t, Page, a.Class, c.name+": run failures page")
	}
}

// Every feed down fails the cycle; every market closed is a quiet cycle.
func TestPrimaryUnavailableVsMarketClosed(t *testing.T) {
	f := newFixture(t)
	for id := range f.in.Snapshot.Streams {
		f.in.Snapshot.Streams[id] = rep(id, 300, datastreams.SessionClosed, noon, noon, 0)
	}
	out := f.run()
	require.Nil(t, out.Failure)
	require.Empty(t, out.Alerts)
	for _, d := range out.Decisions {
		require.Equal(t, CodeMarketClosed, d.Code)
	}
	require.Equal(t, 0, out.State.Halt.FailureStreak)

	for id := range f.in.Snapshot.Streams {
		f.in.Snapshot.Streams[id] = datastreams.Result{Status: datastreams.StatusNoReport}
	}
	out = f.run()
	require.Equal(t, CodePrimaryUnavailable, out.Failure.Code)
	require.Contains(t, out.Failure.Reason, "no_report=")
}

func TestHaltLatch(t *testing.T) {
	f := newFixture(t)
	f.in.Snapshot.Keeper = common.HexToAddress("0x1")
	f.run()
	f.run()
	out := f.run()
	require.True(t, out.State.Halt.Tripped)
	require.NotNil(t, findAlert(out, CodeHaltTripped))

	// Tripped: the cycle stops at once, the streak is not counted again.
	f.in.Snapshot.Keeper = signer
	out = f.run()
	require.Equal(t, CodeHalted, out.Failure.Code)
	require.Empty(t, out.Decisions)
	require.Equal(t, 3, out.State.Halt.FailureStreak)
	require.Equal(t, []string{CodeHalted}, alertCodes(out))
}

func TestBalanceWarnAndSourceAlerts(t *testing.T) {
	f := newFixture(t)
	f.p.Keeper.BalanceWarnWei = profile.Wei{Int: big.NewInt(20_000_000_000_000_000)}
	f.in.Snapshot.Balance = big.NewInt(10_000_000_000_000_000)
	out := f.run()
	require.Len(t, out.Pushes(), 2)
	a := findAlert(out, CodeBalanceLow)
	require.NotNil(t, a)
	require.Equal(t, Warn, a.Class)

	// Every second source down during a priced session: one page.
	f = newFixture(t)
	f.in.Snapshot.Quotes = map[string]map[string]quotes.Quote{}
	f.in.Snapshot.SourcesDown = []string{"alphavantage"}
	out = f.run()
	require.Nil(t, out.Failure, "does not fail the cycle")
	require.Equal(t, Warn, findAlert(out, CodeSourceFailed).Class)
	require.Equal(t, Page, findAlert(out, CodeSourcesDown).Class)
	require.Equal(t, CodeNoFreshSecondSource, decision(out, "rAAPL").Code)

	// The same outage while the market is closed does not page.
	for id := range f.in.Snapshot.Streams {
		f.in.Snapshot.Streams[id] = rep(id, 300, datastreams.SessionClosed, noon, noon, 0)
	}
	out = f.run()
	require.Nil(t, findAlert(out, CodeSourcesDown))
}

// The guard preflight uses the pinned block's time for anchor rotation.
func TestGuardSkipWithAnchorRotation(t *testing.T) {
	f := newFixture(t)
	// Last 260, anchor 200: 300 is +15% per push (breaker 20%), +50% vs the anchor (cap 30%).
	f.oracle("rAAPL", func(o *OracleAsset) {
		o.LastPrice, o.AnchorPrice, o.AnchorTime = e18(260), e18(200), uint64(noon.Add(-2*time.Hour).Unix())
	})
	out := f.run()
	d := decision(out, "rAAPL")
	require.Equal(t, CodeGuardSkip, d.Code)
	require.Contains(t, d.Reason, "cumulative deviation")

	// Anchor older than the window at the pinned block: the contract rotates first.
	f.oracle("rAAPL", func(o *OracleAsset) { o.AnchorTime = uint64(noon.Add(-25 * time.Hour).Unix()) })
	out = f.run()
	require.True(t, decision(out, "rAAPL").Push)
}

// A stale head (no blocks during a sequencer outage) skips every name and
// pages once per cycle, but is not a run failure and touches no streak.
func TestStaleHeadIsNotARunFailure(t *testing.T) {
	f := newFixture(t)
	f.in.Snapshot.Block.Time = noon.Add(-3 * time.Minute)
	f.in.State.Name("rAAPL").SkipStreak = 1
	for range 3 {
		out := f.run()
		require.Nil(t, out.Failure)
		require.Empty(t, out.Pushes())
		for _, d := range out.Decisions {
			require.Equal(t, CodeStaleHead, d.Code)
		}
		require.Equal(t, []string{CodeStaleHead}, alertCodes(out))
		require.Equal(t, Page, out.Alerts[0].Class)
		require.Equal(t, 1, out.State.Names["rAAPL"].SkipStreak, "streaks untouched")
		fl, al := Settle(out.State, f.p, len(out.Pushes()), 0, noon)
		require.Nil(t, fl)
		require.Empty(t, al)
	}
	require.Equal(t, 0, f.in.State.Halt.FailureStreak)
	require.False(t, f.in.State.Halt.Tripped)
}

// K-44: a cycle fails only when names were priced and no chunk landed.
func TestSettle(t *testing.T) {
	// Three closed-market cycles do not trip the latch, and reset a streak.
	f := newFixture(t)
	f.in.State.Halt.FailureStreak = 2
	for id := range f.in.Snapshot.Streams {
		f.in.Snapshot.Streams[id] = rep(id, 300, datastreams.SessionClosed, noon, noon, 0)
	}
	for range 3 {
		out := f.run()
		require.Nil(t, out.Failure)
		fl, al := Settle(out.State, f.p, len(out.Pushes()), 0, noon)
		require.Nil(t, fl)
		require.Empty(t, al)
		require.False(t, out.State.Halt.Tripped)
		require.Equal(t, 0, out.State.Halt.FailureStreak)
	}

	// Three cycles that price names but land nothing trip it.
	f = newFixture(t)
	var al []Alert
	for i := range 3 {
		out := f.run()
		require.Nil(t, out.Failure)
		require.Len(t, out.Pushes(), 2)
		var fl *Failure
		fl, al = Settle(out.State, f.p, len(out.Pushes()), 0, noon)
		require.Equal(t, CodeChunkFailed, fl.Code)
		require.Contains(t, fl.Reason, "2 names priced")
		require.Equal(t, i+1, out.State.Halt.FailureStreak)
	}
	require.True(t, f.in.State.Halt.Tripped)
	require.Equal(t, []string{CodeChunkFailed, CodeHaltTripped}, []string{al[0].Code, al[1].Code})
	require.Equal(t, CodeHalted, f.run().Failure.Code)

	// One landed chunk is a success.
	st := state.New("p", state.Init{})
	st.Halt.FailureStreak = 2
	fl, _ := Settle(st, f.p, 5, 1, noon)
	require.Nil(t, fl)
	require.Equal(t, 0, st.Halt.FailureStreak)
}

// With the stock gate off, names price on Data Streams alone, every cycle
// logs (info, never a page) that D11 is not enforced, and quotes are not
// consulted.
func TestStockGateOff(t *testing.T) {
	f := newFixture(t)
	f.p.StockGate = profile.StockGate{Off: true}
	f.in.Snapshot.Sources, f.in.Snapshot.Quotes = nil, nil
	for range 2 {
		out := f.run()
		require.Nil(t, out.Failure)
		require.Len(t, out.Pushes(), 2)
		require.Equal(t, []string{CodeStockGateOff}, alertCodes(out))
		require.Equal(t, Info, out.Alerts[0].Class)
		require.Contains(t, out.Alerts[0].Detail, "D11 is not enforced")
	}
	// A disagreeing quote is ignored.
	f.in.Snapshot.Sources = []string{"alphavantage"}
	f.in.Snapshot.Quotes = map[string]map[string]quotes.Quote{"alphavantage": {"AAPL": {Price: 100, Time: noon}}}
	require.True(t, decision(f.run(), "rAAPL").Push)
}

// A failed fetch in a session the keeper does not price (overnight, stock
// gate on) is the planned skip, not primary_unavailable.
func TestUnpricedSessionFetchFailure(t *testing.T) {
	f := newFixture(t)
	now := et(22, 0)
	f.in.Now, f.in.Snapshot.Block.Time = now, now
	for _, l := range []string{"rAAPL", "rAMD"} {
		a := f.asset(l)
		for _, id := range a.Feeds.All() {
			f.in.Snapshot.Streams[id] = rep(id, 300, datastreams.SessionOvernight, now, now.Add(-time.Minute), 5)
		}
	}
	a := f.asset("rAAPL")
	f.in.Snapshot.Streams[a.Feeds.On] = datastreams.Result{Status: datastreams.StatusHTTPError, Detail: "timeout"}
	f.in.Snapshot.Streams[a.Feeds.Alt] = datastreams.Result{Status: datastreams.StatusHTTPError, Detail: "timeout"}
	out := f.run()
	require.Nil(t, out.Failure)
	d := decision(out, "rAAPL")
	require.Equal(t, CodeNoSecondSourceConfig, d.Code, d.Reason)
	require.Equal(t, Info, d.Class)
	require.Contains(t, d.Reason, CodePrimaryUnavailable)
	require.Empty(t, out.Alerts)

	// The same failure in a priced session is unplanned.
	f = newFixture(t)
	f.reg("rAAPL", datastreams.Result{Status: datastreams.StatusHTTPError})
	f.in.Snapshot.Streams[f.asset("rAAPL").Feeds.Alt] = rep(f.asset("rAAPL").Feeds.Alt, 300, datastreams.SessionRegular, noon, noon.Add(-time.Hour), 0)
	require.Equal(t, CodeMidStale, decision(f.run(), "rAAPL").Code, "a check failure still outranks")
}

// With the stock gate off, overnight is priced like any session, and a
// name with no feed serving it is the old no_session_feed.
func TestOvernightWithStockGateOff(t *testing.T) {
	f := newFixture(t)
	f.p.StockGate = profile.StockGate{Off: true}
	now := et(22, 0)
	f.in.Now, f.in.Snapshot.Block.Time = now, now
	for _, l := range []string{"rAAPL", "rAMD"} {
		a := f.asset(l)
		for _, id := range a.Feeds.All() {
			f.in.Snapshot.Streams[id] = rep(id, 300, datastreams.SessionOvernight, now, now.Add(-time.Minute), 5)
		}
	}
	amd := f.asset("rAMD")
	for _, id := range []string{amd.Feeds.On, amd.Feeds.Alt} {
		if id != "" {
			f.in.Snapshot.Streams[id] = datastreams.Result{Status: datastreams.StatusNotEntitled}
		}
	}
	out := f.run()
	require.True(t, decision(out, "rAAPL").Push, decision(out, "rAAPL").Reason)
	d := decision(out, "rAMD")
	require.Equal(t, CodeNoSessionFeed, d.Code, d.Reason)
	require.Equal(t, Info, d.Class)
}
