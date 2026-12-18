package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/state"
)

// Missing state keeps the process up (503 on HTTP, one page) until the
// operator runs state init, then returns so the keeper starts.
func TestAwaitStateWaitsForInit(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	store := state.Open(t.TempDir(), "arbitrum-c")
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	done := make(chan struct{})
	go func() {
		awaitState(context.Background(), store, alert.NewRouter(log, "arbitrum-c", nil), log, addr, "arbitrum-c", 20*time.Millisecond)
		close(done)
	}()

	require.Eventually(t, func() bool {
		r, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == http.StatusServiceUnavailable
	}, 5*time.Second, 20*time.Millisecond)
	select {
	case <-done:
		t.Fatal("returned without state")
	case <-time.After(100 * time.Millisecond):
	}
	require.Contains(t, logs.String(), `"code":"state_unavailable"`)
	require.Contains(t, logs.String(), `"paged":true`)

	_, err = store.Init(true, "ops", "launch", time.Now())
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after state init")
	}
	// The wait server is gone, so the keeper can bind the port.
	l, err = net.Listen("tcp", addr)
	require.NoError(t, err)
	l.Close()
}
