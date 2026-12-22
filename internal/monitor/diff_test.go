package monitor

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
)

// world answers the diff's reads as the manifest expects them; over replaces
// one answer by "sig@target" or "sig@target@arg" (nil: the call reverts).
type world struct {
	e    *Expect
	now  time.Time
	over map[string][]byte
}

var sigs = []string{"admin()", "pendingAdmin()", "keeper()", "maxPriceAge()", "anchorWindow()", "governor()", "fallbackOracle()",
	"getConfiguredOracle(address,address)", "resolvedVaults(address)", "hookConfig()", "caps()", "governorAdmin()", "feeReceiver()",
	"interestRateModel()", "interestFee()", "maxLiquidationDiscount()", "liquidationCoolOffTime()", "configFlags()", "cfg(address)",
	"debtCap(address)", "getAssetConfig(address)", "LTVBorrow(address)", "LTVLiquidation(address)", "getBaseInfo(address)",
	"hasRole(bytes32,address)", "isDelisted()", "rebaseIndex()", "latestRoundData()", "getEthBalance(address)"}

func ws(vs ...any) []byte {
	var out []byte
	for _, v := range vs {
		switch x := v.(type) {
		case common.Address:
			out = append(out, common.LeftPadBytes(x.Bytes(), 32)...)
		case *big.Int:
			out = append(out, common.LeftPadBytes(x.Bytes(), 32)...)
		case uint64:
			out = append(out, common.LeftPadBytes(new(big.Int).SetUint64(x).Bytes(), 32)...)
		case int:
			out = append(out, common.LeftPadBytes(big.NewInt(int64(x)).Bytes(), 32)...)
		default:
			panic(v)
		}
	}
	return out
}

// rawCap encodes v (at most 3 significant digits) as an AmountCap:
// 10^exp * mantissa / 100.
func rawCap(v *big.Int) uint64 {
	s, exp := new(big.Int).Set(v), uint64(0)
	ten := big.NewInt(10)
	for new(big.Int).Mod(s, ten).Sign() == 0 {
		s.Div(s, ten)
		exp++
	}
	m := s.Uint64() * 100
	for m > 1023 {
		m /= 10
		exp++
	}
	return m<<6 | exp
}

func (w *world) Aggregate(_ context.Context, calls []multicall.Call3, _ issuer.Block) ([]*multicall.CallResult, error) {
	names := map[string]string{}
	for _, s := range sigs {
		names[hexutil.Encode(cd(s))] = s
	}
	out := make([]*multicall.CallResult, len(calls))
	for i, c := range calls {
		sig := names[hexutil.Encode(c.Data[:4])]
		var arg common.Address
		if len(c.Data) >= 36 {
			arg = common.BytesToAddress(c.Data[len(c.Data)-32:])
		}
		data, ok := w.over[sig+"@"+c.Target.Hex()+"@"+arg.Hex()]
		if !ok {
			data, ok = w.over[sig+"@"+c.Target.Hex()]
		}
		if !ok {
			data = w.answer(c.Target, sig, arg)
		}
		out[i] = &multicall.CallResult{Success: data != nil, Data: data}
	}
	return out, nil
}

