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

// RealityBook is the Reality registry view.
type RealityBook struct {
	// Cursor is the last block applied (inclusive).
	Cursor  uint64                         `json:"cursor"`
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
