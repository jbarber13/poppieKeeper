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
)

var (
	selPause   = selector("pause(address,uint256)")
	selSetCaps = selector("setCaps(uint16,uint16)")
	errNoCaps  = errors.New("cap freeze needed (hook not P1) but no governor or cap key is configured")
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
	// HubOf maps a collateral asset or escrow to its hub (F1 fallback).
	HubOf map[common.Address]common.Address
	Tick  time.Duration // queue and F1 cadence (default 2 s)
	Renew time.Duration // renewal check cadence (default 1 min)
}

// ConfigOf builds the configuration from the manifest's hub list.
func ConfigOf(m monitor.Manifest, governor *common.Address) Config {
	c := Config{P1: m.P1.Address, Oracle: m.Oracle.Address, Governor: governor, HubOf: map[common.Address]common.Address{}}
	for _, h := range m.Hubs {
		c.Hubs = append(c.Hubs, h.Address)
		for _, col := range h.Collateral {
			c.HubOf[col.Asset], c.HubOf[col.Escrow] = h.Address, h.Address
		}
	}
	return c
}

// CheckKeys refuses freeze keys that are equal or that are the keeper
// (the profile's expected_keeper or the manifest's) or the oracle admin.
func CheckKeys(keys []common.Address, expectedKeeper common.Address, m monitor.Manifest) error {
	forbidden := map[string]common.Address{"keeper (profile expected_keeper)": expectedKeeper,
		"keeper (manifest)": m.Roles.OracleKeeper, "oracle admin": m.Roles.OracleAdmin}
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
	return nil
}

type job struct {
	action   string // "pause" or "caps"
	hub      common.Address
	t        monitor.Trigger
	detected time.Time
	attempts int
}

// Service is the freeze service. Freeze, Release and State do not block;
// Run does every read and send on one goroutine.
type Service struct {
	cfg            Config
	r              Reader
	guardian, caps Sender
	route          func([]monitor.Finding)
	log            *slog.Logger
	now            func() time.Time
	pause          time.Duration

	mu        sync.Mutex
	st        monitor.FreezeState
	queue     []*job
	running   *job
	detected  map[string]time.Time
	wake      chan struct{}
	lastRenew time.Time
}

// New reads P1's maxPauseDuration and refuses an inconsistent key set. caps
// may be nil only with no governor; route pages (monitor Router.Events).
func New(ctx context.Context, cfg Config, r Reader, guardian, caps Sender, route func([]monitor.Finding), log *slog.Logger, now func() time.Time) (*Service, error) {
	switch {
	case guardian == nil:
		return nil, errors.New("freeze: a guardian key is required")
	case (caps == nil) != (cfg.Governor == nil):
		return nil, errors.New("freeze: a cap key needs a governor in the monitor configuration, and a governor needs a cap key")
	}
	cfg.Tick, cfg.Renew = or(cfg.Tick, 2*time.Second), or(cfg.Renew, time.Minute)
	s := &Service{cfg: cfg, r: r, guardian: guardian, caps: caps, route: route, log: log, now: now,
		st: monitor.FreezeState{Incidents: map[common.Address]monitor.Incident{}}, detected: map[string]time.Time{}, wake: make(chan struct{}, 1)}
	head, err := r.Head(ctx)
	if err != nil {
		return nil, err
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
	log.Info("freeze service ready", "event", "freeze_start", "guardian", guardian.Address().Hex(), "cap_key", addr(caps),
		"pause_s", int(s.pause.Seconds()), "hubs", len(cfg.Hubs))
	return s, nil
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
// incidents re-check the cap freeze (idempotent).
func (s *Service) Resume(st monitor.FreezeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hub, inc := range st.Incidents {
		s.st.Incidents[hub] = inc
		if inc.Trigger.Kind == monitor.F2 {
			s.enqueue("caps", hub, inc.Trigger)
		}
	}
	s.st.Pending = append(s.st.Pending, st.Pending...)
	s.poke()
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
	} else {
		for _, hub := range s.cfg.Hubs {
			s.open(hub, t)
			s.enqueue("pause", hub, t)
			s.enqueue("caps", hub, t)
		}
	}
	s.poke()
}

// Release closes hub's incident: P1 HubUnpaused (M-61). Renewals stop.
func (s *Service) Release(hub common.Address) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, open := s.st.Incidents[hub]
	delete(s.st.Incidents, hub)
	s.queue = slices.DeleteFunc(s.queue, func(j *job) bool { return j.action == "pause" && j.hub == hub })
	s.log.Info("incident closed: HubUnpaused", "event", "freeze_release", "hub", hub.Hex(), "was_open", open)
}

// State is a copy of the state to persist.
func (s *Service) State() monitor.FreezeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := monitor.FreezeState{Pending: slices.Clone(s.st.Pending)}
	if len(s.st.Incidents) > 0 {
		out.Incidents = map[common.Address]monitor.Incident{}
		for k, v := range s.st.Incidents {
			out.Incidents[k] = v
		}
	}
	return out
}

