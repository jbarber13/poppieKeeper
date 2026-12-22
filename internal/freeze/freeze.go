// Package freeze is the D21 freeze service (Monitor.md 5.5; POP-127): the P1
// guardian pause on every hub with its renewals (F2, F1 fallback), and the
// hub borrow-cap freeze through the governor where P1 is not the hook
// (M-40). It holds the guardian and cap keys; every transaction goes
// through send, which refuses anything but a P1 pause of a listed hub and
// a lowering setCaps of a listed hub through the governor (Monitor.md 5.7).
package freeze

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/monitor"
)

const (
	// MaxPause caps the P1 pause duration (Monitor.md 5.5: 72 h).
	MaxPause = 72 * time.Hour
	// F1Wait is how long the keeper has to land F1 before the fallback.
	F1Wait = 30 * time.Second
	// Attempts bounds sends of one action that fails (as the keeper's D21).
	Attempts = 3
	// HeadWait is how long a due check may wait on an unreadable head before M-87 pages.
	HeadWait = 30 * time.Second
	// receiptReads bounds the reads at a receipt's block (a lagging provider).
	receiptReads = 6
	opBorrow     = 1 << 6 // EVK OP_BORROW
)

var (
	selPause   = selector("pause(address,uint256)")
	selSetCaps = selector("setCaps(uint16,uint16)")
	errNoCaps  = errors.New("cap freeze needed (hook not P1) but no governor or cap key is configured")
	capsRole   = crypto.Keccak256Hash([]byte("CAPS_EMERGENCY_ROLE"))
	// guardianRole is P1's.
	guardianRole = crypto.Keccak256Hash([]byte("GUARDIAN_ROLE"))
)

// Reader is the chain reads the service needs (*chain.Client).
type Reader interface {
	Head(ctx context.Context) (issuer.Block, error)
	BlockAt(ctx context.Context, n uint64) (issuer.Block, error)
	CallAt(ctx context.Context, msg ethereum.CallMsg, h common.Hash) ([]byte, error)
}

// Sender signs and sends for one key (*chain.Sender).
type Sender interface {
	Address() common.Address
	Submit(ctx context.Context, call chain.Call) (*chain.Receipt, error)
}

// Config is what the service acts on.
type Config struct {
	P1       common.Address
	Oracle   common.Address
	Governor *common.Address // nil: no cap freeze possible
	Hubs     []common.Address
	// HookOps are the manifest's hooked ops per hub: P1 protects a hub only
	// as its hook with these ops.
	HookOps map[common.Address]uint32
	// HubsOf maps a collateral asset or escrow to the hubs listing it (F1 fallback).
	HubsOf map[common.Address][]common.Address
	// Forbidden are addresses a freeze key must not be (keepers, oracle admin).
	Forbidden map[string]common.Address
	Tick      time.Duration // queue and F1 cadence (default 2 s)
	Renew     time.Duration // renewal check cadence (default 1 min)
}

// ConfigOf builds the configuration from the monitor's expectations.
func ConfigOf(exp *monitor.Expect, expectedKeeper common.Address) Config {
	m := exp.M
	c := Config{P1: m.P1.Address, Oracle: m.Oracle.Address, Governor: exp.C.Governor, HookOps: map[common.Address]uint32{},
		HubsOf: map[common.Address][]common.Address{}, Forbidden: map[string]common.Address{"keeper (profile expected_keeper)": expectedKeeper,
			"keeper (manifest)": m.Roles.OracleKeeper, "oracle admin (manifest)": m.Roles.OracleAdmin}}
	for i, s := range exp.Profile.StandbyKeepers {
		c.Forbidden[fmt.Sprintf("standby keeper %d (profile)", i)] = s
	}
	for _, h := range m.Hubs {
		c.Hubs = append(c.Hubs, h.Address)
		c.HookOps[h.Address] = h.HookOps
		for _, col := range h.Collateral {
			for _, a := range []common.Address{col.Asset, col.Escrow} {
				if !slices.Contains(c.HubsOf[a], h.Address) {
					c.HubsOf[a] = append(c.HubsOf[a], h.Address)
				}
			}
		}
	}
	return c
}

type job struct {
	action   string // "pause" or "caps"
	hub      common.Address
	incident uint64 // the hub's incident ID when queued
	t        monitor.Trigger
	detected time.Time
	attempts int
	resumed  bool // restored at start: the trigger block is not read
}

// worker is one key's queue: pauses never wait behind a cap send.
type worker struct {
	queue   []*job
	running *job
	wake    chan struct{}
}

// Service is the freeze service. Freeze, Release and State do not block;
// Run works the pause queue (with the F1 and renewal checks) and the cap
// queue on a goroutine each.
type Service struct {
	cfg            Config
	r              Reader
	guardian, caps Sender
	route          func([]monitor.Finding)
	log            *slog.Logger
	now            func() time.Time
	pause          time.Duration
	retry          time.Duration // between reads at a receipt's block

	mu        sync.Mutex
	st        monitor.FreezeState
	w         map[string]*worker
	detected  map[string]time.Time
	alarms    map[string]time.Time // M-87 by action and hub: last paged
	blocked   map[string]time.Time // checks waiting on the head: since
	lastRenew time.Time
	lastID    uint64 // last incident ID
	lastRoles time.Time
}

