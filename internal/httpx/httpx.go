// Package httpx is the one HTTP helper: a client with per-attempt timeouts, a
// small bounded retry for idempotent GETs, and errors that never carry a URL
// or query string (they name the endpoint label instead).
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"time"
)

// MaxBody bounds a response body read by GetJSON.
const MaxBody = 4 << 20

// Error is a request failure. Its text holds the label and a coarse cause only.
type Error struct {
	Label string
	Cause string
}

func (e *Error) Error() string { return e.Label + ": " + e.Cause }

// Transport is the redacting http.RoundTripper: any error from Base is replaced
// by an *Error naming Label. With Target set, every request is sent to Target
// instead of its own URL, so a client can be built on a placeholder URL and
// the real one (which may carry a key) never reaches an error the client or
// net/http formats.
type Transport struct {
	Label  string
	Base   http.RoundTripper
	Target *url.URL
}

func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.Target != nil {
		r = r.Clone(r.Context())
		r.URL = t.Target
		r.Host = ""
	}
	resp, err := t.Base.RoundTrip(r)
	if err != nil {
		return nil, redact(t.Label, err)
	}
	return resp, nil
}

// errCrossHost refuses a redirect to another host: request headers (vendor
// credentials) must never follow one.
var errCrossHost = errors.New("cross-host redirect refused")

func checkRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return errCrossHost
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

func redact(label string, err error) *Error {
	var ne net.Error
	var e *Error
	var errno syscall.Errno
	cause := "request failed"
	switch {
	case errors.Is(err, errCrossHost):
		cause = errCrossHost.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		cause = "timeout"
	case errors.Is(err, context.Canceled):
		cause = "canceled"
	case errors.As(err, &e):
		return e
	case errors.As(err, &errno):
		cause = errno.Error()
	}
	return &Error{Label: label, Cause: cause}
}

// Client sends requests for one endpoint label.
type Client struct {
	label    string
	hc       *http.Client
	attempts int
	backoff  time.Duration
}

// New returns a client whose every attempt is bounded by timeout and whose
// GETs are tried up to attempts times (429, 502, 503, 504 and transport errors).
func New(label string, timeout time.Duration, attempts int) *Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	return &Client{
		label:    label,
		hc:       &http.Client{Timeout: timeout, Transport: &Transport{Label: label, Base: base}, CheckRedirect: checkRedirect},
		attempts: max(1, attempts),
		backoff:  500 * time.Millisecond,
	}
}

// Label is the endpoint label used in errors.
func (c *Client) Label() string { return c.label }

// Do sends req. Errors are *Error. A retried response body is closed.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	retry := req.Method == http.MethodGet && req.Body == nil
	wait := c.backoff
	for attempt := 1; ; attempt++ {
		resp, err := c.hc.Do(req)
		last := !retry || attempt >= c.attempts
		if err != nil {
			e := redact(c.label, err)
			if last || req.Context().Err() != nil || errors.Is(err, errCrossHost) {
				return nil, e
			}
		} else if last || !retryable(resp.StatusCode) {
			return resp, nil
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxBody))
			resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, redact(c.label, req.Context().Err())
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func retryable(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// GetJSON GETs url with header and decodes a 2xx body into out. It returns the
// status; a non-2xx status is not an error (the body is discarded).
func (c *Client) GetJSON(ctx context.Context, url string, header http.Header, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, &Error{Label: c.label, Cause: "bad request"}
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, MaxBody)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, body)
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return resp.StatusCode, &Error{Label: c.label, Cause: "decode response: " + err.Error()}
	}
	return resp.StatusCode, nil
}
