package monitor

import (
	"log/slog"
	"time"
)

// Typed Finding field sets. Each struct is the single source of truth for
// one check's detail payload: json tags shape the Report, Attrs() shapes
// the structured log entry that alerting filters on.

// HaltedFields details the halted ERROR finding.
type HaltedFields struct {
	Reason   string    `json:"halt_reason"`
	Source   string    `json:"halt_source"`
	HaltedAt time.Time `json:"halted_at"`
}

func (f HaltedFields) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("halt_reason", f.Reason),
		slog.String("halt_source", f.Source),
		slog.Time("halted_at", f.HaltedAt),
	}
}

// StreakFields details a non-zero push failure streak.
type StreakFields struct {
	FailureStreak int `json:"failure_streak"`
	TripsAt       int `json:"trips_at"`
}

func (f StreakFields) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.Int("failure_streak", f.FailureStreak),
		slog.Int("trips_at", f.TripsAt),
	}
}

// StaleFields details a price_stale finding.
type StaleFields struct {
	AssetAddress string `json:"asset_address"`
	AgeSeconds   int64  `json:"age_seconds"`
	MaxPriceAge  uint64 `json:"max_price_age"`
}

func (f StaleFields) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("asset_address", f.AssetAddress),
		slog.Int64("age_seconds", f.AgeSeconds),
		slog.Uint64("max_price_age", f.MaxPriceAge),
	}
}

// BreakerFields details a circuit_breaker_proximity finding.
type BreakerFields struct {
	DeviationBps uint64 `json:"deviation_bps"`
	ThresholdBps uint64 `json:"threshold_bps"`
}

func (f BreakerFields) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.Uint64("deviation_bps", f.DeviationBps),
		slog.Uint64("threshold_bps", f.ThresholdBps),
	}
}

// BalanceFields details a keeper_balance_low finding.
type BalanceFields struct {
	Keeper       string `json:"keeper"`
	BalanceWei   string `json:"balance_wei"`   // 256-bit: decimal string
	ThresholdWei string `json:"threshold_wei"` // 256-bit: decimal string
}

func (f BalanceFields) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("keeper", f.Keeper),
		slog.String("balance_wei", f.BalanceWei),
		slog.String("threshold_wei", f.ThresholdWei),
	}
}

// AddressFields carries just an asset address (asset_not_configured).
type AddressFields struct {
	AssetAddress string `json:"asset_address"`
}

func (f AddressFields) Attrs() []slog.Attr {
	return []slog.Attr{slog.String("asset_address", f.AssetAddress)}
}
