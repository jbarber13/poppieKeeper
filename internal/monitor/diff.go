package monitor

import (
	"context"
	"fmt"
	"math/big"
	"time"
	_ "time/tzdata" // America/New_York for the priced session

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gfx-labs/ghost/utility/multicall"

	"github.com/oku-trade/poppie/internal/issuer"
)

// Role ids (Monitor.md Appendix A).
var (
	guardianRole   = common.HexToHash("0x55435dd261a4b9b3364963f7738a7a662ad9c84396d64be3365284bb7f0a5041")
	denylisterRole = common.HexToHash("0x322768a59ff125c97b97e61032dad139a6ca630f408625c2c32dc2f262dc7790")
	one18          = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
)

// cd is calldata: the selector of sig and 32-byte words for the arguments.
func cd(sig string, args ...any) []byte {
	b := crypto.Keccak256([]byte(sig))[:4]
	for _, a := range args {
		switch v := a.(type) {
		case common.Address:
			b = append(b, common.LeftPadBytes(v.Bytes(), 32)...)
		case common.Hash:
			b = append(b, v.Bytes()...)
		default:
			panic(fmt.Sprintf("cd: %T", a))
		}
	}
	return b
}

type words []byte

func (w words) big(i int) *big.Int { return new(big.Int).SetBytes(w[i*32 : i*32+32]) }

func (w words) u(i int) uint64 {
	if v := w.big(i); v.IsUint64() {
		return v.Uint64()
	}
	return ^uint64(0)
}

func (w words) addr(i int) common.Address { return common.BytesToAddress(w[i*32 : i*32+32]) }

// capOf decodes an EVK AmountCap (nil: raw 0, unlimited).
func capOf(raw uint64) *big.Int {
	if raw == 0 {
		return nil
	}
	v := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(raw&63)), nil)
	v.Mul(v, big.NewInt(int64(raw>>6)))
	return v.Div(v, big.NewInt(100))
}

// Priced reports the regular US session (weekdays 09:30-16:00 New York; no
// holiday calendar), the session the keeper prices on C.
func Priced(t time.Time) bool {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return true
	}
	t = t.In(ny)
	m := t.Hour()*60 + t.Minute()
	return t.Weekday() != time.Saturday && t.Weekday() != time.Sunday && m >= 9*60+30 && m < 16*60
}

// Differ is the expected-state diff (M-17, M-68, the invariants of
// Monitor.md 2.4 rule 2, and the polled rows M-22, M-24, M-82, M-83, M-90,
// M-105). Every read is one multicall at a pinned block. Never VaultLens.
type Differ struct {
	Exp  *Expect
	Call issuer.Caller
	// Incident reports a hub's freeze incident open, or closed within the
	// scan lag: its P1 pause is expected (nil: none is).
	Incident func(hub common.Address, now time.Time) bool
}

type read struct {
	target common.Address
	data   []byte
	words  int
	item   string // what a failed read pages as
	id     string
	fn     func(w words)
}

type diff struct {
	e        *Expect
	at       issuer.Block
	incident func(hub common.Address, now time.Time) bool
	out      []Finding
	reads    []read
	stale    []staleAsset
}

func (d *diff) add(id string, sev Severity, trig Kind, c common.Address, subject, expected, actual, reason string) {
	d.out = append(d.out, Finding{ID: id, Sev: sev, Trigger: trig, Contract: c, Label: d.e.Label(c), Event: "state " + subject,
		Args: "actual=" + actual, Subject: subject, Expected: expected, Reason: reason, Block: d.at.Number, BlockTime: d.at.Time})
}

func (d *diff) read(id string, c common.Address, item string, words int, data []byte, fn func(w words)) {
	d.reads = append(d.reads, read{target: c, data: data, words: words, item: item, id: id, fn: fn})
}

// invariant pages a Monitor.md 2.4 rule 2 violation with F2, whatever the files say.
func (d *diff) invariant(id string, c common.Address, subject, expected, actual string) {
	d.add(id, AutoFreeze, F2, c, subject, expected, actual, "invariant violation")
}

