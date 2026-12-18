// Package corpactions is the independent corporate-action calendar the
// v2 multiplier gate checks issuer multiplier changes against. Today it
// is a reviewed JSON file (also the human override: adding an entry
// approves a change); a market-data implementation can satisfy the same
// interface once a vendor is chosen.
package corpactions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Type of corporate action.
type Type string

const (
	Split        Type = "split"         // Ratio = new shares per old share (>1)
	ReverseSplit Type = "reverse_split" // Ratio = new shares per old share (<1)
	Dividend     Type = "dividend"      // reinvested by the issuer; Ratio optional (1 + div/price)
	SpinOff      Type = "spin_off"      // folded into the multiplier; Ratio optional
	// Approval is a manual approval of one specific multiplier change
	// (Ratio required), e.g. after a reviewed issuer correction.
	Approval Type = "approval"
)

// Event is one corporate action for a ticker.
type Event struct {
	Ticker string    `json:"ticker"`
	Type   Type      `json:"type"`
	ExDate time.Time `json:"ex_date"` // date (UTC midnight) or exact time
	// Ratio is the expected multiplier ratio new/old. 0 = unknown
	// (allowed only for dividends and spin-offs, bounded by policy).
	Ratio float64 `json:"ratio,omitempty"`
	// Amount is a cash dividend per share (USD), optional. Used only for
	// warnings on issuers that pay dividends outside the token (Reality).
	Amount float64 `json:"amount,omitempty"`
	Note   string  `json:"note,omitempty"`
}

// UnmarshalJSON accepts ex_date as a date ("2026-12-11", read as UTC
// midnight) or an RFC 3339 time. A bare date used to fail the whole file,
// which made the calendar unavailable for every name.
func (e *Event) UnmarshalJSON(b []byte) error {
	type plain Event
	var aux struct {
		plain
		ExDate string `json:"ex_date"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*e = Event(aux.plain)
	if aux.ExDate == "" {
		return nil
	}
	if t, err := time.Parse("2006-01-02", aux.ExDate); err == nil {
		e.ExDate = t.UTC()
		return nil
	}
	t, err := time.Parse(time.RFC3339, aux.ExDate)
	if err != nil {
		return fmt.Errorf("ex_date %q: want YYYY-MM-DD or RFC 3339", aux.ExDate)
	}
	e.ExDate = t
	return nil
}

// Calendar returns events for a ticker in [from, to].
type Calendar interface {
	Events(ctx context.Context, ticker string, from, to time.Time) ([]Event, error)
}

// File is a calendar loaded from a JSON array of Events. It is re-read on
// every call so edits (approvals) take effect without a restart.
type File struct {
	Path string
}

func (f File) Events(_ context.Context, ticker string, from, to time.Time) ([]Event, error) {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, fmt.Errorf("corporate-action calendar: %w", err)
	}
	var all []Event
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("corporate-action calendar %s: %w", f.Path, err)
	}
	var out []Event
	for _, e := range all {
		if strings.EqualFold(e.Ticker, ticker) && !e.ExDate.Before(from) && !e.ExDate.After(to) {
			out = append(out, e)
		}
	}
	return out, nil
}

// Static is an in-memory calendar for tests.
type Static []Event

func (s Static) Events(_ context.Context, ticker string, from, to time.Time) ([]Event, error) {
	var out []Event
	for _, e := range s {
		if strings.EqualFold(e.Ticker, ticker) && !e.ExDate.Before(from) && !e.ExDate.After(to) {
			out = append(out, e)
		}
	}
	return out, nil
}
