package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/state"
)

var t0 = time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

// lines returns the JSON log lines.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		out = append(out, m)
	}
	return out
}

func newRouter(d *Discord) (*Router, *bytes.Buffer) {
	var buf bytes.Buffer
	return NewRouter(slog.New(slog.NewJSONHandler(&buf, nil)), "arbitrum-c", d), &buf
}

func TestRouteClassesAndLogKeys(t *testing.T) {
	r, buf := newRouter(nil)
	st := state.New("arbitrum-c", state.Init{})
	require.True(t, r.Route(st, Alert{Code: "emergency_pause_sent", Asset: "rAAPL", Address: common.HexToAddress("0xaa"),
		Detail: "paused", Block: 7, Tx: common.Hash{1}, Subject: "0x01:3"}, t0))
	require.False(t, r.Route(st, Alert{Code: "guard_skip", Asset: "rSPY", Streak: 1}, t0), "warn never pages")
	require.False(t, r.Route(st, Alert{Code: "market_closed", Asset: "rSPY"}, t0), "info never pages")
	got := lines(t, buf)
	require.Len(t, got, 3)
	require.Equal(t, "ERROR", got[0]["level"])
	for k, v := range map[string]any{"event": "alert", "code": "emergency_pause_sent", "asset": "rAAPL",
		"asset_address": common.HexToAddress("0xaa").Hex(), "reason": "paused", "block": 7.0, "tx_hash": common.Hash{1}.Hex(), "paged": true} {
		require.Equal(t, v, got[0][k], k)
	}
	require.Equal(t, "WARN", got[1]["level"])
	require.Equal(t, 1.0, got[1]["skip_streak"])
	require.Equal(t, "INFO", got[2]["level"])
}

// A page for the same (code, subject) is sent once per reminder period;
// distinct subjects (D21 events) are never merged.
func TestDedupe(t *testing.T) {
	r, _ := newRouter(nil)
	st := state.New("arbitrum-c", state.Init{})
	a := Alert{Code: "rpc", Detail: "x"}
	require.True(t, r.Route(st, a, t0))
	require.False(t, r.Route(st, a, t0.Add(time.Hour)))
	require.False(t, r.Route(st, a, t0.Add(Reminder-time.Second)))
	require.True(t, r.Route(st, a, t0.Add(Reminder)), "reminder")

	for i, subj := range []string{"0xtx1:0", "0xtx1:1", "0xtx2:0"} {
		require.True(t, r.Route(st, Alert{Code: "emergency_pause_sent", Asset: "rAAPL", Subject: subj}, t0), "event %d", i)
	}
	require.False(t, r.Route(st, Alert{Code: "emergency_pause_sent", Asset: "rAAPL", Subject: "0xtx1:0"}, t0), "the same event")
}

// A cycle alert that is not raised in a cycle loses its mark, so it pages
// again when it comes back.
func TestCycleForgetsClearedConditions(t *testing.T) {
	r, buf := newRouter(nil)
	st := state.New("arbitrum-c", state.Init{})
	paged := func() int {
		n := 0
		for _, l := range lines(t, buf) {
			if l["paged"] == true {
				n++
			}
		}
		buf.Reset()
		return n
	}
	skip := Alert{Code: "zero_mid", Asset: "rAAPL"}
	other := Alert{Code: "zero_mid", Asset: "rSPY"}
	r.Cycle(st, []Alert{skip, other}, t0)
	require.Equal(t, 2, paged())
	r.Cycle(st, []Alert{skip, other}, t0.Add(30*time.Minute))
	require.Equal(t, 0, paged(), "persistent: quiet until the reminder")
	r.Cycle(st, []Alert{other}, t0.Add(time.Hour))
	require.Equal(t, 0, paged())
	r.Cycle(st, []Alert{skip, other}, t0.Add(90*time.Minute))
	require.Equal(t, 1, paged(), "rAAPL cleared and came back")
	// Event marks survive cycles.
	require.True(t, r.Route(st, Alert{Code: "reorg_detected"}, t0))
	r.Cycle(st, nil, t0)
	require.False(t, r.Route(st, Alert{Code: "reorg_detected"}, t0.Add(time.Minute)))
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type hook struct {
	mu      sync.Mutex
	got     []string
	fail    bool
	limited int // answer this many posts with 429 and a Retry-After
	srv     *httptest.Server
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Content string }
		_ = json.NewDecoder(r.Body).Decode(&m)
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		if h.limited > 0 {
			h.limited--
			w.Header().Set("Retry-After", "0.05")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		h.got = append(h.got, m.Content)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

func (h *hook) setFail(v bool) { h.mu.Lock(); h.fail = v; h.mu.Unlock() }

func TestDiscordOneMessagePerPage(t *testing.T) {
	h := newHook(t)
	d := NewDiscord(h.srv.URL+"/api/webhooks/1/secret", slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	r, _ := newRouter(d)
	st := state.New("arbitrum-c", state.Init{})
	r.Route(st, Alert{Code: "emergency_pause_sent", Asset: "rAAPL", Address: common.HexToAddress("0xaa"), Detail: "AdminPriceForced",
		Tx: common.Hash{2}, Block: 9, Subject: "a"}, t0)
	r.Route(st, Alert{Code: "guard_skip", Asset: "rAAPL"}, t0) // warn: not sent
	r.Route(st, Alert{Code: "state_conflict", Detail: "generation"}, t0)
	require.Eventually(t, func() bool { return len(h.messages()) == 2 }, 5*time.Second, 10*time.Millisecond)
	m := h.messages()
	require.Equal(t, "**emergency_pause_sent** [arbitrum-c] rAAPL ("+common.HexToAddress("0xaa").Hex()+")\nAdminPriceForced\ntx "+common.Hash{2}.Hex()+" block 9", m[0])
	require.Equal(t, "**state_conflict** [arbitrum-c]\ngeneration", m[1])
}

// A failed post is retried on its own (backoff), in order, without waiting
// for another alert.
func TestDiscordRetriesFailedPost(t *testing.T) {
	h := newHook(t)
	var logs lockedBuf
	d := NewDiscord(h.srv.URL+"/api/webhooks/1/secret", slog.New(slog.NewJSONHandler(&logs, nil)))
	d.minBackoff, d.maxBackoff = 20*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	h.setFail(true)
	d.Send("one")
	d.Send("two")
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "discord_failed") }, 5*time.Second, 10*time.Millisecond)
	require.NotContains(t, logs.String(), "secret")
	h.setFail(false)
	require.Eventually(t, func() bool { return len(h.messages()) == 2 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"one", "two"}, h.messages())
}

