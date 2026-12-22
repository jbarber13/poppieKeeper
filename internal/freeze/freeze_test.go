package freeze

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/monitor"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

var (
	p1    = common.HexToAddress("0x24D6feb47CDb9b4f177c0C3c351941dC2c0Bcd11")
	orcl  = common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2")
	gov   = common.HexToAddress("0x6060")
	hubA  = common.HexToAddress("0xa1")
	hubB  = common.HexToAddress("0xb2")
	hubC  = common.HexToAddress("0xc3")
	asset = common.HexToAddress("0xaba5")
	t0    = time.Unix(1_800_000_000, 0).UTC()
)

const ops = 20579 // C's hub hookOps (OP_BORROW among them)

type hookCfg struct {
	target common.Address
	ops    int64
}

// fakeChain models the reads and the contract semantics the service relies
// on: P1 pause extends only (HubGuardianPause.sol), setCaps sets both caps.
// Reads at the head or a receipt's block see the current state; a past
// block (BlockAt) sees its hooks in hist, else its state is missing.
type fakeChain struct {
	mu       sync.Mutex
	now      time.Time
	maxPause int64
	until    map[common.Address]int64
	hook     map[common.Address]hookCfg
	hist     map[common.Hash]map[common.Address]hookCfg
	caps     map[common.Address][2]uint16
	borrows  map[common.Address]*big.Int
	paused   map[common.Address]bool
	roles    map[[3]common.Hash]bool // (contract, role, account)
	keeper   common.Address
	admin    common.Address
	missing  map[common.Hash]int // reads at this hash fail this many times
	readErr  error
	failSel  []byte // reads of this selector fail
	blockAts int
	onCall   func(sel []byte)                         // called before each read, outside the lock
	landed   map[common.Hash]map[common.Address]int64 // P1 paused-until at a receipt's block
}

func newChain() *fakeChain {
	p := hookCfg{p1, ops}
	return &fakeChain{now: t0, maxPause: 86400, until: map[common.Address]int64{},
		hook: map[common.Address]hookCfg{hubA: p, hubB: p, hubC: p}, hist: map[common.Hash]map[common.Address]hookCfg{},
		caps:    map[common.Address][2]uint16{hubA: {6409, 32008}, hubB: {6409, 32008}, hubC: {6409, 32008}},
		borrows: map[common.Address]*big.Int{hubA: big.NewInt(0), hubB: big.NewInt(0), hubC: big.NewInt(0)}, paused: map[common.Address]bool{},
		roles: map[[3]common.Hash]bool{}, keeper: common.HexToAddress("0x4ee"), admin: common.HexToAddress("0xad"), missing: map[common.Hash]int{},
		landed: map[common.Hash]map[common.Address]int64{}}
}

func blockHash(n uint64) common.Hash {
	h := common.BigToHash(new(big.Int).SetUint64(n))
	h[0] = 0xb1
	return h
}

func (c *fakeChain) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func (c *fakeChain) set(f func()) { c.mu.Lock(); f(); c.mu.Unlock() }

func roleKey(on common.Address, role common.Hash, k common.Address) [3]common.Hash {
	return [3]common.Hash{common.BytesToHash(on.Bytes()), role, common.BytesToHash(k.Bytes())}
}

func (c *fakeChain) grant(on common.Address, role common.Hash, k common.Address) {
	c.roles[roleKey(on, role, k)] = true
}

func (c *fakeChain) revoke(on common.Address, role common.Hash, k common.Address) {
	delete(c.roles, roleKey(on, role, k))
}

func (c *fakeChain) Head(context.Context) (issuer.Block, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return issuer.Block{Number: uint64(c.now.Unix()), Hash: common.BigToHash(big.NewInt(c.now.Unix())), Time: c.now}, c.readErr
}

func (c *fakeChain) BlockAt(_ context.Context, n uint64) (issuer.Block, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blockAts++
	return issuer.Block{Number: n, Hash: blockHash(n)}, c.readErr
}