func key(t monitor.Trigger) string { return fmt.Sprintf("%s:%s:%d", t.ID, t.Tx.Hex(), t.LogIndex) }

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) open(hub common.Address, t monitor.Trigger) {
	if _, ok := s.st.Incidents[hub]; !ok {
		s.st.Incidents[hub] = monitor.Incident{Trigger: t, Opened: s.now().UTC()}
	}
}

// enqueue queues an action; a P1 pause already queued or in flight for the
// hub absorbs a second one (logged). Called with mu held.
func (s *Service) enqueue(action string, hub common.Address, t monitor.Trigger) {
	j := &job{action: action, hub: hub, t: t, detected: s.detected[key(t)]}
	if j.detected.IsZero() {
		j.detected = s.now()
	}
	if action == "pause" && s.pausing(hub) {
		s.timing(j, timing{outcome: "deduped: a pause for this hub is in flight"})
		return
	}
	s.queue = append(s.queue, j)
}

// pausing reports a pause of hub queued or in flight. Called with mu held.
func (s *Service) pausing(hub common.Address) bool {
	for _, q := range append([]*job{s.running}, s.queue...) {
		if q != nil && q.action == "pause" && q.hub == hub {
			return true
		}
	}
	return false
}

// Run works the queue, the F1 checks and the renewals until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.Tick)
	defer t.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-t.C:
		}
	}
}

// Step runs the due F1 checks, every Renew the renewal check, then the jobs
// queued once (failures retry on the next step).
func (s *Service) Step(ctx context.Context) {
	s.checkF1(ctx)
	if now := s.now(); now.Sub(s.lastRenew) >= s.cfg.Renew {
		s.lastRenew = now
		s.renew(ctx)
	}
	s.mu.Lock()
	n := len(s.queue)
	s.mu.Unlock()
	for range n {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			break
		}
		j := s.queue[0]
		s.queue, s.running = s.queue[1:], j
		s.mu.Unlock()
		s.do(ctx, j)
	}
}