// New reads P1's maxPauseDuration, refuses an inconsistent or unsafe key set
// (checkKeys) and pages a missing role (checkRoles). caps may be nil only with no governor; route pages
// (monitor Router.Events).
func New(ctx context.Context, cfg Config, r Reader, guardian, caps Sender, route func([]monitor.Finding), log *slog.Logger, now func() time.Time) (*Service, error) {
	switch {
	case guardian == nil:
		return nil, errors.New("freeze: a guardian key is required")
	case (caps == nil) != (cfg.Governor == nil):
		return nil, errors.New("freeze: a cap key needs a governor in the monitor configuration, and a governor needs a cap key")
	}
	cfg.Tick, cfg.Renew = or(cfg.Tick, 2*time.Second), or(cfg.Renew, time.Minute)
	s := &Service{cfg: cfg, r: r, guardian: guardian, caps: caps, route: route, log: log, now: now, retry: 500 * time.Millisecond,
		st: monitor.FreezeState{Incidents: map[common.Address]monitor.Incident{}, Closed: map[common.Address]time.Time{}}, detected: map[string]time.Time{},
		alarms: map[string]time.Time{}, blocked: map[string]time.Time{}, w: map[string]*worker{}}
	for _, a := range []string{"pause", "caps"} {
		s.w[a] = &worker{wake: make(chan struct{}, 1)}
	}
	head, err := r.Head(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.checkKeys(ctx, head.Hash); err != nil {
		return nil, fmt.Errorf("freeze: %w", err)
	}
	w, err := s.read(ctx, cfg.P1, head.Hash, 1, "maxPauseDuration()")
	if err != nil {
		return nil, fmt.Errorf("freeze: P1 maxPauseDuration: %w", err)
	}
	max := new(big.Int).SetBytes(w[0])
	s.pause = MaxPause
	if max.Cmp(big.NewInt(int64(MaxPause.Seconds()))) < 0 {
		s.pause = time.Duration(max.Int64()) * time.Second
	}
	if s.pause <= 0 {
		return nil, errors.New("freeze: P1 maxPauseDuration is 0")
	}
	s.lastRoles = now()
	s.checkRoles(ctx, head.Hash)
	log.Info("freeze service ready", "event", "freeze_start", "guardian", guardian.Address().Hex(), "cap_key", addr(caps),
		"pause_s", int(s.pause.Seconds()), "hubs", len(cfg.Hubs))
	return s, nil
}

// checkKeys refuses freeze keys that are equal, that are a configured
// keeper or oracle admin or the oracle's live keeper() or admin(), or that
// hold a loosening role at block at: DEFAULT_ADMIN_ROLE on P1 or the
// governor; on the governor LTV_EMERGENCY_ROLE, HOOK_EMERGENCY_ROLE, the
// wildcard or the setLTV, setHookConfig and setCaps selector roles; and,
// for the guardian key, CAPS_EMERGENCY_ROLE (Monitor.md 5.5 key layout).
func (s *Service) checkKeys(ctx context.Context, at common.Hash) error {
	forbidden := maps.Clone(s.cfg.Forbidden)
	if forbidden == nil {
		forbidden = map[string]common.Address{}
	}
	for _, sig := range []string{"keeper()", "admin()"} {
		w, err := s.read(ctx, s.cfg.Oracle, at, 1, sig)
		if err != nil {
			return fmt.Errorf("oracle %s: %w", sig, err)
		}
		forbidden["oracle "+sig] = common.BytesToAddress(w[0])
	}
	keys := []common.Address{s.guardian.Address()}
	if s.caps != nil {
		keys = append(keys, s.caps.Address())
	}
	for i, k := range keys {
		for name, f := range forbidden {
			if k == f {
				return fmt.Errorf("freeze key %s is the %s", k.Hex(), name)
			}
		}
		if slices.Contains(keys[i+1:], k) {
			return fmt.Errorf("freeze key %s is used twice: the guardian and cap keys must differ", k.Hex())
		}
	}
	type role struct {
		on   common.Address
		name string
		id   common.Hash
	}
	var roles []role
	for _, k := range keys {
		rs := []role{{s.cfg.P1, "P1 DEFAULT_ADMIN_ROLE", common.Hash{}}}
		if g := s.cfg.Governor; g != nil {
			rs = append(rs, role{*g, "governor DEFAULT_ADMIN_ROLE", common.Hash{}},
				role{*g, "governor LTV_EMERGENCY_ROLE", crypto.Keccak256Hash([]byte("LTV_EMERGENCY_ROLE"))},
				role{*g, "governor HOOK_EMERGENCY_ROLE", crypto.Keccak256Hash([]byte("HOOK_EMERGENCY_ROLE"))},
				role{*g, "governor WILD_CARD", common.MaxHash})
			for _, sig := range []string{"setLTV(address,uint16,uint16,uint32)", "setHookConfig(address,uint32)", "setCaps(uint16,uint16)"} {
				rs = append(rs, role{*g, "governor " + sig, common.BytesToHash(common.RightPadBytes(selector(sig), 32))})
			}
			if k == s.guardian.Address() {
				rs = append(rs, role{*g, "governor CAPS_EMERGENCY_ROLE", capsRole})
			}
		}
		for _, r := range rs {
			has, err := s.hasRole(ctx, r.on, at, r.id, k)
			if err != nil {
				return fmt.Errorf("%s of freeze key %s: %w", r.name, k.Hex(), err)
			}
			if has {
				roles = append(roles, role{k, r.name, r.id})
			}
		}
	}
	if len(roles) > 0 {
		return fmt.Errorf("freeze key %s holds %s: the freeze keys must hold no loosening role", roles[0].on.Hex(), roles[0].name)
	}
	return nil
}

func (s *Service) hasRole(ctx context.Context, on common.Address, at, id common.Hash, k common.Address) (bool, error) {
	w, err := s.call(ctx, on, at, 1, slices.Concat(selector("hasRole(bytes32,address)"), id[:], common.LeftPadBytes(k.Bytes(), 32)))
	return err == nil && new(big.Int).SetBytes(w[0]).Sign() != 0, err
}

// checkRoles pages M-87 for a key without the role its action needs (P1
// GUARDIAN_ROLE for the pause, the governor's CAPS_EMERGENCY_ROLE for the
// cap freeze), and its recovery. It never stops the service.
func (s *Service) checkRoles(ctx context.Context, at common.Hash) {
	check := func(action string, on common.Address, name string, id common.Hash, k common.Address) {
		switch has, err := s.hasRole(ctx, on, at, id, k); {
		case err != nil:
			s.log.Warn("freeze key role unreadable", "event", "freeze_role_unread", "role", name, "key", k.Hex(), "error", err.Error())
		case !has:
			s.fail(on, action, fmt.Errorf("freeze key %s does not hold %s", k.Hex(), name), "its freeze action would revert: grant the role", 0)
		default:
			s.ok(on, action)
		}
	}
	check("guardian role", s.cfg.P1, "P1 GUARDIAN_ROLE", guardianRole, s.guardian.Address())
	if s.caps != nil {
		check("cap role", *s.cfg.Governor, "governor CAPS_EMERGENCY_ROLE", capsRole, s.caps.Address())
	}
}

// roles re-checks the keys' roles every Renew. It runs on the cap queue's
// goroutine, so a pause never waits for it.
func (s *Service) roles(ctx context.Context) {
	now := s.now()
	if now.Sub(s.lastRoles) < s.cfg.Renew {
		return
	}
	s.lastRoles = now
	head, err := s.r.Head(ctx)
	if err != nil {
		s.log.Warn("role check waits: head unreadable", "event", "freeze_wait", "check", "role check", "error", err.Error())
		return
	}
	s.checkRoles(ctx, head.Hash)
}

func or(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

func addr(s Sender) string {
	if s == nil {
		return ""
	}
	return s.Address().Hex()
}

// Duration is the P1 pause duration used.
func (s *Service) Duration() time.Duration { return s.pause }

// Resume restores the persisted state: open incidents are renewed, and F2
// incidents re-check the cap freeze (idempotent) from the head only.
func (s *Service) Resume(st monitor.FreezeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hub, at := range st.Closed {
		s.st.Closed[hub] = at
	}
	for hub, inc := range st.Incidents {
		s.lastID = max(s.lastID, inc.ID)
		s.st.Incidents[hub] = inc
		if inc.Trigger.Kind == monitor.F2 {
			s.enqueue("caps", hub, inc.Trigger, true)
		}
	}
	s.st.Pending = append(s.st.Pending, st.Pending...)
}

// Freeze takes a D21 trigger: F2 opens an incident on every hub (P1 pause
// and cap check); F1 fallback starts the 30 s check. Any other kind is
// treated as F2 (fail closed).
func (s *Service) Freeze(_ context.Context, t monitor.Trigger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.detected) > 1000 {
		clear(s.detected)
	}
	s.detected[key(t)] = s.now()
	if t.Kind == monitor.F1Fallback {
		for _, p := range s.st.Pending {
			if key(p) == key(t) {
				return
			}
		}
		s.st.Pending = append(s.st.Pending, t)
		poke(s.w["pause"].wake)
		return
	}
	for _, hub := range s.cfg.Hubs {
		s.open(hub, t)
		s.enqueue("pause", hub, t, false)
		s.enqueue("caps", hub, t, false)
	}
}

// Release closes hub's incident: P1 HubUnpaused (M-61). Renewals stop, and
// a pause not yet sent is dropped. It returns the triggers the incident absorbed.
func (s *Service) Release(hub common.Address) []common.Hash {
	s.mu.Lock()
	inc, open := s.st.Incidents[hub]
	s.close(hub)
	w := s.w["pause"]
	w.queue = slices.DeleteFunc(w.queue, func(j *job) bool { return j.hub == hub })
	s.mu.Unlock()
	s.log.Info("incident closed: HubUnpaused", "event", "freeze_release", "hub", hub.Hex(), "was_open", open, "triggers", fmt.Sprint(inc.Triggers))
	return inc.Triggers
}

// State is a copy of the state to persist.
func (s *Service) State() monitor.FreezeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := monitor.FreezeState{Pending: slices.Clone(s.st.Pending)}
	if len(s.st.Closed) > 0 {
		out.Closed = maps.Clone(s.st.Closed)
	}
	if len(s.st.Incidents) > 0 {
		out.Incidents = map[common.Address]monitor.Incident{}
		for k, v := range s.st.Incidents {
			v.Triggers = slices.Clone(v.Triggers)
			out.Incidents[k] = v
		}
	}
	return out
}

