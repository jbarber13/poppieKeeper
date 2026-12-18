package chainlink

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

// loadFixture reads a real /api/v1/reports/latest response saved from
// mainnet Data Streams (AAPL, 2026-12-10 00:51 UTC, during post-market).
func loadFixture(t *testing.T, name string) reportEnvelope {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	var r latestResponse
	require.NoError(t, json.Unmarshal(b, &r))
	return r.Report
}

func e18(s string) *uint256.Int { return uint256.MustFromDecimal(s) }

// Real reports decode at the positions in Chainlink's v11 and v8 schemas.
func TestDecodeRealReports(t *testing.T) {
	tests := []struct {
		file     string
		schema   string
		session  SessionStatus
		mid      string
		lastSeen int64 // ns
		bid, ask string
	}{
		// v11 regular feed during post-market: status 3, still updating.
		{"aapl_regular_v11", "v11", SessionPost, "349575000000000025000", 1796863883803500000, "349502500000000000000", "349664000000000000000"},
		{"aapl_extended_v11", "v11", SessionPost, "349575000000000000000", 1796863897601000000, "349505000000000000000", "349645000000000000000"},
		// overnight feed outside its session: mid frozen since 04:00 ET.
		{"aapl_overnight_v11", "v11", SessionPost, "351500000000000000000", 1796806800000000000, "349505000000000000000", "353087600000000000000"},
		// v8 all-hours feed reports closed (1) outside regular hours.
		{"aapl_allhours_v8", "v8", SessionClosed, "352300000000000000000", 1796849997195000000, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			env := loadFixture(t, tt.file)
			u, err := decodeReport(env)
			require.NoError(t, err)
			require.Equal(t, tt.schema, u.Schema)
			require.Equal(t, tt.session, u.Session)
			require.Equal(t, e18(tt.mid), u.MidPrice)
			require.Equal(t, time.Unix(0, tt.lastSeen), u.LastSeen)
			require.Equal(t, env.ObservationsTimestamp, u.ObservationsTimestamp)
			require.Equal(t, strings.ToLower(env.FeedID), u.FeedID)
			if tt.bid == "" {
				require.Nil(t, u.Bid)
				require.Nil(t, u.Ask)
				_, ok := u.Spread()
				require.False(t, ok, "no spread for v8")
				return
			}
			require.Equal(t, e18(tt.bid), u.Bid)
			require.Equal(t, e18(tt.ask), u.Ask)
			s, ok := u.Spread()
			require.True(t, ok)
			require.Greater(t, s, 0.0)
		})
	}
	// The frozen overnight feed has the widest spread (~1%) of the three.
	on, _ := decodeReport(loadFixture(t, "aapl_overnight_v11"))
	s, _ := on.Spread()
	require.InDelta(t, 0.0102, s, 0.0005)
}

// blobReport wraps a raw blob in the fullReport ABI envelope.
func blobReport(feedID string, blob []byte) reportEnvelope {
	w := func(v int) []byte { return new(big.Int).SetInt64(int64(v)).FillBytes(make([]byte, 32)) }
	var out []byte
	out = append(out, make([]byte, 96)...)
	out = append(out, w(224)...) // blob offset
	out = append(out, w(224+32+len(blob))...)
	out = append(out, w(224+64+len(blob))...)
	out = append(out, make([]byte, 32)...)
	out = append(out, w(len(blob))...)
	out = append(out, blob...)
	out = append(out, w(0)...)
	out = append(out, w(0)...)
	return reportEnvelope{FeedID: feedID, ObservationsTimestamp: 1, FullReport: "0x" + hex.EncodeToString(out)}
}

func words(vals ...int64) []byte {
	var b []byte
	for _, v := range vals {
		b = append(b, new(big.Int).SetInt64(v).FillBytes(make([]byte, 32))...)
	}
	return b
}

func TestDecodeRejectsMalformed(t *testing.T) {
	const v11 = "0x000b0000000000000000000000000000000000000000000000000000000000aa"
	const v8 = "0x00080000000000000000000000000000000000000000000000000000000000aa"

	ok := words(0, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 2)
	u, err := decodeReport(blobReport(v11, ok))
	require.NoError(t, err)
	require.Equal(t, SessionRegular, u.Session)
	require.Equal(t, uint64(100), u.MidPrice.Uint64())

	// one word short or long for v11
	_, err = decodeReport(blobReport(v11, ok[:13*32]))
	require.ErrorContains(t, err, "want 448")
	_, err = decodeReport(blobReport(v11, append(append([]byte{}, ok...), words(0)...)))
	require.ErrorContains(t, err, "want 448")
	// a v11 blob under a v8 ID
	_, err = decodeReport(blobReport(v8, ok))
	require.ErrorContains(t, err, "want 288")

	// status at its fixed word: an extra trailing word must not move it
	// (the old decoder read "the last word").
	v8ok := words(0, 1, 1, 0, 0, 2, 7, 100, 2)
	u, err = decodeReport(blobReport(v8, v8ok))
	require.NoError(t, err)
	require.Equal(t, SessionRegular, u.Session)
	require.Equal(t, time.Unix(0, 7), u.LastSeen)

	// negative mid
	neg := append([]byte{}, ok...)
	copy(neg[6*32:7*32], new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).Bytes())
	_, err = decodeReport(blobReport(v11, neg))
	require.ErrorContains(t, err, "mid")

	// status 0 and out-of-range statuses are unknown
	unk := words(0, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 0)
	u, err = decodeReport(blobReport(v11, unk))
	require.NoError(t, err)
	require.Equal(t, SessionUnknown, u.Session)
	weird := words(0, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 9)
	u, _ = decodeReport(blobReport(v11, weird))
	require.Equal(t, SessionUnknown, u.Session)

	// zero mid decodes (Select rejects it), zero bid: no spread
	zero := words(0, 1, 1, 0, 0, 2, 0, 5, 0, 0, 101, 0, 0, 2)
	u, err = decodeReport(blobReport(v11, zero))
	require.NoError(t, err)
	require.True(t, u.MidPrice.IsZero())
	_, has := u.Spread()
	require.False(t, has)
}
