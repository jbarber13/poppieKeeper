// Package reality is the Reality (Bitget) rToken issuer. The rToken is the
// oracle base: price = equity x uiMultiplier() / 1e18 (RE-1). Every
// multiplier step must match one executed registry action and one calendar
// entry, and is priced only once the equity source is on the same side of
// the split (RE-2, RE-4, RE-5). Beacon upgrades and registry replacements
// halt names until an operator clears them (RE-7, RE-2).
package reality

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// Name is the profile issuer name.
const Name = profile.IssuerReality

// TripUndecodable is the trip kind for a watched log that does not decode.
const TripUndecodable = "undecodable_log"

// Issuer prices Reality rTokens.
type Issuer struct {
	dep    profile.Reality
	cfg    Config
	tokens map[common.Address]string // token -> label
}

// New builds the issuer for the profile's Reality assets.
func New(p *profile.Profile) *Issuer {
	x := &Issuer{dep: p.Reality, cfg: ConfigFrom(p.Reality), tokens: map[common.Address]string{}}
	for _, a := range p.Assets {
		if a.Issuer == Name {
			x.tokens[a.Address] = a.Label
		}
	}
	return x
}

func (x *Issuer) Name() string { return Name }

// Filter is the registry, the beacon and every listed token.
func (x *Issuer) Filter() issuer.Filter {
	f := issuer.Filter{
		Addresses: []common.Address{x.dep.Registry, x.dep.Beacon},
		Topics: []common.Hash{TopicActionUpdated, TopicActionExecuted, TopicActionCancelled, TopicRegistryReplaced,
			TopicUpgraded, TopicDelisted, TopicRelisted, TopicExpirationDurationUpdated},
	}
	for t := range x.tokens {
		f.Addresses = append(f.Addresses, t)
	}
	return f
}

// Apply folds logs after the follower cursor, up to to, into the book in
// chain order, counting each event only from the contract that emits it. A
// watched log that does not decode trips every Reality name. The caller
// advances the cursor (issuer.Registry.Apply).
func (x *Issuer) Apply(st *state.State, logs []types.Log, to issuer.Block) []issuer.Alert {
	b := BookOf(st)
	b.init()
	logs = slices.Clone(logs)
	slices.SortStableFunc(logs, func(a, b types.Log) int {
		if c := cmp.Compare(a.BlockNumber, b.BlockNumber); c != 0 {
			return c
		}
		return cmp.Compare(a.Index, b.Index)
	})
	var evs []Event
	var out []issuer.Alert
	for _, l := range logs {
		if l.Removed || l.BlockNumber <= st.Follower.Number || l.BlockNumber > to.Number || (*state.RealityBook)(b).Applied(l.TxHash, l.Index) {
			continue
		}
		ev, ok, err := Decode(l)
		if !ok {
			continue
		}
		if !x.emits(ev.Type, l.Address) {
			continue
		}
		if err != nil {
			t := Trip{Kind: TripUndecodable, Block: l.BlockNumber, Tx: l.TxHash, Detail: err.Error()}
			b.Trips = append(b.Trips, t)
			b.Journal = append(b.Journal, state.RealityUndo{Block: l.BlockNumber, Tx: l.TxHash, Index: l.Index, Trip: true})
			out = append(out, issuer.Alert{Code: CodeLogUndecodable, Asset: l.Address.Hex(), Detail: err.Error()})
			continue
		}
		if why := x.beaconHistory(st, ev); why != "" {
			out = append(out, issuer.Alert{Code: CodeBeaconUpgraded, Asset: l.Address.Hex(),
				Detail: fmt.Sprintf("beacon upgraded to %s at block %d (tx %s); %s", ev.New.Hex(), ev.Block, ev.Tx.Hex(), why)})
			continue
		}
		evs = append(evs, ev)
	}
	for _, n := range b.Apply(evs) {
		if n.Kind == NoticeExecutedEarly && !b.AlertOnce("early:"+n.Action.ID.Hex(), to.Time) {
			continue
		}
		subject := n.Token
		if subject == (common.Address{}) {
			subject = n.Action.Token
		}
		code := string(n.Kind)
		if n.Kind == NoticeActionChanged {
			// Pages only for a listed token (before or after the update).
			_, before := x.tokens[n.Token]
			_, after := x.tokens[n.Action.Token]
			if after && !before {
				subject = n.Action.Token
			}
			if !before && !after {
				code = CodeActionChangedUnlisted
			}
		}
		out = append(out, issuer.Alert{Code: code, Asset: x.label(subject), Detail: n.Detail})
	}
	b.Prune(to.Time, x.cfg.PruneAfter)
	return out
}

