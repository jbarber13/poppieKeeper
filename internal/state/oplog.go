package state

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Operator commands.
const (
	OpHold          = "hold"           // label
	OpRelease       = "release"        // label
	OpHalt          = "halt"           // -
	OpUnhalt        = "unhalt"         // -
	OpClearTrip     = "clear-trip"     // token (address or "beacon")
	OpClearDelisted = "clear-delisted" // token
	OpCalendarAdd   = "calendar-add"   // ticker, type, ex_date, ratio, amount, note
	OpCalendarUse   = "calendar-use"   // key, action
	OpCalendarUnuse = "calendar-unuse" // key
)

// Op is one operator command line in operator.log.
type Op struct {
	Op       string            `json:"op"`
	Args     map[string]string `json:"args,omitempty"`
	Operator string            `json:"operator"`
	Reason   string            `json:"reason"`
	At       time.Time         `json:"at"`
}

// Entry is one operator.log line and its byte range.
type Entry struct {
	Op
	Offset, End int64
	// Err is set when the line does not parse.
	Err error
}

// AppendOp appends op to operator.log under the state lock.
func (s *Store) AppendOp(op Op) error {
	if op.Operator == "" || op.Reason == "" {
		return errors.New("operator commands need --operator and --reason")
	}
	if err := checkOp(op); err != nil {
		return err
	}
	line, err := json.Marshal(op)
	if err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	f, err := os.OpenFile(s.path("operator.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadOps returns the complete lines of operator.log from offset on.
func (s *Store) ReadOps(offset int64) ([]Entry, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	f, err := os.Open(s.path("operator.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	var out []Entry
	r := bufio.NewReader(f)
	pos := offset
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return out, nil // a partial last line is read next time
		}
		if err != nil {
			return nil, err
		}
		e := Entry{Offset: pos, End: pos + int64(len(line))}
		pos = e.End
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e.Op); err != nil {
			e.Err = fmt.Errorf("operator.log at %d: %w", e.Offset, err)
		}
		out = append(out, e)
	}
}

// ApplyOps applies entries at or past st.Operator.Offset, in order, once
// each, and advances the offset. A bad entry is recorded with its error and
// skipped.
func ApplyOps(st *State, entries []Entry) []Applied {
	var out []Applied
	for _, e := range entries {
		if e.Offset < st.Operator.Offset {
			continue
		}
		err := e.Err
		if err == nil {
			err = applyOp(st, e.Op)
		}
		a := Applied{Op: e.Op, Offset: e.Offset}
		if err != nil {
			a.Error = err.Error()
		}
		st.Operator.Offset = e.End
		st.Operator.Audit = append(st.Operator.Audit, a)
		if n := len(st.Operator.Audit); n > MaxAudit {
			st.Operator.Audit = st.Operator.Audit[n-MaxAudit:]
		}
		out = append(out, a)
	}
	return out
}

// required lists each command's arguments.
var required = map[string][]string{
	OpHold: {"label"}, OpRelease: {"label"}, OpHalt: nil, OpUnhalt: nil,
	OpClearTrip: {"token"}, OpClearDelisted: {"token"}, OpCalendarAdd: {"ticker", "type", "ex_date"},
	OpCalendarUse: {"key", "action"}, OpCalendarUnuse: {"key"},
}

// checkOp validates a command without state, before it is logged.
func checkOp(op Op) error {
	args, ok := required[op.Op]
	if !ok {
		return fmt.Errorf("unknown operator command %q", op.Op)
	}
	for _, k := range args {
		if strings.TrimSpace(op.Args[k]) == "" {
			return fmt.Errorf("%s: missing %s", op.Op, k)
		}
	}
	if op.Op == OpCalendarAdd {
		_, err := calendarArgs(op.Args)
		return err
	}
	return nil
}

func applyOp(st *State, op Op) error {
	if op.Operator == "" || op.Reason == "" {
		return errors.New("missing operator or reason")
	}
	arg := func(k string) (string, error) {
		v := strings.TrimSpace(op.Args[k])
		if v == "" {
			return "", fmt.Errorf("%s: missing %s", op.Op, k)
		}
		return v, nil
	}
	switch op.Op {
	case OpHold:
		l, err := arg("label")
		if err != nil {
			return err
		}
		st.Name(l).Hold = &Hold{Code: "manual", Reason: fmt.Sprintf("%s (%s)", op.Reason, op.Operator), Since: op.At}
	case OpRelease:
		l, err := arg("label")
		if err != nil {
			return err
		}
		n := st.Names[l]
		if n == nil || n.Hold == nil {
			return fmt.Errorf("release: %s is not held", l)
		}
		n.Hold.Released = true
		delete(st.D21.Frozen, l)
	case OpHalt:
		st.Halt.Tripped, st.Halt.At = true, op.At
		st.Halt.Reason = fmt.Sprintf("operator %s: %s", op.Operator, op.Reason)
	case OpUnhalt:
		st.Halt = Halt{}
	case OpClearTrip:
		t, err := arg("token")
		if err != nil {
			return err
		}
		var want common.Address
		if t != "beacon" {
			if !common.IsHexAddress(t) {
				return fmt.Errorf("clear-trip: token %q: want an address or \"beacon\"", t)
			}
			want = common.HexToAddress(t)
		}
		kept := st.Reality.Trips[:0]
		for _, tr := range st.Reality.Trips {
			if tr.Token != want {
				kept = append(kept, tr)
			}
		}
		if len(kept) == len(st.Reality.Trips) {
			return fmt.Errorf("clear-trip: no trip for %s", t)
		}
		st.Reality.Trips = kept
	case OpClearDelisted:
		t, err := arg("token")
		if err != nil {
			return err
		}
		if !common.IsHexAddress(t) {
			return fmt.Errorf("clear-delisted: token %q is not an address", t)
		}
		a := common.HexToAddress(t)
		if _, ok := st.Reality.Delisted[a]; !ok {
			return fmt.Errorf("clear-delisted: %s is not delisted", a.Hex())
		}
		delete(st.Reality.Delisted, a)
	case OpCalendarAdd:
		e, err := calendarArgs(op.Args)
		if err != nil {
			return err
		}
		for _, x := range st.Calendar {
			if x.Key() == e.Key() {
				return fmt.Errorf("calendar-add: %s already present", e.Key())
			}
		}
		st.Calendar = append(st.Calendar, e)
	case OpCalendarUse:
		k, err := arg("key")
		if err != nil {
			return err
		}
		a, err := arg("action")
		if err != nil {
			return err
		}
		if len(a) != 66 || !strings.HasPrefix(a, "0x") {
			return fmt.Errorf("calendar-use: action %q is not a 32-byte hex id", a)
		}
		st.Reality.CalendarUsed[k] = common.HexToHash(a)
	case OpCalendarUnuse:
		k, err := arg("key")
		if err != nil {
			return err
		}
		if _, ok := st.Reality.CalendarUsed[k]; !ok {
			return fmt.Errorf("calendar-unuse: %s is not marked used", k)
		}
		delete(st.Reality.CalendarUsed, k)
	default:
		return fmt.Errorf("unknown operator command %q", op.Op)
	}
	return nil
}

func calendarArgs(a map[string]string) (CalendarEvent, error) {
	e := CalendarEvent{Ticker: strings.ToUpper(a["ticker"]), Type: CalendarType(a["type"]), Note: a["note"]}
	d := a["ex_date"]
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		if t, err = time.Parse(time.RFC3339, d); err != nil {
			return e, fmt.Errorf("calendar-add: ex_date %q: want YYYY-MM-DD or RFC 3339", d)
		}
	}
	e.ExDate = t.UTC()
	for k, dst := range map[string]*float64{"ratio": &e.Ratio, "amount": &e.Amount} {
		if v := a[k]; v != "" {
			if *dst, err = strconv.ParseFloat(v, 64); err != nil {
				return e, fmt.Errorf("calendar-add: %s %q: %w", k, v, err)
			}
		}
	}
	return e, e.Validate()
}