func (c *fakeChain) CallAt(_ context.Context, msg ethereum.CallMsg, at common.Hash) ([]byte, error) {
	sel, to := msg.Data[:4], *msg.To
	if c.onCall != nil {
		c.onCall(sel)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return nil, c.readErr
	}
	if bytes.Equal(sel, c.failSel) {
		return nil, errors.New("fake: read failed")
	}
	if c.missing[at] > 0 {
		c.missing[at]--
		return nil, errors.New("fake: header not found")
	}
	hooks := c.hook
	if at[0] == 0xb1 {
		if hooks = c.hist[at]; hooks == nil {
			return nil, errors.New("fake: missing trie node (not an archive)")
		}
	}
	arg := func(i int) common.Hash { return common.BytesToHash(msg.Data[4+32*i : 36+32*i]) }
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
		until := c.until
		if l, ok := c.landed[at]; ok {
			until = l
		}
		return w(i(1), i(0), i(0), i(3600), i(until[common.BytesToAddress(arg(0).Bytes())]), i(0), i(1e7), i(0), i(0)), nil
	case to == orcl && bytes.Equal(sel, selector("getAssetConfig(address)")):
		p := int64(0)
		if c.paused[common.BytesToAddress(arg(0).Bytes())] {
			p = 1
		}
		return w(i(0), i(p), i(0), i(0)), nil
	case to == orcl && bytes.Equal(sel, selector("keeper()")):
		return common.LeftPadBytes(c.keeper.Bytes(), 32), nil
	case to == orcl && bytes.Equal(sel, selector("admin()")):
		return common.LeftPadBytes(c.admin.Bytes(), 32), nil
	case bytes.Equal(sel, selector("hasRole(bytes32,address)")):
		if c.roles[[3]common.Hash{common.BytesToHash(to.Bytes()), arg(0), arg(1)}] {
			return w(i(1)), nil
		}
		return w(i(0)), nil
	case bytes.Equal(sel, selector("hookConfig()")):
		return append(common.LeftPadBytes(hooks[to].target.Bytes(), 32), w(i(hooks[to].ops))...), nil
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

// fakeSender applies what it sends to the fake chain. hook runs first
// (another instance acting); block holds the receipt (the tx has landed)
// until closed.
type fakeSender struct {
	mu     sync.Mutex
	addr   common.Address
	c      *fakeChain
	sent   []sent
	err    error
	hook   func()
	block  chan struct{}
	panics int
	lag    int // reads at the receipt's block fail this many times
}

func (s *fakeSender) Address() common.Address { return s.addr }

func (s *fakeSender) Submit(_ context.Context, call chain.Call) (*chain.Receipt, error) {
	s.mu.Lock()
	s.sent = append(s.sent, sent{call.To, call.Data})
	hook, block, err := s.hook, s.block, s.err
	if s.panics > 0 {
		s.panics--
		s.mu.Unlock()
		panic("fake: sender bug")
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		if block != nil {
			<-block
		}
		return nil, err
	}
	r := s.land(call.Data)
	if block != nil {
		<-block
	}
	return r, nil
}

func (s *fakeSender) land(d []byte) *chain.Receipt {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	switch {
	case bytes.Equal(d[:4], selPause):
		hub := common.BytesToAddress(d[4:36])
		if u := s.c.now.Unix() + new(big.Int).SetBytes(d[36:68]).Int64(); u > s.c.until[hub] {
			s.c.until[hub] = u
		}
	case bytes.Equal(d[:4], selSetCaps):
		s.c.caps[common.BytesToAddress(d[68:])] = [2]uint16{uint16(new(big.Int).SetBytes(d[4:36]).Uint64()), uint16(new(big.Int).SetBytes(d[36:68]).Uint64())}
	}
	h := crypto.Keccak256Hash(slices.Concat(d, big.NewInt(s.c.now.UnixNano()).Bytes()))
	bh := crypto.Keccak256Hash(h[:])
	s.c.missing[bh] = s.lag
	s.c.landed[bh] = maps.Clone(s.c.until)
	return &chain.Receipt{Hash: h, Block: 1, BlockHash: bh}
}

func (s *fakeSender) sends() []sent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sent(nil), s.sent...)
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *syncBuf) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

type rig struct {
	c               *fakeChain
	s               *Service
	guardian, capsK *fakeSender
	mu              sync.Mutex
	pages           []monitor.Finding
	logs            *syncBuf
}

func build(t *testing.T, governor bool, setup func(*rig, *Config)) (*rig, error) {
	c := newChain()
	r := &rig{c: c, guardian: &fakeSender{addr: common.HexToAddress("0x9a"), c: c}, capsK: &fakeSender{addr: common.HexToAddress("0xca"), c: c}, logs: &syncBuf{}}
	c.grant(p1, crypto.Keccak256Hash([]byte("GUARDIAN_ROLE")), r.guardian.addr)
	c.grant(gov, capsRole, r.capsK.addr)
	cfg := Config{P1: p1, Oracle: orcl, Hubs: []common.Address{hubA, hubB}, HookOps: map[common.Address]uint32{hubA: ops, hubB: ops, hubC: ops},
		HubsOf: map[common.Address][]common.Address{asset: {hubB}}, Renew: time.Nanosecond}
	var caps Sender
	if governor {
		cfg.Governor, caps = &gov, r.capsK
	}
	if setup != nil {
		setup(r, &cfg)
	}
	var err error
	r.s, err = New(context.Background(), cfg, c, r.guardian, caps, func(fs []monitor.Finding) { r.mu.Lock(); r.pages = append(r.pages, fs...); r.mu.Unlock() },
		slog.New(slog.NewJSONHandler(r.logs, nil)), func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now })
	if r.s != nil {
		r.s.retry = time.Millisecond
	}
	return r, err
}

