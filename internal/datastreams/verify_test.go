package datastreams

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// dons is a DONSource over full signer sets, by config digest.
type dons struct {
	set   map[common.Hash]DON
	calls int
}

func (d *dons) DON(_ context.Context, _, digest common.Hash, addrs []common.Address) (DON, error) {
	d.calls++
	full, ok := d.set[digest]
	if !ok {
		return DON{}, errors.New("verifier has no config for the digest")
	}
	out := DON{F: full.F, Signers: map[common.Address]bool{}}
	for _, a := range addrs {
		out.Signers[a] = full.Signers[a]
	}
	return out, nil
}

// verify decodes and binds each fullReport, by feed ID, then runs Verify.
func verify(src DONSource, reports map[string]string) map[string]Result {
	res := map[string]Result{}
	for id, full := range reports {
		res[id] = check(id, full)
	}
	Verify(context.Background(), res, src, common.Hash{1})
	return res
}

// The captured AAPL reports verify against the real Arbitrum DON (signer
// set read from the Verifier's storage, testdata/don_arbitrum.json); a
// flipped byte in a real blob does not.
func TestVerifyRealReports(t *testing.T) {
	raw, err := os.ReadFile("testdata/don_arbitrum.json")
	require.NoError(t, err)
	var cap struct {
		Digest  common.Hash
		F       int
		Signers []common.Address
	}
	require.NoError(t, json.Unmarshal(raw, &cap))
	src := &dons{set: map[common.Hash]DON{cap.Digest: {F: cap.F, Signers: map[common.Address]bool{}}}}
	for _, s := range cap.Signers {
		src.set[cap.Digest].Signers[s] = true
	}
	reports := map[string]string{}
	for _, f := range []string{"aapl_regular_v11", "aapl_extended_v11", "aapl_overnight_v11", "aapl_allhours_v8"} {
		env := loadFixture(t, f)
		reports[Normalize(env.FeedID)] = env.FullReport
	}
	for id, r := range verify(src, reports) {
		require.Equal(t, StatusOK, r.Status, "%s: %s", id, r.Detail)
	}
	require.Equal(t, 1, src.calls, "one DON read per config digest")

	env := loadFixture(t, "aapl_regular_v11")
	data, err := hex.DecodeString(strings.TrimPrefix(env.FullReport, "0x"))
	require.NoError(t, err)
	data[224+32+v11Mid*32+31] ^= 1 // the mid's last byte (blob at 224 in this encoding)
	got := verify(src, map[string]string{Normalize(env.FeedID): "0x" + hex.EncodeToString(data)})[Normalize(env.FeedID)]
	require.Equal(t, StatusUnverified, got.Status)
	require.Regexp(t, `^DON signatures: config 0x00097e7e[0-9a-f]+: signature 0: 0x[0-9a-fA-F]{40} is not a signer of the config$`, got.Detail)
	require.Nil(t, got.Report.Mid, "an unverified result carries no report")
}

// A generated test DON: 4 keys, f = 1 (2 signatures per report).
var (
	donKeys      = genKeys(4)
	digestA      = common.HexToHash("0x0009aa")
	digestB      = common.HexToHash("0x0009bb")
	syntheticDON = func() *dons {
		set := map[common.Address]bool{}
		for _, k := range donKeys {
			set[crypto.PubkeyToAddress(k.PublicKey)] = true
		}
		return &dons{set: map[common.Hash]DON{digestA: {F: 1, Signers: set}, digestB: {F: 1, Signers: set}}}
	}
)

func genKeys(n int) []*ecdsa.PrivateKey {
	var out []*ecdsa.PrivateKey
	for i := range n {
		k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(i + 1)}, 32))
		if err != nil {
			panic(err)
		}
		out = append(out, k)
	}
	return out
}

// sign signs blob under digest as the Verifier expects: keccak256 of
// keccak256(blob) and the report context.
func sign(digest common.Hash, blob []byte, keys ...*ecdsa.PrivateKey) ([96]byte, [][65]byte) {
	var ctx [96]byte
	copy(ctx[:32], digest[:])
	ctx[63] = 7 // epoch and round
	h := crypto.Keccak256(crypto.Keccak256(blob), ctx[:])
	var sigs [][65]byte
	for _, k := range keys {
		s, err := crypto.Sign(h, k)
		if err != nil {
			panic(err)
		}
		sigs = append(sigs, [65]byte(s))
	}
	return ctx, sigs
}

