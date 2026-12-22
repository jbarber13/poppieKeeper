package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/httpx"
)

// AlpacaTradingURL is Alpaca's trading API, which serves the market calendar.
const AlpacaTradingURL = "https://api.alpaca.markets"

const (
	dateLayout    = "2006-01-02"
	calendarBack  = 1  // days before today in a fetched window
	calendarAhead = 14 // days after today
	calendarEvery = 6 * time.Hour
	calendarRetry = 5 * time.Minute
	// calendarMaxAge: a calendar older than this is not trusted.
	calendarMaxAge = 48 * time.Hour
)

// Calendar is the US market calendar: the regular session of each trading
// day, early closes included. Priced uses it while it is fresh and falls back
// to the weekday rule otherwise. A nil *Calendar is that rule alone.
type Calendar struct {
	base, key, secret string
	http              *httpx.Client
	every, retry      time.Duration

	mu      sync.Mutex
	days    map[string]session // by New York date; a missing day is closed
	fetched time.Time
}

type session struct{ open, close time.Time }

// NewCalendar returns the production client.
func NewCalendar(key, secret string) *Calendar { return NewCalendarAt(AlpacaTradingURL, key, secret) }

// NewCalendarAt is NewCalendar against another base URL (tests only).
func NewCalendarAt(base, key, secret string) *Calendar {
	return &Calendar{base: strings.TrimRight(base, "/"), key: key, secret: secret, http: httpx.New("alpaca-calendar", 10*time.Second, 3),
		every: calendarEvery, retry: calendarRetry}
}

// Refresh fetches the window around now. A bad answer leaves the cache as it was.
func (c *Calendar) Refresh(ctx context.Context, now time.Time) error {
	today := now.In(datastreams.NewYork)
	from, to := today.AddDate(0, 0, -calendarBack).Format(dateLayout), today.AddDate(0, 0, calendarAhead).Format(dateLayout)
	h := http.Header{}
	h.Set("APCA-API-KEY-ID", c.key)
	h.Set("APCA-API-SECRET-KEY", c.secret)
	var rows []struct {
		Date  string `json:"date"`
		Open  string `json:"open"`
		Close string `json:"close"`
	}
	q := url.Values{"start": {from}, "end": {to}}
	code, err := c.http.GetJSON(ctx, c.base+"/v2/calendar?"+q.Encode(), h, &rows)
	switch {
	case err != nil:
		return err
	case code < 200 || code > 299:
		return fmt.Errorf("alpaca-calendar: HTTP %d", code)
	}
	days := map[string]session{}
	for _, r := range rows {
		open, err1 := time.ParseInLocation(dateLayout+" 15:04", r.Date+" "+r.Open, datastreams.NewYork)
		cl, err2 := time.ParseInLocation(dateLayout+" 15:04", r.Date+" "+r.Close, datastreams.NewYork)
		if err1 != nil || err2 != nil || !cl.After(open) {
			return fmt.Errorf("alpaca-calendar: bad trading day %q", r.Date)
		}
		days[r.Date] = session{open, cl}
	}
	if len(days) == 0 {
		return fmt.Errorf("alpaca-calendar: no trading days from %s to %s", from, to)
	}
	c.mu.Lock()
	c.days, c.fetched = days, now
	c.mu.Unlock()
	return nil
}

// Run refreshes every 6 h (every 5 min while it fails) until ctx ends.
func (c *Calendar) Run(ctx context.Context, log *slog.Logger) {
	for {
		wait := c.every
		if err := c.Refresh(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn("market calendar refresh failed", "event", "calendar_failed", "error", err.Error())
			wait = c.retry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Unavailable says why the calendar cannot answer for t ("" when it can; a
// nil calendar is not wired, so not unavailable).
func (c *Calendar) Unavailable(t time.Time) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.fetched.IsZero():
		return "never fetched"
	case t.Sub(c.fetched).Abs() > calendarMaxAge:
		return "last fetched " + c.fetched.UTC().Format(time.RFC3339)
	}
	return ""
}

// Priced reports whether t is in a regular session: [open, close) of a
// trading day, the session the keeper prices on C. Without a usable
// calendar it is the weekday rule (09:30-16:00 New York, no holidays).
func (c *Calendar) Priced(t time.Time) bool {
	if c == nil || c.Unavailable(t) != "" {
		return weekdayPriced(t)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.days[t.In(datastreams.NewYork).Format(dateLayout)]
	return ok && !t.Before(s.open) && t.Before(s.close)
}

func weekdayPriced(t time.Time) bool {
	t = t.In(datastreams.NewYork)
	m := t.Hour()*60 + t.Minute()
	return t.Weekday() != time.Saturday && t.Weekday() != time.Sunday && m >= 9*60+30 && m < 16*60
}
