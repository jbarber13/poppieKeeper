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

// Route routes one event alert (D21, follower, operator log). Its dedupe
// mark lives in st.Alerts until the reminder passes. It reports whether the
// alert was sent to the pager.
func (r *Router) Route(st *state.State, a Alert, now time.Time) bool {
	return r.route(st, "event|"+a.Code+"|"+a.subject(), a, now)
}

// Cycle routes one push cycle's alerts, then forgets the marks of cycle
// alerts this cycle did not raise: a condition that cleared and comes back
// pages again.
func (r *Router) Cycle(st *state.State, alerts []Alert, now time.Time) {
	raised := map[string]bool{}
	for _, a := range alerts {
		k := "cycle|" + a.Code + "|" + a.subject()
		raised[k] = true
		r.route(st, k, a, now)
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
	if page && r.discord != nil {
		r.discord.Send(r.message(a))
	}
	return page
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
	s := b.String()
	if len(s) > 1900 { // Discord's content limit is 2000
		s = s[:1900] + "…"
	}
	return s
}

// QueueSize bounds the Discord queue.
const QueueSize = 64

// Discord posts messages to a webhook from its own goroutine. Send never
// blocks: a full queue drops its oldest message. A failed post is logged
// and retried when the next message arrives.
type Discord struct {
	url     string
	hc      *httpx.Client
	log     *slog.Logger
	mu      sync.Mutex
	q       []item
	seq     uint64
	dropped int
	wake    chan struct{}
}

type item struct {
	seq uint64
	msg string
}

// NewDiscord returns a webhook sender; call Run to deliver.
func NewDiscord(url string, log *slog.Logger) *Discord {
	return &Discord{url: url, hc: httpx.New("discord", 10*time.Second, 1), log: log, wake: make(chan struct{}, 1)}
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

// Run delivers queued messages until ctx ends.
func (d *Discord) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
		}
		for {
			d.mu.Lock()
			if len(d.q) == 0 {
				d.mu.Unlock()
				break
			}
			it := d.q[0]
			d.mu.Unlock()
			if err := d.post(ctx, it.msg); err != nil {
				d.log.Warn("discord webhook failed; retrying on the next alert", "event", "discord_failed", "error", err.Error())
				break
			}
			d.mu.Lock()
			if len(d.q) > 0 && d.q[0].seq == it.seq {
				d.q = d.q[1:]
			}
			d.mu.Unlock()
		}
	}
}

func (d *Discord) post(ctx context.Context, msg string) error {
	body, err := json.Marshal(map[string]any{"content": msg, "allowed_mentions": map[string]any{"parse": []string{}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("discord: bad webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("discord: HTTP %d", resp.StatusCode)
	}
	return nil
}