func key(t monitor.Trigger) string { return fmt.Sprintf("%s:%s:%d", t.ID, t.Tx.Hex(), t.LogIndex) }

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// close closes hub's incident, if open. Called with mu held.
func (s *Service) close(hub common.Address) {
	if _, ok := s.st.Incidents[hub]; ok {
		delete(s.st.Incidents, hub)
		s.st.Closed[hub] = s.now().UTC()
	}
}

// open opens hub's incident, or adds the trigger to the open one. Called with mu held.
func (s *Service) open(hub common.Address, t monitor.Trigger) {
	inc, ok := s.st.Incidents[hub]
	if !ok {
		s.lastID++
		inc = monitor.Incident{ID: s.lastID, Trigger: t, Opened: s.now().UTC()}
	}
	if t.Tx != (common.Hash{}) && !slices.Contains(inc.Triggers, t.Tx) {
		inc.Triggers = append(inc.Triggers, t.Tx)
	}
	s.st.Incidents[hub] = inc
}

// enqueue queues an action; one queued for the hub absorbs it (logged), as
// does a pause in flight for the hub's current incident. Called with mu held.
func (s *Service) enqueue(action string, hub common.Address, t monitor.Trigger, resumed bool) {
	j := &job{action: action, hub: hub, incident: s.st.Incidents[hub].ID, t: t, detected: s.detected[key(t)], resumed: resumed}
	if j.detected.IsZero() {
		j.detected = s.now()
	}
	w := s.w[action]
	if slices.ContainsFunc(w.queue, func(q *job) bool { return q.hub == hub }) || (action == "pause" && s.busy(hub)) {
		s.timing(j, timing{outcome: "deduped: a " + action + " for this hub is queued or in flight"})
		return
	}
	w.queue = append(w.queue, j)
	poke(w.wake)
}

