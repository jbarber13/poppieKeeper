package freeze

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
)

var (
	p1    = common.HexToAddress("0x24D6feb47CDb9b4f177c0C3c351941dC2c0Bcd11")
	orcl  = common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2")
	gov   = common.HexToAddress("0x6060")
	hubA  = common.HexToAddress("0xa1")
	hubB  = common.HexToAddress("0xb2")
	asset = common.HexToAddress("0xaba5")
)

// fakeChain models the reads and the contract semantics the service relies
// on: P1 pause extends only (HubGuardianPause.sol), setCaps sets both caps.
type fakeChain struct {
	mu       sync.Mutex
	now      time.Time
	maxPause int64
	until    map[common.Address]int64
	hook     map[common.Address]common.Address
	caps     map[common.Address][2]uint16
	borrows  map[common.Address]*big.Int
	paused   map[common.Address]bool
	readErr  error
	failSel  []byte // reads of this selector fail
}

func newChain() *fakeChain {
	return &fakeChain{now: time.Unix(1_800_000_000, 0), maxPause: 86400, until: map[common.Address]int64{},
		hook:    map[common.Address]common.Address{hubA: p1, hubB: p1},
		caps:    map[common.Address][2]uint16{hubA: {6409, 32008}, hubB: {6409, 32008}},
		borrows: map[common.Address]*big.Int{hubA: big.NewInt(0), hubB: big.NewInt(0)}, paused: map[common.Address]bool{}}
}

func (c *fakeChain) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func (c *fakeChain) Head(context.Context) (issuer.Block, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return issuer.Block{Number: uint64(c.now.Unix()), Hash: common.BigToHash(big.NewInt(c.now.Unix())), Time: c.now}, c.readErr
}

func (c *fakeChain) BlockAt(ctx context.Context, n uint64) (issuer.Block, error) { return c.Head(ctx) }

func (c *fakeChain) CallAt(_ context.Context, msg ethereum.CallMsg, _ common.Hash) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return nil, c.readErr
	}
	sel, to := msg.Data[:4], *msg.To
	if bytes.Equal(sel, c.failSel) {
		return nil, errors.New("fake: read failed")
	}
	arg := func() common.Address { return common.BytesToAddress(msg.Data[4:36]) }
	w := func(vs ...*big.Int) []byte {
		var out []byte
		for _, v := range vs {
			out = append(out, word(v)...)
		}
		return out
	}
	i := func(v int64) *big.Int { return big.NewInt(v) }
	switch {
	case to == p1 && bytes.Equal(sel, selector("maxPauseDuration()")):
		return w(i(c.maxPause)), nil
	case to == p1 && bytes.Equal(sel, selector("cfg(address)")):
		return w(i(1), i(0), i(0), i(3600), i(c.until[arg()]), i(0), i(1e7), i(0), i(0)), nil
	case to == orcl && bytes.Equal(sel, selector("getAssetConfig(address)")):
		p := int64(0)
		if c.paused[arg()] {
			p = 1
		}
		return w(i(0), i(p), i(0), i(0)), nil
	case bytes.Equal(sel, selector("hookConfig()")):
		return append(common.LeftPadBytes(c.hook[to].Bytes(), 32), w(i(20579))...), nil
	case bytes.Equal(sel, selector("caps()")):
		return w(i(int64(c.caps[to][0])), i(int64(c.caps[to][1]))), nil
	case bytes.Equal(sel, selector("totalBorrows()")):
		return w(c.borrows[to]), nil
	}
	return nil, errors.New("fake: unexpected call")
}

type sent struct {
	to   common.Address
	data []byte
}

// fakeSender applies what it sends to the fake chain.
type fakeSender struct {
	addr common.Address
	c    *fakeChain
	sent []sent
	err  error
}

func (s *fakeSender) Address() common.Address { return s.addr }