func (w *world) answer(to common.Address, sig string, arg common.Address) []byte {
	m := w.e.M
	h := m.Hubs[0]
	role := w.e.RoleOf(to)
	switch sig {
	case "admin()":
		if role == RoleOracle {
			return ws(m.Roles.OracleAdmin)
		}
		return ws(m.Roles.AdapterAdmin)
	case "pendingAdmin()", "fallbackOracle()", "debtCap(address)":
		return ws(0)
	case "keeper()":
		return ws(m.Roles.OracleKeeper)
	case "maxPriceAge()":
		return ws(m.Oracle.MaxPriceAge)
	case "anchorWindow()":
		return ws(m.Oracle.AnchorWindow)
	case "governor()":
		return ws(m.Roles.RouterGovernor)
	case "getConfiguredOracle(address,address)":
		return nil // answered by routes (by the first argument)
	case "resolvedVaults(address)":
		if c, ok := w.e.coll[arg]; ok && c.Escrow == arg {
			return ws(c.Asset)
		}
		return ws(0)
	case "hookConfig()":
		if role == RoleHub {
			return ws(m.P1.Address, uint64(h.HookOps))
		}
		return ws(0, uint64(h.EscrowHook.Ops))
	case "caps()":
		if role == RoleHub {
			return ws(rawCap(big.NewInt(int64(h.SupplyCapUSDC*1e6))), rawCap(big.NewInt(int64(h.BorrowCapUSDC*1e6))))
		}
		c := w.e.coll[to]
		if c.Retired != "" || !c.Seeded {
			return ws(1, 1)
		}
		return ws(rawCap(new(big.Int).Mul(big.NewInt(int64(h.EscrowCapTokens)), one18)), 0) // live escrows have borrow cap raw 0: no IRM, not borrowable
	case "governorAdmin()":
		return ws(m.Roles.VaultGovernor)
	case "feeReceiver()":
		return ws(h.FeeReceiver)
	case "interestRateModel()":
		return ws(m.IRM.Address)
	case "interestFee()":
		return ws(h.InterestFeeBps)
	case "maxLiquidationDiscount()":
		return ws(h.MaxLiqDiscount)
	case "liquidationCoolOffTime()":
		return ws(h.LiqCoolOffSec)
	case "configFlags()":
		return ws(uint64(w.e.C.ConfigFlags))
	case "cfg(address)":
		return ws(1, h.P1.Flash, h.P1.FeeBps, h.P1.WindowSec, 0, 0, h.P1.LimitUSDC6, 0, 0)
	case "getAssetConfig(address)":
		c, ok := w.e.Live(arg)
		if !ok {
			return ws(1, 1, 0, 0, 0, 0, 0, 0, 0)
		}
		b := m.Bands[c.Band]
		price := uint64(0)
		if c.Seeded {
			price = 1e18
		}
		ts := uint64(w.now.Unix() - 60)
		return ws(1, 0, b.BreakerBps, b.CumCapBps, ts, ts, price, price, 0)
	case "LTVBorrow(address)":
		return ws(m.Bands[w.e.coll[arg].Band].BorrowLTV)
	case "LTVLiquidation(address)":
		return ws(m.Bands[w.e.coll[arg].Band].LiqLTV)
	case "getBaseInfo(address)":
		return ws(1, 18)
	case "hasRole(bytes32,address)":
		return ws(1)
	case "isDelisted()":
		return ws(0)
	case "rebaseIndex()":
		return ws(one18)
	case "latestRoundData()":
		return ws(1, 0, 1, 1, 1)
	case "getEthBalance(address)":
		return ws(one18)
	}
	panic("world: no answer for " + sig)
}

func (w *world) route(asset common.Address) []byte {
	if asset == w.e.M.External.USDC {
		return ws(w.e.M.USDCUSDOracle)
	}
	return ws(w.e.M.Oracle.Adapter)
}

// routes answers getConfiguredOracle by its first argument.
type routes struct{ *world }

func (r routes) Aggregate(ctx context.Context, calls []multicall.Call3, b issuer.Block) ([]*multicall.CallResult, error) {
	res, err := r.world.Aggregate(ctx, calls, b)
	sel := hexutil.Encode(cd("getConfiguredOracle(address,address)"))
	for i, c := range calls {
		if hexutil.Encode(c.Data[:4]) == sel && res[i].Data == nil {
			if _, over := r.over["route@"+common.BytesToAddress(c.Data[4:36]).Hex()]; over {
				res[i] = &multicall.CallResult{Success: true, Data: r.over["route@"+common.BytesToAddress(c.Data[4:36]).Hex()]}
				continue
			}
			res[i] = &multicall.CallResult{Success: true, Data: r.route(common.BytesToAddress(c.Data[4:36]))}
		}
	}
	return res, err
}

// A weekday inside the regular session, New York.
var tradingNow = time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)

func runDiff(t *testing.T, over map[string][]byte, now time.Time) []Finding {
	t.Helper()
	return runDiffWith(t, over, now, nil, nil)
}

