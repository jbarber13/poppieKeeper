package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Finding is one classified event or state difference.
type Finding struct {
	ID       string // M-n; "" when no row applies (logged only)
	Sev      Severity
	Trigger  Kind
	Contract common.Address
	Label    string
	Event    string // event name, or the state item for a difference
	Args     string // decoded event arguments, or the actual value
	Call     string // the transaction's top-level call
	Sender   common.Address
	Tx       common.Hash
	LogIndex uint
	Block    uint64
	// BlockTime is the triggering block's time (time to page).
	BlockTime time.Time
	Expected  string
	Reason    string
	Runbook   string
	// Subject tells state differences of one row and contract apart.
	Subject string
	// Target is the asset (M-1) or hub (M-61) a freezer acts on.
	Target common.Address
}

// Planned is always false: there is no intent registry (Monitor.md 5.3).
func (f Finding) Planned() bool { return false }

func (f Finding) event() bool { return f.Tx != (common.Hash{}) }

// key is the dedup key (Monitor.md 3.1): alert ID, contract, subject. An
// event's subject is its transaction and log index, so distinct security
// events never fold.
func (f Finding) key() string {
	s := f.Subject
	if f.event() {
		s = fmt.Sprintf("%s:%d", f.Tx.Hex(), f.LogIndex)
	}
	return f.ID + "|" + f.Contract.Hex() + "|" + s
}

// Trigger is a D21 trigger for the freeze service (POP-127).
type Trigger struct {
	Kind     Kind
	ID       string
	Contract common.Address
	Tx       common.Hash
	LogIndex uint
	Block    uint64
	// BlockTime is t0 for the freeze timing record (POP-128).
	BlockTime time.Time
	// Target is the asset of an F1-fallback trigger.
	Target common.Address
	Reason string
}

// Freezer acts on triggers (POP-127). No method blocks.
type Freezer interface {
	Freeze(ctx context.Context, t Trigger)
	// Release stops the renewals for hub: HubUnpaused seen (M-61). It
	// returns the trigger transactions the closed incident absorbed.
	Release(hub common.Address) []common.Hash
	// State is the freeze state to persist with the watcher's.
	State() FreezeState
}

// Reminder is how long a standing condition stays quiet.
const Reminder = 24 * time.Hour

// Router logs every finding (slog JSON) and sends alert-level and above to
// the chat sink: one message per batch, split only past the length limit.
type Router struct {
	log     *slog.Logger
	profile string
	send    func(string) // nil: no sink
	now     func() time.Time
}

// NewRouter returns a router; send may be nil (alert.Discord.Send in run).
func NewRouter(log *slog.Logger, profile string, send func(string), now func() time.Time) *Router {
	return &Router{log: log, profile: profile, send: send, now: now}
}

// Events routes event findings. The caller has dropped logs already seen.
func (r *Router) Events(fs []Finding) {
	var out []Finding
	for _, f := range fs {
		if r.record(f, f.Sev >= Alert) {
			out = append(out, f)
		}
	}
	r.deliver(out)
}

// Conditions routes one pass of standing conditions of a class: each pages
// once per Reminder while it holds; marks of conditions not raised this
// pass are dropped, so one that clears and comes back is sent again.
func (r *Router) Conditions(open map[string]time.Time, class string, fs []Finding) {
	now := r.now()
	raised := map[string]bool{}
	var out []Finding
	for _, f := range fs {
		k := class + "|" + f.key()
		raised[k] = true
		last, ok := open[k]
		send := f.Sev >= Alert && (!ok || now.Sub(last) >= Reminder)
		if send {
			open[k] = now
		}
		if r.record(f, send) {
			out = append(out, f)
		}
	}
	for k := range open {
		if strings.HasPrefix(k, class+"|") && !raised[k] {
			delete(open, k)
		}
	}
	r.deliver(out)
}

func (r *Router) record(f Finding, send bool) bool {
	level := slog.LevelInfo
	switch {
	case f.Sev >= Page:
		level = slog.LevelError
	case f.Sev == Alert:
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{slog.String("event", "finding"), slog.String("id", f.ID), slog.String("severity", f.Sev.String()),
		slog.String("contract", f.Contract.Hex()), slog.String("label", f.Label), slog.String("name", f.Event),
		slog.String("args", f.Args), slog.Bool("planned", f.Planned()), slog.Bool("sent", send && r.send != nil)}
	for k, v := range map[string]string{"trigger": string(f.Trigger), "call": f.Call, "expected": f.Expected, "reason": f.Reason,
		"runbook": f.Runbook, "subject": f.Subject} {
		if v != "" {
			attrs = append(attrs, slog.String(k, v))
		}
	}
	if f.Sender != (common.Address{}) {
		attrs = append(attrs, slog.String("sender", f.Sender.Hex()))
	}
	if f.event() {
		attrs = append(attrs, slog.String("tx_hash", f.Tx.Hex()), slog.Uint64("log_index", uint64(f.LogIndex)))
	}
	if f.Block != 0 {
		attrs = append(attrs, slog.Uint64("block", f.Block))
	}
	if !f.BlockTime.IsZero() {
		attrs = append(attrs, slog.Time("block_time", f.BlockTime), slog.Int64("block_to_alert_ms", r.now().Sub(f.BlockTime).Milliseconds()))
	}
	r.log.LogAttrs(context.Background(), level, "finding", attrs...)
	return send && r.send != nil
}

const maxMessage = 1900

func (r *Router) deliver(fs []Finding) {
	if len(fs) == 0 {
		return
	}
	cur := ""
	if len(fs) > 1 {
		cur = fmt.Sprintf("**%d findings** [%s]", len(fs), r.profile)
	}
	for _, f := range fs {
		m := r.message(f)
		if cur != "" && len(cur)+2+len(m) > maxMessage {
			r.send(cur)
			cur = ""
		}
		if cur != "" {
			cur += "\n\n"
		}
		cur += m
	}
	r.send(cur)
}

// message names the alert ID, decoded call and event, sender, expected
// value, intent result and runbook (Monitor.md 3.1).
func (r *Router) message(f Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** %s [%s] %s (%s)", or(f.ID, "unclassified"), f.Sev, r.profile, f.Label, f.Contract.Hex())
	fmt.Fprintf(&b, "\n%s %s", f.Event, f.Args)
	if f.Call != "" || f.Sender != (common.Address{}) {
		fmt.Fprintf(&b, "\ncall %s from %s", or(f.Call, "?"), f.Sender.Hex())
	}
	if f.Expected != "" {
		fmt.Fprintf(&b, "\nexpected: %s", f.Expected)
	}
	if f.Reason != "" {
		fmt.Fprintf(&b, "\n%s", f.Reason)
	}
	if f.Trigger != None {
		fmt.Fprintf(&b, "\n%s trigger", f.Trigger)
	}
	fmt.Fprintf(&b, "\nintent: none registered (no registry)")
	if f.Runbook != "" {
		fmt.Fprintf(&b, " · runbook %s", f.Runbook)
	}
	if f.event() {
		fmt.Fprintf(&b, "\ntx %s log %d block %d", f.Tx.Hex(), f.LogIndex, f.Block)
	}
	s := b.String()
	if len(s) > maxMessage {
		s = s[:maxMessage] + "…"
	}
	return s
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
