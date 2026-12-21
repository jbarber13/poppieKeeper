package decide

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// oldClasses is every code kept from the reference keeper with its
// severity there (Keeper.md section 3: page = Page, alert = Warn, log and
// planned = Info).
var oldClasses = map[string]Class{
	// 3.1 run level
	"no_second_sources": Page, "halted": Page, "halt_tripped": Page, "insufficient_funds": Page, "rpc": Page,
	"sequencer_gate": Page, "second_sources_unavailable": Page, "second_source_failed": Warn,
	"multiplier_bootstrapped": Page, "multiplier_change_accepted": Warn, "state_save_failed": Page,
	"feed_not_entitled": Warn, "operator_hold_set": Page, "operator_hold": Info,
	// 3.2 per name
	"not_configured": Info, "unseeded": Info, "paused_unseeded": Page, "no_issuer": Page,
	"market_closed": Info, "no_session_feed": Info, "regular_open_pending": Info, "market_status_unknown": Warn,
	"no_fresh_primary": Warn, "mid_stale": Warn, "wide_spread": Warn, "zero_mid": Page,
	"no_second_source_for_session": Info, "no_fresh_second_source": Warn, "second_source_disagrees": Page,
	"invalid_primary_price": Page, "zero_price": Warn, "guard_skip": Warn, "batch_revert": Page, "chunk_failed": Page,
	"issuer_read_failed": Page, "issuer_paused": Warn, "split_pending": Info, "unexplained_multiplier_change": Page,
	// 3.3 Reality
	"split_regime_pending": Info, "split_not_executed": Page, "registry_action_unexecuted": Page,
	"registry_duplicate_open": Page, "registry_actions_net_zero": Info, "registry_action_executed_early": Page,
	"registry_action_executed_twice": Page, "registry_action_executed_unseen": Warn, "reality_control_changed": Page,
	"reality_beacon_changed": Page, "reality_registry_replaced": Page, "reality_rebase_index_set": Page,
	"reality_not_erc8056": Page, "reality_registry_incomplete": Warn, "reality_registry_initialised": Info,
	"reality_delisted": Page, "reality_relisted": Page, "reality_execution_window_changed": Page,
	"dividend_exceeds_breaker": Warn,
}

// newClasses pins the codes added in v3 (BRIEF "Codes and alerts").
var newClasses = map[string]Class{
	"primary_unavailable": Warn, "state_conflict": Page, "reorg_detected": Page, "keeper_balance_low": Warn,
	"emergency_pause_sent": Page, "emergency_pause_failed": Page, "emergency_pause_rate_limited": Page,
	// The test tier runs with the gate off on purpose: a planned, logged
	// relaxation that must never page.
	"stock_gate_off": Info, "follower_catching_up": Info,
	"operator_log_truncated": Page, "operator_command_rejected": Warn,
	// K-14: a tampered report, or one whose DON cannot be read, is never a
	// quiet skip.
	"report_unverified": Page,
	// K-71/K-72: the read quorum and the log scan cross-check.
	"rpc_no_quorum": Page, "rpc_dissent": Page, "rpc_log_mismatch": Page,
	// POP-99: a registry update changing a listed name's action pages; an
	// unlisted token's is logged.
	"reality_action_changed": Page, "reality_action_changed_unlisted": Info,
}

func TestNewCodesHaveTheirClass(t *testing.T) {
	for code, want := range newClasses {
		require.True(t, Known(code), code)
		require.Equal(t, want, ClassOf(code), code)
	}
}

func TestOldCodesKeepTheirClass(t *testing.T) {
	for code, want := range oldClasses {
		require.True(t, Known(code), code)
		require.Equal(t, want, ClassOf(code), code)
	}
	require.False(t, Known("manifest_drift"), "removed with the drift check")
	require.Equal(t, Page, ClassOf("something_new"), "an unknown code pages")
	require.Equal(t, Page, ClassOf(StreakPrefix+CodeMidStale))
}

// Every code constant (Code*, Alert*, Notice*) declared in the packages that
// emit codes has a class in the table.
func TestEveryDeclaredCodeHasAClass(t *testing.T) {
	var found []string
	for _, dir := range []string{".", "../reality", "../state", "../keeper", "../alert"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			require.NoError(t, err)
			af, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
			require.NoError(t, err)
			for _, d := range af.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, sp := range g.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if !strings.HasPrefix(n.Name, "Code") && !strings.HasPrefix(n.Name, "Alert") && !strings.HasPrefix(n.Name, "Notice") || i >= len(vs.Values) {
							continue
						}
						lit, ok := vs.Values[i].(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						v, err := strconv.Unquote(lit.Value)
						require.NoError(t, err)
						if v == "ok" {
							continue
						}
						found = append(found, v)
						require.True(t, Known(v), "%s (%s in %s) has no class", v, n.Name, f)
					}
				}
			}
		}
	}
	require.Greater(t, len(found), 60, "the scan found the code constants")
}
