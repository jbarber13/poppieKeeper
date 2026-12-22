package monitor

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/datastreams"
)

// calServer answers /v2/calendar with status and body and keeps the last request.
type calServer struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	body   []byte
	last   *http.Request
}

func newCalServer(t *testing.T, body []byte) *calServer {
	s := &calServer{status: http.StatusOK, body: body}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.last = r
		w.WriteHeader(s.status)
		_, _ = w.Write(s.body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *calServer) set(status int, body string) {
	s.mu.Lock()
	s.status, s.body = status, []byte(body)
	s.mu.Unlock()
}

// ny is a New York wall-clock time.
func ny(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, datastreams.NewYork)
}

func fixture(t *testing.T) []byte {
	raw, err := os.ReadFile("testdata/calendar.json")
	require.NoError(t, err)
	return raw
}

// loaded is a calendar fetched at now from the recorded response.
func loaded(t *testing.T, now time.Time) *Calendar {
	return loadedFrom(t, fixture(t), now)
}

func loadedFrom(t *testing.T, body []byte, now time.Time) *Calendar {
	c := NewCalendarAt(newCalServer(t, body).URL, "KEYID", "SECRET")
	require.NoError(t, c.Refresh(context.Background(), now))
	return c
}

// freshAt is a calendar of body fetched half a day before at, so it answers for at.
func freshAt(t *testing.T, body []byte, at time.Time) *Calendar {
	c := loadedFrom(t, body, at.Add(-12*time.Hour))
	require.Empty(t, c.Unavailable(at))
	return c
}

// The recorded Alpaca answer: sessions by day, early close, and the days it
// omits (holiday, weekend) are closed.
func TestCalendarPriced(t *testing.T) {
	srv := newCalServer(t, fixture(t))
	c := NewCalendarAt(srv.URL, "KEYID", "SECRET")
	require.NoError(t, c.Refresh(context.Background(), ny(2026, 12, 21, 12, 0)))

	r := srv.last
	require.Equal(t, "/v2/calendar", r.URL.Path)
	require.Equal(t, "2026-12-20", r.URL.Query().Get("start"), "from yesterday")
	require.Equal(t, "2027-01-04", r.URL.Query().Get("end"), "to 14 days ahead")
	require.Equal(t, "KEYID", r.Header.Get("APCA-API-KEY-ID"))
	require.Equal(t, "SECRET", r.Header.Get("APCA-API-SECRET-KEY"))
	require.NotContains(t, r.URL.RawQuery, "KEYID")
	require.NotContains(t, r.URL.RawQuery, "SECRET")

	for name, tc := range map[string]struct {
		at   time.Time
		want bool
	}{
		"before the open":         {ny(2026, 12, 22, 9, 29), false},
		"the open":                {ny(2026, 12, 22, 9, 30), true},
		"midday":                  {ny(2026, 12, 22, 12, 0), true},
		"last minute":             {ny(2026, 12, 22, 15, 59), true},
		"the close":               {ny(2026, 12, 22, 16, 0), false},
		"early close, 12:59":      {ny(2026, 12, 24, 12, 59), true},
		"early close, 13:00":      {ny(2026, 12, 24, 13, 0), false},
		"early close, 15:00":      {ny(2026, 12, 24, 15, 0), false},
		"Christmas":               {ny(2026, 12, 25, 10, 0), false},
		"Saturday":                {ny(2026, 12, 26, 11, 0), false},
		"Sunday":                  {ny(2026, 12, 27, 11, 0), false},
		"after the holiday":       {ny(2026, 12, 28, 10, 0), true},
		"New Year's Day":          {ny(2027, 1, 1, 10, 0), false},
		"a UTC instant, the open": {time.Date(2026, 12, 22, 14, 30, 0, 0, time.UTC), true},
	} {
		require.Equal(t, tc.want, freshAt(t, fixture(t), tc.at).Priced(tc.at), name)
	}
}

