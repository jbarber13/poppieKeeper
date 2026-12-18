package ondo

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func newGateServer(t *testing.T, events []ondoEvent) *HaltGate {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(events)
	}))
	t.Cleanup(srv.Close)
	return NewHaltGate(slog.Default(), srv.URL, "test-key")
}

func TestHaltGate_ActiveHardPause(t *testing.T) {
	now := time.Now()
	events := []ondoEvent{{
		Symbol: "NVDAon",
		Status: "active",
		Reason: struct {
			Code string `json:"code"`
		}{Code: "ASSET_PAUSED"},
		Start: now.Add(-1 * time.Hour).Format(time.RFC3339),
		End:   now.Add(1 * time.Hour).Format(time.RFC3339),
	}}
	gate := newGateServer(t, events)
	halted := gate.HaltedAssets(context.Background())
	assert.Contains(t, halted, "NVDAon")
}

func TestHaltGate_LimitedNotPaused(t *testing.T) {
	now := time.Now()
	events := []ondoEvent{{
		Symbol: "NVDAon",
		Status: "active",
		Reason: struct {
			Code string `json:"code"`
		}{Code: "ASSET_LIMITED"},
		Start: now.Add(-1 * time.Hour).Format(time.RFC3339),
		End:   now.Add(1 * time.Hour).Format(time.RFC3339),
	}}
	gate := newGateServer(t, events)
	halted := gate.HaltedAssets(context.Background())
	assert.Empty(t, halted)
}

func TestHaltGate_FutureWindowNotActive(t *testing.T) {
	now := time.Now()
	events := []ondoEvent{{
		Symbol: "NVDAon",
		Status: "upcoming",
		Reason: struct {
			Code string `json:"code"`
		}{Code: "ASSET_PAUSED"},
		Start: now.Add(1 * time.Hour).Format(time.RFC3339),
		End:   now.Add(2 * time.Hour).Format(time.RFC3339),
	}}
	gate := newGateServer(t, events)
	halted := gate.HaltedAssets(context.Background())
	assert.Empty(t, halted)
}

func TestHaltGate_OpenEndedPause(t *testing.T) {
	now := time.Now()
	events := []ondoEvent{{
		Symbol: "TSLAon",
		Status: "active",
		Reason: struct {
			Code string `json:"code"`
		}{Code: "ASSET_PAUSED"},
		Start: now.Add(-1 * time.Hour).Format(time.RFC3339),
		End:   "", // open-ended
	}}
	gate := newGateServer(t, events)
	halted := gate.HaltedAssets(context.Background())
	assert.Contains(t, halted, "TSLAon")
}

func TestHaltGate_APIErrorFailsOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	gate := NewHaltGate(slog.Default(), srv.URL, "test-key")
	halted := gate.HaltedAssets(context.Background())
	assert.Empty(t, halted, "should fail open on API error")
}

func TestHaltGate_EmptyResponse(t *testing.T) {
	gate := newGateServer(t, []ondoEvent{})
	halted := gate.HaltedAssets(context.Background())
	assert.Empty(t, halted)
}
