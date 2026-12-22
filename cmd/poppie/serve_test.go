package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// A page still queued when the process ends (here the webhook fails the
// first post of state_unavailable and the shutdown comes during the
// backoff) reaches the webhook before serve returns.
func TestServeDeliversQueuedPage(t *testing.T) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	p.State = profile.StateStore{}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hexutil.Uint64(p.ChainID)})
	}))
	defer node.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts, got := 0, make(chan string, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Content string }
		_ = json.NewDecoder(r.Body).Decode(&m)
		if posts++; posts == 1 {
			http.Error(w, "down", http.StatusInternalServerError)
			time.AfterFunc(200*time.Millisecond, cancel)
			return
		}
		got <- m.Content
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	require.NoError(t, serve(ctx, &config.Config{RPCURLs: []string{node.URL}, StateDir: t.TempDir(), StreamsUser: "u", StreamsSecret: "s", Discord: hook.URL,
		PrivateKey: "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"}, p)) // anvil account 1
	select {
	case m := <-got:
		require.Contains(t, m, "**state_unavailable** [arbitrum-c]")
	default:
		t.Fatal("serve returned with the page undelivered")
	}
}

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
