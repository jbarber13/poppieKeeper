// Package alert routes alerts by the code table's class: every alert is
// logged (slog JSON); page-class alerts also go to the Discord webhook,
// deduplicated by (code, subject) with a 24 h reminder.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/httpx"
	"github.com/oku-trade/poppie/internal/state"
)

// Reminder is how long a page for the same (code, subject) stays quiet.
const Reminder = 24 * time.Hour

// Alert is one alert.
type Alert struct {
	Code    string
	Asset   string // label, or an address when no name applies
	Address common.Address
	Detail  string
	Streak  int
	Block   uint64
	Tx      common.Hash
	// Subject tells events of one code apart; empty means Asset.
	Subject string
}

// Class is the alert's class from the code table.
func (a Alert) Class() decide.Class { return decide.ClassOf(a.Code) }

func (a Alert) subject() string {
	if a.Subject != "" {
		return a.Subject
	}
	return a.Asset
}

// Router logs alerts and pages through Discord.
type Router struct {
	log     *slog.Logger
	profile string
	discord *Discord // nil: no pager
}

// NewRouter returns a router; discord may be nil.
func NewRouter(log *slog.Logger, profile string, discord *Discord) *Router {
	return &Router{log: log, profile: profile, discord: discord}
}

// Route routes one event alert (D21, follower, operator log), paged as its
// own message. Its dedupe mark lives in st.Alerts until the reminder passes.
// It reports whether the alert was sent to the pager.
func (r *Router) Route(st *state.State, a Alert, now time.Time) bool {
	page := r.route(st, "event|"+a.Code+"|"+a.subject(), a, now)
	if page && r.discord != nil {
		r.discord.Send(r.message(a))
	}
	return page
}

// Cycle routes one push cycle's alerts, paging them as one grouped message,
// then forgets the marks of cycle alerts this cycle did not raise: a
// condition that cleared and comes back pages again.
func (r *Router) Cycle(st *state.State, alerts []Alert, now time.Time) {
	raised := map[string]bool{}
	var paged []Alert
	for _, a := range alerts {
		k := "cycle|" + a.Code + "|" + a.subject()
		raised[k] = true
		if r.route(st, k, a, now) {
			paged = append(paged, a)
		}
	}
	if r.discord != nil {
		for _, m := range r.grouped(paged) {
			r.discord.Send(m)
		}
	}
	for k := range st.Alerts {
		if strings.HasPrefix(k, "cycle|") && !raised[k] {
			delete(st.Alerts, k)
		}
	}
}

func (r *Router) route(st *state.State, key string, a Alert, now time.Time) bool {
	class := a.Class()
	page := false
	if class == decide.Page {
		if last, ok := st.Alerts[key]; !ok || now.Sub(last) >= Reminder {
			page = true
			st.Alerts[key] = now
		}
	}
	level := slog.LevelInfo
	switch class {
	case decide.Page:
		level = slog.LevelError
	case decide.Warn:
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{slog.String("event", "alert"), slog.String("code", a.Code), slog.String("class", string(class)), slog.Bool("paged", page)}
	if a.Asset != "" {
		attrs = append(attrs, slog.String("asset", a.Asset))
	}
	if a.Address != (common.Address{}) {
		attrs = append(attrs, slog.String("asset_address", a.Address.Hex()))
	}
	if a.Detail != "" {
		attrs = append(attrs, slog.String("reason", a.Detail))
	}
	if a.Streak > 0 {
		attrs = append(attrs, slog.Int("skip_streak", a.Streak))
	}
	if a.Block != 0 {
		attrs = append(attrs, slog.Uint64("block", a.Block))
	}
	if a.Tx != (common.Hash{}) {
		attrs = append(attrs, slog.String("tx_hash", a.Tx.Hex()))
	}
	r.log.LogAttrs(context.Background(), level, "alert", attrs...)
	return page
}

// maxMessage keeps a message under Discord's 2000-character limit.
const maxMessage = 1900

func clip(s string) string {
	if len(s) > maxMessage {
		return s[:maxMessage] + "…"
	}
	return s
}

// grouped renders a cycle's pages: one alert as message renders it; more as
// one message (split only past the length limit) with a line per code
// listing its assets and the first reason.
func (r *Router) grouped(alerts []Alert) []string {
	switch len(alerts) {
	case 0:
		return nil
	case 1:
		return []string{r.message(alerts[0])}
	}
	var codes []string
	by := map[string][]Alert{}
	for _, a := range alerts {
		if _, ok := by[a.Code]; !ok {
			codes = append(codes, a.Code)
		}
		by[a.Code] = append(by[a.Code], a)
	}
	lines := []string{fmt.Sprintf("**%d pages** [%s]", len(alerts), r.profile)}
	for _, c := range codes {
		as := by[c]
		var names []string
		same := true
		for _, a := range as {
			names = append(names, a.subject())
			same = same && a.Detail == as[0].Detail
		}
		line := fmt.Sprintf("**%s** (%d): %s", c, len(as), strings.Join(names, ", "))
		if d := as[0].Detail; d != "" {
			if !same {
				d = "e.g. " + d
			}
			line += "\n  " + d
		}
		lines = append(lines, clip(line))
	}
	var out []string
	cur := ""
	for _, l := range lines {
		if cur != "" && len(cur)+1+len(l) > maxMessage {
			out = append(out, cur)
			cur = ""
		}
		if cur != "" {
			cur += "\n"
		}
		cur += l
	}
	return append(out, cur)
}

func (r *Router) message(a Alert) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** [%s]", a.Code, r.profile)
	if a.Asset != "" {
		fmt.Fprintf(&b, " %s", a.Asset)
	}
	if a.Address != (common.Address{}) {
		fmt.Fprintf(&b, " (%s)", a.Address.Hex())
	}
	if a.Detail != "" {
		fmt.Fprintf(&b, "\n%s", a.Detail)
	}
	if a.Tx != (common.Hash{}) {
		fmt.Fprintf(&b, "\ntx %s", a.Tx.Hex())
	}
	if a.Block != 0 {
		fmt.Fprintf(&b, " block %d", a.Block)
	}
	return clip(b.String())
}