func newRig(t *testing.T, governor bool) *rig {
	r, err := build(t, governor, nil)
	require.NoError(t, err)
	return r
}

func (r *rig) pagesOf(id string) []monitor.Finding {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []monitor.Finding
	for _, p := range r.pages {
		if p.ID == id {
			out = append(out, p)
		}
	}
	return out
}

func f2(tx string) monitor.Trigger {
	return monitor.Trigger{Kind: monitor.F2, ID: "M-9", Tx: common.HexToHash(tx), Block: 7, BlockTime: t0}
}

func f1(a common.Address, tx string) monitor.Trigger {
	return monitor.Trigger{Kind: monitor.F1Fallback, ID: "M-1", Tx: common.HexToHash(tx), Target: a, BlockTime: t0}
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
// F2 while the actions are queued is deduped (pause and cap check alike),
// and one after the pause lands sends nothing (P1 read first). Every action
// logs its timing record.
func TestF2PauseIdempotent(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	require.Equal(t, 24*time.Hour, r.s.Duration())
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Freeze(ctx, f2("0x02"))
	r.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubA, 86400)}, {p1, pauseData(hubB, 86400)}}, r.guardian.sent)
	require.Empty(t, r.capsK.sent, "hook is P1: no cap freeze")
	require.Equal(t, 2, strings.Count(r.logs.String(), "deduped: a pause"))
	require.Equal(t, 2, strings.Count(r.logs.String(), "deduped: a caps"))
	require.Equal(t, 2, strings.Count(r.logs.String(), "hook is P1: no cap freeze"))

	r.c.advance(time.Hour)
	r.s.Freeze(ctx, f2("0x03"))
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	require.Contains(t, r.logs.String(), `"outcome":"already paused until`)
	require.Len(t, r.pagesOf("D21"), 2)
	require.Empty(t, r.pagesOf("M-87"))
	require.Equal(t, []common.Hash{common.HexToHash("0x01"), common.HexToHash("0x02"), common.HexToHash("0x03")}, r.s.State().Incidents[hubA].Triggers)
	require.Regexp(t, `"event":"freeze_timing".*"action":"pause".*"t0_ms":1800000000000,"detected_ms":1800000000000,"decided_ms":[1-9].*"submitted_ms":[1-9].*"included_ms":[1-9].*"tx_hash":"0x[1-9a-f]`, r.logs.String())

	// 72 h cap when P1 allows longer.
	r.c.maxPause = 7 * 86400
	s, err := New(ctx, Config{P1: p1, Oracle: orcl, Hubs: []common.Address{hubA}}, r.c, r.guardian, nil, func([]monitor.Finding) {}, slog.New(slog.DiscardHandler), time.Now)
	require.NoError(t, err)
	require.Equal(t, MaxPause, s.Duration())
}