// The open follows New York's offset on the days either side of a DST change.
func TestCalendarDST(t *testing.T) {
	body := `[{"date":"2027-03-12","open":"09:30","close":"16:00"},{"date":"2027-03-15","open":"09:30","close":"16:00"},
		{"date":"2027-11-05","open":"09:30","close":"16:00"},{"date":"2027-11-08","open":"09:30","close":"16:00"}]`
	utc := func(m time.Month, d, h, min int) time.Time { return time.Date(2027, m, d, h, min, 0, 0, time.UTC) }
	for name, c := range map[string]struct {
		at   time.Time
		want bool
	}{
		"Friday before spring forward, open (EST)":   {utc(3, 12, 14, 30), true},
		"Friday, an hour earlier":                    {utc(3, 12, 13, 30), false},
		"Monday after spring forward, open (EDT)":    {utc(3, 15, 13, 30), true},
		"Monday, a minute before the open":           {utc(3, 15, 13, 29), false},
		"Monday close (EDT)":                         {utc(3, 15, 20, 0), false},
		"Friday before fall back, last minute (EDT)": {utc(11, 5, 19, 59), true},
		"Friday close (EDT)":                         {utc(11, 5, 20, 0), false},
		"Monday after fall back, open (EST)":         {utc(11, 8, 14, 30), true},
		"Monday, an hour earlier":                    {utc(11, 8, 13, 30), false},
		"Monday, last minute (EST)":                  {utc(11, 8, 20, 59), true},
		"Monday close (EST)":                         {utc(11, 8, 21, 0), false},
	} {
		require.Equal(t, c.want, freshAt(t, []byte(body), c.at).Priced(c.at), name)
	}
}

// Without a usable calendar the weekday rule answers, and Unavailable says why.
func TestCalendarFallback(t *testing.T) {
	christmas, earlyClose := ny(2026, 12, 25, 10, 0), ny(2026, 12, 24, 14, 0)

	var nilCal *Calendar
	require.True(t, nilCal.Priced(christmas), "nil: the weekday rule")
	require.Empty(t, nilCal.Unavailable(christmas), "nil is not wired, not unavailable")

	never := NewCalendarAt("http://unused", "k", "s")
	require.Equal(t, "never fetched", never.Unavailable(christmas))
	require.True(t, never.Priced(christmas))
	require.False(t, never.Priced(ny(2026, 12, 26, 10, 0)), "the weekday rule still closes weekends")

	fetched := ny(2026, 12, 23, 12, 0)
	c := loaded(t, fetched)
	require.False(t, c.Priced(earlyClose), "fresh: the calendar")
	// Exactly 48 h on (Dec 25 noon) is still fresh; a second past it is stale.
	require.Empty(t, c.Unavailable(fetched.Add(48*time.Hour)))
	require.False(t, c.Priced(fetched.Add(48*time.Hour)), "fresh: Christmas is closed")
	require.Equal(t, "last fetched 2026-12-23T17:00:00Z", c.Unavailable(fetched.Add(48*time.Hour+time.Second)))
	require.True(t, c.Priced(fetched.Add(48*time.Hour+time.Second)), "stale: the weekday rule")
}