// runDiffWith runs the diff with the incident view of a watcher holding frz,
// and the market calendar cal.
func runDiffWith(t *testing.T, over map[string][]byte, now time.Time, frz Freezer, cal *Calendar) []Finding {
	t.Helper()
	e := fixtureExpect(t, nil)
	w := &world{e: e, now: now, over: over}
	df := &Differ{Exp: e, Call: routes{w}, Cal: cal}
	if frz != nil {
		df.Incident = (&Watcher{d: Deps{Exp: e, Freezer: frz}}).incident
	}
	fs, err := df.Diff(context.Background(), issuer.Block{Number: 1, Time: now}, now,
		common.HexToAddress("0xca11"), big.NewInt(5e15), big.NewInt(5e15))
	require.NoError(t, err)
	return fs
}

// A paused hub pages M-68 unless the freeze service has an incident open for
// it, or closed within the scan lag (POP-129).
func TestDiffPausedHubIncident(t *testing.T) {
	e := fixtureExpect(t, nil)
	hub, p1 := e.M.Hubs[0].Address, e.M.P1.Address.Hex()
	paused := map[string][]byte{"cfg(address)@" + p1: ws(1, 0, 0, 3600, uint64(tradingNow.Unix()+3600), 0, 10000000, 0, 0)}
	other := common.HexToAddress("0xbeef")
	for name, c := range map[string]struct {
		frz  Freezer
		page bool
	}{
		"no freezer":           {nil, true},
		"no incident":          {&fakeFreezer{}, true},
		"open incident":        {&fakeFreezer{st: FreezeState{Incidents: map[common.Address]Incident{hub: {Opened: tradingNow}}}}, false},
		"closed in the window": {&fakeFreezer{st: FreezeState{Closed: map[common.Address]time.Time{hub: tradingNow.Add(-5 * time.Second)}}}, false},
		"closed before":        {&fakeFreezer{st: FreezeState{Closed: map[common.Address]time.Time{hub: tradingNow.Add(-time.Hour)}}}, true},
		"another hub's":        {&fakeFreezer{st: FreezeState{Incidents: map[common.Address]Incident{other: {Opened: tradingNow}}}}, true},
	} {
		fs := runDiffWith(t, paused, tradingNow, c.frz, nil)
		if !c.page {
			require.Empty(t, fs, name)
			continue
		}
		require.Len(t, fs, 1, name)
		require.Equal(t, want{"M-68", Page, None}, want{fs[0].ID, fs[0].Sev, fs[0].Trigger}, name)
		require.Contains(t, fs[0].Subject, "P1 paused", name)
	}
}

func TestDiffClean(t *testing.T) {
	require.Empty(t, runDiff(t, nil, tradingNow))
}