// Stopping delivers what is queued, and gives up after flushWait when the
// webhook stays down.
func TestDiscordStopFlushes(t *testing.T) {
	h := newHook(t)
	d := NewDiscord(h.srv.URL, slog.New(slog.DiscardHandler))
	stop := d.Start()
	d.Send("one")
	d.Send("two")
	stop()
	require.Subset(t, h.messages(), []string{"one", "two"})

	h.setFail(true)
	d.flushWait = 100 * time.Millisecond
	stop = d.Start()
	d.Send("three")
	start := time.Now()
	stop()
	require.Less(t, time.Since(start), 2*time.Second)
	require.NotContains(t, h.messages(), "three")
}

// HTTP 429 waits for Discord's Retry-After, not the (longer) backoff.
func TestDiscordHonoursRetryAfter(t *testing.T) {
	h := newHook(t)
	h.mu.Lock()
	h.limited = 2
	h.mu.Unlock()
	var logs lockedBuf
	d := NewDiscord(h.srv.URL, slog.New(slog.NewJSONHandler(&logs, nil)))
	d.minBackoff = 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	d.Send("one")
	require.Eventually(t, func() bool { return len(h.messages()) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, logs.String(), `"retry_in":"50ms"`)
}

// A cycle's pages go out as one message grouped by code; a single page
// keeps the one-alert format; event alerts stay one message each.
func TestCyclePagesAreGrouped(t *testing.T) {
	h := newHook(t)
	d := NewDiscord(h.srv.URL, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	r, _ := newRouter(d)
	st := state.New("arbitrum-c", state.Init{})
	var alerts []Alert
	for i := range 83 {
		alerts = append(alerts, Alert{Code: "reality_beacon_changed", Asset: fmt.Sprintf("r%02d", i), Detail: "beacon upgraded"})
	}
	alerts = append(alerts,
		Alert{Code: "zero_mid", Asset: "rAAPL", Detail: "mid 0"},
		Alert{Code: "zero_mid", Asset: "rSPY", Detail: "mid 0 again"},
		Alert{Code: "guard_skip", Asset: "rTSLA"}) // warn: not paged
	r.Cycle(st, alerts, t0)
	require.Eventually(t, func() bool { return len(h.messages()) == 1 }, 5*time.Second, 10*time.Millisecond)
	m := h.messages()[0]
	require.LessOrEqual(t, len(m), maxMessage)
	require.True(t, strings.HasPrefix(m, "**85 pages** [arbitrum-c]\n**reality_beacon_changed** (83): r00, r01,"), m)
	require.Contains(t, m, "r82\n  beacon upgraded\n**zero_mid** (2): rAAPL, rSPY\n  e.g. mid 0")
	require.NotContains(t, m, "rTSLA")

	st = state.New("arbitrum-c", state.Init{})
	r.Cycle(st, []Alert{{Code: "zero_mid", Asset: "rAAPL", Detail: "mid 0"}}, t0)
	r.Route(st, Alert{Code: "state_conflict", Detail: "generation"}, t0)
	require.Eventually(t, func() bool { return len(h.messages()) == 3 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"**zero_mid** [arbitrum-c] rAAPL\nmid 0", "**state_conflict** [arbitrum-c]\ngeneration"}, h.messages()[1:])
}

// Pages past the length limit split into several messages, none lost.
func TestGroupedSplitsLongMessages(t *testing.T) {
	r, _ := newRouter(nil)
	var alerts []Alert
	for i := range 40 {
		alerts = append(alerts, Alert{Code: fmt.Sprintf("code_%02d", i), Asset: "rAAPL", Detail: strings.Repeat("x", 100)})
	}
	ms := r.grouped(alerts)
	require.Greater(t, len(ms), 1)
	n := 0
	for _, m := range ms {
		require.LessOrEqual(t, len(m), maxMessage)
		n += strings.Count(m, "**code_")
	}
	require.Equal(t, 40, n)
}

// Send never blocks: with no deliverer the queue keeps the newest
// QueueSize messages and counts the dropped ones.
func TestDiscordQueueDropsOldest(t *testing.T) {
	var logs bytes.Buffer
	d := NewDiscord("http://127.0.0.1:1", slog.New(slog.NewJSONHandler(&logs, nil)))
	done := make(chan struct{})
	go func() {
		for i := range QueueSize + 3 {
			d.Send(string(rune('a' + i%26)))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Send blocked")
	}
	require.Len(t, d.q, QueueSize)
	require.EqualValues(t, 4, d.q[0].seq, "the three oldest were dropped")
	require.Equal(t, 3, d.dropped)
	require.Equal(t, 3, strings.Count(logs.String(), "discord_dropped"))
}
