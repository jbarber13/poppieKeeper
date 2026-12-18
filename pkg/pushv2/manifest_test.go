package pushv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/issuers/reality"
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/manifest"
	"github.com/oku-trade/poppie/pkg/oracle"
	"github.com/oku-trade/poppie/pkg/perrors"
)

var (
	keeperAddr = common.HexToAddress("0xf9E5aD9959547864bD490b849D5c312C243F3064")
	rAAPL      = common.HexToAddress("0xaba5e0c80e9f58e391214689fb342049c0d31892")
	rAVGO      = common.HexToAddress("0xb79b7b1022fd670f144c9d35af5492d8ba342f45")
	rUSO       = common.HexToAddress("0x15ccb4ac43863b159297c2520afb49b1c83b6226")
	oracleAddr = common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2")
	hubAddr    = common.HexToAddress("0x1296b5d145CC0F54C23896F37570D477e22EF9Ec")
)

const testManifest = `{
  "chainId": 42161,
  "oracle": {"address": "0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2", "maxPriceAge": 86400, "anchorWindow": 86400},
  "roles": {"oracleKeeper": "0xf9E5aD9959547864bD490b849D5c312C243F3064"},
  "bands": {"C": {"breakerBps": 2000, "cumCapBps": 3000}},
  "hubs": [{
    "address": "0x1296b5d145CC0F54C23896F37570D477e22EF9Ec",
    "defaultBand": "C",
    "collateral": [
      {"symbol": "rAAPL", "issuer": "reality", "asset": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "token": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "band": "C", "seeded": true},
      {"symbol": "rAVGO", "issuer": "reality", "asset": "0xb79b7b1022fd670f144c9d35af5492d8ba342f45", "token": "0xb79b7b1022fd670f144c9d35af5492d8ba342f45", "band": "C", "seeded": false},
      {"symbol": "rUSO", "issuer": "reality", "asset": "0x15ccb4ac43863b159297c2520afb49b1c83b6226", "token": "0x15ccb4ac43863b159297c2520afb49b1c83b6226", "band": "C", "seeded": true, "retired": "dropped"}
    ]
  }]
}`

func loadManifest(t *testing.T, s string) *manifest.Manifest {
	var m manifest.Manifest
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return &m
}

func realityAsset(label string, a common.Address) chains.Asset {
	return chains.Asset{Label: label, Address: a, Token: a, Multiplier: chains.Multiplier{Type: reality.Type}}
}

func goodView() oracleView {
	live := oracle.AssetState{Configured: true, CircuitBreakerThreshold: 2000, CumulativeDeviationCap: 3000}
	return oracleView{
		MaxPriceAge: 86400, AnchorWindow: 86400, Keeper: keeperAddr,
		States: map[common.Address]oracle.AssetState{rAAPL: live, rAVGO: live},
	}
}

func goodCompiled() []chains.Asset {
	return []chains.Asset{realityAsset("rAAPL", rAAPL), realityAsset("rAVGO", rAVGO)}
}

func TestDriftNone(t *testing.T) {
	assert.Empty(t, driftItems(loadManifest(t, testManifest), goodView(), goodCompiled()))
}