func (s *Service) do(ctx context.Context, j *job) {
	var err error
	if j.action == "pause" {
		err = s.pauseHub(ctx, j)
	} else {
		err = s.capFreeze(ctx, j)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = nil
	if err == nil {
		return
	}
	j.attempts++
	final := j.attempts >= Attempts || errors.Is(err, errNoCaps)
	reason := fmt.Sprintf("attempt %d of %d failed", j.attempts, Attempts)
	switch {
	case final && j.action == "pause":
		reason += "; given up until the next renewal check (the incident stays open)"
	case final:
		reason += "; given up: cut the borrow cap by hand (R16)"
	default:
		s.queue = append(s.queue, j)
	}
	s.route([]monitor.Finding{{ID: "M-87", Sev: monitor.Page, Contract: j.hub, Label: "freeze " + j.action, Event: j.action + " failed",
		Args: err.Error(), Subject: j.action + " " + j.hub.Hex(), Reason: reason + "; trigger " + j.t.ID + " " + j.t.Tx.Hex(), Runbook: "R3",
		Expected: "the D21 action lands within 30 s", Block: j.t.Block}})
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
		s.paused(j.hub, until)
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
	if until, err = s.pausedUntil(ctx, j.hub, r.BlockHash); err != nil {
		return err
	}
	if renewDue(until, head.Time, s.pause) {
		return fmt.Errorf("tx %s landed but P1 reads paused until %s", r.Hash.Hex(), until.UTC().Format(time.RFC3339))
	}
	tm.outcome = "paused until " + until.UTC().Format(time.RFC3339)
	s.paused(j.hub, until)
	sev := monitor.Page
	if j.t.ID == "renewal" {
		sev = monitor.Alert
	}
	s.route([]monitor.Finding{{ID: "D21", Sev: sev, Contract: s.cfg.P1, Label: "freeze", Event: "P1 pause", Tx: r.Hash, Block: r.Block,
		Args: fmt.Sprintf("hub=%s until=%s", j.hub.Hex(), until.UTC().Format(time.RFC3339)), Runbook: "R3, R15",
		Reason: "trigger " + j.t.ID + " " + j.t.Tx.Hex(), Sender: s.guardian.Address()}})
	return nil
}

func (s *Service) paused(hub common.Address, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inc, ok := s.st.Incidents[hub]; ok {
		inc.PausedUntil = until.UTC()
		s.st.Incidents[hub] = inc
	}
}

// capFreeze lowers the hub's borrow cap to FreezeCap(totalBorrows), supply
// cap unchanged, when P1 is not the hook at the trigger block or now (an
// unreadable hook counts as not P1).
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
	if !s.hookNotP1(ctx, j, head) {
		tm.decided, tm.outcome = s.now(), "hook is P1: no cap freeze"
		return nil
	}
	if s.caps == nil || s.cfg.Governor == nil {
		return errNoCaps
	}
	supply, borrow, err := s.capsOf(ctx, j.hub, head.Hash)
	if err != nil {
		return err
	}
	w, err := s.read(ctx, j.hub, head.Hash, 1, "totalBorrows()")
	if err != nil {
		return err
	}
	borrows := new(big.Int).SetBytes(w[0])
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
		return err
	}
	tm.tx = r.Hash
	gotS, gotB, err := s.capsOf(ctx, j.hub, r.BlockHash)
	if err != nil {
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

func (s *Service) hookNotP1(ctx context.Context, j *job, head issuer.Block) bool {
	blocks := []common.Hash{head.Hash}
	if j.t.Block != 0 {
		b, err := s.r.BlockAt(ctx, j.t.Block)
		if err != nil {
			return true
		}
		blocks = append(blocks, b.Hash)
	}
	for _, h := range blocks {
		w, err := s.read(ctx, j.hub, h, 1, "hookConfig()")
		if err != nil || common.BytesToAddress(w[0]) != s.cfg.P1 {
			return true
		}
	}
	return false
}

// checkF1 runs the F1-fallback checks 30 s (chain time) after their
// trigger: an asset the keeper has not paused gets its hub P1-paused (every
// hub when the asset is not in the manifest, or the read fails).
func (s *Service) checkF1(ctx context.Context) {
	s.mu.Lock()
	n := len(s.st.Pending)
	s.mu.Unlock()
	if n == 0 {
		return
	}
	head, err := s.r.Head(ctx)
	if err != nil {
		s.log.Warn("F1 fallback check waits: head unreadable", "event", "freeze_f1_wait", "error", err.Error())
		return
	}
	s.mu.Lock()
	var due []monitor.Trigger
	s.st.Pending = slices.DeleteFunc(s.st.Pending, func(t monitor.Trigger) bool {
		if head.Time.Before(t.BlockTime.Add(F1Wait)) {
			return false
		}
		due = append(due, t)
		return true
	})
	s.mu.Unlock()
	for _, t := range due {
		w, err := s.read(ctx, s.cfg.Oracle, head.Hash, 2, "getAssetConfig(address)", t.Target)
		if err == nil && new(big.Int).SetBytes(w[1]).Sign() != 0 {
			s.timing(&job{action: "f1-check", t: t, detected: s.detected[key(t)]}, timing{decided: s.now(), outcome: "the keeper paused the asset (F1): nothing sent"})
			continue
		}
		hubs := s.cfg.Hubs
		if hub, ok := s.cfg.HubOf[t.Target]; ok && err == nil {
			hubs = []common.Address{hub}
		}
		s.mu.Lock()
		for _, hub := range hubs {
			s.open(hub, t)
			s.enqueue("pause", hub, t)
		}
		s.mu.Unlock()
		s.log.Warn("F1 not landed 30 s after AdminPriceForced: P1 pause queued", "event", "freeze_f1_fallback", "asset", t.Target.Hex(),
			"trigger_tx", t.Tx.Hex(), "hubs", len(hubs), "read_error", fmt.Sprint(err))
	}
}

// renew queues a pause for every open incident with less than a third of
// the duration left, and closes one whose pause was lifted (paused until 0
// after a pause: HubUnpaused not yet scanned).
func (s *Service) renew(ctx context.Context) {
	s.mu.Lock()
	open := maps(s.st.Incidents)
	s.mu.Unlock()
	if len(open) == 0 {
		return
	}
	head, err := s.r.Head(ctx)
	if err != nil {
		s.log.Warn("renewal check waits: head unreadable", "event", "freeze_renew_wait", "error", err.Error())
		return
	}
	for hub, inc := range open {
		until, err := s.pausedUntil(ctx, hub, head.Hash)
		s.mu.Lock()
		switch {
		case err == nil && until.Unix() == 0 && !inc.PausedUntil.IsZero():
			delete(s.st.Incidents, hub)
			s.log.Info("incident closed: P1 reads unpaused", "event", "freeze_release", "hub", hub.Hex())
		case (err != nil || renewDue(until, head.Time, s.pause)) && !s.pausing(hub):
			s.enqueue("pause", hub, monitor.Trigger{Kind: monitor.F2, ID: "renewal", Contract: s.cfg.P1, BlockTime: head.Time})
		}
		s.mu.Unlock()
	}
	s.poke()
}

func maps(m map[common.Address]monitor.Incident) map[common.Address]monitor.Incident {
	out := make(map[common.Address]monitor.Incident, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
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
	raw, err := s.r.CallAt(ctx, ethereum.CallMsg{To: &to, Data: data}, at)
	if err != nil {
		return nil, err
	}
	if len(raw) < 32*n {
		return nil, fmt.Errorf("%s on %s: %d bytes", sig, to.Hex(), len(raw))
	}
	out := make([][]byte, n)
	for i := range out {
		out[i] = raw[32*i : 32*i+32]
	}
	return out, nil
}

func selector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

func word(v *big.Int) []byte { return common.LeftPadBytes(v.Bytes(), 32) }