func (d *diff) addrEq(id string, sev Severity, trig Kind, c common.Address, item, sig string, want common.Address, args ...any) {
	d.read(id, c, item, 1, cd(sig, args...), func(w words) {
		if got := w.addr(0); got != want {
			d.add(id, sev, trig, c, item, want.Hex(), got.Hex(), "")
		}
	})
}

func (d *diff) uEq(id string, sev Severity, c common.Address, item, sig string, want uint64, args ...any) {
	d.read(id, c, item, 1, cd(sig, args...), func(w words) {
		if got := w.u(0); got != want {
			d.add(id, sev, None, c, item, fmt.Sprint(want), fmt.Sprint(got), "")
		}
	})
}

// Diff reads the chain at at and returns every difference. now is the
// wall clock (staleness, P1 pause, priced session).
func (df *Differ) Diff(ctx context.Context, at issuer.Block, now time.Time, multicallAddr common.Address, balanceFloor, balanceWarn *big.Int) ([]Finding, error) {
	e := df.Exp
	m := e.M
	d := &diff{e: e, at: at, incident: df.Incident}
	o, ad, r, p1 := m.Oracle.Address, m.Oracle.Adapter, m.Router, m.P1.Address

	d.addrEq("M-17", AutoFreeze, F2, o, "oracle.admin", "admin()", m.Roles.OracleAdmin)
	d.read("M-17", o, "oracle.pendingAdmin", 1, cd("pendingAdmin()"), func(w words) {
		if a := w.addr(0); a != (common.Address{}) {
			d.invariant("M-17", o, "oracle.pendingAdmin", "zero", a.Hex())
		}
	})
	d.addrEq("M-17", AutoFreeze, F2, o, "oracle.keeper", "keeper()", m.Roles.OracleKeeper)
	var globalAge uint64
	d.read("M-17", o, "oracle.maxPriceAge", 1, cd("maxPriceAge()"), func(w words) {
		globalAge = w.u(0)
		if globalAge != m.Oracle.MaxPriceAge {
			d.add("M-17", Page, None, o, "oracle.maxPriceAge", fmt.Sprint(m.Oracle.MaxPriceAge), fmt.Sprint(globalAge), "")
		}
	})
	d.uEq("M-17", Page, o, "oracle.anchorWindow", "anchorWindow()", m.Oracle.AnchorWindow)

	d.addrEq("M-32", AutoFreeze, F2, ad, "adapter.admin", "admin()", m.Roles.AdapterAdmin)
	d.read("M-32", ad, "adapter.pendingAdmin", 1, cd("pendingAdmin()"), func(w words) {
		if a := w.addr(0); a != (common.Address{}) {
			d.invariant("M-32", ad, "adapter.pendingAdmin", "zero", a.Hex())
		}
	})
	d.addrEq("M-36", AutoFreeze, F2, r, "router.governor", "governor()", m.Roles.RouterGovernor)
	d.addrEq("M-35", AutoFreeze, F2, r, "router.fallbackOracle", "fallbackOracle()", common.Address{})
	d.read("M-33", r, "router route USDC/USD", 1, cd("getConfiguredOracle(address,address)", m.External.USDC, m.External.USD), func(w words) {
		if got := w.addr(0); got != m.USDCUSDOracle {
			d.invariant("M-33", r, "router route USDC/USD", m.USDCUSDOracle.Hex(), got.Hex())
		}
	})

	for _, h := range m.Hubs {
		d.hub(h, now)
	}
	d.p1Roles(p1)
	for _, a := range e.Profile.Assets {
		t := a.Address
		d.read("M-90", t, a.Label+".isDelisted", 1, []byte{0x4a, 0xd0, 0x9a, 0xa5}, func(w words) {
			if w.u(0) != 0 {
				d.add("M-90", Page, None, t, a.Label+".isDelisted", "false", "true", "")
			}
		})
		d.read("M-105", t, a.Label+".rebaseIndex", 1, cd("rebaseIndex()"), func(w words) {
			if v := w.big(0); v.Cmp(one18) != 0 {
				d.add("M-105", Page, None, t, a.Label+".rebaseIndex", "1e18", v.String(), "")
			}
		})
	}
	seq := e.Profile.SequencerFeed
	d.read("M-83", seq, "sequencer", 2, cd("latestRoundData()"), func(w words) {
		if w.big(1).Sign() != 0 {
			d.add("M-83", Page, None, seq, "sequencer", "up (answer 0)", w.big(1).String(), "Arbitrum sequencer down")
		}
	})
	if lag := now.Sub(at.Time); lag > time.Minute {
		d.add("M-83", Page, None, seq, "head", "head within 60 s", lag.Round(time.Second).String(), "chain head behind wall clock")
	}
	balance := func(id string, a common.Address, who string, sev Severity, min *big.Int) {
		d.read(id, multicallAddr, who+" balance", 1, cd("getEthBalance(address)", a), func(w words) {
			if v := w.big(0); v.Cmp(min) < 0 {
				d.add(id, sev, None, a, who+" balance", ">= "+min.String()+" wei", v.String(), "")
			}
		})
	}
	balance("M-24", m.Roles.OracleKeeper, "keeper", Page, balanceFloor)
	if balanceWarn.Cmp(balanceFloor) > 0 {
		balance("M-24", m.Roles.OracleKeeper, "keeper (warning)", Alert, balanceWarn)
	}
	for _, k := range e.C.FreezeKeys {
		balance("M-82", k, "freeze key", Page, e.C.FreezeFloor(balanceFloor))
	}
	if s := e.C.StandbyKeeper; s != nil {
		balance("M-82", *s, "standby keeper", Page, balanceFloor)
	}

	calls := make([]multicall.Call3, len(d.reads))
	for i, rd := range d.reads {
		calls[i] = multicall.Call3{Target: rd.target, AllowFailure: true, Data: rd.data}
	}
	res, err := df.Call.Aggregate(ctx, calls, at)
	if err != nil {
		return nil, err
	}
	for i, rd := range d.reads {
		if !res[i].Success || len(res[i].Data) < 32*rd.words {
			d.add(rd.id, Page, None, rd.target, rd.item, "a readable value", "read failed", "state unknown: read reverted or short")
			continue
		}
		rd.fn(words(res[i].Data))
	}
	// Staleness (M-22) needs the global age read above.
	for _, s := range d.stale {
		age := s.age
		if age == 0 {
			age = globalAge
		}
		if Priced(now) && age > 0 && uint64(at.Time.Unix()) > s.last+age {
			d.add("M-22", Page, None, o, s.label+" staleness", fmt.Sprintf("price younger than %d s in a priced session", age),
				fmt.Sprintf("last price at %d", s.last), "")
		}
	}
	return d.out, nil
}

