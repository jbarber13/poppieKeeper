package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const secret = "SECRETKEY123"

func fast(c *Client) *Client {
	c.backoff = time.Millisecond
	return c
}

// No error text may carry the URL, the host or the query string.
func TestErrorsNeverContainURL(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hang.Close()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer bad.Close()

	for name, url := range map[string]string{
		"timeout":   hang.URL + "/q?apikey=" + secret,
		"refused":   closedURL + "/q?apikey=" + secret,
		"bad body":  bad.URL + "/q?apikey=" + secret,
		"bad url":   "http://[::1]:namedport/q?apikey=" + secret,
		"no scheme": "ftp://example.invalid/q?apikey=" + secret,
	} {
		c := fast(New("vendor-x", 200*time.Millisecond, 2))
		var out map[string]any
		_, err := c.GetJSON(context.Background(), url, nil, &out)
		require.Error(t, err, name)
		msg := err.Error()
		require.NotContains(t, msg, secret, name)
		require.NotContains(t, msg, "apikey", name)
		require.NotContains(t, msg, "127.0.0.1", name)
		require.NotContains(t, msg, "http", name)
		require.True(t, strings.HasPrefix(msg, "vendor-x: "), name+": "+msg)
	}

	c := fast(New("vendor-x", 200*time.Millisecond, 1))
	_, err := c.GetJSON(context.Background(), hang.URL+"/q?apikey="+secret, nil, &map[string]any{})
	require.EqualError(t, err, "vendor-x: timeout")
	_, err = c.GetJSON(context.Background(), closedURL+"/q?apikey="+secret, nil, &map[string]any{})
	require.EqualError(t, err, "vendor-x: connection refused")
}

func TestRetryIdempotentGetOnly(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var out struct{ OK bool }
	status, err := fast(New("v", time.Second, 3)).GetJSON(context.Background(), srv.URL, nil, &out)
	require.NoError(t, err)
	require.Equal(t, 200, status)
	require.True(t, out.OK)
	require.Equal(t, int32(3), n.Load())

	// Bounded: two attempts both 503 return the status, not an error.
	n.Store(-10)
	status, err = fast(New("v", time.Second, 2)).GetJSON(context.Background(), srv.URL, nil, &out)
	require.NoError(t, err)
	require.Equal(t, 503, status)
	require.Equal(t, int32(-8), n.Load())

	// A POST is never retried.
	n.Store(0)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("x"))
	resp, err := fast(New("v", time.Second, 3)).Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 503, resp.StatusCode)
	require.Equal(t, int32(1), n.Load())

	// A 4xx other than 429 is final.
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv4.Close()
	n.Store(0)
	status, err = fast(New("v", time.Second, 3)).GetJSON(context.Background(), srv4.URL, nil, &out)
	require.NoError(t, err)
	require.Equal(t, 403, status)
	require.Equal(t, int32(1), n.Load())
}

func TestHeadersSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	_, err := New("v", time.Second, 1).GetJSON(context.Background(), srv.URL, http.Header{"Authorization": {"Bearer k"}}, &map[string]any{})
	require.NoError(t, err)
}

// A redirect to another host is refused before any request reaches it, so
// credentials in headers never follow; a same-host redirect is followed.
func TestCrossHostRedirectRefused(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer other.Close()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	h := http.Header{"X-Authorization-Signature-SHA256": {secret}}
	c := fast(New("v", time.Second, 3))
	_, err := c.GetJSON(context.Background(), srv.URL+"/away", h, &map[string]any{})
	require.EqualError(t, err, "v: cross-host redirect refused")
	require.Zero(t, reached.Load())
	require.Equal(t, int32(1), n.Load(), "not retried")

	var out struct{ OK bool }
	status, err := c.GetJSON(context.Background(), srv.URL+"/here", h, &out)
	require.NoError(t, err)
	require.Equal(t, 200, status)
	require.True(t, out.OK)
}
