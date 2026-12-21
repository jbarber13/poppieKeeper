package state

import (
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// RealityKind is a registry action type.
type RealityKind uint8

const (
	KindRebase       RealityKind = 0 // split or reverse split (uiMultiplier step)
	KindNameChange   RealityKind = 1
	KindDistribution RealityKind = 2 // dividend, paid outside the token
)

// RealityAction is one registry action.
type RealityAction struct {
	ID       common.Hash    `json:"id"`
	Token    common.Address `json:"token"`
	Kind     RealityKind    `json:"kind"`
	TypeName string         `json:"type"`
	// FromBps and ToBps are the Rebase ratio (10000 -> 30000 = x3).
	FromBps     uint64    `json:"from_bps,omitempty"`
	ToBps       uint64    `json:"to_bps,omitempty"`
	EffectiveAt time.Time `json:"effective_at"`
	// Status from the event: 0 Valid, 1 Invalid (cancelled by update), 2 Executed.
	Status uint8 `json:"status,omitempty"`

	CreatedBlock   uint64      `json:"created_block,omitempty"`
	ExecutedBlock  uint64      `json:"executed_block,omitempty"`
	ExecutedAt     time.Time   `json:"executed_at,omitzero"`
	ExecutedTx     common.Hash `json:"executed_tx,omitzero"`
	CancelledBlock uint64      `json:"cancelled_block,omitempty"`
}

// Ratio is the multiplier step the action applies (new/old).
func (a RealityAction) Ratio() float64 {
	if a.FromBps == 0 {
		return 0
	}
	return float64(a.ToBps) / float64(a.FromBps)
}

func (a RealityAction) Executed() bool  { return a.ExecutedBlock != 0 }
func (a RealityAction) Cancelled() bool { return a.CancelledBlock != 0 }

func (a RealityAction) String() string {
	return fmt.Sprintf("%s %s %d->%d effective %s", a.ID.Hex()[:10], a.TypeName, a.FromBps, a.ToBps, a.EffectiveAt.UTC().Format(time.RFC3339))
}

// RealityTrip is a control change that halts Reality names until an
// operator clears it (clear-trip).
type RealityTrip struct {
	Kind   string         `json:"kind"`           // registry_replaced or beacon_upgraded
	Token  common.Address `json:"token,omitzero"` // zero: every Reality name
	Block  uint64         `json:"block"`
	Tx     common.Hash    `json:"tx"`
	Detail string         `json:"detail"`
}

// RealityBook is the Reality registry view. It holds logs up to the
// follower cursor (State.Follower).
type RealityBook struct {
	Actions map[common.Hash]*RealityAction `json:"actions"` // Rebase actions only
	Trips   []RealityTrip                  `json:"trips,omitempty"`
	// Consumed: executed actions already used to explain an accepted step.
	Consumed map[common.Hash]time.Time `json:"consumed"`
	// CalendarUsed: calendar entry key -> the action it explained.
	CalendarUsed map[string]common.Hash `json:"calendar_used"`
	// Alerted: one-shot alerts already sent (kind:id).
	Alerted map[string]time.Time `json:"alerted"`
	// Delisted: tokens seen with isDelisted() true. Sticky until cleared.
	Delisted map[common.Address]time.Time `json:"delisted"`
	// Journal: every log applied since the oldest checkpoint, in chain
	// order, with what it changed (a reorg undoes it; a rescan skips it).
	Journal []RealityUndo `json:"journal,omitempty"`
}

// RealityUndo is one applied log and the book change it made.
type RealityUndo struct {
	Block uint64      `json:"block"`
	Tx    common.Hash `json:"tx"`
	Index uint        `json:"index"`
	// Action is the action the log changed, Prev that action before (nil:
	// it did not exist).
	Action common.Hash    `json:"action,omitzero"`
	Prev   *RealityAction `json:"prev,omitempty"`
	// Trip: the log appended a trip.
	Trip bool `json:"trip,omitempty"`
}

// Applied reports whether the log (tx, index) is in the journal.
func (b *RealityBook) Applied(tx common.Hash, index uint) bool {
	for _, u := range b.Journal {
		if u.Tx == tx && u.Index == index {
			return true
		}
	}
	return false
}

// Checkpoint records the follower cursor as a rewind point, at most one
// every depth/16 blocks. It keeps the newest point at least depth behind
// the cursor and every newer one, and drops journal entries at or below
// the oldest point kept.
func (s *State) Checkpoint(depth uint64) {
	c := s.Follower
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
	j := s.Reality.Journal
	for len(j) > 0 && j[0].Block <= cps[0].Number {
		j = j[1:]
	}
	s.Reality.Journal = j
}

// Rewind undoes, newest first, the book changes of logs after c and moves
// the follower cursor back to c (a checkpoint still canonical after a
// reorg). It returns how many logs it undid.
func (s *State) Rewind(c Cursor) int {
	b := &s.Reality
	b.Init()
	n := 0
	for len(b.Journal) > 0 && b.Journal[len(b.Journal)-1].Block > c.Number {
		u := b.Journal[len(b.Journal)-1]
		b.Journal = b.Journal[:len(b.Journal)-1]
		n++
		switch {
		case u.Trip:
			for i := len(b.Trips) - 1; i >= 0; i-- {
				if b.Trips[i].Block == u.Block && b.Trips[i].Tx == u.Tx {
					b.Trips = append(b.Trips[:i], b.Trips[i+1:]...)
					break
				}
			}
		case u.Action != (common.Hash{}) && u.Prev == nil:
			delete(b.Actions, u.Action)
		case u.Action != (common.Hash{}):
			prev := *u.Prev
			b.Actions[u.Action] = &prev
		}
	}
	for len(s.Checkpoints) > 0 && s.Checkpoints[len(s.Checkpoints)-1].Number > c.Number {
		s.Checkpoints = s.Checkpoints[:len(s.Checkpoints)-1]
	}
	s.Follower = c
	return n
}

// Init allocates nil maps.
func (b *RealityBook) Init() {
	if b.Actions == nil {
		b.Actions = map[common.Hash]*RealityAction{}
	}
	if b.Consumed == nil {
		b.Consumed = map[common.Hash]time.Time{}
	}
	if b.CalendarUsed == nil {
		b.CalendarUsed = map[string]common.Hash{}
	}
	if b.Alerted == nil {
		b.Alerted = map[string]time.Time{}
	}
	if b.Delisted == nil {
		b.Delisted = map[common.Address]time.Time{}
	}
}