// busy reports a pause of hub queued, or in flight for its current
// incident. Called with mu held.
func (s *Service) busy(hub common.Address) bool {
	w := s.w["pause"]
	return (w.running != nil && w.running.hub == hub && w.running.incident == s.st.Incidents[hub].ID) ||
		slices.ContainsFunc(w.queue, func(q *job) bool { return q.hub == hub })
}

// Run works the queues, the F1 checks and the renewals until ctx ends.
func (s *Service) Run(ctx context.Context) {
	go s.loop(ctx, "caps", s.roles)
	s.loop(ctx, "pause", s.checks)
}

func (s *Service) loop(ctx context.Context, action string, every func(context.Context)) {
	t := time.NewTicker(s.cfg.Tick)
	defer t.Stop()
	for {
		every(ctx)
		s.drain(ctx, action)
		select {
		case <-ctx.Done():
			return
		case <-s.w[action].wake:
		case <-t.C:
		}
	}
}

// Step runs the checks, then each queue once, on the caller's goroutine.
func (s *Service) Step(ctx context.Context) {
	s.checks(ctx)
	s.drain(ctx, "pause")
	s.roles(ctx)
	s.drain(ctx, "caps")
}

// checks runs the due F1 checks and, every Renew, the renewal check.
func (s *Service) checks(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			s.fail(common.Address{}, "checks", fmt.Errorf("panic: %v", p), "recovered: the service keeps running", 0)
		}
	}()
	s.checkF1(ctx)
	if now := s.now(); now.Sub(s.lastRenew) >= s.cfg.Renew && s.renew(ctx) {
		s.lastRenew = now
	}
}

// drain runs the jobs queued on action's worker once (failures retry on the next pass).
func (s *Service) drain(ctx context.Context, action string) {
	w := s.w[action]
	s.mu.Lock()
	n := len(w.queue)
	s.mu.Unlock()
	for range n {
		s.mu.Lock()
		if len(w.queue) == 0 {
			s.mu.Unlock()
			return
		}
		j := w.queue[0]
		w.queue, w.running = w.queue[1:], j
		s.mu.Unlock()
		s.do(ctx, j)
	}
}

