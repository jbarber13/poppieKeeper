package keeper

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/oku-trade/poppie/internal/state"
)

// health is what /healthz judges, updated by the main loop at each cycle.
type health struct {
	start     time.Time
	lastCycle time.Time // any cycle finished
	lastOK    time.Time // a cycle without a run-level failure
	priced    bool      // the last cycle had a name to price (a priced session)
}

// Status is the /status document (liteUi KeeperPage).
type Status struct {
	Enabled bool `json:"enabled"`
	State   struct {
		Names map[string]StatusName `json:"names"`
	} `json:"state"`
	Halt *StatusHalt `json:"halt"` // null unless tripped: liteUi shows any non-null halt
	Runs []state.Run `json:"runs"`
}

// StatusName is one name in /status.
type StatusName struct {
	LastPushTime string `json:"last_push_time,omitempty"`
	SkipStreak   int    `json:"skip_streak"`
	LastSkipCode string `json:"last_skip_code,omitempty"`
}

// StatusHalt is the halt latch in /status.
type StatusHalt struct {
	Tripped       bool   `json:"tripped"`
	Reason        string `json:"reason,omitempty"`
	At            string `json:"at,omitempty"`
	FailureStreak int    `json:"failure_streak"`
}

// statusOf builds the /status document from st.
func statusOf(st *state.State) Status {
	s := Status{Enabled: true, Runs: []state.Run{}}
	s.State.Names = map[string]StatusName{}
	for l, n := range st.Names {
		sn := StatusName{SkipStreak: n.SkipStreak, LastSkipCode: n.LastSkipCode}
		if !n.LastPushTime.IsZero() {
			sn.LastPushTime = n.LastPushTime.UTC().Format(time.RFC3339)
		}
		s.State.Names[l] = sn
	}
	if st.Halt.Tripped {
		s.Halt = &StatusHalt{Tripped: true, Reason: st.Halt.Reason, FailureStreak: st.Halt.FailureStreak}
		if !st.Halt.At.IsZero() {
			s.Halt.At = st.Halt.At.UTC().Format(time.RFC3339)
		}
	}
	for _, r := range st.Runs {
		r.At = r.At.UTC().Truncate(time.Second)
		s.Runs = append(s.Runs, r)
	}
	return s
}

type snapshot struct {
	doc    []byte
	halted bool
	health health
}

// publish swaps in a new /status snapshot.
func (k *Keeper) publish() {
	doc, err := json.Marshal(statusOf(k.st))
	if err != nil {
		k.log.Error("status marshal failed", "event", "status_failed", "error", err.Error())
		return
	}
	k.snap.Store(&snapshot{doc: doc, halted: k.st.Halt.Tripped, health: k.health})
}

// Handler serves /status and /healthz from the last published snapshot.
func (k *Keeper) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		s := k.snap.Load()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.doc)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		s := k.snap.Load()
		if why := unhealthy(s, k.p.Cadence.Duration, k.now()); why != "" {
			http.Error(w, why, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// unhealthy explains why the keeper is unhealthy ("" when healthy): halted,
// no cycle finished within twice the cadence, or no successful cycle within
// twice the cadence while the last cycle had names to price.
func unhealthy(s *snapshot, cadence time.Duration, now time.Time) string {
	limit := 2 * cadence
	switch {
	case s.halted:
		return "halted"
	case now.Sub(s.health.lastCycle) > limit:
		return "no push cycle within twice the cadence"
	case s.health.priced && now.Sub(s.health.lastOK) > limit:
		return "no successful push cycle within twice the cadence in a priced session"
	}
	return ""
}

// Facts are the deployment facts the tier rules check.
type Facts struct {
	KMS bool // the signer is a KMS key
	// GateOff: the profile turns the stock gate (D11) off.
	GateOff bool
	// SecondSources: second sources wired with the gate on.
	SecondSources int
	Discord       bool
	// Verified: Data Streams DON report signatures are verified (K-14).
	Verified bool
	// SharedState: state lives in GCS, not on a local volume (K-51).
	SharedState bool
	// RPCs: read endpoints in the quorum (K-71).
	RPCs int
}

// Gaps lists the guarantees this deployment runs without: the production
// tier refuses to start with any, the test tier logs them.
func Gaps(f Facts) []string {
	var g []string
	if !f.KMS {
		g = append(g, "signer: a local private key, not a KMS key")
	}
	switch {
	case f.GateOff:
		g = append(g, "stock gate off: D11 is not enforced, names are priced on Data Streams alone")
	case f.SecondSources < 1:
		g = append(g, "second sources: none configured (ALPACA_KEY, ALPACA_SECRET); the stock gate is on, so every cycle fails no_second_sources")
	}
	if f.RPCs < 2 {
		g = append(g, "RPC: one read endpoint, no quorum (POPPIE_RPC_URLS with two or more endpoints, K-71)")
	}
	if !f.SharedState {
		g = append(g, "state store: a local volume, not a shared store (state.store gcs, K-51)")
	}
	if !f.Discord {
		g = append(g, "pager: no Discord webhook (POPPIE_DISCORD_WEBHOOK)")
	}
	if !f.Verified {
		g = append(g, "Data Streams: DON report signatures are not verified (data_streams.unverified_reports)")
	}
	return g
}
