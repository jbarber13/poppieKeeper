package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/alert"
	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// callNode answers eth_chainId and eth_call (with result).
func callNode(t *testing.T, chainID uint64, result string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var res any = result
		if req.Method == "eth_chainId" {
			res = hexutil.Uint64(chainID)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Dissent is paged once per cycle however many reads saw it, and not again
// in a cycle without dissent.
func TestDissentPagedOncePerCycle(t *testing.T) {
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	c, err := chain.Dial(context.Background(), chain.Endpoints{Reads: []string{
		callNode(t, p.ChainID, "0x01"), callNode(t, p.ChainID, "0x01"), callNode(t, p.ChainID, "0x02")}}, p)
	require.NoError(t, err)
	defer c.Close()
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	store := state.Open(t.TempDir(), p.Name)
	st, err := store.Init(true, "test", "test", t0)
	require.NoError(t, err)
	k := &Keeper{d: Deps{Client: c, Store: store, Alerts: alert.NewRouter(log, p.Name, nil)}, p: p, log: log, st: st,
		now: func() time.Time { return t0 }}

	to := common.Address{1}
	for range 3 {
		_, err := c.CallAt(context.Background(), ethereum.CallMsg{To: &to}, common.Hash{1})
		require.NoError(t, err)
	}
	run := k.finish(&cycle{run: state.Run{ID: "1"}}, t0)
	require.Equal(t, []state.RunError{{Sev: "page", Kind: decide.CodeRPCDissent, Asset: "rpc2",
		Message: "rpc2: eth_call: answer differs from 2 of 3 endpoints"}}, run.Errors)
	require.Equal(t, 1, strings.Count(logs.String(), `"code":"rpc_dissent"`))

	logs.Reset()
	run = k.finish(&cycle{run: state.Run{ID: "2"}}, t0)
	require.Empty(t, run.Errors)
	require.NotContains(t, logs.String(), "rpc_dissent")
}
