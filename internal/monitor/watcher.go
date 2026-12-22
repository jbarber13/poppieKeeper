package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/httpx"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/state"
)

// Cadences (Monitor.md 2.3).
const (
	DiffEvery = 10 * time.Minute
	Beat      = time.Minute
	saveEvery = 30 * time.Second
	lagAlert  = time.Minute
	lagPage   = 5 * time.Minute
	// ReadTimeout bounds one endpoint's answer on the monitor and freeze
	// path (chain.Client.SetReadTimeout): a hung endpoint costs at most this.
	ReadTimeout = 5 * time.Second
)

// Deps are the watcher's dependencies.
type Deps struct {
	Exp     *Expect
	Client  *chain.Client
	Store   *Store
	Router  *Router
	Freezer Freezer // nil: no freeze keys
	Log     *slog.Logger
	Listen  string // "": no HTTP server
	// Heartbeat is a URL pinged each beat for an external dead-man service (M-88); "": off.
	Heartbeat string
	// Calendar says when a session is priced (M-22, M-23); nil: the weekday rule, no alert.
	Calendar *Calendar
	Now      func() time.Time
}

// Watcher is the security watcher.
type Watcher struct {
	d       Deps
	st      *State
	dec     *Decoder
	differ  *Differ
	batches chan chain.Batch
	stop    context.CancelFunc
	synced  bool
	diffDue bool
	fatal   error
	started time.Time
	// cursorTime is the cursor block's time (M-89).
	cursorTime time.Time
	head       issuer.Block
	lastBeat   atomic.Int64 // unix nanoseconds
	lastSave   time.Time
	lastEvent  *Finding
	txs        map[common.Hash]chain.Tx
	status     atomic.Pointer[[]byte]
	healthy    atomic.Pointer[string]
	hb         *httpx.Client
}

// New loads the state; a missing state refuses (ErrMissing).
func New(ctx context.Context, d Deps) (*Watcher, error) {
	st, err := d.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("load monitor state: %w", err)
	}
	w := &Watcher{d: d, st: st, dec: NewDecoder(d.Exp), differ: &Differ{Exp: d.Exp, Call: d.Client, Cal: d.Calendar}, started: d.Now(),
		txs: map[common.Hash]chain.Tx{}, hb: httpx.New("heartbeat", 10*time.Second, 1)}
	w.differ.Incident = w.incident
	w.dec.Actions = st.Actions
	w.dec.Paused = w.paused
	if len(st.Checkpoints) == 0 {
		st.Checkpoint(d.Exp.Profile.Follower.ReorgDepth) // a reorg of the first scan rewinds to the start
	}
	if st.Cursor.Hash != (common.Hash{}) {
		b, err := d.Client.BlockAt(ctx, st.Cursor.Number)
		if err != nil {
			return nil, err
		}
		w.cursorTime = b.Time
	}
	w.lastSave = w.started
	w.lastBeat.Store(w.started.UnixNano())
	d.Log.Info("monitor started", "event", "start", "profile", d.Exp.Profile.Name, "cursor", st.Cursor.Number,
		"state_generation", st.Generation, "watched", len(d.Exp.Addresses()), "topics", len(w.dec.Topics()), "freezer", d.Freezer != nil)
	w.publish()
	return w, nil
}

// paused reads getAssetConfig(asset).paused at block (M-1 vs M-3).
func (w *Watcher) paused(ctx context.Context, asset common.Address, block common.Hash) (bool, error) {
	o := w.d.Exp.M.Oracle.Address
	raw, err := w.d.Client.CallAt(ctx, ethereum.CallMsg{To: &o, Data: cd("getAssetConfig(address)", asset)}, block)
	if err != nil {
		return false, err
	}
	if len(raw) < 64 {
		return false, fmt.Errorf("getAssetConfig: %d bytes", len(raw))
	}
	return words(raw).u(1) == 1, nil
}

// State returns the state (tests).
func (w *Watcher) State() *State { return w.st }

