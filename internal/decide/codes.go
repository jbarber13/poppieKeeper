package decide

import "strings"

// Class is how a code is routed.
type Class string

const (
	// Info: planned, never pages.
	Info Class = "info"
	// Warn: unplanned; a per-name skip pages on the second consecutive cycle.
	Warn Class = "warn"
	// Page: pages now.
	Page Class = "page"
)

// StreakPrefix marks a warn-class skip that reached the page streak.
const StreakPrefix = "consecutive_skips/"

// codes is the one code table. Run-level failures always page whatever
// the class of their code (primary_unavailable is warn as a per-name skip).
var codes = map[string]Class{
	// Per-name runner and selection.
	"not_configured":               Info,
	"unseeded":                     Info,
	"operator_hold":                Info,
	"market_closed":                Info,
	"no_session_feed":              Info,
	"regular_open_pending":         Info,
	"no_second_source_for_session": Info,
	"market_status_unknown":        Warn,
	"no_fresh_primary":             Warn,
	"mid_stale":                    Warn,
	"wide_spread":                  Warn,
	"primary_unavailable":          Warn,
	"report_unverified":            Page,
	"no_fresh_second_source":       Warn,
	"zero_price":                   Warn,
	"guard_skip":                   Warn,
	"zero_mid":                     Page,
	"second_source_disagrees":      Page,
	"invalid_primary_price":        Page,
	"paused_unseeded":              Page,
	"no_issuer":                    Page,
	"batch_revert":                 Page,
	"chunk_failed":                 Page,
	"sequencer_gate":               Page,
	"sequencer_grace":              Warn,

	// Issuer gates (shared and Reality).
	"split_pending":                    Info,
	"split_regime_pending":             Info,
	"issuer_paused":                    Warn,
	"reality_registry_incomplete":      Warn,
	"split_regime_overdue":             Page,
	"split_not_executed":               Page,
	"unexplained_multiplier_change":    Page,
	"issuer_read_failed":               Page,
	"reality_rebase_index_set":         Page,
	"reality_not_erc8056":              Page,
	"reality_registry_replaced":        Page,
	"reality_beacon_changed":           Page,
	"reality_log_undecodable":          Page,
	"reality_delisted":                 Page,
	"reality_relisted":                 Page,
	"registry_actions_net_zero":        Info,
	"reality_registry_initialised":     Info,
	"reality_beacon_upgraded":          Info,
	"dividend_exceeds_breaker":         Warn,
	"registry_action_executed_unseen":  Warn,
	"registry_action_unexecuted":       Page,
	"registry_duplicate_open":          Page,
	"registry_action_executed_early":   Page,
	"registry_action_executed_twice":   Page,
	"reality_control_changed":          Page,
	"reality_execution_window_changed": Page,
	"reality_action_changed":           Page,
	"reality_action_changed_unlisted":  Info,

	// Run level.
	"multiplier_bootstrapped":    Page,
	"multiplier_change_accepted": Warn,
	"operator_hold_set":          Page,
	"keeper_balance_low":         Warn,
	"insufficient_funds":         Page,
	"keeper_mismatch":            Page,
	"stale_head":                 Page,
	"halted":                     Page,
	"halt_tripped":               Page,
	"second_sources_unavailable": Page,
	"second_source_failed":       Warn,
	"feed_not_entitled":          Warn,
	"no_second_sources":          Page,
	"stock_gate_off":             Info,
	"rpc":                        Page,
	"rpc_no_quorum":              Page,
	"rpc_dissent":                Page,
	"rpc_log_mismatch":           Page,
	"state_conflict":             Page,
	"state_save_failed":          Page,
	"state_unavailable":          Page,
	"reorg_detected":             Page,
	"operator_log_truncated":     Page,
	"operator_command_rejected":  Warn,
	"follower_catching_up":       Info,

	// D21.
	"emergency_pause_sent":         Page,
	"emergency_pause_failed":       Page,
	"emergency_pause_rate_limited": Page,
}

// ClassOf returns a code's class. An unknown code pages.
func ClassOf(code string) Class {
	if strings.HasPrefix(code, StreakPrefix) {
		return Page
	}
	if c, ok := codes[code]; ok {
		return c
	}
	return Page
}

// Known reports whether code is in the table.
func Known(code string) bool {
	_, ok := codes[strings.TrimPrefix(code, StreakPrefix)]
	return ok
}
