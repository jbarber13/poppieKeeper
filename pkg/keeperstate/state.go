// Package keeperstate is the v2 keeper's per-name memory between runs:
// the multiplier used at the last accepted push (the multiplier gate's
// reference), schedules observed while pending (Backed's reason is only
// visible then), and consecutive-skip streaks for paging.
//
// The BSC keeper keeps no state except the halt latch; v2 needs this
// (KEEP-7). The file backend serves development; production would use
// the same GCS generation-match pattern as the halt latch.
package keeperstate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/holiman/uint256"
)

// Name is one asset's state.
type Name struct {
	LastMultiplier string         `json:"last_multiplier,omitempty"` // 18dp decimal
	LastPushTime   time.Time      `json:"last_push_time,omitempty"`
	LastPushPrice  string         `json:"last_push_price,omitempty"`
	LastPushBlock  uint64         `json:"last_push_block,omitempty"` // pinned block the push was priced at
	SkipStreak     int            `json:"skip_streak,omitempty"`
	LastSkipCode   string         `json:"last_skip_code,omitempty"`
	LastSkipAt     time.Time      `json:"last_skip_at,omitempty"`
	Seen           []SeenSchedule `json:"seen_schedules,omitempty"`
	// Hold stops the keeper pricing this name until a human clears it
	// (cmd/keeper-state). Set when the keeper sees the asset paused on the
	// oracle: a pause is an emergency (D21 freeze, or an admin pause), and
	// the keeper's own push would otherwise unpause it as soon as the
	// admin re-seeds a price within the breaker.
	Hold *Hold `json:"hold,omitempty"`
}

// Hold is an operator hold on one name.
type Hold struct {
	Code   string    `json:"code"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	// Released: a human cleared the hold after review. The keeper may push
	// the name again (its push unpauses the asset on the oracle) and drops
	// the hold once it sees the asset unpaused.
	Released bool `json:"released,omitempty"`
}

// State is the whole store for one chain.
type State struct {
	Names map[string]*Name `json:"names"`
	// Issuers holds issuer-specific state (pkg/issuer), keyed by issuer
	// name, e.g. Reality's action-registry book.
	Issuers map[string]json.RawMessage `json:"issuers,omitempty"`
	// ManifestDrift is the hash of the drift set last reported against the
	// deployment manifest; empty when there was none. A new set pages.
	ManifestDrift string    `json:"manifest_drift,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Issuer decodes an issuer's state into v (left unchanged if absent).
func (s *State) Issuer(name string, v any) error {
	raw, ok := s.Issuers[name]
	if !ok || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

// SetIssuer stores an issuer's state.
func (s *State) SetIssuer(name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.Issuers == nil {
		s.Issuers = map[string]json.RawMessage{}
	}
	s.Issuers[name] = raw
	return nil
}

// Get returns (and creates) the entry for a symbol.
func (s *State) Get(symbol string) *Name {
	if s.Names == nil {
		s.Names = map[string]*Name{}
	}
	n, ok := s.Names[symbol]
	if !ok {
		n = &Name{}
		s.Names[symbol] = n
	}
	return n
}

// RecordSeen appends a pending schedule once, keeping the last 10.
func (n *Name) RecordSeen(sc SeenSchedule) bool {
	for _, s := range n.Seen {
		if s.New == sc.New && s.Activation.Equal(sc.Activation) {
			return false
		}
	}
	n.Seen = append(n.Seen, sc)
	if len(n.Seen) > 10 {
		n.Seen = n.Seen[len(n.Seen)-10:]
	}
	return true
}

// Store persists State.
type Store interface {
	Load() (*State, error)
	Save(*State) error
}

// File is a JSON file store.
type File struct{ Path string }

func (f File) Load() (*State, error) {
	raw, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{Names: map[string]*Name{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.Names == nil {
		s.Names = map[string]*Name{}
	}
	return &s, nil
}

func (f File) Save(s *State) error {
	s.UpdatedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	tmp := f.Path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}

// SeenSchedule is a pending schedule the keeper observed (with Backed's
// reason, which the API only shows while pending).
type SeenSchedule struct {
	New        string    `json:"new"` // 18dp decimal string
	Activation time.Time `json:"activation"`
	Reason     string    `json:"reason"`
	FirstSeen  time.Time `json:"first_seen"`
}

// LastMultiplierValue is the multiplier used at the last accepted push,
// or nil when there is none or the stored value is corrupt (treated as no
// reference: bootstrap, alerted).
func (n *Name) LastMultiplierValue() *uint256.Int {
	if n == nil || n.LastMultiplier == "" {
		return nil
	}
	v, err := uint256.FromDecimal(n.LastMultiplier)
	if err != nil {
		return nil
	}
	return v
}