// Start runs the log follower from the cursor.
func (w *Watcher) Start(ctx context.Context) {
	if w.stop != nil {
		w.stop()
	}
	fctx, stop := context.WithCancel(ctx)
	w.stop, w.batches = stop, make(chan chain.Batch, 4)
	f := chain.NewFollower(w.d.Client, w.d.Exp.Profile, issuer.Filter{Addresses: w.d.Exp.Addresses(), Topics: w.dec.Topics()})
	f.Monitor(w.d.Exp.C.Pin(), w.d.Exp.C.PollEvery())
	out, cursor := w.batches, w.st.Cursor
	go func() {
		if err := f.Run(fctx, cursor, out); err != nil && fctx.Err() == nil && !errors.Is(err, chain.ErrReorg) {
			w.d.Log.Warn("log follower stopped", "event", "follower_stopped", "error", err.Error())
		}
	}()
}

// Close stops the follower and saves the state.
func (w *Watcher) Close() {
	if w.stop != nil {
		w.stop()
	}
	w.save()
}

// Run watches until ctx ends (nil) or the state store reports a second writer.
func (w *Watcher) Run(ctx context.Context) error {
	w.Start(ctx)
	if w.d.Listen != "" {
		srv := &http.Server{Addr: w.d.Listen, Handler: w.Handler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				w.d.Log.Error("http server failed", "event", "http_failed", "error", err.Error())
			}
		}()
		defer srv.Close()
	}
	diff, beat := time.NewTicker(DiffEvery), time.NewTicker(Beat)
	defer diff.Stop()
	defer beat.Stop()
	w.diffDue = true
	for w.fatal == nil {
		select {
		case <-ctx.Done():
			w.Close()
			return nil
		case b := <-w.batches:
			w.Handle(ctx, b)
		case <-diff.C:
			w.diffDue = true
		case <-beat.C:
			w.Heartbeat(ctx)
		}
		if w.diffDue && w.synced {
			w.Diff(ctx)
		}
	}
	return w.fatal
}

// Sync handles batches until one is synced to the safe block as of the call.
func (w *Watcher) Sync(ctx context.Context) error {
	safe, err := w.d.Client.SafeAt(ctx, w.d.Exp.C.Pin())
	if err != nil {
		return err
	}
	for w.fatal == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b := <-w.batches:
			w.Handle(ctx, b)
			if b.Synced && b.Block.Number >= safe.Number {
				return w.fatal
			}
		}
	}
	return w.fatal
}

// Handle applies one follower batch.
func (w *Watcher) Handle(ctx context.Context, b chain.Batch) {
	now := w.d.Now()
	switch {
	case errors.Is(b.Err, chain.ErrLogMismatch):
		w.synced = false
		w.d.Router.Conditions(w.st.Open, "logs", []Finding{{ID: "M-86", Sev: Page, Event: "log endpoint", Subject: "follower",
			Args: b.Err.Error(), Expected: "the log endpoint agrees with the read quorum", Reason: "scan not trusted: cursor held"}})
		return
	case b.Err != nil:
		w.d.Log.Warn("log follower poll failed", "event", "follower_error", "error", b.Err.Error())
		return
	case b.Reorg:
		w.rewind(ctx, b.Block)
		return
	}
	w.d.Router.Conditions(w.st.Open, "logs", nil)
	var fresh []Finding
	for _, f := range w.dec.Batch(ctx, b.Logs) {
		k := fmt.Sprintf("%s:%d", f.Tx.Hex(), f.LogIndex)
		if _, seen := w.st.Seen[k]; seen {
			continue
		}
		w.st.Seen[k] = f.Block
		if f.Sev >= Alert {
			w.attribute(ctx, &f)
			if f.ID == "M-60" && w.d.Exp.FreezeKey(f.Sender) {
				if w.incident(f.Target, now) {
					f.Sev, f.Reason = Log, "by a freeze key (D21)"
				} else {
					f.Reason = join(f.Reason, "by a freeze key with no open incident for this hub, nor one just closed: a stolen key? (Monitor.md 5.10, R21)")
				}
			}
			if f.ID == "M-61" && w.d.Freezer != nil {
				if txs := w.d.Freezer.Release(f.Target); len(txs) > 0 {
					f.Reason = join(f.Reason, fmt.Sprintf("closed incident absorbed triggers %v", txs))
				}
			}
			w.dispatch(ctx, &f)
			w.diffDue = true
		}
		if f.ID == "M-23" && f.BlockTime.After(w.st.LastRefresh) {
			w.st.LastRefresh = f.BlockTime
		}
		fresh = append(fresh, f)
	}
	w.d.Router.Events(fresh)
	if n := len(fresh); n > 0 {
		w.lastEvent = &fresh[n-1]
	}
	w.st.Cursor, w.cursorTime, w.synced = state.Cursor{Number: b.Block.Number, Hash: b.Block.Hash}, b.Block.Time, b.Synced
	w.st.Checkpoint(w.d.Exp.Profile.Follower.ReorgDepth)
	if len(fresh) > 0 || now.Sub(w.lastSave) >= saveEvery {
		w.save()
	}
	if len(w.txs) > 1000 {
		w.txs = map[common.Hash]chain.Tx{}
	}
}