// The cap freeze runs unless P1 protects the hub: P1 is its hook with the
// manifest's ops (borrow among them), at the head and at the trigger block.
// It cuts the borrow cap to the largest encoding at or below borrows,
// supply unchanged; nothing when the cap is already at or below borrows.
func TestCapFreeze(t *testing.T) {
	ctx := context.Background()
	nb := FreezeCap(big.NewInt(123_456_789))
	trig := f2("0x01")
	for _, c := range []struct {
		name        string
		head, trig  *hookCfg // nil: P1 with the manifest's ops; trig nil: as the head
		archive     bool
		cut         bool
		blockAtRead bool
	}{
		{name: "P1 with the manifest's ops", archive: true, blockAtRead: true},
		{name: "no hook", head: &hookCfg{}, cut: true},
		{name: "P1 with no ops (M-40)", head: &hookCfg{p1, 0}, cut: true},
		{name: "P1 without OP_BORROW", head: &hookCfg{p1, ops &^ opBorrow}, cut: true},
		{name: "P1 with other ops than the manifest's", head: &hookCfg{p1, ops | 128}, cut: true},
		{name: "not P1 at the trigger block", trig: &hookCfg{}, archive: true, cut: true, blockAtRead: true},
		{name: "trigger block state missing: the head decides", blockAtRead: true},
	} {
		r := newRig(t, true)
		r.s.cfg.Hubs = []common.Address{hubB}
		r.c.borrows[hubB] = big.NewInt(123_456_789)
		if c.head != nil {
			r.c.hook[hubB] = *c.head
		}
		if c.archive {
			h := r.c.hook[hubB]
			if c.trig != nil {
				h = *c.trig
			}
			r.c.hist[blockHash(trig.Block)] = map[common.Address]hookCfg{hubB: h}
		}
		r.s.Freeze(ctx, trig)
		r.s.Step(ctx)
		require.Equal(t, c.blockAtRead, r.c.blockAts > 0, c.name)
		require.Empty(t, r.pagesOf("M-87"), c.name)
		if !c.cut {
			require.Empty(t, r.capsK.sent, c.name)
			continue
		}
		require.Equal(t, []sent{{gov, setCaps(6409, nb, hubB)}}, r.capsK.sent, c.name)
		require.Equal(t, [2]uint16{6409, nb}, r.c.caps[hubB], c.name)
		require.Len(t, r.guardian.sent, 1, "P1 pause as well: %s", c.name)
		r.s.Freeze(ctx, f2("0x02"))
		r.s.Step(ctx)
		require.Len(t, r.capsK.sent, 1, "already at or below borrows: %s", c.name)
	}

	// Borrows above the cap: nothing to cut.
	r2 := newRig(t, true)
	r2.c.hook[hubA] = hookCfg{}
	r2.c.borrows[hubA] = big.NewInt(600e6)
	r2.s.Freeze(ctx, f2("0x01"))
	r2.s.Step(ctx)
	require.Empty(t, r2.capsK.sent)

	// No governor (instance C): M-87, not retried.
	r3 := newRig(t, false)
	r3.c.hook[hubA] = hookCfg{}
	r3.s.Freeze(ctx, f2("0x01"))
	r3.s.Step(ctx)
	r3.s.Step(ctx)
	require.Len(t, r3.pagesOf("M-87"), 1)
	require.Len(t, r3.guardian.sent, 2)

	// An unreadable hook at the head counts as not P1 (fail closed).
	r4 := newRig(t, true)
	r4.c.borrows[hubA] = big.NewInt(5)
	r4.c.failSel = selector("hookConfig()")
	r4.s.Freeze(ctx, f2("0x01"))
	r4.s.Step(ctx)
	require.Len(t, r4.capsK.sent, 2)
	require.Equal(t, setCaps(6409, FreezeCap(big.NewInt(5)), hubA), r4.capsK.sent[0].data)
}

// Two instances race: the other cuts first, ours reverts; the caps read at
// or below borrows with the supply unchanged count as success.
func TestCapRace(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.cfg.Hubs = []common.Address{hubA}
	r.c.hook[hubA] = hookCfg{}
	r.c.borrows[hubA] = big.NewInt(100e6)
	r.capsK.hook = func() { r.c.set(func() { r.c.caps[hubA] = [2]uint16{6409, FreezeCap(big.NewInt(100e6))} }) }
	r.capsK.err = errors.New("execution reverted")
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Step(ctx)
	r.s.Step(ctx)
	require.Len(t, r.capsK.sent, 1)
	require.Empty(t, r.pagesOf("M-87"))
	require.Contains(t, r.logs.String(), "cut by another instance")

	// A revert with the cap still above the borrows is a failure.
	r2 := newRig(t, true)
	r2.s.cfg.Hubs = []common.Address{hubA}
	r2.c.hook[hubA] = hookCfg{}
	r2.c.borrows[hubA] = big.NewInt(100e6)
	r2.capsK.err = errors.New("execution reverted")
	r2.s.Freeze(ctx, f2("0x01"))
	r2.s.Step(ctx)
	require.Len(t, r2.pagesOf("M-87"), 1)
}