// QueueSize bounds the Discord queue.
const QueueSize = 64

// Discord posts messages to a webhook from its own goroutine. Send never
// blocks: a full queue drops its oldest message. A failed post is logged
// and retried after Discord's Retry-After (rate limit) or a backoff.
type Discord struct {
	url     string
	hc      *httpx.Client
	log     *slog.Logger
	mu      sync.Mutex
	q       []item
	seq     uint64
	dropped int
	wake    chan struct{}
	// Retry backoff bounds for failed posts without a Retry-After.
	minBackoff, maxBackoff time.Duration
	// flushWait bounds the delivery at exit (Fly kills 60 s after SIGTERM).
	flushWait time.Duration
}

type item struct {
	seq uint64
	msg string
}

// NewDiscord returns a webhook sender; call Start to deliver.
func NewDiscord(url string, log *slog.Logger) *Discord {
	return &Discord{url: url, hc: httpx.New("discord", 10*time.Second, 1), log: log, wake: make(chan struct{}, 1),
		minBackoff: 2 * time.Second, maxBackoff: time.Minute, flushWait: 5 * time.Second}
}

// Send queues msg.
func (d *Discord) Send(msg string) {
	d.mu.Lock()
	if len(d.q) >= QueueSize {
		d.q = d.q[1:]
		d.dropped++
		d.log.Warn("discord queue full: dropped the oldest message", "event", "discord_dropped", "dropped_total", d.dropped)
	}
	d.seq++
	d.q = append(d.q, item{d.seq, msg})
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Start delivers in the background until stop, which the process calls on its
// way out: it gives what is still queued flushWait to go (a post it cuts
// short is sent again).
func (d *Discord) Start() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	return func() {
		cancel()
		<-done
		fctx, cancel := context.WithTimeout(context.Background(), d.flushWait)
		defer cancel()
		d.deliver(fctx)
	}
}

// Run delivers queued messages until ctx ends.
func (d *Discord) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
		}
		d.deliver(ctx)
	}
}

// deliver posts until the queue is empty or ctx ends.
func (d *Discord) deliver(ctx context.Context) {
	backoff := d.minBackoff
	for {
		d.mu.Lock()
		if len(d.q) == 0 {
			d.mu.Unlock()
			return
		}
		it := d.q[0]
		d.mu.Unlock()
		if wait, err := d.post(ctx, it.msg); err != nil {
			wait = max(wait, backoff)
			backoff = min(2*backoff, d.maxBackoff)
			d.log.Warn("discord webhook failed; retrying", "event", "discord_failed", "error", err.Error(), "retry_in", wait.String())
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		backoff = d.minBackoff
		d.mu.Lock()
		if len(d.q) > 0 && d.q[0].seq == it.seq {
			d.q = d.q[1:]
		}
		d.mu.Unlock()
	}
}

// post sends one message. On HTTP 429 it returns Discord's Retry-After.
func (d *Discord) post(ctx context.Context, msg string) (time.Duration, error) {
	body, err := json.Marshal(map[string]any{"content": msg, "allowed_mentions": map[string]any{"parse": []string{}}})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("discord: bad webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var wait time.Duration
		if resp.StatusCode == http.StatusTooManyRequests {
			if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && s > 0 {
				wait = min(time.Duration(s*float64(time.Second)), 10*time.Minute)
			}
		}
		return wait, fmt.Errorf("discord: HTTP %d", resp.StatusCode)
	}
	return 0, nil
}