func TestDriftKinds(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(v *oracleView, c *[]chains.Asset)
		want   []string
	}{
		{"maxPriceAge", func(v *oracleView, _ *[]chains.Asset) { v.MaxPriceAge = 3600 },
			[]string{"oracle.maxPriceAge: expected 86400, actual 3600"}},
		{"anchorWindow", func(v *oracleView, _ *[]chains.Asset) { v.AnchorWindow = 0 },
			[]string{"oracle.anchorWindow: expected 86400, actual 0"}},
		{"keeper", func(v *oracleView, _ *[]chains.Asset) { v.Keeper = common.HexToAddress("0xbeef") },
			[]string{"oracle.keeper: expected " + keeperAddr.Hex() + ", actual 0x000000000000000000000000000000000000bEEF"}},
		{"not configured", func(v *oracleView, _ *[]chains.Asset) { v.States[rAAPL] = oracle.AssetState{} },
			[]string{"rAAPL.configured: expected true, actual false"}}, // its band parameters are not also reported
		{"paused while seeded", func(v *oracleView, _ *[]chains.Asset) {
			s := v.States[rAAPL]
			s.Paused = true
			v.States[rAAPL] = s
		}, []string{"rAAPL.paused: expected false, actual true"}},
		{"paused while unseeded is not drift", func(v *oracleView, _ *[]chains.Asset) {
			s := v.States[rAVGO]
			s.Paused = true
			v.States[rAVGO] = s
		}, nil},
		{"breaker", func(v *oracleView, _ *[]chains.Asset) {
			s := v.States[rAVGO]
			s.CircuitBreakerThreshold = 500
			v.States[rAVGO] = s
		}, []string{"rAVGO.breakerBps: expected 2000, actual 500"}},
		{"cumulative cap", func(v *oracleView, _ *[]chains.Asset) {
			s := v.States[rAAPL]
			s.CumulativeDeviationCap = 10000
			v.States[rAAPL] = s
		}, []string{"rAAPL.cumCapBps: expected 3000, actual 10000"}},
		{"keeper lists a name the manifest retired", func(_ *oracleView, c *[]chains.Asset) {
			*c = append(*c, realityAsset("rUSO", rUSO))
		}, []string{"asset rUSO " + rUSO.Hex() + ": expected in the manifest, actual absent"}},
		{"manifest name the keeper does not list", func(_ *oracleView, c *[]chains.Asset) { *c = (*c)[:1] },
			[]string{"asset rAVGO " + rAVGO.Hex() + ": expected in the keeper list, actual absent"}},
		{"a non-Reality compiled name is not compared", func(_ *oracleView, c *[]chains.Asset) {
			*c = append(*c, chains.Asset{Label: "NVDAon", Address: common.HexToAddress("0x01"), Multiplier: chains.Multiplier{Type: chains.MultiplierOndoGM}})
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, c := goodView(), goodCompiled()
			tt.mutate(&v, &c)
			assert.Equal(t, tt.want, driftItems(loadManifest(t, testManifest), v, c))
		})
	}
}

func TestDriftSortedAndNullsSkipped(t *testing.T) {
	v := goodView()
	v.MaxPriceAge, v.Keeper = 1, common.HexToAddress("0xbeef")
	v.States[rAAPL] = oracle.AssetState{Configured: true, CircuitBreakerThreshold: 1, CumulativeDeviationCap: 1}
	got := driftItems(loadManifest(t, testManifest), v, goodCompiled())
	require.Len(t, got, 4)
	assert.IsIncreasing(t, got)

	undecided := `{"chainId": 42161, "oracle": {"address": "0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2", "maxPriceAge": null, "anchorWindow": null},
	  "roles": {"oracleKeeper": null}, "bands": {"C": {"breakerBps": null, "cumCapBps": null}},
	  "hubs": [{"address": "0x1296b5d145CC0F54C23896F37570D477e22EF9Ec", "defaultBand": "C", "collateral": [
	    {"symbol": "rAAPL", "issuer": "reality", "asset": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "token": "0xaba5e0c80e9f58e391214689fb342049c0d31892", "seeded": true}]}]}`
	assert.Equal(t, []string{"asset rAVGO " + rAVGO.Hex() + ": expected in the manifest, actual absent"},
		driftItems(loadManifest(t, undecided), v, goodCompiled()), "only the decided values are checked")
}

// logs captures one JSON object per log record.
type logs struct{ buf bytes.Buffer }

func (l *logs) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(&l.buf, nil)) }

// take returns the (level, error_kind) of every record since the last call.
func (l *logs) take(t *testing.T) [][2]string {
	var out [][2]string
	for _, line := range bytes.Split(bytes.TrimSpace(l.buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(line, &m))
		kind, _ := m["error_kind"].(string)
		out = append(out, [2]string{m["level"].(string), kind})
	}
	l.buf.Reset()
	return out
}

