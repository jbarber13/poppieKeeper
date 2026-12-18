package xstocks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"resty.dev/v3"
)

// Reasons Backed publishes for a multiplier change.
const (
	ReasonFeeAccrual     = "FeeAccrual"
	ReasonDividend       = "Dividend"
	ReasonSplit          = "Split"
	ReasonReverseSplit   = "ReverseSplit"
	ReasonAdministrative = "Administrative"
)

// APIMultiplier is Backed's published multiplier state for one symbol on
// one network. Values are floats in the API: use them to cross-check and
// for the reason, never to price.
type APIMultiplier struct {
	Current    float64
	New        float64 // 0 = none pending
	Activation time.Time
	Reason     string // "" when nothing is pending
	FetchedAt  time.Time
}

// Status is Backed's per-symbol trading status.
type Status struct {
	Symbol            string
	Halted            bool
	AllowedOperations []string
	// HasOperations is false when the API omitted allowedOperations (or
	// sent null), so a schema change cannot flag every name.
	HasOperations    bool
	TradingHoursMode string // TwentyFourFive, MarketHours, Regular
	CurrentPeriod    string // market, extended, overnight, closed
	OpenNow          bool
}

// WindDown reports Backed's early wind-down signals: trading halted, or
// Issuance no longer allowed (KVUEx, QRVOx and WBDx showed these first).
func (s Status) WindDown() bool {
	if s.Halted {
		return true
	}
	if !s.HasOperations {
		return false
	}
	for _, op := range s.AllowedOperations {
		if op == "Issuance" {
			return false
		}
	}
	return true
}

// API is Backed's public xStocks API.
type API struct {
	http    *resty.Client
	network string

	mu        sync.Mutex
	status    map[string]Status
	statusAt  time.Time
	StatusTTL time.Duration
}

// NewAPI builds a client. baseURL defaults to https://api.xstocks.fi.
// network is Backed's network name, e.g. "Arbitrum".
func NewAPI(baseURL, network string) *API {
	if baseURL == "" {
		baseURL = "https://api.xstocks.fi"
	}
	c := resty.New().
		SetBaseURL(strings.TrimRight(baseURL, "/")).
		SetTimeout(10*time.Second).
		SetRetryCount(2).
		SetRetryWaitTime(300*time.Millisecond).
		// Backed's API rejects Python's default user agent (403); set one.
		SetHeader("User-Agent", "poppie-keeper/2").
		AddRetryConditions(func(r *resty.Response, err error) bool {
			return err != nil || r.StatusCode() == 429 || r.StatusCode() >= 500
		})
	return &API{http: c, network: network, StatusTTL: 5 * time.Minute}
}

type multiplierResp struct {
	CurrentMultiplier  float64 `json:"currentMultiplier"`
	NewMultiplier      float64 `json:"newMultiplier"`
	ActivationDateTime any     `json:"activationDateTime"` // 0 or ISO string
	Reason             *string `json:"reason"`
}

// Multiplier fetches /api/v2/public/assets/{symbol}/multiplier.
func (a *API) Multiplier(ctx context.Context, symbol string) (APIMultiplier, error) {
	var resp multiplierResp
	r, err := a.http.R().SetContext(ctx).SetResult(&resp).
		SetQueryParam("network", a.network).
		Get("/api/v2/public/assets/" + symbol + "/multiplier")
	if err != nil {
		return APIMultiplier{}, fmt.Errorf("xstocks api multiplier %s: %w", symbol, err)
	}
	if r.IsStatusFailure() {
		return APIMultiplier{}, fmt.Errorf("xstocks api multiplier %s: status %d", symbol, r.StatusCode())
	}
	out := APIMultiplier{Current: resp.CurrentMultiplier, New: resp.NewMultiplier, FetchedAt: time.Now()}
	if resp.Reason != nil {
		out.Reason = *resp.Reason
	}
	switch v := resp.ActivationDateTime.(type) {
	case string:
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return APIMultiplier{}, fmt.Errorf("xstocks api multiplier %s: activation %q: %w", symbol, v, err)
		}
		out.Activation = t
	case float64:
		if v > 0 {
			// seconds or milliseconds since epoch
			if v > 1e12 {
				out.Activation = time.UnixMilli(int64(v))
			} else {
				out.Activation = time.Unix(int64(v), 0)
			}
		}
	}
	if out.Current <= 0 {
		return APIMultiplier{}, fmt.Errorf("xstocks api multiplier %s: non-positive current %v", symbol, out.Current)
	}
	return out, nil
}

type assetsPage struct {
	Nodes []struct {
		Symbol            string   `json:"symbol"`
		IsTradingHalted   bool     `json:"isTradingHalted"`
		AllowedOperations []string `json:"allowedOperations"`
		Trading           *struct {
			TradingHoursMode string `json:"tradingHoursMode"`
			CurrentPeriod    string `json:"currentPeriod"`
			OpenNow          bool   `json:"openNow"`
			IsTradingHalted  bool   `json:"isTradingHalted"`
		} `json:"trading"`
	} `json:"nodes"`
	Page struct {
		HasNextPage bool `json:"hasNextPage"`
	} `json:"page"`
}

// Statuses returns every symbol's status, paging through
// /api/v2/public/assets (100 per page; ~15 pages for 1,500 names).
// Cached for StatusTTL.
func (a *API) Statuses(ctx context.Context) (map[string]Status, error) {
	a.mu.Lock()
	if a.status != nil && time.Since(a.statusAt) < a.StatusTTL {
		s := a.status
		a.mu.Unlock()
		return s, nil
	}
	a.mu.Unlock()

	out := map[string]Status{}
	for page := 0; page < 100; page++ {
		var p assetsPage
		r, err := a.http.R().SetContext(ctx).SetResult(&p).
			SetQueryParam("page", fmt.Sprint(page)).
			Get("/api/v2/public/assets")
		if err != nil {
			return nil, fmt.Errorf("xstocks api assets page %d: %w", page, err)
		}
		if r.IsStatusFailure() {
			return nil, fmt.Errorf("xstocks api assets page %d: status %d", page, r.StatusCode())
		}
		for _, n := range p.Nodes {
			s := Status{Symbol: n.Symbol, Halted: n.IsTradingHalted, AllowedOperations: n.AllowedOperations, HasOperations: n.AllowedOperations != nil}
			if n.Trading != nil {
				s.TradingHoursMode = n.Trading.TradingHoursMode
				s.CurrentPeriod = n.Trading.CurrentPeriod
				s.OpenNow = n.Trading.OpenNow
				s.Halted = s.Halted || n.Trading.IsTradingHalted
			}
			out[n.Symbol] = s
		}
		if !p.Page.HasNextPage {
			break
		}
	}
	a.mu.Lock()
	a.status, a.statusAt = out, time.Now()
	a.mu.Unlock()
	return out, nil
}
