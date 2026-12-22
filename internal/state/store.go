package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/holiman/uint256"
)

// Load errors. Each refuses start-up.
var (
	ErrMissing  = errors.New("state missing: run `poppie state init --ack-bootstrap` (or restore a backup)")
	ErrCorrupt  = errors.New("state corrupt")
	ErrSchema   = errors.New("state schema unknown")
	ErrProfile  = errors.New("state belongs to another profile")
	ErrConflict = errors.New("state conflict: generation changed (a second writer?)")
	ErrExists   = errors.New("state already exists")
)

// Backend is a state store: the file store (Store) or GCS. Every
// implementation refuses missing, corrupt and conflicting state the same way.
type Backend interface {
	Load() (*State, error)
	Save(st *State, now time.Time) error
	Init(ackBootstrap bool, operator, reason string, now time.Time) (*State, error)
	AppendOp(op Op, labels []string) error
	ReadOps(offset int64) ([]Entry, error)
	String() string // where the state lives
}

// Store is the file store in one directory.
type Store struct {
	dir     string
	profile string
}

// Open returns the store for profile in dir.
func Open(dir, profile string) *Store { return &Store{dir: dir, profile: profile} }

func (s *Store) String() string { return s.dir }

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// lock holds an exclusive flock on state.lock until the returned func runs.
func (s *Store) lock() (func(), error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.path("state.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock state: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// Load reads state.json. Missing, corrupt, unknown-schema and other-profile
// state are distinct errors; none reads as empty state.
func (s *Store) Load() (*State, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.read()
}

func (s *Store) read() (*State, error) {
	raw, err := os.ReadFile(s.path("state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	return decode(raw, s.profile)
}

// decode parses and checks one state document.
func decode(raw []byte, profile string) (*State, error) {
	var head struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if head.Schema != Schema {
		return nil, fmt.Errorf("%w: %d (want %d)", ErrSchema, head.Schema, Schema)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var st State
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if st.Generation == 0 {
		return nil, fmt.Errorf("%w: generation 0", ErrCorrupt)
	}
	if st.Profile != profile {
		return nil, fmt.Errorf("%w: %q, want %q", ErrProfile, st.Profile, profile)
	}
	for l, n := range st.Names {
		if n == nil {
			return nil, fmt.Errorf("%w: names.%s is null", ErrCorrupt, l)
		}
		for f, v := range map[string]string{"last_multiplier": n.LastMultiplier, "last_push_price": n.LastPushPrice} {
			if _, err := uint256.FromDecimal(v); v != "" && err != nil {
				return nil, fmt.Errorf("%w: names.%s.%s %q: %v", ErrCorrupt, l, f, v, err)
			}
		}
	}
	st.normalise()
	return &st, nil
}

// Save writes st if the file's generation still equals st.Generation, then
// increments st.Generation. A mismatch is ErrConflict.
func (s *Store) Save(st *State, now time.Time) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.read()
	if err != nil {
		return fmt.Errorf("%w: reread before save: %v", ErrConflict, err)
	}
	if cur.Generation != st.Generation {
		return fmt.Errorf("%w: file %d, ours %d", ErrConflict, cur.Generation, st.Generation)
	}
	next := *st
	next.Generation++
	next.UpdatedAt = now.UTC()
	// Once the rename lands the file holds next, whatever the directory
	// sync then says: st must follow it, or the next save is a false conflict.
	return s.write(&next, func() { st.Generation, st.UpdatedAt = next.Generation, next.UpdatedAt })
}

// Init creates the first state. It refuses without an acknowledgement, an
// operator and a reason, or when state already exists.
func (s *Store) Init(ackBootstrap bool, operator, reason string, now time.Time) (*State, error) {
	st, err := first(s.profile, ackBootstrap, operator, reason, now)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := os.Stat(s.path("state.json")); err == nil {
		return nil, ErrExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := s.write(st, func() {}); err != nil {
		return nil, err
	}
	return st, nil
}

// first returns the acknowledged first state (generation 1).
func first(profile string, ackBootstrap bool, operator, reason string, now time.Time) (*State, error) {
	if !ackBootstrap {
		return nil, errors.New("state init needs --ack-bootstrap: the first cycle accepts every current multiplier unchecked")
	}
	if operator == "" || reason == "" {
		return nil, errors.New("state init needs an operator and a reason")
	}
	st := New(profile, Init{Operator: operator, Reason: reason, At: now.UTC()})
	st.Generation, st.UpdatedAt = 1, now.UTC()
	return st, nil
}

// encode is the stored form of st.
func encode(st *State) ([]byte, error) {
	raw, err := json.MarshalIndent(st, "", "  ")
	return append(raw, '\n'), err
}

// write replaces state.json atomically: unique temp file, fsync, rename,
// fsync dir. renamed runs right after the rename.
func (s *Store) write(st *State, renamed func()) error {
	raw, err := encode(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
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
	if err := os.Rename(tmp.Name(), s.path("state.json")); err != nil {
		return err
	}
	renamed()
	return syncDir(s.dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
