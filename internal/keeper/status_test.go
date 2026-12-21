package keeper

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

var t0 = time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

// The /status document has the shape liteUi's KeeperPage reads.
func TestStatusShape(t *testing.T) {
	st := state.New("arbitrum-c", state.Init{})
	st.Name("rAAPL").LastPushTime = t0
	st.Name("rSPY").SkipStreak, st.Name("rSPY").LastSkipCode = 2, "mid_stale"
	st.Halt = state.Halt{Tripped: true, Reason: "3 consecutive failed cycles", At: t0, FailureStreak: 3}
	st.AddRun(state.Run{ID: "r1", At: t0.Add(123 * time.Millisecond), Pushed: []string{}, Skipped: []state.Skip{{Label: "rSPY", Code: "mid_stale", Reason: "x"}},
		Txs: []state.Tx{{Hash: "0x01", Block: 5}}, Errors: []state.RunError{{Sev: "warn", Kind: "mid_stale", Message: "x", Asset: "rSPY"}}, Duration: "1.2s"})
	raw, err := json.Marshal(statusOf(st))
	require.NoError(t, err)
	require.JSONEq(t, `{"enabled":true,
		"state":{"names":{"rAAPL":{"last_push_time":"2026-12-18T15:00:00Z","skip_streak":0},"rSPY":{"skip_streak":2,"last_skip_code":"mid_stale"}}},
		"halt":{"tripped":true,"reason":"3 consecutive failed cycles","at":"2026-12-18T15:00:00Z","failure_streak":3},
		"runs":[{"file":"r1","at":"2026-12-18T15:00:00Z","pushed":[],"skipped":[{"label":"rSPY","code":"mid_stale","reason":"x"}],
			"txs":[{"hash":"0x01","block":5}],"errors":[{"sev":"warn","kind":"mid_stale","message":"x","asset":"rSPY"}],"duration":"1.2s"}]}`, string(raw))

	empty, err := json.Marshal(statusOf(state.New("arbitrum-c", state.Init{})))
	require.NoError(t, err)
	require.JSONEq(t, `{"enabled":true,"state":{"names":{}},"halt":null,"runs":[]}`, string(empty))
}

func TestHealth(t *testing.T) {
	cadence := 30 * time.Minute
	ok := &snapshot{health: health{lastCycle: t0, lastOK: t0, priced: true}}
	require.Empty(t, unhealthy(ok, cadence, t0.Add(time.Hour)))
	require.Equal(t, "halted", unhealthy(&snapshot{halted: true, health: ok.health}, cadence, t0))
	require.Equal(t, "no push cycle within twice the cadence", unhealthy(ok, cadence, t0.Add(time.Hour+time.Second)))
	failing := &snapshot{health: health{lastCycle: t0.Add(55 * time.Minute), lastOK: t0, priced: true}}
	require.Equal(t, "no successful push cycle within twice the cadence in a priced session", unhealthy(failing, cadence, t0.Add(61*time.Minute)))
	closed := &snapshot{health: health{lastCycle: t0.Add(55 * time.Minute), lastOK: t0}}
	require.Empty(t, unhealthy(closed, cadence, t0.Add(61*time.Minute)), "nothing to price: not a failure")
}

func TestHealthzAndStatusHandlers(t *testing.T) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	k := &Keeper{p: p, now: func() time.Time { return t0 }, st: state.New("arbitrum-c", state.Init{}), health: health{lastCycle: t0, lastOK: t0}}
	k.publish()
	srv := httptest.NewServer(k.Handler())
	defer srv.Close()
	get := func(path string) int {
		resp, err := http.Get(srv.URL + path)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	require.Equal(t, http.StatusOK, get("/healthz"))
	require.Equal(t, http.StatusOK, get("/status"))
	require.Equal(t, http.StatusNotFound, get("/"))
	k.st.Halt.Tripped = true
	k.publish()
	require.Equal(t, http.StatusServiceUnavailable, get("/healthz"))
}

func TestGaps(t *testing.T) {
	all := Gaps(Facts{})
	require.Len(t, all, 6)
	require.Contains(t, all, "second sources: none configured (ALPACA_KEY, ALPACA_SECRET); the stock gate is on, so every cycle fails no_second_sources")
	require.Contains(t, all, "Data Streams: DON report signatures are not verified (data_streams.unverified_reports)")
	require.Contains(t, all, "state store: a local volume, not a shared store (state.store gcs, K-51)")
	one := Gaps(Facts{KMS: true, SecondSources: 1, Discord: true, Verified: true, SharedState: true, RPCs: 1})
	require.Equal(t, []string{
		"RPC: one read endpoint, no quorum (POPPIE_RPC_URLS with two or more endpoints, K-71)",
	}, one)
	require.Empty(t, Gaps(Facts{KMS: true, SecondSources: 1, Discord: true, Verified: true, SharedState: true, RPCs: 2}),
		"a read quorum of two or more endpoints closes the last gap")
	// The second-source gap goes only when the gate is enforced with a source.
	off := Gaps(Facts{GateOff: true, Discord: true, Verified: true})
	require.Contains(t, off, "stock gate off: D11 is not enforced, names are priced on Data Streams alone")
	require.NotContains(t, strings.Join(off, "\n"), "second sources")
	require.Contains(t, off, "signer: a local private key, not a KMS key")
	require.NotContains(t, strings.Join(off, "\n"), "DON report signatures")
}
