package monitor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/state"
)

// Schema is the monitor state schema.
const Schema = 1

// ErrMissing refuses start-up: the monitor never falls back to a lookback
// (Monitor.md 2.3).
var ErrMissing = errors.New("monitor state missing: run `monitor state init --from-deploy` (scan from the deployment block) " +
	"or `monitor state init --from-head --ack-bootstrap` (skip history), with --operator and --reason, or restore a backup")

// State is what the watcher remembers.
type State struct {
	Schema     int        `json:"schema"`
	Generation uint64     `json:"generation"`
	Profile    string     `json:"profile"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Init       state.Init `json:"init"`
	// Cursor is the last fully scanned block; Checkpoints are earlier
	// cursors a reorg rewinds to (oldest first).
	Cursor      state.Cursor   `json:"cursor"`
	Checkpoints []state.Cursor `json:"checkpoints,omitempty"`
	// Seen: "tx:logindex" -> block of every log routed, kept back to the
	// oldest checkpoint (a rescan routes nothing twice).
	Seen map[string]uint64 `json:"seen"`
	// Actions: registry action id -> digest of its last ActionUpdated (M-95).
	Actions map[common.Hash]common.Hash `json:"actions"`
	// Open: standing condition marks, last sent time.
	Open map[string]time.Time `json:"open"`
	// LastRefresh is the block time of the last PricesRefreshed (M-23).
	LastRefresh time.Time `json:"last_refresh,omitzero"`
	// Freeze is the freeze service's state, so a restart resumes renewals.
	Freeze FreezeState `json:"freeze,omitzero"`
}

// FreezeState is what the freeze service remembers (POP-127).
type FreezeState struct {
	// Incidents are the open D21 incidents by hub.
	Incidents map[common.Address]Incident `json:"incidents,omitempty"`
	// Pending are F1-fallback checks not yet due.
	Pending []Trigger `json:"pending,omitempty"`
	// Closed is when each hub's last incident closed (M-60).
	Closed map[common.Address]time.Time `json:"closed,omitempty"`
}

// Incident is one hub under a D21 P1 pause.
type Incident struct {
	// ID tells a hub's successive incidents apart: a pause sent for an
	// earlier one neither absorbs nor closes it.
	ID      uint64    `json:"id,omitempty"`
	Trigger Trigger   `json:"trigger"` // the trigger that opened it
	Opened  time.Time `json:"opened"`
	// PausedUntil is the P1 pause end last read or set; zero before the first pause.
	PausedUntil time.Time `json:"paused_until,omitzero"`
	// Triggers are the trigger transactions the incident absorbed, in order.
	Triggers []common.Hash `json:"triggers,omitempty"`
}

func (s *State) normalise() {
	if s.Seen == nil {
		s.Seen = map[string]uint64{}
	}
	if s.Actions == nil {
		s.Actions = map[common.Hash]common.Hash{}
	}
	if s.Open == nil {
		s.Open = map[string]time.Time{}
	}
}

// Checkpoint records the cursor as a rewind point (at most one every
// depth/16 blocks, kept back to depth) and prunes Seen below the oldest.
func (s *State) Checkpoint(depth uint64) {
	c := s.Cursor
	if c.Hash == (common.Hash{}) {
		return
	}
	cps := s.Checkpoints
	if len(cps) == 0 || c.Number >= cps[len(cps)-1].Number+max(1, depth/16) {
		cps = append(cps, c)
	}
	for len(cps) > 1 && cps[1].Number+depth <= c.Number {
		cps = cps[1:]
	}
	s.Checkpoints = cps
	for k, b := range s.Seen {
		if b < cps[0].Number {
			delete(s.Seen, k)
		}
	}
}

// Store is the file store: monitor.json in a directory (flock, generation
// compare-and-swap, atomic replace), as internal/state.Store.
type Store struct {
	dir, profile string
}

// OpenStore returns the store for profile in dir.
func OpenStore(dir, profile string) *Store { return &Store{dir: dir, profile: profile} }

func (s *Store) String() string { return filepath.Join(s.dir, "monitor.json") }

func (s *Store) lock() (func(), error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "monitor.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// Load reads the state; missing, corrupt, unknown-schema and other-profile
// state are errors, never empty state.
func (s *Store) Load() (*State, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.read()
}

func (s *Store) read() (*State, error) {
	raw, err := os.ReadFile(s.String())
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var st State
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("%w: %v", state.ErrCorrupt, err)
	}
	switch {
	case st.Schema != Schema:
		return nil, fmt.Errorf("%w: %d", state.ErrSchema, st.Schema)
	case st.Generation == 0:
		return nil, fmt.Errorf("%w: generation 0", state.ErrCorrupt)
	case st.Profile != s.profile:
		return nil, fmt.Errorf("%w: %q", state.ErrProfile, st.Profile)
	}
	st.normalise()
	return &st, nil
}

// Save writes st if the file's generation still equals st.Generation.
func (s *Store) Save(st *State, now time.Time) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.read()
	if err != nil {
		return fmt.Errorf("%w: reread before save: %v", state.ErrConflict, err)
	}
	if cur.Generation != st.Generation {
		return fmt.Errorf("%w: file %d, ours %d", state.ErrConflict, cur.Generation, st.Generation)
	}
	next := *st
	next.Generation++
	next.UpdatedAt = now.UTC()
	if err := s.write(&next); err != nil {
		return err
	}
	st.Generation, st.UpdatedAt = next.Generation, next.UpdatedAt
	return nil
}

// Init creates the first state with the cursor at c (the block before the
// deployment, or an acknowledged head). It refuses without an operator and
// a reason, or when state exists.
func (s *Store) Init(c state.Cursor, operator, reason string, now time.Time) (*State, error) {
	if operator == "" || reason == "" {
		return nil, errors.New("state init needs --operator and --reason")
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := os.Stat(s.String()); err == nil {
		return nil, state.ErrExists
	}
	st := &State{Schema: Schema, Generation: 1, Profile: s.profile, UpdatedAt: now.UTC(),
		Init: state.Init{Operator: operator, Reason: reason, At: now.UTC()}, Cursor: c}
	st.normalise()
	return st, s.write(st)
}

func (s *Store) write(st *State) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "monitor-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.String()); err != nil {
		return err
	}
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
