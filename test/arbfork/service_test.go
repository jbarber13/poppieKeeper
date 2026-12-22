package arbfork

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// TestStandbyKeeper (K-59B, runbook R4): a listed standby starts and pushes
// once setKeeper made it the oracle's keeper, not before; a signer the
// profile does not list refuses even as the oracle's keeper.
func TestStandbyKeeper(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.stop()
	standby, unlisted := newKey(t), newKey(t)
	h.p.StandbyKeepers = []common.Address{standby.Address()}
	setKeeper := func(a common.Address) {
		h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, cd("setKeeper(address)", aw(a)))
	}
	h.signer = standby
	_, err := h.tryKeeper("")
	require.ErrorContains(t, err, "keeper mismatch", "setKeeper has not landed")

	setKeeper(unlisted.Address())
	h.signer = unlisted
	_, err = h.tryKeeper("")
	require.ErrorContains(t, err, "keeper mismatch", "not in the profile")

	setKeeper(standby.Address())
	h.signer = standby
	h.call("anvil_setBalance", standby.Address(), "0x8AC7230489E80000")
	h.startKeeper()
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, []string{"rAAPL"}, res.Pushed, "%+v", res.Skipped)
}

// TestServiceLoop runs the service as deployed (Run: follower, push ticker,
// operator log, HTTP) and checks the first cycle runs once the follower is
// synced, D21 acts between cycles, operator commands are applied, /status
// and /healthz serve, and a shutdown saves the state and returns nil.
func TestServiceLoop(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL", "rSPY"), harnessOpts{profile: func(p *profile.Profile) {
		p.Cadence = profile.Duration{Duration: 4 * time.Second}
	}})
	h.stop() // the harness's own follower
	h.refreshFeeds(fakes.StatusRegular)
	port, err := freePortErr()
	require.NoError(t, err)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	k := h.newKeeper(addr)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- k.Run(ctx) }()

	status := func() keeper.Status {
		var s keeper.Status
		resp, err := http.Get("http://" + addr + "/status")
		if err != nil {
			return s
		}
		defer resp.Body.Close()
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&s))
		return s
	}
	require.Eventually(t, func() bool {
		s := status()
		return len(s.Runs) > 0 && len(s.Runs[0].Pushed) == 2
	}, 30*time.Second, 200*time.Millisecond, "the first cycle runs once the follower is synced")
	s := status()
	require.True(t, s.Enabled)
	require.NotEmpty(t, s.State.Names["rAAPL"].LastPushTime)
	resp, err := http.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// D21 between cycles.
	from := h.head() + 1
	a := pickReality("rAAPL")[0]
	h.adminSetPrice(a.Address, scale(e18, 500, 1))
	require.Eventually(t, func() bool { return len(h.oracleEvents(from, "AssetPaused")) == 1 }, 20*time.Second, 200*time.Millisecond)

	// An operator hold on the other name is applied and shows in the next cycles.
	h.operator(state.OpHold, map[string]string{"label": "rSPY"})
	require.Eventually(t, func() bool {
		h.refreshFeeds(fakes.StatusRegular)
		s := status()
		return len(s.Runs) > 0 && s.State.Names["rSPY"].LastSkipCode == "" && skipCode(s.Runs[0], "rSPY") == decide.CodeOperatorHold &&
			skipCode(s.Runs[0], "rAAPL") == decide.CodeOperatorHold
	}, 30*time.Second, 300*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	st, err := h.store.Load()
	require.NoError(t, err)
	require.Equal(t, "manual", st.Names["rSPY"].Hold.Code)
	require.Equal(t, keeper.HoldD21, st.Names["rAAPL"].Hold.Code)
	_, err = net.Dial("tcp", addr)
	require.Error(t, err, "the HTTP server stopped")
}