// Renewal when less than a third remains, and of a pause that expired while
// the incident is open; none after HubUnpaused (Release), even for a pause
// already read and about to be sent, and none once P1 reads unpaused after
// our pause. Release returns the triggers the incident absorbed.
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
	d21 := r.pagesOf("D21")
	require.Len(t, d21, 4)
	require.Equal(t, monitor.Alert, d21[3].Sev, "renewals alert, the first pause pages")
	require.Equal(t, monitor.Page, d21[0].Sev)

	r.c.advance(30 * time.Hour) // expired, incident open: paused again
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 6)
	require.Equal(t, r.c.now.Unix()+86400, r.c.until[hubA])

	require.Equal(t, []common.Hash{common.HexToHash("0x01")}, r.s.Release(hubA))
	r.c.set(func() { r.c.until[hubB] = 0 }) // unpaused, HubUnpaused not yet scanned
	r.c.advance(20 * time.Hour)
	r.s.Step(ctx)
	r.c.advance(20 * time.Hour)
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 6)
	require.Empty(t, r.s.State().Incidents)
	require.Equal(t, map[common.Address]time.Time{hubA: t0.Add(47*time.Hour + time.Second), hubB: t0.Add(67*time.Hour + time.Second)}, r.s.State().Closed, "when each closed (M-60)")

	// HubUnpaused scanned while hubA's pause is past its P1 read: not sent.
	r2 := newRig(t, true)
	r2.s.lastRenew, r2.s.cfg.Renew = r2.c.now, time.Hour
	once := sync.Once{}
	r2.c.onCall = func(sel []byte) {
		if bytes.Equal(sel, selector("cfg(address)")) {
			once.Do(func() { r2.s.Release(hubA) })
		}
	}
	r2.s.Freeze(ctx, f2("0x01"))
	r2.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubB, 86400)}}, r2.guardian.sent)
	require.Contains(t, r2.logs.String(), "dropped: the incident closed")
	require.NotContains(t, r2.s.State().Incidents, hubA)
}

// A pause still waiting for its receipt when a person unpauses and a new
// trigger arrives neither absorbs nor closes the new incident: the new
// incident gets its own pause (finding-inflight-dedup.md).
func TestStaleInflightPause(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.cfg.Hubs = []common.Address{hubA}
	r.guardian.block = make(chan struct{})
	r.s.Freeze(ctx, f2("0x01"))
	done := make(chan struct{})
	go func() { r.s.Step(ctx); close(done) }()
	require.Eventually(t, func() bool { return len(r.guardian.sends()) == 1 }, 5*time.Second, time.Millisecond)

	r.c.set(func() { r.c.until[hubA] = 0 }) // R15 unpause, seen as HubUnpaused
	r.s.Release(hubA)
	r.c.advance(time.Second)
	r.s.Freeze(ctx, f2("0x02"))
	close(r.guardian.block)
	<-done
	r.c.advance(time.Second)
	r.s.Step(ctx)
	r.c.advance(time.Second)
	r.s.Step(ctx)
	require.NotZero(t, r.c.until[hubA], "the new incident's pause")
	require.Len(t, r.guardian.sends(), 2)
	require.Regexp(t, `"trigger_tx":"`+common.HexToHash("0x02").Hex()+`".*"outcome":"paused until`, r.logs.String(), "sent for the trigger, not a later renewal")
	require.Equal(t, []common.Hash{common.HexToHash("0x02")}, r.s.State().Incidents[hubA].Triggers)
}

// F1 fallback: nothing before 30 s of chain time; then the asset's hubs are
// paused unless the keeper paused the asset; an unknown asset pauses every hub.
func TestF1Fallback(t *testing.T) {
	ctx := context.Background()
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

	// An asset listed on two of three hubs pauses those two.
	r4, err := build(t, true, func(_ *rig, c *Config) {
		c.Hubs, c.HubsOf = []common.Address{hubA, hubB, hubC}, map[common.Address][]common.Address{asset: {hubA, hubC}}
	})
	require.NoError(t, err)
	r4.s.Freeze(ctx, f1(asset, "0x01"))
	r4.c.advance(time.Minute)
	r4.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubA, 86400)}, {p1, pauseData(hubC, 86400)}}, r4.guardian.sent)
}

// ConfigOf lists every hub holding an asset (F1 fallback), the manifest's
// hook ops, and the forbidden keys (keepers, standby keeper, oracle admin).
func TestConfigOf(t *testing.T) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	exp, err := monitor.Load(p)
	require.NoError(t, err)
	standby := common.HexToAddress("0x5b")
	p.StandbyKeepers = []common.Address{standby}
	h := exp.M.Hubs[0]
	second := h
	second.Address = hubC
	exp.M.Hubs = append(exp.M.Hubs, second)
	cfg := ConfigOf(exp, p.ExpectedKeeper)
	col := h.Collateral[0]
	require.Equal(t, []common.Address{h.Address, hubC}, cfg.HubsOf[col.Asset])
	require.Equal(t, []common.Address{h.Address, hubC}, cfg.HubsOf[col.Escrow])
	require.Equal(t, h.HookOps, cfg.HookOps[h.Address])
	require.NotZero(t, h.HookOps&opBorrow)
	require.Subset(t, slices.Collect(maps.Values(cfg.Forbidden)), []common.Address{p.ExpectedKeeper, exp.M.Roles.OracleKeeper, exp.M.Roles.OracleAdmin, standby})
}