func (s *Service) do(ctx context.Context, j *job) {
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		if j.action == "pause" {
			return s.pauseHub(ctx, j)
		}
		return s.capFreeze(ctx, j)
	}()
	s.mu.Lock()
	s.w[j.action].running = nil
	if err != nil {
		j.attempts++
	}
	final := j.attempts >= Attempts || errors.Is(err, errNoCaps)
	if err != nil && !final {
		s.w[j.action].queue = append(s.w[j.action].queue, j)
	}
	s.mu.Unlock()
	if err == nil {
		s.ok(j.hub, j.action)
		return
	}
	reason := fmt.Sprintf("attempt %d of %d failed", j.attempts, Attempts)
	switch {
	case final && j.action == "pause":
		reason += "; given up until the next renewal check (the incident stays open)"
	case final:
		reason += "; given up: cut the borrow cap by hand (R16)"
	}
	s.fail(j.hub, j.action, err, reason+"; trigger "+j.t.ID+" "+j.t.Tx.Hex(), j.t.Block)
}

// fail pages M-87 for an action on a hub: on the first failure, then once
// per monitor.Reminder while it lasts; the others are logged.
func (s *Service) fail(hub common.Address, action string, err error, reason string, block uint64) {
	k := action + " " + hub.Hex()
	s.mu.Lock()
	last, ok := s.alarms[k]
	page := !ok || s.now().Sub(last) >= monitor.Reminder
	if page {
		s.alarms[k] = s.now()
	}
	s.mu.Unlock()
	if !page {
		s.log.Warn("freeze action failed again (paged)", "event", "freeze_failed", "action", action, "hub", hub.Hex(), "error", err.Error(), "reason", reason)
		return
	}
	s.route([]monitor.Finding{{ID: "M-87", Sev: monitor.Page, Contract: hub, Label: "freeze " + action, Event: action + " failed",
		Args: err.Error(), Subject: k, Reason: reason, Runbook: "R3", Expected: "the D21 action lands within 30 s", Block: block}})
}

// ok pages the recovery of a failure paged by fail.
func (s *Service) ok(hub common.Address, action string) {
	k := action + " " + hub.Hex()
	s.mu.Lock()
	_, paged := s.alarms[k]
	delete(s.alarms, k)
	s.mu.Unlock()
	if paged {
		s.route([]monitor.Finding{{ID: "M-87", Sev: monitor.Page, Contract: hub, Label: "freeze " + action, Event: action + " recovered",
			Subject: k, Reason: "the failure paged earlier has cleared", Runbook: "R3"}})
	}
}

// waiting logs a due check held by an unreadable head; past HeadWait it pages M-87.
func (s *Service) waiting(check string, err error) {
	s.mu.Lock()
	since, ok := s.blocked[check]
	if !ok {
		since = s.now()
		s.blocked[check] = since
	}
	s.mu.Unlock()
	s.log.Warn(check+" waits: head unreadable", "event", "freeze_wait", "check", check, "error", err.Error())
	if d := s.now().Sub(since); d > HeadWait {
		s.fail(common.Address{}, check, err, "the head is unreadable: the due "+check+" has waited "+d.Round(time.Second).String(), 0)
	}
}

func (s *Service) unblocked(check string) {
	s.mu.Lock()
	delete(s.blocked, check)
	s.mu.Unlock()
	s.ok(common.Address{}, check)
}

type timing struct {
	outcome                      string
	decided, submitted, included time.Time
	tx                           common.Hash
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// timing logs the one POP-128 timing record of an action.
func (s *Service) timing(j *job, t timing) {
	s.log.Info("freeze action", "event", "freeze_timing", "trigger", j.t.ID, "trigger_tx", j.t.Tx.Hex(), "log_index", j.t.LogIndex,
		"action", j.action, "hub", j.hub.Hex(), "outcome", t.outcome, "t0_ms", ms(j.t.BlockTime), "detected_ms", ms(j.detected),
		"decided_ms", ms(t.decided), "submitted_ms", ms(t.submitted), "included_ms", ms(t.included), "tx_hash", t.tx.Hex())
}

// renewDue: less than a third of the duration remains.
func renewDue(until, now time.Time, d time.Duration) bool { return until.Sub(now) < d/3 }

func (s *Service) pauseHub(ctx context.Context, j *job) (err error) {
	tm := timing{outcome: "failed"}
	defer func() {
		if err != nil {
			tm.outcome += ": " + err.Error()
		}
		s.timing(j, tm)
	}()
	head, err := s.r.Head(ctx)
	if err != nil {
		return err
	}
	until, err := s.pausedUntil(ctx, j.hub, head.Hash)
	if err != nil {
		return err
	}
	tm.decided = s.now()
	if !renewDue(until, head.Time, s.pause) {
		tm.outcome = "already paused until " + until.UTC().Format(time.RFC3339)
		s.paused(j, until)
		return nil
	}
	s.mu.Lock()
	inc, open := s.st.Incidents[j.hub]
	s.mu.Unlock()
	if !open || inc.ID != j.incident {
		tm.outcome = "dropped: the incident closed (HubUnpaused) before the send"
		return nil
	}
	data := slices.Concat(selPause, common.LeftPadBytes(j.hub.Bytes(), 32), word(big.NewInt(int64(s.pause.Seconds()))))
	tm.submitted = s.now()
	r, err := s.send(ctx, s.guardian, s.cfg.P1, data)
	tm.included = s.now()
	if err != nil {
		return err
	}
	tm.tx = r.Hash
	if err = s.atReceipt(ctx, func() (err error) { until, err = s.pausedUntil(ctx, j.hub, r.BlockHash); return }); err != nil {
		return err
	}
	if renewDue(until, head.Time, s.pause) {
		return fmt.Errorf("tx %s landed but P1 reads paused until %s", r.Hash.Hex(), until.UTC().Format(time.RFC3339))
	}
	tm.outcome = "paused until " + until.UTC().Format(time.RFC3339)
	s.paused(j, until)
	sev := monitor.Page
	if j.t.ID == "renewal" {
		sev = monitor.Alert
	}
	s.route([]monitor.Finding{{ID: "D21", Sev: sev, Contract: s.cfg.P1, Label: "freeze", Event: "P1 pause", Tx: r.Hash, Block: r.Block,
		Args: fmt.Sprintf("hub=%s until=%s", j.hub.Hex(), until.UTC().Format(time.RFC3339)), Runbook: "R3, R15",
		Reason: "trigger " + j.t.ID + " " + j.t.Tx.Hex(), Sender: s.guardian.Address()}})
	return nil
}

// atReceipt retries a read at a receipt's block for a few seconds: a
// lagging provider may not have the block yet.
func (s *Service) atReceipt(ctx context.Context, read func() error) error {
	err := read()
	for i := 1; err != nil && i < receiptReads; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.retry):
		}
		err = read()
	}
	return err
}