// beaconHistory says why a beacon upgrade does not trip, or "" if it does:
// an upgrade to the reviewed implementation, or one before state init (a
// fresh bootstrap replaying history; the live implementation check covers
// the present). A log without a block time is treated as live.
func (x *Issuer) beaconHistory(st *state.State, ev Event) string {
	switch {
	case ev.Type != EventBeaconUpgraded:
		return ""
	case ev.New == x.dep.Implementation:
		return "the reviewed implementation, not a trip"
	case !ev.Time.IsZero() && !st.Init.At.IsZero() && ev.Time.Before(st.Init.At):
		return "before state init, not a trip (the live implementation is checked every cycle)"
	}
	return ""
}

func (x *Issuer) emits(t EventType, emitter common.Address) bool {
	switch t {
	case EventActionCreated, EventActionExecuted, EventActionCancelled, EventWindowChanged:
		return emitter == x.dep.Registry
	case EventRegistryReplaced, EventDelisted, EventRelisted:
		_, ok := x.tokens[emitter]
		return ok
	case EventBeaconUpgraded:
		return emitter == x.dep.Beacon
	}
	return false
}

func (x *Issuer) label(a common.Address) string {
	if l, ok := x.tokens[a]; ok {
		return l
	}
	if a == (common.Address{}) {
		return ""
	}
	return a.Hex()
}

// Read reads the beacon and assets' tokens at the pinned block.
func (x *Issuer) Read(ctx context.Context, c issuer.Caller, assets []profile.Asset, at issuer.Block) (any, error) {
	tokens := make([]common.Address, len(assets))
	for i, a := range assets {
		tokens[i] = a.Address
	}
	return read(ctx, c, x.dep.Beacon, tokens, at)
}

// halt is a cause that holds the name before any per-token check.
func (x *Issuer) halt(b *Book, cursor uint64, snap Snapshot, a profile.Asset, block uint64) (code, detail string) {
	switch {
	case snap.ImplErr != nil:
		return CodeBeaconChanged, fmt.Sprintf("beacon.implementation(): %v", snap.ImplErr)
	case snap.Implementation != x.dep.Implementation:
		return CodeBeaconChanged, fmt.Sprintf("beacon implementation %s, reviewed %s", snap.Implementation.Hex(), x.dep.Implementation.Hex())
	}
	clear := "clear with `poppie state clear-trip` after review"
	for _, t := range b.Trips {
		if t.Token == (common.Address{}) {
			code := CodeBeaconChanged
			if t.Kind == TripUndecodable {
				code = CodeLogUndecodable
			}
			return code, fmt.Sprintf("%s at block %d (tx %s); %s", t.Detail, t.Block, t.Tx.Hex(), clear)
		}
	}
	if cursor < block {
		return CodeRegistryIncomplete, fmt.Sprintf("registry applied to block %d of %d", cursor, block)
	}
	for _, t := range b.Trips {
		if t.Token == a.Address {
			return CodeRegistryReplaced, fmt.Sprintf("%s at block %d (tx %s); %s", t.Detail, t.Block, t.Tx.Hex(), clear)
		}
	}
	return "", ""
}