// A failing action pages M-87 once, then once per monitor.Reminder while it
// keeps failing (each renewal check retries it), and pages its recovery.
func TestFailureReminder(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.cfg.Hubs, r.s.cfg.Renew = []common.Address{hubA}, time.Hour
	r.guardian.err = errors.New("insufficient funds for gas")
	r.s.Freeze(ctx, f2("0x01"))
	for range 5 {
		r.s.Step(ctx)
	}
	require.Len(t, r.guardian.sent, Attempts)
	require.Len(t, r.pagesOf("M-87"), 1)
	require.Contains(t, r.pagesOf("M-87")[0].Args, "insufficient funds")
	for range 23 { // a renewal check an hour: retried, not paged
		r.c.advance(time.Hour)
		for range Attempts {
			r.s.Step(ctx)
		}
	}
	require.Len(t, r.guardian.sent, 24*Attempts)
	require.Len(t, r.pagesOf("M-87"), 1)
	r.c.advance(time.Hour)
	r.s.Step(ctx)
	require.Len(t, r.pagesOf("M-87"), 2, "reminder after a day")
	require.Contains(t, r.logs.String(), "given up until the next renewal check")

	r.guardian.err = nil
	r.c.advance(time.Hour)
	for range Attempts {
		r.s.Step(ctx)
	}
	m87 := r.pagesOf("M-87")
	require.Len(t, m87, 3)
	require.Equal(t, "pause recovered", m87[2].Event)
	require.Equal(t, r.c.now.Unix()+86400, r.c.until[hubA])
}

// A due F1 fallback or renewal check held by an unreadable head pages M-87
// after HeadWait, and its recovery once the head reads again.
func TestHeadBlocked(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, true)
	r.s.Freeze(ctx, f1(asset, "0x01"))
	r.c.advance(F1Wait)
	r.c.readErr = errors.New("all endpoints down")
	r.s.Step(ctx)
	require.Empty(t, r.pagesOf("M-87"))
	r.c.advance(HeadWait + time.Second)
	r.s.Step(ctx)
	r.s.Step(ctx)
	require.Len(t, r.pagesOf("M-87"), 1)
	require.Contains(t, r.pagesOf("M-87")[0].Reason, "F1 fallback check")
	r.c.readErr = nil
	r.s.Step(ctx)
	require.Len(t, r.pagesOf("M-87"), 2)
	require.Equal(t, []sent{{p1, pauseData(hubB, 86400)}}, r.guardian.sent)

	r2 := newRig(t, true)
	r2.s.cfg.Renew = time.Minute
	r2.s.Freeze(ctx, f2("0x01"))
	r2.s.Step(ctx)
	r2.c.advance(17 * time.Hour)
	r2.c.readErr = errors.New("all endpoints down")
	r2.s.Step(ctx)
	r2.c.advance(HeadWait + time.Second)
	r2.s.Step(ctx)
	require.Len(t, r2.pagesOf("M-87"), 1)
	require.Contains(t, r2.pagesOf("M-87")[0].Reason, "renewal check")
}

// A restart resumes from the stored state (JSON round trip): an incident
// near its end is renewed (an alert, trigger "renewal", not a first-pause
// page), one unpaused during the downtime closes with nothing sent, a
// pending F1 check fires, and the cap check re-runs from the head only.
func TestResume(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, true)
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Step(ctx)
	late := f1(asset, "0x02")
	late.BlockTime = t0.Add(23 * time.Hour)
	r.s.Freeze(ctx, late)
	st := r.s.State()
	require.Len(t, st.Incidents, 2)
	require.Len(t, st.Pending, 1)

	store := monitor.OpenStore(t.TempDir(), "arbitrum-c")
	saved, err := store.Init(state.Cursor{Number: 9}, "op", "test", time.Now())
	require.NoError(t, err)
	saved.Freeze = st
	require.NoError(t, store.Save(saved, time.Now()))
	loaded, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, st, loaded.Freeze)

	r2 := newRig(t, true)
	r2.c.advance(23 * time.Hour)
	r2.c.until[hubA] = r.c.until[hubA]
	r2.c.hook[hubB] = hookCfg{}
	r2.c.borrows[hubB] = big.NewInt(7)
	r2.s.Resume(loaded.Freeze)
	r2.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubA, 86400)}}, r2.guardian.sent)
	require.NotContains(t, r2.s.State().Incidents, hubB, "unpaused during the downtime")
	d21 := r2.pagesOf("D21")
	require.Equal(t, monitor.Alert, d21[0].Sev)
	require.Contains(t, d21[0].Reason, "trigger renewal")
	require.Equal(t, []sent{{gov, setCaps(6409, FreezeCap(big.NewInt(7)), hubB)}}, r2.capsK.sent)
	require.Zero(t, r2.c.blockAts, "resumed: no read at the trigger block")

	r2.c.advance(F1Wait)
	r2.s.Step(ctx)
	require.Equal(t, []sent{{p1, pauseData(hubA, 86400)}, {p1, pauseData(hubB, 86400)}}, r2.guardian.sent)
	d21 = r2.pagesOf("D21")
	require.Equal(t, "P1 pause", d21[len(d21)-1].Event)
	require.Contains(t, d21[len(d21)-1].Reason, "trigger M-1")
}

