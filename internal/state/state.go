// Package state is the keeper's one persisted document (schema 1), the
// operator log, and their stores: a directory (flock, generation CAS, atomic
// replace) or a GCS bucket (generation preconditions).
package state

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// Schema is the current schema version.
const Schema = 1

// MaxRuns is how many run summaries are kept.
const MaxRuns = 10

// State is everything the keeper remembers between cycles.
type State struct {
	Schema     int       `json:"schema"`
	Generation uint64    `json:"generation"`
	Profile    string    `json:"profile"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Init records the acknowledged bootstrap that created this state.
	Init Init `json:"init"`

	Names    map[string]*Name `json:"names"`
	Halt     Halt             `json:"halt"`
	D21      D21              `json:"d21"`
	Reality  RealityBook      `json:"reality"`
	Calendar []CalendarEvent  `json:"calendar"`
	Follower Cursor           `json:"follower"`
	// Checkpoints are earlier follower cursors a reorg rewinds to (oldest first).
	Checkpoints []Cursor `json:"checkpoints,omitempty"`
	// Alerts are dedupe marks: last sent time by "code|subject".
	Alerts   map[string]time.Time `json:"alerts"`
	Runs     []Run                `json:"runs"`
	Operator Operator             `json:"operator"`
}

// Init is who created the state and why.
type Init struct {
	Operator string    `json:"operator"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
}

// Name is one asset's state, keyed by label.
type Name struct {
	LastMultiplier string    `json:"last_multiplier,omitempty"` // 18 dp decimal
	LastPushTime   time.Time `json:"last_push_time,omitzero"`
	LastPushPrice  string    `json:"last_push_price,omitempty"`
	LastPushBlock  uint64    `json:"last_push_block,omitempty"`
	SkipStreak     int       `json:"skip_streak"`
	LastSkipCode   string    `json:"last_skip_code,omitempty"`
	LastSkipAt     time.Time `json:"last_skip_at,omitzero"`
	Hold           *Hold     `json:"hold,omitempty"`
}

// LastMultiplierValue is the multiplier of the last accepted push, or nil
// when there is none (no reference: bootstrap). Loading refuses an
// unreadable one (K-52).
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

// Hold stops pricing a name until an operator releases it. Released holds
// are dropped once the asset is seen unpaused.
type Hold struct {
	Code     string    `json:"code"`
	Reason   string    `json:"reason"`
	Since    time.Time `json:"since"`
	Released bool      `json:"released,omitempty"`
}

// Halt is the halt latch.
type Halt struct {
	Tripped       bool      `json:"tripped"`
	Reason        string    `json:"reason,omitempty"`
	At            time.Time `json:"at,omitzero"`
	FailureStreak int       `json:"failure_streak"`
}

// D21 is the emergency freeze record.
type D21 struct {
	// Frozen: assets paused by the keeper, by label.
	Frozen map[string]Frozen `json:"frozen"`
	// Pauses: send times inside the rate-limit window.
	Pauses []time.Time `json:"pauses,omitempty"`
	// Since: AdminPriceForced events at or before this block predate the
	// keeper (set once, at the first start) and are not acted on.
	Since uint64 `json:"since,omitempty"`
	// Pending: pauses not sent yet, in trigger order (the follower cursor
	// is already past their triggers).
	Pending []PendingPause `json:"pending,omitempty"`
}

// PendingPause is one queued pause.
type PendingPause struct {
	Asset    common.Address `json:"asset"`
	Trigger  common.Hash    `json:"trigger"` // AdminPriceForced tx
	Index    uint           `json:"index"`   // its log index
	Block    uint64         `json:"block"`
	Attempts int            `json:"attempts,omitempty"` // failed sends
}

// Frozen is one asset the keeper paused.
type Frozen struct {
	Asset   common.Address `json:"asset"`
	At      time.Time      `json:"at"`
	Tx      common.Hash    `json:"tx"`
	Trigger common.Hash    `json:"trigger"` // AdminPriceForced tx
}

// Cursor is the last block the follower processed: every issuer's state
// holds the watched logs up to and including it.
type Cursor struct {
	Number uint64      `json:"number"`
	Hash   common.Hash `json:"hash"`
}

// Run is one cycle's summary (the /status runs entry).
type Run struct {
	ID       string     `json:"file"`
	At       time.Time  `json:"at"`
	Pushed   []string   `json:"pushed"`
	Skipped  []Skip     `json:"skipped"`
	Txs      []Tx       `json:"txs"`
	Errors   []RunError `json:"errors"`
	Duration string     `json:"duration"`
}

// Skip is one name not pushed.
type Skip struct {
	Label  string `json:"label"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// Tx is one landed transaction.
type Tx struct {
	Hash  string `json:"hash"`
	Block uint64 `json:"block"`
}

// RunError is one alert or failure raised by a cycle.
type RunError struct {
	Sev     string `json:"sev"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Asset   string `json:"asset,omitempty"`
}