func (s *fakeSender) Submit(_ context.Context, call chain.Call) (*chain.Receipt, error) {
	s.sent = append(s.sent, sent{call.To, call.Data})
	if s.err != nil {
		return nil, s.err
	}
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	d := call.Data
	switch {
	case bytes.Equal(d[:4], selPause):
		hub := common.BytesToAddress(d[4:36])
		if u := s.c.now.Unix() + new(big.Int).SetBytes(d[36:68]).Int64(); u > s.c.until[hub] {
			s.c.until[hub] = u
		}
	case bytes.Equal(d[:4], selSetCaps):
		s.c.caps[common.BytesToAddress(d[68:])] = [2]uint16{uint16(new(big.Int).SetBytes(d[4:36]).Uint64()), uint16(new(big.Int).SetBytes(d[36:68]).Uint64())}
	}
	var h common.Hash
	copy(h[:], d)
	return &chain.Receipt{Hash: h, Block: 1}, nil
}

type rig struct {
	c               *fakeChain
	s               *Service
	guardian, capsK *fakeSender
	pages           []monitor.Finding
	logs            *bytes.Buffer
}

func newRig(t *testing.T, governor bool) *rig {
	c := newChain()
	r := &rig{c: c, guardian: &fakeSender{addr: common.HexToAddress("0x9a"), c: c}, capsK: &fakeSender{addr: common.HexToAddress("0xca"), c: c}, logs: &bytes.Buffer{}}
	cfg := Config{P1: p1, Oracle: orcl, Hubs: []common.Address{hubA, hubB}, HubOf: map[common.Address]common.Address{asset: hubB}, Renew: time.Nanosecond}
	var caps Sender
	if governor {
		cfg.Governor, caps = &gov, r.capsK
	}
	var err error
	r.s, err = New(context.Background(), cfg, c, r.guardian, caps, func(fs []monitor.Finding) { r.pages = append(r.pages, fs...) },
		slog.New(slog.NewJSONHandler(r.logs, nil)), func() time.Time { return c.now })
	require.NoError(t, err)
	return r
}

func (r *rig) pagesOf(id string) int {
	n := 0
	for _, p := range r.pages {
		if p.ID == id {
			n++
		}
	}
	return n
}

func f2(tx string) monitor.Trigger {
	return monitor.Trigger{Kind: monitor.F2, ID: "M-9", Tx: common.HexToHash(tx), Block: 1, BlockTime: time.Unix(1_800_000_000, 0)}
}

func pauseData(hub common.Address, secs int64) []byte {
	return append(append(selPause, common.LeftPadBytes(hub.Bytes(), 32)...), word(big.NewInt(secs))...)
}

func TestResolve(t *testing.T) {
	// C's hub caps (read on the fork): supply 1,000 USDC, borrow 500 USDC.
	require.Equal(t, "1000000000", Resolve(6409).String())
	require.Equal(t, "500000000", Resolve(32008).String())
	require.Equal(t, MaxSane, Resolve(0))
	require.Equal(t, "0", Resolve(1).String()) // raw 1 is zero (Operations.md 7)
}

// FreezeCap is the brute-force maximum over every finite encoding at or
// below the borrows (and MaxSane), and never raw 0.
func TestFreezeCap(t *testing.T) {
	huge, _ := new(big.Int).SetString("1"+strings.Repeat("0", 70), 10)
	for _, b := range []*big.Int{big.NewInt(0), big.NewInt(1), big.NewInt(99), big.NewInt(500_000_000), big.NewInt(123_456_789),
		big.NewInt(1023), big.NewInt(1024), big.NewInt(10_235), MaxSane, new(big.Int).Add(MaxSane, big.NewInt(1)), huge} {
		limit := b
		if limit.Cmp(MaxSane) > 0 {
			limit = MaxSane
		}
		want := new(big.Int)
		for raw := 1; raw <= 0xffff; raw++ {
			if v := Resolve(uint16(raw)); v.Cmp(limit) <= 0 && v.Cmp(want) > 0 {
				want = v
			}
		}
		got := FreezeCap(b)
		require.NotZero(t, got, b)
		require.Equal(t, want.String(), Resolve(got).String(), "borrows %s: raw %d", b, got)
	}
	// Between two encodings it rounds down (mantissa at most 1023): 123,456,789 -> 123 x 10^6.
	require.Equal(t, "123000000", Resolve(FreezeCap(big.NewInt(123_456_789))).String())
}