// Pauses never wait behind a cap send (one worker per key), and Freeze
// returns while a send blocks.
func TestWorkers(t *testing.T) {
	r := newRig(t, true)
	r.s.cfg.Tick = time.Millisecond
	r.c.hook[hubA] = hookCfg{}
	r.c.borrows[hubA] = big.NewInt(5)
	r.capsK.block = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.s.Run(ctx); close(done) }()
	r.s.Freeze(ctx, f2("0x01"))
	require.Eventually(t, func() bool { return len(r.guardian.sends()) == 2 && len(r.capsK.sends()) == 1 }, 5*time.Second, time.Millisecond)

	r.guardian.mu.Lock()
	r.guardian.block = make(chan struct{})
	r.guardian.mu.Unlock()
	r.c.advance(17 * time.Hour)
	require.Eventually(t, func() bool { return len(r.guardian.sends()) == 3 }, 5*time.Second, time.Millisecond)
	returned := make(chan struct{})
	go func() { r.s.Freeze(ctx, f2("0x02")); r.s.State(); r.s.Release(hubB); close(returned) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Freeze blocked behind a send")
	}
	close(r.capsK.block)
	close(r.guardian.block)
	cancel()
	<-done
}

// A panic in an action or a check pages M-87 and the service keeps running.
func TestPanic(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.s.cfg.Hubs = []common.Address{hubA}
	r.guardian.panics = 1
	r.s.Freeze(ctx, f2("0x01"))
	require.NotPanics(t, func() { r.s.Step(ctx) })
	require.Contains(t, r.pagesOf("M-87")[0].Args, "panic: fake: sender bug")
	r.s.Step(ctx)
	require.Len(t, r.guardian.sent, 2)
	require.Equal(t, r.c.now.Unix()+86400, r.c.until[hubA])

	r.c.onCall = func(sel []byte) {
		if bytes.Equal(sel, selector("getAssetConfig(address)")) {
			panic("fake: read bug")
		}
	}
	r.s.Freeze(ctx, f1(asset, "0x02"))
	r.c.advance(time.Minute)
	require.NotPanics(t, func() { r.s.Step(ctx) })
	require.Contains(t, r.pagesOf("M-87")[2].Args, "panic: fake: read bug")
}

// A provider that has not yet the receipt's block: the post-send read is
// retried briefly, not paged.
func TestReceiptLag(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	r.guardian.lag = receiptReads - 1
	r.s.Freeze(ctx, f2("0x01"))
	r.s.Step(ctx)
	require.Empty(t, r.pagesOf("M-87"))
	require.Len(t, r.pagesOf("D21"), 2)

	r.guardian.lag = receiptReads
	r.c.advance(17 * time.Hour)
	r.s.Step(ctx)
	require.Len(t, r.pagesOf("M-87"), 2, "bounded: a block that never appears fails")
}