// paused records the pause on the job's incident, if still open.
func (s *Service) paused(j *job, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inc, ok := s.st.Incidents[j.hub]; ok && inc.ID == j.incident {
		inc.PausedUntil = until.UTC()
		s.st.Incidents[j.hub] = inc
	}
}

// capFreeze lowers the hub's borrow cap to FreezeCap(totalBorrows), supply
// cap unchanged, when P1 does not protect the hub (hookP1).
func (s *Service) capFreeze(ctx context.Context, j *job) (err error) {
	tm := timing{outcome: "failed"}
	defer func() {
		if err != nil {
			tm.outcome += ": " + err.Error()
		}
		s.timing(j, tm)
	}()
	head, err := s.r.Head(ctx)
	if err != nil {
		return err
	}
	if s.hookP1(ctx, j, head) {
		tm.decided, tm.outcome = s.now(), "hook is P1: no cap freeze"
		return nil
	}
	if s.caps == nil || s.cfg.Governor == nil {
		return errNoCaps
	}
	supply, borrow, borrows, err := s.capsAndBorrows(ctx, j.hub, head.Hash)
	if err != nil {
		return err
	}
	tm.decided = s.now()
	if Resolve(borrow).Cmp(borrows) <= 0 {
		tm.outcome = fmt.Sprintf("borrow cap %s already at or below borrows %s", Resolve(borrow), borrows)
		return nil
	}
	nb := FreezeCap(borrows)
	tm.submitted = s.now()
	r, err := s.send(ctx, s.caps, *s.cfg.Governor, setCaps(supply, nb, j.hub))
	tm.included = s.now()
	if err != nil {
		if s.cut(ctx, j.hub, supply) {
			tm.outcome = "cut by another instance (send failed: " + err.Error() + ")"
			return nil
		}
		return err
	}
	tm.tx = r.Hash
	var gotS, gotB uint16
	if err = s.atReceipt(ctx, func() (err error) { gotS, gotB, err = s.capsOf(ctx, j.hub, r.BlockHash); return }); err != nil {
		return err
	}
	if gotS != supply || gotB != nb {
		return fmt.Errorf("tx %s landed but caps read (%d, %d), want (%d, %d)", r.Hash.Hex(), gotS, gotB, supply, nb)
	}
	tm.outcome = fmt.Sprintf("borrow cap raw %d -> %d (%s, borrows %s)", borrow, nb, Resolve(nb), borrows)
	s.route([]monitor.Finding{{ID: "D21", Sev: monitor.Page, Contract: j.hub, Label: "freeze", Event: "borrow-cap freeze", Tx: r.Hash, Block: r.Block,
		Args: tm.outcome, Runbook: "R16, R17", Reason: "trigger " + j.t.ID + " " + j.t.Tx.Hex(), Sender: s.caps.Address()}})
	return nil
}

// cut reports the hub's borrow cap at or below its borrows at the head,
// supply cap unchanged: another instance cut it first.
func (s *Service) cut(ctx context.Context, hub common.Address, supply uint16) bool {
	head, err := s.r.Head(ctx)
	if err != nil {
		return false
	}
	gotS, gotB, borrows, err := s.capsAndBorrows(ctx, hub, head.Hash)
	return err == nil && gotS == supply && Resolve(gotB).Cmp(borrows) <= 0
}

func (s *Service) capsAndBorrows(ctx context.Context, hub common.Address, at common.Hash) (supply, borrow uint16, borrows *big.Int, err error) {
	if supply, borrow, err = s.capsOf(ctx, hub, at); err != nil {
		return
	}
	w, err := s.read(ctx, hub, at, 1, "totalBorrows()")
	if err != nil {
		return
	}
	return supply, borrow, new(big.Int).SetBytes(w[0]), nil
}