// send refuses everything but a listed hub's P1 pause from the guardian key
// and a lowering setCaps through the governor from the cap key.
func TestAllowList(t *testing.T) {
	r := newRig(t, true)
	r.c.borrows[hubA] = big.NewInt(100e6)
	ctx := context.Background()
	other := common.HexToAddress("0xbeef")
	word16 := func(v int64) []byte { return word(big.NewInt(v)) }
	via := func(sig string, args ...[]byte) []byte {
		d := selector(sig)
		for _, a := range args {
			d = append(d, a...)
		}
		return append(d, hubA.Bytes()...)
	}
	h := common.LeftPadBytes(hubA.Bytes(), 32)
	refused := []struct {
		name string
		from Sender
		to   common.Address
		data []byte
	}{
		{"P1 unpause", r.guardian, p1, append(selector("unpause(address)"), h...)},
		{"pause of a non-hub", r.guardian, p1, pauseData(other, 86400)},
		{"pause above maxPause", r.guardian, p1, pauseData(hubA, 86401)},
		{"pause of 0", r.guardian, p1, pauseData(hubA, 0)},
		{"pause from the cap key", r.capsK, p1, pauseData(hubA, 86400)},
		{"pause to another target", r.guardian, other, pauseData(hubA, 86400)},
		{"pause with trailing data", r.guardian, p1, append(pauseData(hubA, 86400), 0)},
		{"setLTV", r.capsK, gov, via("setLTV(address,uint16,uint16,uint32)", common.LeftPadBytes(asset.Bytes(), 32), word16(0), word16(0), word16(0))},
		{"setHookConfig all-ops", r.capsK, gov, via("setHookConfig(address,uint32)", word16(0), word16(4194303))},
		{"setCaps raise", r.capsK, gov, setCaps(6409, 32009, hubA)},
		{"setCaps unchanged", r.capsK, gov, setCaps(6409, 32008, hubA)},
		{"setCaps raw 0 borrow", r.capsK, gov, setCaps(6409, 0, hubA)},
		{"setCaps supply cut", r.capsK, gov, setCaps(6408, 1, hubA)},
		{"setCaps supply raise", r.capsK, gov, setCaps(6410, 1, hubA)},
		{"setCaps of a non-hub", r.capsK, gov, setCaps(6409, 1, other)},
		{"setCaps from the guardian", r.guardian, gov, setCaps(6409, 1, hubA)},
		{"setCaps to the vault directly", r.capsK, hubA, setCaps(6409, 1, hubA)[:68]},
		{"pauseAssets", r.guardian, orcl, append(selector("pauseAssets(address[])"), word16(32)...)},
		{"setKeeper", r.guardian, orcl, append(selector("setKeeper(address)"), h...)},
		{"grantRole", r.guardian, p1, append(append(selector("grantRole(bytes32,address)"), word16(0)...), h...)},
		{"no selector", r.guardian, p1, nil},
	}
	for _, c := range refused {
		_, err := r.s.send(ctx, c.from, c.to, c.data)
		require.ErrorContains(t, err, "refused", c.name)
	}
	require.Empty(t, r.guardian.sent)
	require.Empty(t, r.capsK.sent)

	_, err := r.s.send(ctx, r.guardian, p1, pauseData(hubA, 86400))
	require.NoError(t, err)
	_, err = r.s.send(ctx, r.capsK, gov, setCaps(6409, 1, hubA))
	require.NoError(t, err)
	require.Len(t, r.guardian.sent, 1)
	require.Len(t, r.capsK.sent, 1)
}