// A freeze key without the role its action needs pages M-87 at start and
// when the role is lost later, once while it lasts, and its recovery; the
// service starts and keeps running either way. An unreadable role is no page.
func TestMissingRole(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		on   common.Address
		role common.Hash
		key  common.Address
	}{
		{"P1 GUARDIAN_ROLE", p1, crypto.Keccak256Hash([]byte("GUARDIAN_ROLE")), common.HexToAddress("0x9a")},
		{"governor CAPS_EMERGENCY_ROLE", gov, capsRole, common.HexToAddress("0xca")},
	} {
		r, err := build(t, true, func(r *rig, _ *Config) { r.c.revoke(c.on, c.role, c.key) })
		require.NoError(t, err, c.name)
		m87 := r.pagesOf("M-87")
		require.Len(t, m87, 1, c.name)
		require.Equal(t, monitor.Page, m87[0].Sev)
		require.Contains(t, m87[0].Args, c.key.Hex()+" does not hold "+c.name)

		r.c.advance(time.Minute)
		r.s.Step(ctx)
		require.Len(t, r.pagesOf("M-87"), 1, "paged once: %s", c.name)
		r.c.set(func() { r.c.grant(c.on, c.role, c.key) })
		r.c.advance(time.Minute)
		r.s.Step(ctx)
		require.Len(t, r.pagesOf("M-87"), 2, c.name)
		require.Contains(t, r.pagesOf("M-87")[1].Event, "recovered")

		r.c.set(func() { r.c.revoke(c.on, c.role, c.key); r.c.failSel = selector("hasRole(bytes32,address)") })
		r.c.advance(time.Minute)
		r.s.Step(ctx)
		require.Len(t, r.pagesOf("M-87"), 2, "unreadable: %s", c.name)
		r.c.set(func() { r.c.failSel = nil })
		r.c.advance(time.Minute)
		r.s.Step(ctx)
		require.Len(t, r.pagesOf("M-87"), 3, "lost while running: %s", c.name)
	}
}

// New refuses freeze keys that are equal, a keeper (profile, manifest,
// standby, live keeper()), an oracle admin (manifest, live admin()), or
// that hold a loosening role on P1 or the governor; the guardian key also
// no CAPS_EMERGENCY_ROLE. Without a governor only P1 is read.
func TestCheckKeys(t *testing.T) {
	g, k := common.HexToAddress("0x9a"), common.HexToAddress("0xca")
	b32 := func(sig string) common.Hash { return common.BytesToHash(common.RightPadBytes(selector(sig), 32)) }
	role := func(n string) common.Hash { return crypto.Keccak256Hash([]byte(n)) }
	for _, c := range []struct {
		name     string
		governor bool
		setup    func(*rig, *Config)
		err      string
	}{
		{"valid", true, nil, ""},
		{"valid: cap key with P1 GUARDIAN_ROLE as well", true, func(r *rig, _ *Config) { r.c.grant(p1, role("GUARDIAN_ROLE"), k) }, ""},
		{"equal keys", true, func(r *rig, _ *Config) { r.capsK.addr = g }, "must differ"},
		{"forbidden (profile keeper)", true, func(_ *rig, c *Config) { c.Forbidden = map[string]common.Address{"keeper": k} }, "is the keeper"},
		{"live oracle keeper()", true, func(r *rig, _ *Config) { r.c.keeper = g }, "oracle keeper()"},
		{"live oracle admin()", true, func(r *rig, _ *Config) { r.c.admin = k }, "oracle admin()"},
		{"P1 DEFAULT_ADMIN_ROLE", true, func(r *rig, _ *Config) { r.c.grant(p1, common.Hash{}, g) }, "P1 DEFAULT_ADMIN_ROLE"},
		{"P1 DEFAULT_ADMIN_ROLE, no governor", false, func(r *rig, _ *Config) { r.c.grant(p1, common.Hash{}, g) }, "P1 DEFAULT_ADMIN_ROLE"},
		{"governor DEFAULT_ADMIN_ROLE", true, func(r *rig, _ *Config) { r.c.grant(gov, common.Hash{}, k) }, "governor DEFAULT_ADMIN_ROLE"},
		{"LTV_EMERGENCY_ROLE", true, func(r *rig, _ *Config) { r.c.grant(gov, role("LTV_EMERGENCY_ROLE"), k) }, "LTV_EMERGENCY_ROLE"},
		{"HOOK_EMERGENCY_ROLE", true, func(r *rig, _ *Config) { r.c.grant(gov, role("HOOK_EMERGENCY_ROLE"), g) }, "HOOK_EMERGENCY_ROLE"},
		{"wildcard", true, func(r *rig, _ *Config) { r.c.grant(gov, common.MaxHash, k) }, "WILD_CARD"},
		{"setHookConfig selector", true, func(r *rig, _ *Config) { r.c.grant(gov, b32("setHookConfig(address,uint32)"), k) }, "setHookConfig"},
		{"guardian with CAPS_EMERGENCY_ROLE", true, func(r *rig, _ *Config) { r.c.grant(gov, capsRole, g) }, "CAPS_EMERGENCY_ROLE"},
	} {
		_, err := build(t, c.governor, c.setup)
		if c.err == "" {
			require.NoError(t, err, c.name)
		} else {
			require.ErrorContains(t, err, c.err, c.name)
		}
	}
	_, err := New(context.Background(), Config{P1: p1, Governor: &gov}, newChain(), &fakeSender{}, nil, nil, slog.New(slog.DiscardHandler), time.Now)
	require.ErrorContains(t, err, "governor needs a cap key")
}