// Operator is the operator-log bookkeeping.
type Operator struct {
	// Offset is the byte offset in operator.log up to which entries are applied.
	Offset int64 `json:"offset"`
	// Audit is the most recent applied entries (newest last).
	Audit []Applied `json:"audit,omitempty"`
}

// Applied is an operator entry as applied.
type Applied struct {
	Op
	Offset int64  `json:"offset"`
	Code   string `json:"code,omitempty"` // CodeCommandRejected when not applied
	Error  string `json:"error,omitempty"`
}

// MaxAudit is how many applied entries state keeps.
const MaxAudit = 100

// New returns an empty schema-1 state for profile.
func New(profile string, init Init) *State {
	s := &State{Schema: Schema, Profile: profile, Init: init}
	s.normalise()
	return s
}

func (s *State) normalise() {
	if s.Names == nil {
		s.Names = map[string]*Name{}
	}
	if s.D21.Frozen == nil {
		s.D21.Frozen = map[string]Frozen{}
	}
	if s.Alerts == nil {
		s.Alerts = map[string]time.Time{}
	}
	s.Reality.Init()
}

// Name returns (creating) the entry for label.
func (s *State) Name(label string) *Name {
	if s.Names == nil {
		s.Names = map[string]*Name{}
	}
	n, ok := s.Names[label]
	if !ok {
		n = &Name{}
		s.Names[label] = n
	}
	return n
}

// Clone returns a deep copy.
func (s *State) Clone() *State {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("state: marshal: %v", err))
	}
	var c State
	if err := json.Unmarshal(raw, &c); err != nil {
		panic(fmt.Sprintf("state: unmarshal: %v", err))
	}
	c.normalise()
	return &c
}

// RecordFailure counts a failed cycle and trips the latch at threshold.
// It reports whether this call tripped it.
func (s *State) RecordFailure(reason string, now time.Time, threshold int) bool {
	s.Halt.FailureStreak++
	if s.Halt.Tripped || threshold <= 0 || s.Halt.FailureStreak < threshold {
		return false
	}
	s.Halt.Tripped, s.Halt.At = true, now
	s.Halt.Reason = fmt.Sprintf("%d consecutive failed cycles; last: %s", s.Halt.FailureStreak, reason)
	return true
}

// RecordSuccess resets the failure streak.
func (s *State) RecordSuccess() { s.Halt.FailureStreak = 0 }

// AddRun records a run summary, keeping the newest MaxRuns (newest first).
func (s *State) AddRun(r Run) {
	s.Runs = append([]Run{r}, s.Runs...)
	if len(s.Runs) > MaxRuns {
		s.Runs = s.Runs[:MaxRuns]
	}
}

// CalendarType is a corporate-action type.
type CalendarType string

const (
	Split        CalendarType = "split"         // Ratio = new shares per old share (>1)
	ReverseSplit CalendarType = "reverse_split" // Ratio < 1
	Dividend     CalendarType = "dividend"
	SpinOff      CalendarType = "spin_off"
	// Approval is a manual approval of one specific multiplier change (Ratio required).
	Approval CalendarType = "approval"
)

// CalendarEvent is one reviewed corporate action.
type CalendarEvent struct {
	Ticker string       `json:"ticker"`
	Type   CalendarType `json:"type"`
	ExDate time.Time    `json:"ex_date"`
	// Ratio is the expected multiplier ratio new/old (0: unknown).
	Ratio float64 `json:"ratio,omitempty"`
	// Amount is a cash dividend per share (USD).
	Amount float64 `json:"amount,omitempty"`
	Note   string  `json:"note,omitempty"`
}

// Key identifies one calendar entry.
func (e CalendarEvent) Key() string {
	return fmt.Sprintf("%s|%s|%s|%g", strings.ToUpper(e.Ticker), e.Type, e.ExDate.UTC().Format("2006-01-02"), e.Ratio)
}

// Validate checks one entry.
func (e CalendarEvent) Validate() error {
	if e.Ticker == "" || e.ExDate.IsZero() {
		return fmt.Errorf("calendar entry needs ticker and ex_date")
	}
	switch e.Type {
	case Split, ReverseSplit, Approval:
		if e.Ratio <= 0 {
			return fmt.Errorf("calendar %s needs a positive ratio", e.Type)
		}
	case Dividend, SpinOff:
		if e.Ratio < 0 || e.Amount < 0 {
			return fmt.Errorf("calendar %s: negative ratio or amount", e.Type)
		}
	default:
		return fmt.Errorf("calendar type %q unknown", e.Type)
	}
	return nil
}

// CalendarBetween returns entries for ticker with ex-date in [from, to].
func CalendarBetween(cal []CalendarEvent, ticker string, from, to time.Time) []CalendarEvent {
	var out []CalendarEvent
	for _, e := range cal {
		if strings.EqualFold(e.Ticker, ticker) && !e.ExDate.Before(from) && !e.ExDate.After(to) {
			out = append(out, e)
		}
	}
	return out
}