// Each deliberate difference yields exactly its row, severity and trigger.
func TestDiffDifferences(t *testing.T) {
	e := fixtureExpect(t, nil)
	m := e.M
	o, r, hub, p1 := m.Oracle.Address.Hex(), m.Router.Hex(), m.Hubs[0].Address.Hex(), m.P1.Address.Hex()
	asset := common.HexToAddress("0xaba5e0c80e9f58e391214689fb342049c0d31892")
	escrow := common.HexToAddress("0x6D6Eca68b2FaAa5E94138743fA6A64C8BAF38744")
	other := common.HexToAddress("0xbeef")
	b := m.Bands["C"]
	old := uint64(tradingNow.Unix() - 200000)
	for name, c := range map[string]struct {
		over map[string][]byte
		want want
	}{
		"keeper changed":      {map[string][]byte{"keeper()@" + o: ws(other)}, want{"M-17", AutoFreeze, F2}},
		"oracle admin":        {map[string][]byte{"admin()@" + o: ws(other)}, want{"M-17", AutoFreeze, F2}},
		"pendingAdmin set":    {map[string][]byte{"pendingAdmin()@" + o: ws(other)}, want{"M-17", AutoFreeze, F2}},
		"maxPriceAge":         {map[string][]byte{"maxPriceAge()@" + o: ws(172800)}, want{"M-17", Page, None}},
		"keeper unreadable":   {map[string][]byte{"keeper()@" + o: nil}, want{"M-17", Page, None}},
		"route not adapter":   {map[string][]byte{"route@" + asset.Hex(): ws(other)}, want{"M-33", AutoFreeze, F2}},
		"token as vault":      {map[string][]byte{"resolvedVaults(address)@" + r + "@" + asset.Hex(): ws(asset)}, want{"M-34", AutoFreeze, F2}},
		"fallback oracle":     {map[string][]byte{"fallbackOracle()@" + r: ws(other)}, want{"M-35", AutoFreeze, F2}},
		"hook not P1":         {map[string][]byte{"hookConfig()@" + hub: ws(other, 20579)}, want{"M-40", AutoFreeze, F2}},
		"repay hooked":        {map[string][]byte{"hookConfig()@" + hub: ws(m.P1.Address, 20579|128)}, want{"M-40", AutoFreeze, F2}},
		"hook mask differs":   {map[string][]byte{"hookConfig()@" + hub: ws(m.P1.Address, 20579&^2)}, want{"M-68", Page, None}},
		"hub cap unlimited":   {map[string][]byte{"caps()@" + hub: ws(0, 32008)}, want{"M-45", AutoFreeze, F2}},
		"escrow hook skim":    {map[string][]byte{"hookConfig()@" + escrow.Hex(): ws(0, 0)}, want{"M-41", AutoFreeze, F2}},
		"P1 paused":           {map[string][]byte{"cfg(address)@" + p1: ws(1, 0, 0, 3600, uint64(tradingNow.Unix()+3600), 0, 10000000, 0, 0)}, want{"M-68", Page, None}},
		"P1 debtCap":          {map[string][]byte{"debtCap(address)@" + p1: ws(1)}, want{"M-68", Page, None}},
		"breaker raised":      {map[string][]byte{"getAssetConfig(address)@" + o + "@" + asset.Hex(): ws(1, 0, 2500, b.CumCapBps, uint64(tradingNow.Unix()), 0, one18, one18, 0)}, want{"M-17", Page, None}},
		"stale in session":    {map[string][]byte{"getAssetConfig(address)@" + o + "@" + asset.Hex(): ws(1, 0, b.BreakerBps, b.CumCapBps, old, old, one18, one18, 0)}, want{"M-22", Page, None}},
		"keeper balance low":  {map[string][]byte{"getEthBalance(address)@0x000000000000000000000000000000000000cA11@" + m.Roles.OracleKeeper.Hex(): ws(1)}, want{"M-24", Page, None}},
		"sequencer down":      {map[string][]byte{"latestRoundData()@" + e.Profile.SequencerFeed.Hex(): ws(1, 1, 1, 1, 1)}, want{"M-83", Page, None}},
		"delisted":            {map[string][]byte{"isDelisted()@" + e.Profile.Assets[0].Address.Hex(): ws(1)}, want{"M-90", Page, None}},
		"rebase index":        {map[string][]byte{"rebaseIndex()@" + e.Profile.Assets[0].Address.Hex(): ws(2)}, want{"M-105", Page, None}},
		"vault governor":      {map[string][]byte{"governorAdmin()@" + hub: ws(other)}, want{"M-52", AutoFreeze, F2}},
		"escrow cap unlimit":  {map[string][]byte{"caps()@" + escrow.Hex(): ws(0, 1)}, want{"M-45", AutoFreeze, F2}},
		"LTV above band":      {map[string][]byte{"LTVBorrow(address)@" + hub + "@" + escrow.Hex(): ws(b.BorrowLTV + 1)}, want{"M-42", Page, None}},
		"config flags differ": {map[string][]byte{"configFlags()@" + hub: ws(1)}, want{"M-49", Page, None}},
	} {
		fs := runDiff(t, c.over, tradingNow)
		var got []string
		for _, f := range fs {
			got = append(got, f.ID+" "+f.Subject)
		}
		require.Len(t, fs, 1, "%s: %v", name, got)
		require.Equal(t, c.want, want{fs[0].ID, fs[0].Sev, fs[0].Trigger}, "%s: %+v", name, fs[0])
	}
	// The dev wallet holds all three P1 roles on C: losing them is three pages.
	fs := runDiff(t, map[string][]byte{"hasRole(bytes32,address)@" + p1 + "@" + m.Roles.OracleAdmin.Hex(): ws(0)}, tradingNow)
	require.Len(t, fs, 3)
	for _, f := range fs {
		require.Equal(t, want{"M-66", Page, None}, want{f.ID, f.Sev, f.Trigger})
	}
	// Staleness outside the priced session does not page.
	sat := time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC)
	stale := map[string][]byte{"getAssetConfig(address)@" + o + "@" + asset.Hex(): ws(1, 0, b.BreakerBps, b.CumCapBps, old, old, one18, one18, 0)}
	require.Empty(t, runDiff(t, stale, sat))
}