// Every way a report can fail verification fails with its own error; the
// valid reports in the same call still pass.
func TestVerifyRejects(t *testing.T) {
	outsider := genKeys(5)[4]
	signed := func(digest common.Hash, b []byte, keys ...*ecdsa.PrivateKey) string {
		ctx, s := sign(digest, b, keys...)
		return signedReport(ctx, b, s)
	}
	tests := []struct {
		name  string
		build func(b []byte) string
		want  string // Detail; "" passes
	}{
		{"valid", func(b []byte) string { return signed(digestA, b, donKeys[0], donKeys[1]) }, ""},
		{"valid under another active config", func(b []byte) string { return signed(digestB, b, donKeys[2], donKeys[3]) }, ""},
		{"tampered signature", func(b []byte) string {
			ctx, s := sign(digestA, b, donKeys[0], donKeys[1])
			s[1][40] ^= 1
			return signedReport(ctx, b, s)
		}, "signature 1: 0x"},
		{"duplicate signer", func(b []byte) string { return signed(digestA, b, donKeys[0], donKeys[0]) },
			"signature 1: duplicate signer " + crypto.PubkeyToAddress(donKeys[0].PublicKey).Hex()},
		{"below threshold", func(b []byte) string { return signed(digestA, b, donKeys[0]) }, "1 signatures, want f+1 = 2"},
		{"above threshold", func(b []byte) string { return signed(digestA, b, donKeys[0], donKeys[1], donKeys[2]) },
			"3 signatures, want f+1 = 2"},
		{"signer not in set", func(b []byte) string { return signed(digestA, b, donKeys[0], outsider) },
			"signature 1: " + crypto.PubkeyToAddress(outsider.PublicKey).Hex() + " is not a signer of the config"},
		{"unknown config digest", func(b []byte) string { return signed(common.HexToHash("0x0009cc"), b, donKeys[0], donKeys[1]) },
			"config 0x00000000000000000000000000000000000000000000000000000000000009cc: verifier has no config for the digest"},
		{"signed under one digest, presented under another", func(b []byte) string {
			ctx, s := sign(digestA, b, donKeys[0], donKeys[1])
			copy(ctx[:32], digestB[:])
			return signedReport(ctx, b, s)
		}, "signature 0: 0x"},
		{"bad recovery id", func(b []byte) string {
			ctx, s := sign(digestA, b, donKeys[0], donKeys[1])
			s[0][64] = 27
			return signedReport(ctx, b, s)
		}, "signature 0: recovery id 27"},
	}
	src := syntheticDON()
	reports := map[string]string{}
	for i, tt := range tests {
		id := feed(byte(i + 1))
		reports[id] = tt.build(blob(id, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 2))
	}
	got := verify(src, reports)
	for i, tt := range tests {
		r := got[feed(byte(i+1))]
		if tt.want == "" {
			require.Equal(t, StatusOK, r.Status, "%s: %s", tt.name, r.Detail)
			continue
		}
		require.Equal(t, StatusUnverified, r.Status, tt.name)
		require.Contains(t, r.Detail, tt.want, tt.name)
		if strings.HasSuffix(tt.want, ": 0x") {
			require.Contains(t, r.Detail, "is not a signer of the config", tt.name)
		}
	}
	require.Equal(t, 3, src.calls, "one DON read per config digest")
}

// A truncated report never reaches verification: it does not decode.
func TestVerifyTruncated(t *testing.T) {
	b := blob(v11ID, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 2)
	ctx, sigs := sign(digestA, b, donKeys[0], donKeys[1])
	full := signedReport(ctx, b, sigs)
	cut := full[:2+2*(224+32+100)] // inside the blob
	r := verify(syntheticDON(), map[string]string{v11ID: cut})[v11ID]
	require.Equal(t, StatusDecodeError, r.Status)
	require.Equal(t, "report blob: data out of range: start=256 len=448 total=356", r.Detail)
}

// A report that bypassed Decode (no proof) and other statuses: only ok
// results are checked, and one without signatures is unverified.
func TestVerifyOnlyOK(t *testing.T) {
	res := map[string]Result{
		feed(1): {Status: StatusOK, Report: Report{FeedID: feed(1)}},
		feed(2): {Status: StatusHTTPError, Detail: "x"},
	}
	src := syntheticDON()
	Verify(context.Background(), res, src, common.Hash{})
	require.Equal(t, Result{Status: StatusUnverified, Detail: "DON signatures: " + errNoProof.Error()}, res[feed(1)])
	require.Equal(t, Result{Status: StatusHTTPError, Detail: "x"}, res[feed(2)])
	require.Zero(t, src.calls)
}