// hookP1 reports P1 protecting the hub: its hook with the manifest's ops,
// borrow among them (M-40), at the head and, unless the job was resumed,
// at the trigger block. An unreadable head counts as not P1; a trigger
// block whose state is unreadable (not an archive) is skipped.
func (s *Service) hookP1(ctx context.Context, j *job, head issuer.Block) bool {
	if ok, err := s.hookAt(ctx, j.hub, head.Hash); err != nil || !ok {
		return false
	}
	if j.t.Block == 0 || j.resumed {
		return true
	}
	b, err := s.r.BlockAt(ctx, j.t.Block)
	if err == nil {
		var ok bool
		if ok, err = s.hookAt(ctx, j.hub, b.Hash); err == nil {
			return ok
		}
	}
	s.log.Warn("hook at the trigger block unreadable: decided from the head", "event", "freeze_hook_head_only", "hub", j.hub.Hex(),
		"block", j.t.Block, "error", err.Error())
	return true
}

func (s *Service) hookAt(ctx context.Context, hub common.Address, at common.Hash) (bool, error) {
	w, err := s.read(ctx, hub, at, 2, "hookConfig()")
	if err != nil {
		return false, err
	}
	ops := new(big.Int).SetBytes(w[1])
	return common.BytesToAddress(w[0]) == s.cfg.P1 && ops.IsUint64() && uint32(ops.Uint64()) == s.cfg.HookOps[hub] && ops.Uint64()&opBorrow != 0, nil
}

// checkF1 runs the F1-fallback checks 30 s (chain time) after their
// trigger: an asset the keeper has not paused gets its hubs P1-paused (every
// hub when the asset is not in the manifest, or the read fails).
func (s *Service) checkF1(ctx context.Context) {
	s.mu.Lock()
	n := len(s.st.Pending)
	due := slices.ContainsFunc(s.st.Pending, func(t monitor.Trigger) bool { return !s.now().Before(t.BlockTime.Add(F1Wait)) })
	s.mu.Unlock()
	if n == 0 {
		return
	}
	head, err := s.r.Head(ctx)
	if err != nil {
		if due {
			s.waiting("F1 fallback check", err)
		}
		return
	}
	s.unblocked("F1 fallback check")
	var ready []monitor.Trigger
	s.mu.Lock()
	s.st.Pending = slices.DeleteFunc(s.st.Pending, func(t monitor.Trigger) bool {
		if head.Time.Before(t.BlockTime.Add(F1Wait)) {
			return false
		}
		ready = append(ready, t)
		return true
	})
	s.mu.Unlock()
	for _, t := range ready {
		w, err := s.read(ctx, s.cfg.Oracle, head.Hash, 2, "getAssetConfig(address)", t.Target)
		if err == nil && new(big.Int).SetBytes(w[1]).Sign() != 0 {
			s.timing(&job{action: "f1-check", t: t, detected: s.detected[key(t)]}, timing{decided: s.now(), outcome: "the keeper paused the asset (F1): nothing sent"})
			continue
		}
		hubs := s.cfg.Hubs
		if hs, ok := s.cfg.HubsOf[t.Target]; ok && err == nil {
			hubs = hs
		}
		s.mu.Lock()
		for _, hub := range hubs {
			s.open(hub, t)
			s.enqueue("pause", hub, t, false)
		}
		s.mu.Unlock()
		s.log.Warn("F1 not landed 30 s after AdminPriceForced: P1 pause queued", "event", "freeze_f1_fallback", "asset", t.Target.Hex(),
			"trigger_tx", t.Tx.Hex(), "hubs", len(hubs), "read_error", fmt.Sprint(err))
	}
}

// renew queues a pause for every open incident with less than a third of
// the duration left, and closes one whose pause was lifted (paused until 0
// after a pause: HubUnpaused not yet scanned). False: the head is unreadable.
func (s *Service) renew(ctx context.Context) bool {
	s.mu.Lock()
	open := maps.Clone(s.st.Incidents)
	s.mu.Unlock()
	if len(open) == 0 {
		return true
	}
	head, err := s.r.Head(ctx)
	if err != nil {
		s.waiting("renewal check", err)
		return false
	}
	s.unblocked("renewal check")
	for hub, inc := range open {
		until, err := s.pausedUntil(ctx, hub, head.Hash)
		s.mu.Lock()
		switch {
		case err == nil && until.Unix() == 0 && !inc.PausedUntil.IsZero():
			s.close(hub)
			s.log.Info("incident closed: P1 reads unpaused", "event", "freeze_release", "hub", hub.Hex(), "triggers", fmt.Sprint(inc.Triggers))
		case (err != nil || renewDue(until, head.Time, s.pause)) && !s.busy(hub):
			s.enqueue("pause", hub, monitor.Trigger{Kind: monitor.F2, ID: "renewal", Contract: s.cfg.P1, BlockTime: head.Time}, false)
		}
		s.mu.Unlock()
	}
	return true
}

