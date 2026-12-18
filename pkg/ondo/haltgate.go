package ondo

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"resty.dev/v3"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// HaltGate checks the Ondo GM tradability gate: which assets are
// currently hard-paused for corporate actions (splits, earnings halts,
// etc.). Fails OPEN on any error — a transient Ondo outage must not
// freeze normal pricing.
type HaltGate struct {
	http *resty.Client
	log  *slog.Logger
}

// NewHaltGate constructs the halt gate client. baseURL is the Ondo GM
// API base (e.g. https://api.gm.ondo.finance). apiKey is the x-api-key.
func NewHaltGate(log *slog.Logger, baseURL, apiKey string) *HaltGate {
	c := resty.New().
		SetBaseURL(baseURL).
		SetHeader("x-api-key", apiKey).
		SetTimeout(5 * time.Second)
	return &HaltGate{
		http: c,
		log:  log.With(slog.String("component", "halt_gate")),
	}
}

// ondoEvent mirrors one entry from GET /v1/status/assets.
type ondoEvent struct {
	Symbol string `json:"symbol"`
	Status string `json:"status"`
	Reason struct {
		Code string `json:"code"`
	} `json:"reason"`
	Start string `json:"start"` // ISO 8601 or empty
	End   string `json:"end"`   // ISO 8601 or empty
}

// HaltedAssets returns the set of asset symbols (e.g. "NVDAon") that are
// currently hard-paused per the Ondo halt gate. The logic mirrors the
// previous keeper exactly:
//
//   - an event window must be currently active (start <= now <= end)
//   - the reason code must be ASSET_PAUSED (not ASSET_LIMITED, which only
//     reduces trade size and should not block pricing)
//
// Fails OPEN: any API error returns an empty set with a warning log.
func (g *HaltGate) HaltedAssets(ctx context.Context) map[string]string {
	start := time.Now()
	var events []ondoEvent
	res, err := g.http.R().
		SetContext(ctx).
		SetResult(&events).
		Get("/v1/status/assets")
	if err != nil {
		g.log.WarnContext(ctx, "ondo halt gate fetch failed — gate disabled this run",
			slog.String("op", "halt_gate"),
			slog.String("error", err.Error()),
		)
		return nil
	}
	if res.IsStatusFailure() {
		g.log.WarnContext(ctx, "ondo halt gate returned error — gate disabled this run",
			slog.String("op", "halt_gate"),
			slog.Int("status", res.StatusCode()),
		)
		return nil
	}

	now := time.Now()
	// halted maps symbol -> reason for logging
	halted := map[string]string{}
	for _, e := range events {
		if !isWindowActive(e, now) {
			continue
		}
		if !isHardPause(e) {
			continue
		}
		halted[e.Symbol] = fmt.Sprintf("%s (status: %s)", e.Reason.Code, e.Status)
	}

	g.log.DebugContext(ctx, "halt gate checked",
		slog.String("op", "halt_gate"),
		slog.Int("events", len(events)),
		slog.Int("halted", len(halted)),
		slog.Duration("duration", time.Since(start)),
	)
	if len(halted) > 0 {
		symbols := make([]string, 0, len(halted))
		for s := range halted {
			symbols = append(symbols, s)
		}
		g.log.WarnContext(ctx, "ondo assets currently halted",
			slog.String("op", "halt_gate"),
			slog.String("halted_symbols", strings.Join(symbols, ",")),
		)
	}
	return halted
}

// isWindowActive checks if an event window is currently active.
// An empty/invalid end is treated as open-ended when start has passed
// (unscheduled live pause with no end time set yet).
func isWindowActive(e ondoEvent, now time.Time) bool {
	startTime, err := time.Parse(time.RFC3339, e.Start)
	if err != nil {
		// no valid start — not active
		return false
	}
	if now.Before(startTime) {
		return false
	}
	if e.End == "" {
		// open-ended: start has passed, no end set — currently active
		return true
	}
	endTime, err := time.Parse(time.RFC3339, e.End)
	if err != nil {
		// invalid end but start has passed — treat as active (fail safe)
		return true
	}
	return !now.After(endTime)
}

// isHardPause returns true for ASSET_PAUSED. ASSET_LIMITED only reduces
// trade size and should not block pricing.
func isHardPause(e ondoEvent) bool {
	return strings.EqualFold(e.Reason.Code, "ASSET_PAUSED")
}

// ErrNoAPIKey indicates the halt gate is not configured.
var ErrNoAPIKey = perrors.New(perrors.KindConfig, false, fmt.Errorf("ondo api key not configured — halt gate disabled"))