// Every keeper run is a new process: the drift set is remembered only in
// the state file.
func TestRecordDriftPagesOnlyOnChange(t *testing.T) {
	state := keeperstate.File{Path: filepath.Join(t.TempDir(), "state.json")}
	seed, err := state.Load()
	require.NoError(t, err)
	seed.Get("rAAPL").LastMultiplier = "1000000000000000000"
	require.NoError(t, state.Save(seed))

	var l logs
	run := func(items ...string) [][2]string {
		r := &Runner{d: Deps{Log: l.logger(), State: state}}
		r.recordDrift(context.Background(), items)
		return l.take(t)
	}
	a, b := []string{"oracle.maxPriceAge: expected 86400, actual 3600"}, []string{"oracle.maxPriceAge: expected 86400, actual 3600", "rAAPL.paused: expected false, actual true"}

	assert.Equal(t, [][2]string{{"ERROR", "manifest_drift"}}, run(a...), "first run pages")
	assert.Equal(t, [][2]string{{"WARN", "manifest_drift_unchanged"}}, run(a...), "same set only warns")
	assert.Equal(t, [][2]string{{"WARN", "manifest_drift_unchanged"}}, run(a...))
	assert.Equal(t, [][2]string{{"ERROR", "manifest_drift"}}, run(b...), "a changed set pages")
	assert.Equal(t, [][2]string{{"INFO", "manifest_drift_cleared"}}, run(), "cleared logs once")
	assert.Empty(t, run(), "then nothing")
	assert.Equal(t, [][2]string{{"ERROR", "manifest_drift"}}, run(b...), "a recurrence pages again")

	got, err := state.Load()
	require.NoError(t, err)
	assert.Equal(t, "1000000000000000000", got.Get("rAAPL").LastMultiplier, "the rest of the state is kept")
}

func TestRecordDriftNewValueIsNewDrift(t *testing.T) {
	state := keeperstate.File{Path: filepath.Join(t.TempDir(), "state.json")}
	var l logs
	r := &Runner{d: Deps{Log: l.logger(), State: state}}
	r.recordDrift(context.Background(), []string{"a: expected 1, actual 2"})
	l.take(t)
	r.recordDrift(context.Background(), []string{"a: expected 1, actual 3"})
	assert.Equal(t, [][2]string{{"ERROR", "manifest_drift"}}, l.take(t), "same key with another actual value is a new drift")
}

// codeClient answers CodeAt only.
type codeClient struct {
	evm.Client
	code map[common.Address][]byte
	err  error
}

func (c codeClient) CodeAt(_ context.Context, a common.Address, _ *big.Int) ([]byte, error) {
	return c.code[a], c.err
}

func TestCheckManifestCode(t *testing.T) {
	m := loadManifest(t, testManifest)
	m.Hubs[0].Address = hubAddr
	runner := func(c codeClient, m *manifest.Manifest) *Runner {
		return &Runner{d: Deps{Client: c, Chain: chains.Chain{Name: "arbitrum", Manifest: m}}}
	}
	both := map[common.Address][]byte{oracleAddr: {0x60}, hubAddr: {0x60}}
	ctx := context.Background()

	require.NoError(t, runner(codeClient{code: both}, m).checkManifestCode(ctx))
	require.NoError(t, runner(codeClient{}, nil).checkManifestCode(ctx), "no manifest, no check")

	err := runner(codeClient{code: map[common.Address][]byte{hubAddr: {0x60}}}, m).checkManifestCode(ctx)
	require.ErrorContains(t, err, "oracle "+oracleAddr.Hex()+" has no contract code")
	assert.Equal(t, perrors.KindConfig, perrors.KindOf(err))
	assert.False(t, perrors.IsRetryable(err), "a missing contract is not retried")

	err = runner(codeClient{code: map[common.Address][]byte{oracleAddr: {0x60}}}, m).checkManifestCode(ctx)
	require.ErrorContains(t, err, "hub "+hubAddr.Hex()+" has no contract code")

	err = runner(codeClient{err: errors.New("rpc down")}, m).checkManifestCode(ctx)
	require.Error(t, err)
	assert.Equal(t, perrors.KindRPC, perrors.KindOf(err))
	assert.True(t, perrors.IsRetryable(err))
}