// attribute sets the transaction sender and top-level call (Monitor.md
// 4.4: vault events do not show the caller).
func (w *Watcher) attribute(ctx context.Context, f *Finding) {
	tx, ok := w.txs[f.Tx]
	if !ok {
		var err error
		if tx, err = w.d.Client.TxByHash(ctx, f.Tx); err != nil {
			f.Reason = join(f.Reason, "sender unknown: "+err.Error())
			return
		}
		w.txs[f.Tx] = tx
	}
	f.Sender = tx.From
	if len(tx.Input) >= 4 {
		sel := hexutil.Encode(tx.Input[:4])
		f.Call = or(calls[sel], sel)
	}
}

// incident reports hub's incident open, or closed within the scan's lag
// (the pin window, at under a second a block, plus a poll) and 10 s: a
// person may unpause before the watcher scans the pause (R15).
func (w *Watcher) incident(hub common.Address, now time.Time) bool {
	if w.d.Freezer == nil {
		return false
	}
	st := w.d.Freezer.State()
	_, ok := st.Incidents[hub]
	window := time.Duration(w.d.Exp.C.Pin())*time.Second + w.d.Exp.C.PollEvery() + 10*time.Second
	return ok || now.Sub(st.Closed[hub]) <= window
}

// dispatch hands a trigger to the freezer, or notes that none is attached.
func (w *Watcher) dispatch(ctx context.Context, f *Finding) {
	if f.Trigger == None {
		return
	}
	if w.d.Freezer != nil {
		w.d.Freezer.Freeze(ctx, Trigger{Kind: f.Trigger, ID: f.ID, Contract: f.Contract, Tx: f.Tx, LogIndex: f.LogIndex, Block: f.Block,
			BlockTime: f.BlockTime, Target: f.Target, Reason: f.Reason})
		return
	}
	if f.Trigger == F1Fallback {
		f.Reason = join(f.Reason, "F1 is the keeper's (in-process); F1 fallback not wired (POP-127)")
	} else {
		f.Reason = join(f.Reason, "freeze not wired (POP-127)")
	}
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// rewind answers a reorg of the cursor block: back to the newest checkpoint
// still canonical, then rescan (Seen dedups). None canonical stops.
func (w *Watcher) rewind(ctx context.Context, lost issuer.Block) {
	w.synced = false
	for i := len(w.st.Checkpoints) - 1; i >= 0; i-- {
		cp := w.st.Checkpoints[i]
		b, err := w.d.Client.BlockAt(ctx, cp.Number)
		if err != nil {
			break
		}
		if b.Hash == cp.Hash {
			w.st.Checkpoints = w.st.Checkpoints[:i+1]
			w.st.Cursor, w.cursorTime = cp, b.Time
			w.d.Router.Events([]Finding{{ID: "reorg", Sev: Alert, Event: "reorg", Subject: lost.Hash.Hex(), Block: lost.Number,
				Args: fmt.Sprintf("block %d no longer canonical: rewound to %d, rescanning", lost.Number, cp.Number)}})
			w.save()
			w.Start(ctx)
			return
		}
	}
	w.fatal = fmt.Errorf("reorg: block %d (%s) is no longer canonical and no checkpoint within %d blocks is", lost.Number, lost.Hash.Hex(), w.d.Exp.Profile.Follower.ReorgDepth)
	w.d.Router.Events([]Finding{{ID: "reorg", Sev: Page, Event: "reorg", Subject: lost.Hash.Hex(), Block: lost.Number, Args: w.fatal.Error()}})
}

// Diff runs the expected-state diff at the safe block.
func (w *Watcher) Diff(ctx context.Context) {
	w.diffDue = false
	now := w.d.Now()
	at, err := w.d.Client.SafeAt(ctx, w.d.Exp.C.Pin())
	var fs []Finding
	if err == nil {
		p := w.d.Exp.Profile
		fs, err = w.differ.Diff(ctx, at, now, p.Multicall, p.Keeper.BalanceFloorWei.Int, p.Keeper.BalanceWarnWei.Int)
	}
	if err != nil {
		sev := Alert
		if errors.Is(err, chain.ErrNoQuorum) {
			sev = Page
		}
		w.d.Router.Conditions(w.st.Open, "diff-read", []Finding{{ID: "M-86", Sev: sev, Event: "state diff", Subject: "diff",
			Args: err.Error(), Expected: "a quorum read", Reason: "expected-state diff not run"}})
		return
	}
	w.d.Router.Conditions(w.st.Open, "diff-read", nil)
	for i := range fs {
		if _, had := w.st.Open["diff|"+fs[i].key()]; !had {
			w.dispatch(ctx, &fs[i])
		}
	}
	w.d.Router.Conditions(w.st.Open, "diff", fs)
	w.d.Log.Info("state diff", "event", "diff", "block", at.Number, "differences", len(fs))
	w.save()
}

// Heartbeat logs, checks cursor lag (M-89), keeper liveness (M-23) and RPC
// dissent (M-86), pings the dead-man URL and publishes /status.
func (w *Watcher) Heartbeat(ctx context.Context) {
	now := w.d.Now()
	w.lastBeat.Store(now.UnixNano())
	head, err := w.d.Client.Head(ctx)
	if err == nil {
		w.head = head
	}
	var lag time.Duration
	if !w.cursorTime.IsZero() && w.head.Number != 0 {
		lag = w.head.Time.Sub(w.cursorTime)
	} else {
		lag = now.Sub(w.started)
	}
	var fs []Finding
	if lag > lagAlert {
		sev := Alert
		if lag > lagPage {
			sev = Page
		}
		fs = append(fs, Finding{ID: "M-89", Sev: sev, Event: "cursor lag", Subject: "cursor", Args: lag.Round(time.Second).String(),
			Expected: "cursor within 1 min of the head", Block: w.st.Cursor.Number})
	}
	last := w.st.LastRefresh
	if last.IsZero() {
		last = w.started
	}
	if cad := w.d.Exp.Profile.Cadence.Duration; w.d.Calendar.Priced(now) && now.Sub(last) > 2*cad {
		fs = append(fs, Finding{ID: "M-23", Sev: Page, Contract: w.d.Exp.M.Oracle.Address, Label: "oracle", Event: "PricesRefreshed", Subject: "keeper",
			Args: "last " + last.UTC().Format(time.RFC3339), Expected: "a push every " + cad.String() + " in a priced session", Runbook: "R7, R4"})
	}
	if why := w.d.Calendar.Unavailable(now); why != "" {
		fs = append(fs, Finding{ID: "M-86", Sev: Alert, Event: "market calendar", Subject: "calendar", Args: why, Expected: "a calendar fetched within 48 h",
			Reason: "market calendar unavailable: holiday false pages possible (the weekday rule applies)"})
	}
	if h := w.d.Client.TakeHealth(); len(h.Dissent) > 0 {
		fs = append(fs, Finding{ID: "M-86", Sev: Alert, Event: "rpc dissent", Subject: "rpc", Args: fmt.Sprint(h.Dissent), Expected: "endpoints agree"})
	}
	w.d.Router.Conditions(w.st.Open, "beat", fs)
	w.deadEndpoints()
	w.d.Log.Info("heartbeat", "event", "heartbeat", "head", w.head.Number, "cursor", w.st.Cursor.Number, "lag_s", int(lag.Seconds()), "synced", w.synced)
	if w.d.Heartbeat != "" {
		if _, err := w.hb.GetJSON(ctx, w.d.Heartbeat, nil, &json.RawMessage{}); err != nil {
			w.d.Log.Warn("heartbeat ping failed", "event", "heartbeat_failed", "error", err.Error())
		}
	}
	why := ""
	if lag > lagPage {
		why = "cursor more than 5 min behind the head"
	}
	w.healthy.Store(&why)
	w.publish()
}

// deadEndpoints alerts M-86 for each endpoint that failed its last
// Config.Dead() reads (once per reminder while it lasts) and notes its
// recovery.
func (w *Watcher) deadEndpoints() {
	const class = "rpc-dead"
	was := map[string]bool{}
	for k := range w.st.Open {
		if strings.HasPrefix(k, class+"|") {
			was[k[strings.LastIndexByte(k, '|')+1:]] = true
		}
	}
	n := w.d.Exp.C.Dead()
	var fs []Finding
	dead := map[string]bool{}
	for _, name := range w.d.Client.Dead(n) {
		dead[name] = true
		fs = append(fs, Finding{ID: "M-86", Sev: Alert, Event: "rpc endpoint down", Subject: name, Label: name,
			Args: fmt.Sprintf("%s failed or timed out on its last %d reads or more", name, n), Expected: "every endpoint answers"})
	}
	w.d.Router.Conditions(w.st.Open, class, fs)
	var back []Finding
	for name := range was {
		if !dead[name] {
			back = append(back, Finding{ID: "M-86", Sev: Alert, Event: "rpc endpoint recovered", Subject: name, Label: name, Args: name + " answers again"})
		}
	}
	w.d.Router.Events(back)
}

func (w *Watcher) save() {
	now := w.d.Now()
	if w.d.Freezer != nil {
		w.st.Freeze = w.d.Freezer.State()
	}
	if err := w.d.Store.Save(w.st, now); err != nil {
		w.d.Router.Events([]Finding{{ID: "state_save_failed", Sev: Page, Event: "state", Subject: "save", Args: err.Error()}})
		if errors.Is(err, state.ErrConflict) {
			w.fatal = err
		}
		return
	}
	w.lastSave = now
}

// Status is the /status document.
type Status struct {
	Profile  string    `json:"profile"`
	Head     uint64    `json:"head"`
	Cursor   uint64    `json:"cursor"`
	LagS     int64     `json:"lag_s"`
	Last     *Finding  `json:"last_event"`
	Rows     int       `json:"catalogue_rows"`
	NotBuilt []NotRow  `json:"not_built"`
	At       time.Time `json:"at"`
}

// NotRow is one row not built.
type NotRow struct{ ID, Reason string }

// StatusOf builds the status document (also `monitor status`).
func StatusOf(profile string, st *State, head uint64, lag time.Duration, last *Finding, now time.Time) Status {
	s := Status{Profile: profile, Head: head, LagS: int64(lag.Seconds()), Last: last, Rows: len(Catalogue), At: now.UTC()}
	if st != nil {
		s.Cursor = st.Cursor.Number
	}
	for _, n := range NotBuilt {
		s.NotBuilt = append(s.NotBuilt, NotRow(n))
	}
	return s
}

func (w *Watcher) publish() {
	lag := time.Duration(0)
	if !w.cursorTime.IsZero() && w.head.Number != 0 {
		lag = w.head.Time.Sub(w.cursorTime)
	}
	doc, _ := json.Marshal(StatusOf(w.d.Exp.Profile.Name, w.st, w.head.Number, lag, w.lastEvent, w.d.Now()))
	w.status.Store(&doc)
}

// Handler serves /status and /healthz.
func (w *Watcher) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write(*w.status.Load())
	})
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) {
		why := ""
		if p := w.healthy.Load(); p != nil {
			why = *p
		}
		if w.d.Now().Sub(time.Unix(0, w.lastBeat.Load())) > 3*Beat {
			why = "no heartbeat within 3 min"
		}
		if why != "" {
			http.Error(rw, why, http.StatusServiceUnavailable)
			return
		}
		_, _ = rw.Write([]byte("ok\n"))
	})
	return mux
}