// F2 pauses every hub once for maxPause (86400 on C, under 72 h); a second
// F2 while the pause is queued is deduped, and one after it lands sends
// nothing (P1 read first). Every action logs its timing record.
func TestF2PauseIdempotent(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	require.Equal(t, 24*time.Hour, r.s.Duration())
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Freeze(ctx, f2("0x02"))
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	require.Equal(t, pauseData(hubA, 86400), r.guardian.sent[0].data)
	require.Equal(t, pauseData(hubB, 86400), r.guardian.sent[1].data)
	require.Empty(t, r.capsK.sent, "hook is P1: no cap freeze")
	require.Equal(t, 2, strings.Count(r.logs.String(), "deduped"))

	r.c.advance(time.Hour)
	r.s.Freeze(ctx, f2("0x03"))
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	require.Contains(t, r.logs.String(), `"outcome":"already paused until`)
	require.Equal(t, 2, r.pagesOf("D21"))
	require.Zero(t, r.pagesOf("M-87"))
	require.Contains(t, r.s.State().Incidents, hubA)
	require.Regexp(t, `"event":"freeze_timing".*"action":"pause".*"t0_ms":1800000000000,"detected_ms":1800000000000,"decided_ms":[1-9].*"submitted_ms":[1-9].*"included_ms":[1-9].*"tx_hash":"0x82203684`, r.logs.String())

	// 72 h cap when P1 allows longer.
	r.c.maxPause = 7 * 86400
	s, err := New(ctx, Config{P1: p1, Hubs: []common.Address{hubA}}, r.c, r.guardian, nil, func([]monitor.Finding) {}, slog.New(slog.DiscardHandler), time.Now)
	require.NoError(t, err)
	require.Equal(t, MaxPause, s.Duration())
}

// The cap freeze runs only where P1 is not the hook: borrow cap to the
// largest encoding at or below borrows, supply unchanged; nothing when the
// cap is already at or below borrows; a page when no governor is set.
func TestCapFreeze(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.c.hook[hubB] = common.Address{}
	r.c.borrows[hubB] = big.NewInt(123_456_789)
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Step(ctx)
	nb := FreezeCap(big.NewInt(123_456_789))
	require.Equal(t, []sent{{gov, setCaps(6409, nb, hubB)}}, r.capsK.sent)
	require.Equal(t, [2]uint16{6409, nb}, r.c.caps[hubB])
	require.Equal(t, [2]uint16{6409, 32008}, r.c.caps[hubA])
	require.Len(t, r.guardian.sent, 2, "P1 pause on every hub as well")

	r.s.Freeze(ctx, f2("0x02"))
	r.s.Step(ctx)
	require.Len(t, r.capsK.sent, 1, "already at or below borrows")

	// Borrows above the cap: nothing to cut.
	r2 := newRig(t, true)
	r2.c.hook[hubA] = common.Address{}
	r2.c.borrows[hubA] = big.NewInt(600e6)
	r2.s.Freeze(ctx, f2("0x01"))
	r2.s.Step(ctx)
	require.Empty(t, r2.capsK.sent)

	// No governor (instance C): M-87, not retried.
	r3 := newRig(t, false)
	r3.c.hook[hubA] = common.Address{}
	r3.s.Freeze(ctx, f2("0x01"))
	r3.s.Step(ctx)
	r3.s.Step(ctx)
	require.Equal(t, 1, r3.pagesOf("M-87"))
	require.Len(t, r3.guardian.sent, 2)

	// An unreadable hook counts as not P1 (fail closed).
	r4 := newRig(t, true)
	r4.c.borrows[hubA] = big.NewInt(5)
	r4.c.failSel = selector("hookConfig()")
	r4.s.Freeze(ctx, f2("0x01"))
	r4.s.Step(ctx)
	require.Len(t, r4.capsK.sent, 2)
	require.Equal(t, setCaps(6409, FreezeCap(big.NewInt(5)), hubA), r4.capsK.sent[0].data)
}

// Renewal when less than a third remains; none after HubUnpaused (Release),
// and none once P1 reads unpaused after our pause.
func TestRenewal(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	r.c.advance(16 * time.Hour) // 8 h left of 24: not due
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	r.c.advance(time.Hour + time.Second) // under 8 h left: due
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 4)
	require.Equal(t, 4, r.pagesOf("D21"))
	require.Equal(t, monitor.Alert, r.pages[3].Sev, "renewals alert, the first pause pages")
	require.Equal(t, monitor.Page, r.pages[0].Sev)

	r.s.Release(hubA)
	r.c.mu.Lock()
	r.c.until[hubB] = 0 // unpaused, HubUnpaused not yet scanned
	r.c.mu.Unlock()
	r.c.advance(20 * time.Hour)
	r.s.Step(ctx)
	r.c.advance(20 * time.Hour)
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 4)
	require.Empty(t, r.s.State().Incidents)
}