// Gate is the multiplier gate for one name.
func (x *Issuer) Gate(in issuer.GateInput) issuer.Verdict {
	a := in.Asset
	snap, ok := in.Snapshot.(Snapshot)
	if !ok {
		return issuer.Verdict{Code: CodeIssuerReadFailed, Detail: "no Reality snapshot"}
	}
	b := BookOf(in.State)
	if code, detail := x.halt(b, in.State.Follower.Number, snap, a, in.Block.Number); code != "" {
		return issuer.Verdict{Code: code, Detail: detail}
	}
	st, ok := snap.States[a.Address]
	if !ok {
		return issuer.Verdict{Code: CodeIssuerReadFailed, Detail: fmt.Sprintf("%v", snap.Errs[a.Address])}
	}
	var changes []func(*state.State)
	v := issuer.Verdict{}
	// Delisted (RE-18, RE-20): sticky; a relist holds until an operator clears it.
	if st.Delisted {
		since, seen := b.Delisted[a.Address]
		if !seen {
			since = in.Now
			changes = append(changes, func(s *state.State) { s.Reality.Delisted[a.Address] = since })
		}
		v.Code, v.Detail = CodeDelisted, fmt.Sprintf("%s: isDelisted() is true since %s", a.Symbol, since.UTC().Format(time.RFC3339))
		v.Change = apply(changes)
		return v
	}
	if at, seen := b.Delisted[a.Address]; seen {
		v.Code = CodeRelisted
		v.Detail = fmt.Sprintf("%s: delisted at %s, now relisted; review, then `poppie state clear-delisted`", a.Symbol, at.UTC().Format(time.RFC3339))
		return v
	}
	once := func(key, code, detail string) {
		if _, seen := b.Alerted[key]; seen {
			return
		}
		now := in.Now
		changes = append(changes, func(s *state.State) { s.Reality.Alerted[key] = now })
		v.Alerts = append(v.Alerts, issuer.Alert{Code: code, Asset: a.Label, Detail: detail})
	}
	actions := b.TokenActions(a.Address)
	for _, d := range DuplicateOpen(x.cfg, actions, in.Now) {
		once("duplicate_open:"+d.ID.Hex(), AlertDuplicateOpen, d.String())
	}
	// Dividends never touch the multiplier: warn once ahead of a drop the breaker would block.
	if in.Equity != nil {
		for _, w := range DividendWarnings(in.State.Calendar, a.Ticker, in.Now, x.cfg.DividendLookahead, datastreams.Float18(in.Equity), in.BreakerBps) {
			once("dividend:"+w.Key, AlertDividendOverBreak, w.Detail)
		}
	}
	name := in.State.Names[a.Label]
	gin := Input{
		Symbol: a.Symbol, Ticker: a.Ticker, Now: in.Now, OnChain: st, Registry: x.dep.Registry,
		Equity: in.Equity, LastPrice: in.LastPrice, Actions: actions, Consumed: b.Consumed, CalendarUsed: b.CalendarUsed,
	}
	if name != nil {
		gin.Prev, gin.PrevTime, gin.PrevBlock = name.LastMultiplierValue(), name.LastPushTime, name.LastPushBlock
	}
	rv := Gate(x.cfg, in.State.Calendar, gin)
	for _, u := range rv.Unexecuted {
		once("unexecuted:"+u.ID.Hex(), AlertActionUnexecuted, u.String())
	}
	for _, al := range rv.Alerts {
		v.Alerts = append(v.Alerts, issuer.Alert{Code: al, Asset: a.Label, Detail: rv.Detail})
	}
	v.Pass, v.Code, v.Detail, v.Multiplier, v.Explained = rv.Pass, rv.Code, rv.Detail, rv.Multiplier, rv.Explained
	v.Change = apply(changes)
	if rv.Pass && len(rv.Consume) > 0 {
		consume, key, now := rv.Consume, rv.CalendarKey, in.Now
		v.OnPush = func(s *state.State) {
			for _, id := range consume {
				s.Reality.Consumed[id] = now
			}
			if key != "" {
				s.Reality.CalendarUsed[key] = consume[0]
			}
		}
	}
	return v
}

func apply(fs []func(*state.State)) func(*state.State) {
	if len(fs) == 0 {
		return nil
	}
	return func(s *state.State) {
		s.Reality.Init()
		for _, f := range fs {
			f(s)
		}
	}
}
