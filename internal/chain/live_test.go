package chain_test

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/reality"
)

// host names an endpoint without its path (which may carry a key).
func host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "?"
	}
	return u.Host
}

// TestRPCQuorumLive (`make smoke-rpc`, not CI) probes each endpoint of
// POPPIE_SMOKE_RPC_URLS (comma separated) for the reads the keeper makes:
// a pinned multicall eth_call and eth_getStorageAt by block hash
// (EIP-1898), and the widest eth_getLogs range over Reality's filter. It
// then runs one cycle's reads through the quorum of the endpoints that
// passed (the first one that serves 1M-block log ranges serves logs).
func TestRPCQuorumLive(t *testing.T) {
	raw := os.Getenv("POPPIE_SMOKE_RPC_URLS")
	if raw == "" {
		t.Skip("POPPIE_SMOKE_RPC_URLS not set")
	}
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var assets []common.Address
	for _, a := range p.Assets {
		assets = append(assets, a.Address)
	}
	f := reality.New(p).Filter()

	var reads []string
	logs := ""
	for _, u := range strings.Split(raw, ",") {
		u = strings.TrimSpace(u)
		c, err := chain.Dial(ctx, chain.Endpoints{Reads: []string{u}}, p)
		if err != nil {
			t.Logf("%s: dial: %v", host(u), err)
			continue
		}
		b, err := c.Safe(ctx)
		if err != nil {
			t.Logf("%s: safe block: %v", host(u), err)
			c.Close()
			continue
		}
		_, callErr := chain.NewOracle(c, p).Read(ctx, b, p.ExpectedKeeper, assets)
		_, slotErr := c.StorageAt(ctx, p.Oracle, common.Hash{}, b.Hash)
		widest := uint64(0)
		var logErr error
		for _, r := range []uint64{1_000_000, 100_000, 10_000, 1_000} {
			start := time.Now()
			got, err := c.Logs(ctx, b.Number-r+1, b.Number, f.Addresses, f.Topics)
			if err == nil {
				widest = r
				t.Logf("%s: eth_getLogs %d blocks: %d logs in %s", host(u), r, len(got), time.Since(start).Round(time.Millisecond))
				break
			}
			logErr = err
		}
		t.Logf("%s: block %d; eth_call by hash: %v; eth_getStorageAt by hash: %v; widest eth_getLogs range: %d (last error: %v)",
			host(u), b.Number, errText(callErr), errText(slotErr), widest, logErr)
		c.Close()
		if callErr == nil && slotErr == nil {
			reads = append(reads, u)
			if logs == "" && widest == 1_000_000 {
				logs = u
			}
		}
	}
	require.GreaterOrEqual(t, len(reads), 2, "a quorum needs two endpoints that serve pinned reads")
	c, err := chain.Dial(ctx, chain.Endpoints{Reads: reads, Logs: logs}, p)
	require.NoError(t, err)
	defer c.Close()
	n, need := c.Quorum()
	b, err := c.Safe(ctx)
	require.NoError(t, err)
	r, err := chain.NewOracle(c, p).Read(ctx, b, p.ExpectedKeeper, assets)
	require.NoError(t, err)
	snap, err := reality.New(p).Read(ctx, c, p.Assets, b)
	require.NoError(t, err)
	end, err := c.LogsBlockAt(ctx, b.Number)
	require.NoError(t, err)
	require.Equal(t, b.Hash, end.Hash, "the log endpoint holds the quorum's pinned block")
	h := c.TakeHealth()
	t.Logf("quorum %d of %d (logs on %s) at block %d %s: keeper %s, %d assets, %d token states; dissent %v; failures %v",
		need, n, host(logs), b.Number, b.Hash.Hex(), r.Keeper.Hex(), len(r.Assets), len(snap.(reality.Snapshot).States), h.Dissent, h.Failed)
	require.Empty(t, h.Dissent)
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}
