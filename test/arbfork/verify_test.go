package arbfork

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// realDigest is the config digest of the real AAPL reports in
// internal/datastreams/testdata, active on Arbitrum at ForkBlock.
var realDigest = common.HexToHash("0x00097e7edb2c4d5a5787110573f962512c3ce37b1e7458b7cb18e9ada581cb69")

// VerifierProxy's mapping(bytes32 configDigest => address verifier) slot.
const proxyVerifiersSlot = 3

func slotOf(key common.Hash, slot *big.Int) common.Hash {
	return crypto.Keccak256Hash(key[:], common.BigToHash(slot).Bytes())
}

// verifier is the real Verifier behind the real digest.
func (h *harness) verifier() common.Address {
	out := h.view(h.p.DataStreams.VerifierProxy, append(ghostabi.SIG("getVerifier", ghostabi.BYTES32).Fn(), realDigest[:]...))
	v, err := ghostabi.NewDecoder(out).Address()
	require.NoError(h.t, err)
	require.NotEqual(h.t, common.Address{}, v)
	return v
}

// setDONConfig writes the fake DON's config word for DONDigest into the
// real Verifier's storage (layout as chain.DON reads it).
func (h *harness) setDONConfig(active bool, f int) {
	h.t.Helper()
	var w common.Hash
	binary.BigEndian.PutUint32(w[28:], 12345) // the low uint32 (a block number on chain)
	if active {
		w[31-4] = 1
	}
	w[31-5], w[31-6] = byte(f), byte(len(fakes.DONSigners()))
	base := slotOf(fakes.DONDigest, big.NewInt(chain.VerifierConfigsSlot))
	h.call("anvil_setStorageAt", h.verifier(), base, w)
}

// installDON registers the fake DON with the real VerifierProxy and
// Verifier on the fork, so the fakes' signed reports verify.
func (h *harness) installDON() {
	h.t.Helper()
	v := h.verifier()
	h.call("anvil_setStorageAt", h.p.DataStreams.VerifierProxy, slotOf(fakes.DONDigest, big.NewInt(proxyVerifiersSlot)), common.BytesToHash(v[:]))
	h.setDONConfig(true, fakes.DONF)
	base := slotOf(fakes.DONDigest, big.NewInt(chain.VerifierConfigsSlot)).Big()
	oracles := new(big.Int).Add(base, big.NewInt(1))
	for i, a := range fakes.DONSigners() {
		h.call("anvil_setStorageAt", v, slotOf(common.BytesToHash(a[:]), oracles), common.BigToHash(big.NewInt(int64(1<<8|i))))
	}
}

// verifyOnChain runs the real Verifier's verify as the proxy calls it.
func (h *harness) verifyOnChain(full []byte) error {
	data := new(ghostabi.Builder).Bytes(full).Address(common.Address{1}).Finish(ghostabi.SIG("verify", ghostabi.BYTES, ghostabi.ADDRESS).Fn())
	v := h.verifier()
	_, err := h.eth.CallContract(h.ctx, ethereum.CallMsg{From: h.p.DataStreams.VerifierProxy, To: &v, Data: data}, nil)
	return err
}

// chain.DON against the real VerifierProxy and Verifier on the fork: the
// real AAPL reports verify against the real on-chain signer set; the fake
// DON written in the layout chain.DON assumes is accepted, and rejected, by
// the real Verifier's own verify exactly when chain.DON accepts or rejects.
func TestDONOnChain(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	don := chain.NewDON(h.client, h.p.DataStreams.VerifierProxy)
	head, err := h.client.Head(h.ctx)
	require.NoError(t, err)

	res := map[string]datastreams.Result{}
	for _, f := range []string{"aapl_regular_v11", "aapl_extended_v11", "aapl_overnight_v11", "aapl_allhours_v8"} {
		raw, err := os.ReadFile("../../internal/datastreams/testdata/" + f + ".json")
		require.NoError(t, err)
		var env struct {
			Report struct{ FeedID, FullReport string }
		}
		require.NoError(t, json.Unmarshal(raw, &env))
		r, err := datastreams.Decode(env.Report.FeedID, env.Report.FullReport)
		require.NoError(t, err)
		res[r.FeedID] = datastreams.Result{Status: datastreams.StatusOK, Report: r}
		if f == "aapl_regular_v11" {
			full, _ := hex.DecodeString(strings.TrimPrefix(env.Report.FullReport, "0x"))
			require.NoError(t, h.verifyOnChain(full), "the real Verifier accepts the real report")
			full[224+32+6*32+31] ^= 1 // the mid
			tampered, err := datastreams.Decode(env.Report.FeedID, "0x"+hex.EncodeToString(full))
			require.NoError(t, err)
			res["tampered"] = datastreams.Result{Status: datastreams.StatusOK, Report: tampered}
			require.ErrorContains(t, h.verifyOnChain(full), "revert", "and rejects it tampered")
		}
	}
	datastreams.Verify(h.ctx, res, don, head.Hash)
	for id, r := range res {
		if id == "tampered" {
			require.Equal(t, datastreams.StatusUnverified, r.Status)
			require.Contains(t, r.Detail, "is not a signer of the config")
			continue
		}
		require.Equal(t, datastreams.StatusOK, r.Status, "%s: %s", id, r.Detail)
	}

	// The fake DON (installed by the harness): f+1 = 2 signatures.
	feed := h.assets[0].Feeds.Reg
	check := func(full []byte) error {
		r, err := datastreams.Decode(feed, "0x"+hex.EncodeToString(full))
		require.NoError(t, err)
		h.mine()
		head, err := h.client.Head(h.ctx)
		require.NoError(t, err)
		res := map[string]datastreams.Result{feed: {Status: datastreams.StatusOK, Report: r}}
		datastreams.Verify(h.ctx, res, don, head.Hash)
		if res[feed].Status == datastreams.StatusOK {
			return nil
		}
		return errors.New(res[feed].Detail)
	}
	full := fakes.EncodeReport(feed, fakes.Price18(270), h.now().Unix(), fakes.StatusRegular)
	require.NoError(t, h.verifyOnChain(full))
	require.NoError(t, check(full))

	// f = 2 (3 signatures wanted): both reject the 2-signature report.
	h.setDONConfig(true, 2)
	require.ErrorContains(t, h.verifyOnChain(full), "revert")
	require.ErrorContains(t, check(full), "2 signatures, want f+1 = 3")

	// Deactivated: both reject.
	h.setDONConfig(false, fakes.DONF)
	require.ErrorContains(t, h.verifyOnChain(full), "revert")
	require.ErrorContains(t, check(full), "config inactive")
}

// K-14 end to end: a report altered after signing is rejected and pages
// (report_unverified); the other name still pushes; once reports verify
// again the name pushes.
func TestTamperedReportPages(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	for _, a := range h.assets {
		if a.Label == "rAAPL" {
			for _, id := range a.Feeds.All() {
				h.ds.SetOpts(id, fakes.ReportOpts{Tamper: true})
			}
		}
	}
	res := h.run()
	require.NotContains(t, res.Pushed, "rAAPL")
	require.Contains(t, res.Pushed, "rSPY")
	require.Equal(t, decide.CodeReportUnverified, skipCode(res, "rAAPL"))
	require.Contains(t, h.logs.pages(), decide.CodeReportUnverified)

	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
	require.NotContains(t, h.logs.pages(), decide.CodeReportUnverified)
}