// M-22 pages a stale price only in a session the calendar prices: not on a
// holiday, not after an early close, and by the weekday rule without a calendar.
func TestDiffStaleUsesCalendar(t *testing.T) {
	e := fixtureExpect(t, nil)
	asset := common.HexToAddress("0xaba5e0c80e9f58e391214689fb342049c0d31892")
	b := e.M.Bands["C"]
	for name, c := range map[string]struct {
		at   time.Time
		cal  bool
		page bool
	}{
		"trading day":                  {ny(2026, 12, 22, 10, 0), true, true},
		"holiday":                      {ny(2026, 12, 25, 10, 0), true, false},
		"holiday, no calendar":         {ny(2026, 12, 25, 10, 0), false, true},
		"after the early close":        {ny(2026, 12, 24, 14, 0), true, false},
		"early close day, no calendar": {ny(2026, 12, 24, 14, 0), false, true},
		"before the early close":       {ny(2026, 12, 24, 12, 0), true, true},
	} {
		old := uint64(c.at.Unix() - 200000)
		stale := map[string][]byte{"getAssetConfig(address)@" + e.M.Oracle.Address.Hex() + "@" + asset.Hex(): ws(1, 0, b.BreakerBps, b.CumCapBps, old, old, one18, one18, 0)}
		var cal *Calendar
		if c.cal {
			cal = freshAt(t, fixture(t), c.at)
		}
		fs := runDiffWith(t, stale, c.at, nil, cal)
		if !c.page {
			require.Empty(t, fs, name)
			continue
		}
		require.Len(t, fs, 1, name)
		require.Equal(t, "M-22", fs[0].ID, name)
	}
}

// The profile's standby keepers are held to the keeper's floor (M-82).
func TestDiffStandbyBalance(t *testing.T) {
	standby := common.HexToAddress("0x5b")
	e := fixtureExpect(t, func(_ *Manifest, _ *Config, p *profile.Profile) { p.StandbyKeepers = []common.Address{standby} })
	mc := common.HexToAddress("0xca11")
	w := &world{e: e, now: tradingNow, over: map[string][]byte{"getEthBalance(address)@" + mc.Hex() + "@" + standby.Hex(): ws(1)}}
	fs, err := (&Differ{Exp: e, Call: routes{w}}).Diff(context.Background(), issuer.Block{Number: 1, Time: tradingNow}, tradingNow, mc, big.NewInt(5e15), big.NewInt(5e15))
	require.NoError(t, err)
	require.Len(t, fs, 1)
	require.Equal(t, want{"M-82", Page, None}, want{fs[0].ID, fs[0].Sev, fs[0].Trigger})
	require.Equal(t, standby, fs[0].Contract)
}

// A freeze key's M-82 floor is its own (a pause costs ~0.00002 ETH), not the keeper's.
func TestFreezeFloor(t *testing.T) {
	keeper := big.NewInt(2_500_000_000_000_000)
	require.Equal(t, keeper, Config{}.FreezeFloor(keeper))
	require.Equal(t, keeper, Config{FreezeFloorWei: "junk"}.FreezeFloor(keeper))
	require.Equal(t, big.NewInt(500_000_000_000_000), Config{FreezeFloorWei: "500000000000000"}.FreezeFloor(keeper))
	c := fixtureExpect(t, nil).C
	require.Equal(t, -1, c.FreezeFloor(keeper).Cmp(keeper), "instance C's freeze floor sits below the keeper's")
}