// F1 fallback: nothing before 30 s of chain time; then the asset's hub is
// paused unless the keeper paused the asset; an unknown asset pauses every hub.
func TestF1Fallback(t *testing.T) {
	ctx := context.Background()
	f1 := func(a common.Address, tx string) monitor.Trigger {
		return monitor.Trigger{Kind: monitor.F1Fallback, ID: "M-1", Tx: common.HexToHash(tx), Target: a, BlockTime: time.Unix(1_800_000_000, 0)}
	}
	r := newRig(t, true)
	r.s.Freeze(ctx, f1(asset, "0x01"))
	r.s.Freeze(ctx, f1(asset, "0x01"))
	r.c.advance(29 * time.Second)
	r.s.Step(ctx)
	require.Empty(t, r.guardian.sent)
	require.Len(t, r.s.State().Pending, 1)
	r.c.advance(time.Second)
	r.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubB, 86400)}}, r.guardian.sent)
	require.Contains(t, r.s.State().Incidents, hubB)
	require.Empty(t, r.s.State().Pending)

	r2 := newRig(t, true)
	r2.c.paused[asset] = true
	r2.s.Freeze(ctx, f1(asset, "0x01"))
	r2.c.advance(time.Minute)
	r2.s.Step(ctx)
	require.Empty(t, r2.guardian.sent)
	require.Contains(t, r2.logs.String(), "the keeper paused the asset")

	r3 := newRig(t, true)
	r3.s.Freeze(ctx, f1(common.HexToAddress("0x404"), "0x01"))
	r3.c.advance(time.Minute)
	r3.s.Step(ctx)
	require.Len(t, r3.guardian.sent, 2)
}

// A failing send pages M-87 per attempt, at most Attempts times per job;
// the open incident is retried at the next renewal check.
func TestFailurePages(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.cfg.Hubs, r.s.cfg.Renew = []common.Address{hubA}, time.Hour
	r.guardian.err = errors.New("insufficient funds for gas")
	r.s.Freeze(ctx, f2("0x01"))
	for range 5 {
		r.s.Step(ctx)
	}
	require.Len(t, r.guardian.sent, Attempts)
	require.Equal(t, Attempts, r.pagesOf("M-87"))
	require.Contains(t, r.pages[0].Args, "insufficient funds")
	require.Contains(t, r.pages[Attempts-1].Reason, "given up until the next renewal check")
	r.c.advance(time.Hour)
	r.s.lastRenew = time.Time{}
	r.guardian.err = nil
	r.s.Step(ctx)
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, Attempts+1)
	require.Equal(t, int64(r.c.now.Unix()+86400), r.c.until[hubA])
}

// A restart resumes: the persisted incident is renewed and its cap check re-run.
func TestResume(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.Freeze(ctx, f2("0x01"))
	st := r.s.State()
	require.Len(t, st.Incidents, 2)

	r2 := newRig(t, true)
	r2.c.hook[hubA] = common.Address{}
	r2.c.borrows[hubA] = big.NewInt(7)
	r2.s.Resume(st)
	r2.s.Step(ctx)
	r2.s.Step(ctx)
	require.Len(t, r2.guardian.sent, 2)
	require.Len(t, r2.capsK.sent, 1)
}

func TestCheckKeys(t *testing.T) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	exp, err := monitor.Load(p)
	require.NoError(t, err)
	a, b := common.HexToAddress("0xa"), common.HexToAddress("0xb")
	require.NoError(t, CheckKeys([]common.Address{a, b}, p.ExpectedKeeper, exp.M))
	require.ErrorContains(t, CheckKeys([]common.Address{a, a}, p.ExpectedKeeper, exp.M), "must differ")
	require.ErrorContains(t, CheckKeys([]common.Address{p.ExpectedKeeper}, p.ExpectedKeeper, exp.M), "keeper")
	require.ErrorContains(t, CheckKeys([]common.Address{a, exp.M.Roles.OracleAdmin}, p.ExpectedKeeper, exp.M), "oracle admin")
	other := common.HexToAddress("0xf00")
	require.ErrorContains(t, CheckKeys([]common.Address{a, other}, other, exp.M), "keeper (profile expected_keeper)")

	_, err = New(context.Background(), Config{P1: p1, Governor: &gov}, newChain(), &fakeSender{}, nil, nil, slog.New(slog.DiscardHandler), time.Now)
	require.ErrorContains(t, err, "governor needs a cap key")
}