type staleAsset struct {
	label     string
	last, age uint64
}

func (d *diff) hub(h Hub, now time.Time) {
	m := d.e.M
	o, ad, r, p1, hub := m.Oracle.Address, m.Oracle.Adapter, m.Router, m.P1.Address, h.Address
	n := "hub " + h.ID
	d.read("M-40", hub, n+".hookConfig", 2, cd("hookConfig()"), func(w words) {
		t, ops := w.addr(0), uint32(w.u(1))
		switch {
		case t != p1:
			d.invariant("M-40", hub, n+".hook target", p1.Hex(), t.Hex())
		case ops&opRepayOrLiquidate != 0:
			d.invariant("M-40", hub, n+".hook ops (repay, liquidation)", "not hooked", fmt.Sprint(ops))
		case ops != h.HookOps:
			d.add("M-68", Page, None, hub, n+".hook ops", fmt.Sprint(h.HookOps), fmt.Sprint(ops), "")
		}
	})
	d.read("M-45", hub, n+".caps", 2, cd("caps()"), func(w words) {
		for i, want := range []uint64{h.SupplyCapUSDC, h.BorrowCapUSDC} {
			item := n + [...]string{".supply cap", ".borrow cap"}[i]
			got := capOf(w.u(i))
			switch exp := new(big.Int).Mul(new(big.Int).SetUint64(want), big.NewInt(1e6)); {
			case got == nil:
				d.invariant("M-45", hub, item, exp.String(), "raw 0 (unlimited)")
			case got.Cmp(exp) != 0:
				d.add("M-45", Page, None, hub, item, exp.String(), got.String(), "")
			}
		}
	})
	d.addrEq("M-52", AutoFreeze, F2, hub, n+".governorAdmin", "governorAdmin()", m.Roles.VaultGovernor)
	d.addrEq("M-48", Page, None, hub, n+".feeReceiver", "feeReceiver()", h.FeeReceiver)
	d.addrEq("M-46", Page, None, hub, n+".interestRateModel", "interestRateModel()", m.IRM.Address)
	d.uEq("M-47", Page, hub, n+".interestFee", "interestFee()", h.InterestFeeBps)
	d.uEq("M-50", Page, hub, n+".maxLiquidationDiscount", "maxLiquidationDiscount()", h.MaxLiqDiscount)
	d.uEq("M-51", Alert, hub, n+".liquidationCoolOffTime", "liquidationCoolOffTime()", h.LiqCoolOffSec)
	d.uEq("M-49", Page, hub, n+".configFlags", "configFlags()", uint64(d.e.C.ConfigFlags))

	d.read("M-68", p1, n+" P1 cfg", 9, cd("cfg(address)", hub), func(w words) {
		if w.u(0) != 1 {
			d.add("M-68", Page, None, p1, n+" P1 configured", "true", "false", "")
			return
		}
		if until := w.u(4); until > uint64(now.Unix()) && (d.incident == nil || !d.incident(hub, now)) {
			d.add("M-68", Page, None, p1, n+" P1 paused", "not paused (no open incident)", fmt.Sprintf("paused until %d", until), "")
		}
		for _, c := range []struct {
			item      string
			got, want uint64
		}{{"limit", w.u(6), h.P1.LimitUSDC6}, {"window", w.u(3), h.P1.WindowSec}, {"fee", w.u(2), h.P1.FeeBps}, {"flash", w.u(1), h.P1.Flash}} {
			if c.got != c.want {
				d.add("M-62", Page, None, p1, n+" P1 "+c.item, fmt.Sprint(c.want), fmt.Sprint(c.got), "")
			}
		}
		want := common.Address{}
		if h.P1.FeeReceiver != nil {
			want = *h.P1.FeeReceiver
		}
		if got := w.addr(7); got != want {
			d.add("M-62", Page, None, p1, n+" P1 fee receiver", want.Hex(), got.Hex(), "")
		}
	})
	d.uEq("M-68", Page, p1, n+" P1 debtCap", "debtCap(address)", 0, hub)

	var target common.Address
	if h.EscrowHook.Target != nil {
		target = *h.EscrowHook.Target
	}
	for _, c := range h.Collateral {
		c, esc, asset, sym := c, c.Escrow, c.Asset, c.Symbol
		d.read("M-41", esc, sym+" escrow hookConfig", 2, cd("hookConfig()"), func(w words) {
			if t, ops := w.addr(0), uint32(w.u(1)); t != target || ops != h.EscrowHook.Ops {
				d.invariant("M-41", esc, sym+" escrow hook", fmt.Sprintf("(%s, %d)", target.Hex(), h.EscrowHook.Ops), fmt.Sprintf("(%s, %d)", t.Hex(), ops))
			}
		})
		d.read("M-34", r, sym+" resolvedVaults(escrow)", 1, cd("resolvedVaults(address)", esc), func(w words) {
			if got := w.addr(0); got != asset {
				d.invariant("M-34", r, sym+" resolvedVaults(escrow)", asset.Hex(), got.Hex())
			}
		})
		if c.Retired != "" {
			d.read("M-17", o, sym+" (retired) oracle paused", 2, cd("getAssetConfig(address)", asset), func(w words) {
				if w.u(1) != 1 {
					d.add("M-17", Page, None, o, sym+" (retired) oracle paused", "true", "false", "")
				}
			})
			d.read("M-45", esc, sym+" (retired) escrow caps", 2, cd("caps()"), func(w words) {
				if w.u(0) != 1 || w.u(1) != 1 {
					d.add("M-45", Page, None, esc, sym+" (retired) escrow caps", "raw (1, 1)", fmt.Sprintf("raw (%d, %d)", w.u(0), w.u(1)), "")
				}
			})
			continue
		}
		b := m.Bands[c.Band]
		d.read("M-17", o, sym+" getAssetConfig", 9, cd("getAssetConfig(address)", asset), func(w words) {
			chk := func(item string, got, want uint64) {
				if got != want {
					d.add("M-17", Page, None, o, sym+" "+item, fmt.Sprint(want), fmt.Sprint(got), "")
				}
			}
			chk("configured", w.u(0), 1)
			chk("paused", w.u(1), 0)
			chk("breakerBps", w.u(2), b.BreakerBps)
			chk("cumCapBps", w.u(3), b.CumCapBps)
			chk("maxPriceAge override", w.u(8), 0)
			seeded := uint64(0)
			if c.Seeded {
				seeded = 1
			}
			chk("seeded", min(w.u(6), 1), seeded)
			if w.u(0) == 1 && w.u(1) == 0 && w.u(6) != 0 {
				d.stale = append(d.stale, staleAsset{label: sym, last: w.u(4), age: w.u(8)})
			}
		})
		d.read("M-33", r, sym+" route", 1, cd("getConfiguredOracle(address,address)", asset, m.External.USD), func(w words) {
			if got := w.addr(0); got != ad {
				d.invariant("M-33", r, sym+" route", ad.Hex(), got.Hex())
			}
		})
		d.read("M-34", r, sym+" resolvedVaults(asset)", 1, cd("resolvedVaults(address)", asset), func(w words) {
			if got := w.addr(0); got != (common.Address{}) {
				d.invariant("M-34", r, sym+" resolvedVaults(asset)", "zero (a token is never a resolved vault)", got.Hex())
			}
		})
		d.uEq("M-42", Page, hub, sym+" LTVBorrow", "LTVBorrow(address)", b.BorrowLTV, esc)
		d.uEq("M-42", Page, hub, sym+" LTVLiquidation", "LTVLiquidation(address)", b.LiqLTV, esc)
		var dec uint64
		d.read("M-31", ad, sym+" getBaseInfo", 2, cd("getBaseInfo(address)", asset), func(w words) {
			if w.u(0) != 1 {
				d.add("M-31", Page, None, ad, sym+" base registered", "true", "false", "")
			}
			dec = w.u(1)
		})
		capTokens := h.EscrowCapTokens
		if c.CapTokens != nil {
			capTokens = *c.CapTokens
		}
		d.read("M-45", esc, sym+" escrow caps", 2, cd("caps()"), func(w words) {
			sc := w.u(0)
			switch {
			case sc == 0:
				d.invariant("M-45", esc, sym+" escrow supply cap", "finite", "raw 0 (unlimited)")
			case !c.Seeded && sc != 1:
				d.add("M-45", Page, None, esc, sym+" escrow supply cap", "raw 1 (unseeded)", fmt.Sprint(sc), "")
			case c.Seeded && dec <= 36:
				want := new(big.Int).Mul(new(big.Int).SetUint64(capTokens), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil))
				if got := capOf(sc); got.Cmp(want) != 0 {
					d.add("M-45", Page, None, esc, sym+" escrow supply cap", want.String(), got.String(), "")
				}
			}
		})
	}
}

func (d *diff) p1Roles(p1 common.Address) {
	for name, id := range map[string]common.Hash{"DEFAULT_ADMIN_ROLE": {}, "GUARDIAN_ROLE": guardianRole, "DENYLISTER_ROLE": denylisterRole} {
		holder := d.e.M.Roles.P1[name]
		if holder == nil {
			continue
		}
		item := "P1 " + name + " held by " + holder.Hex()
		d.read("M-66", p1, item, 1, cd("hasRole(bytes32,address)", id, *holder), func(w words) {
			if w.u(0) != 1 {
				d.add("M-66", Page, None, p1, item, "true", "false", "")
			}
		})
	}
	for _, k := range d.e.C.GuardianKeys {
		item := "P1 GUARDIAN_ROLE held by freeze key " + k.Hex()
		d.read("M-66", p1, item, 1, cd("hasRole(bytes32,address)", guardianRole, k), func(w words) {
			if w.u(0) != 1 {
				d.invariant("M-66", p1, item, "true", "false")
			}
		})
	}
}