// A failed or bad answer keeps the cache and its age; nothing in the error
// carries the credentials.
func TestCalendarRefreshFailures(t *testing.T) {
	now := ny(2026, 12, 24, 9, 0)
	srv := newCalServer(t, fixture(t))
	c := NewCalendarAt(srv.URL, "KEYID", "SECRET")
	require.NoError(t, c.Refresh(context.Background(), now))

	for name, r := range map[string]struct {
		status int
		body   string
		err    string
	}{
		"forbidden":      {http.StatusForbidden, `{"message":"forbidden KEYID SECRET"}`, "alpaca-calendar: HTTP 403"},
		"server error":   {http.StatusInternalServerError, ``, "alpaca-calendar: HTTP 500"},
		"not json":       {http.StatusOK, `<html>`, "alpaca-calendar: decode response"},
		"no days":        {http.StatusOK, `[]`, "alpaca-calendar: no trading days from 2026-12-23 to 2027-01-07"},
		"close at open":  {http.StatusOK, `[{"date":"2026-12-22","open":"09:30","close":"09:30"}]`, `alpaca-calendar: bad trading day "2026-12-22"`},
		"unparsable day": {http.StatusOK, `[{"date":"2026-12-22","open":"9.30","close":"16:00"}]`, `alpaca-calendar: bad trading day "2026-12-22"`},
	} {
		srv.set(r.status, r.body)
		err := c.Refresh(context.Background(), now.Add(time.Hour))
		require.ErrorContains(t, err, r.err, name)
		require.NotContains(t, err.Error(), "KEYID", name)
		require.NotContains(t, err.Error(), "SECRET", name)
		require.False(t, c.Priced(ny(2026, 12, 24, 13, 0)), name+": the cache stands (early close)")
		require.False(t, c.Priced(ny(2026, 12, 25, 10, 0)), name+": the cache stands (holiday)")
		require.Equal(t, "last fetched 2026-12-24T14:00:00Z", c.Unavailable(now.Add(49*time.Hour)), name+": the cache keeps its age")
	}

	url := srv.URL
	srv.Close()
	err := NewCalendarAt(url, "KEYID", "SECRET").Refresh(context.Background(), now)
	require.EqualError(t, err, "alpaca-calendar: connection refused")
}

// Run fetches at once, retries after a failure sooner than the refresh, and stops with ctx.
func TestCalendarRun(t *testing.T) {
	srv := newCalServer(t, fixture(t))
	srv.set(http.StatusInternalServerError, ``)
	c := NewCalendarAt(srv.URL, "k", "s")
	c.every, c.retry = time.Hour, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil))); close(done) }()
	require.Never(t, func() bool { return !c.fetchedAt().IsZero() }, 100*time.Millisecond, 10*time.Millisecond)
	srv.set(http.StatusOK, string(fixture(t)))
	require.Eventually(t, func() bool { return !c.fetchedAt().IsZero() }, 5*time.Second, 10*time.Millisecond, "retried after the failure")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func (c *Calendar) fetchedAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetched
}

// TestCalendarLive reads the real calendar for the next 14 days (read only;
// needs ALPACA_KEY, ALPACA_SECRET and MONITOR_LIVE=1, so CI skips it).
func TestCalendarLive(t *testing.T) {
	key, secret := os.Getenv("ALPACA_KEY"), os.Getenv("ALPACA_SECRET")
	if key == "" || secret == "" || os.Getenv("MONITOR_LIVE") == "" {
		t.Skip("ALPACA_KEY, ALPACA_SECRET and MONITOR_LIVE not set")
	}
	now := time.Now()
	c := NewCalendar(key, secret)
	require.NoError(t, c.Refresh(context.Background(), now))
	require.Empty(t, c.Unavailable(now))
	var trading int
	for i := range 14 {
		d := now.In(datastreams.NewYork).AddDate(0, 0, i)
		s, ok := c.days[d.Format(dateLayout)]
		if wd := d.Weekday(); wd == time.Saturday || wd == time.Sunday {
			require.False(t, ok, "%s is a weekend", d.Format(dateLayout))
		}
		if ok {
			trading++
			require.Equal(t, 9, s.open.Hour(), d.Format(dateLayout))
			require.Contains(t, []int{13, 16}, s.close.Hour(), d.Format(dateLayout))
		}
	}
	require.Positive(t, trading)
	t.Logf("%d trading days in the next 14; priced now: %v", trading, c.Priced(now))
	today, ok := c.days[now.In(datastreams.NewYork).Format(dateLayout)]
	require.Equal(t, ok && !now.Before(today.open) && now.Before(today.close), c.Priced(now))
}