// send is the only path to a key: it refuses any call but a P1 pause of a
// listed hub for at most the duration, from the guardian key, and a
// setCaps of a listed hub through the governor, from the cap key, that
// keeps the supply cap and lowers the borrow cap to a finite value.
func (s *Service) send(ctx context.Context, from Sender, to common.Address, data []byte) (*chain.Receipt, error) {
	if err := s.allowed(ctx, from, to, data); err != nil {
		return nil, fmt.Errorf("refused by the tighten-only allow-list: %w", err)
	}
	return from.Submit(ctx, chain.Call{To: to, Data: data})
}

func (s *Service) allowed(ctx context.Context, from Sender, to common.Address, data []byte) error {
	if len(data) < 4 {
		return errors.New("no selector")
	}
	sel := data[:4]
	switch {
	case from != nil && from == s.guardian && to == s.cfg.P1 && bytes.Equal(sel, selPause) && len(data) == 68:
		hub, d := data[4:36], new(big.Int).SetBytes(data[36:68])
		switch {
		case !s.hub(hub):
			return fmt.Errorf("pause of %x: not a listed hub", hub)
		case d.Sign() <= 0 || d.Cmp(big.NewInt(int64(s.pause.Seconds()))) > 0:
			return fmt.Errorf("pause duration %s outside (0, %d]", d, int(s.pause.Seconds()))
		}
		return nil
	case from != nil && from == s.caps && s.cfg.Governor != nil && to == *s.cfg.Governor && bytes.Equal(sel, selSetCaps) && len(data) == 88:
		hub := common.BytesToAddress(data[68:])
		supply, borrow := new(big.Int).SetBytes(data[4:36]), new(big.Int).SetBytes(data[36:68])
		if !s.hub(common.LeftPadBytes(hub.Bytes(), 32)) || !supply.IsUint64() || supply.Uint64() > 0xffff || !borrow.IsUint64() || borrow.Uint64() > 0xffff {
			return fmt.Errorf("setCaps: hub %s not listed or a cap out of range", hub.Hex())
		}
		if borrow.Sign() == 0 {
			return errors.New("setCaps: borrow cap raw 0 is unlimited")
		}
		head, err := s.r.Head(ctx)
		if err != nil {
			return err
		}
		curS, curB, err := s.capsOf(ctx, hub, head.Hash)
		if err != nil {
			return err
		}
		if uint16(supply.Uint64()) != curS || Resolve(uint16(borrow.Uint64())).Cmp(Resolve(curB)) >= 0 {
			return fmt.Errorf("setCaps (%s, %s) from (%d, %d): not a borrow-cap cut with the supply cap unchanged", supply, borrow, curS, curB)
		}
		return nil
	}
	return fmt.Errorf("selector %x to %s from %s", sel, to.Hex(), addr(from))
}

// hub reports a 32-byte word holding a listed hub address.
func (s *Service) hub(w []byte) bool {
	if len(w) != 32 || !bytes.Equal(w[:12], make([]byte, 12)) {
		return false
	}
	return slices.Contains(s.cfg.Hubs, common.BytesToAddress(w[12:]))
}

func setCaps(supply, borrow uint16, hub common.Address) []byte {
	return slices.Concat(selSetCaps, word(big.NewInt(int64(supply))), word(big.NewInt(int64(borrow))), hub.Bytes())
}

func (s *Service) pausedUntil(ctx context.Context, hub common.Address, at common.Hash) (time.Time, error) {
	w, err := s.read(ctx, s.cfg.P1, at, 5, "cfg(address)", hub)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(new(big.Int).SetBytes(w[4]).Int64(), 0), nil
}

func (s *Service) capsOf(ctx context.Context, hub common.Address, at common.Hash) (supply, borrow uint16, err error) {
	w, err := s.read(ctx, hub, at, 2, "caps()")
	if err != nil {
		return 0, 0, err
	}
	return uint16(new(big.Int).SetBytes(w[0]).Uint64()), uint16(new(big.Int).SetBytes(w[1]).Uint64()), nil
}

// read calls sig with address arguments at a block and returns at least n words.
func (s *Service) read(ctx context.Context, to common.Address, at common.Hash, n int, sig string, args ...common.Address) ([][]byte, error) {
	data := selector(sig)
	for _, a := range args {
		data = append(data, common.LeftPadBytes(a.Bytes(), 32)...)
	}
	return s.call(ctx, to, at, n, data)
}

func (s *Service) call(ctx context.Context, to common.Address, at common.Hash, n int, data []byte) ([][]byte, error) {
	raw, err := s.r.CallAt(ctx, ethereum.CallMsg{To: &to, Data: data}, at)
	if err != nil {
		return nil, err
	}
	if len(raw) < 32*n {
		return nil, fmt.Errorf("%x on %s: %d bytes", data[:4], to.Hex(), len(raw))
	}
	out := make([][]byte, n)
	for i := range out {
		out[i] = raw[32*i : 32*i+32]
	}
	return out, nil
}

func selector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

func word(v *big.Int) []byte { return common.LeftPadBytes(v.Bytes(), 32) }
