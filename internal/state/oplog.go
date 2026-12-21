package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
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

// Alert codes for the operator log.
const (
	// CodeOplogTruncated: operator.log is shorter than the applied offset;
	// the service stops applying until a person repairs it.
	CodeOplogTruncated = "operator_log_truncated"
	// CodeCommandRejected: an entry was recorded but not applied.
	CodeCommandRejected = "operator_command_rejected"
)

// ErrOplogTruncated is ReadOps on a log shorter than the applied offset.
var ErrOplogTruncated = errors.New("operator.log is shorter than the applied offset (truncated or replaced)")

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

// AppendOp appends op to operator.log under the state lock. labels are the
// profile's asset labels, which label arguments must name.
func (s *Store) AppendOp(op Op, labels []string) error {
	line, err := opLine(op, labels)
	if err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	f, err := os.OpenFile(s.path("operator.log"), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	// A partial last line (a writer that died) must not swallow this entry.
	if fi, err := f.Stat(); err != nil {
		f.Close()
		return err
	} else if fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
			f.Close()
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadOps returns the complete lines of operator.log from offset on. A log
// shorter than offset is ErrOplogTruncated: entries past the applied ones
// can no longer be located.
func (s *Store) ReadOps(offset int64) ([]Entry, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	raw, err := os.ReadFile(s.path("operator.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseOps(raw, offset)
}

// opLine validates op and returns its operator.log line.
func opLine(op Op, labels []string) ([]byte, error) {
	if op.Operator == "" || op.Reason == "" {
		return nil, errors.New("operator commands need --operator and --reason")
	}
	if err := checkOp(op, labels); err != nil {
		return nil, err
	}
	line, err := json.Marshal(op)
	return append(line, '\n'), err
}

// parseOps returns the complete lines of log from offset on.
func parseOps(log []byte, offset int64) ([]Entry, error) {
	if offset < 0 {
		return nil, fmt.Errorf("operator offset %d is negative", offset)
	}
	if int64(len(log)) < offset {
		return nil, fmt.Errorf("%w: %d bytes, applied offset %d", ErrOplogTruncated, len(log), offset)
	}
	var out []Entry
	pos := offset
	for rest := log[offset:]; ; {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			return out, nil // a partial last line is read next time
		}
		line := rest[:i+1]
		rest = rest[i+1:]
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
// CodeCommandRejected, and skipped. labels are the profile's asset labels.
func ApplyOps(st *State, entries []Entry, labels []string) []Applied {
	var out []Applied
	for _, e := range entries {
		if e.Offset < st.Operator.Offset {
			continue
		}
		err := e.Err
		if err == nil {
			err = checkOp(e.Op, labels)
		}
		if err == nil {
			err = applyOp(st, e.Op)
		}
		a := Applied{Op: e.Op, Offset: e.Offset}
		if err != nil {
			a.Code, a.Error = CodeCommandRejected, err.Error()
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

// checkOp validates a command without state: arguments, and label
// arguments against the profile's labels.
func checkOp(op Op, labels []string) error {
	args, ok := required[op.Op]
	if !ok {
		return fmt.Errorf("unknown operator command %q", op.Op)
	}
	for _, k := range args {
		if strings.TrimSpace(op.Args[k]) == "" {
			return fmt.Errorf("%s: missing %s", op.Op, k)
		}
	}
	if l, ok := op.Args["label"]; ok && !slices.Contains(labels, strings.TrimSpace(l)) {
		return fmt.Errorf("%s: label %q is not an asset of this profile", op.Op, l)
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
