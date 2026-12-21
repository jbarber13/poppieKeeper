package datastreams

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

type envelope struct {
	FeedID                string `json:"feedID"`
	ObservationsTimestamp int64  `json:"observationsTimestamp"`
	FullReport            string `json:"fullReport"`
}

// loadFixture reads a real /api/v1/reports/latest response saved from
// mainnet Data Streams (AAPL, 2026-12-10 00:51 UTC, during post-market).
func loadFixture(t *testing.T, name string) envelope {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	var r struct{ Report envelope }
	require.NoError(t, json.Unmarshal(b, &r))
	return r.Report
}

func e18(s string) *uint256.Int { return uint256.MustFromDecimal(s) }

// Real reports decode at the positions in Chainlink's v11 and v8 schemas;
// the blob's feed ID and observation time match the envelope's.
func TestDecodeRealReports(t *testing.T) {
	tests := []struct {
		file     string
		schema   string
		session  Session
		mid      string
		lastSeen int64 // ns
		bid, ask string
	}{
		{"aapl_regular_v11", "v11", SessionPost, "349575000000000025000", 1796863883803500000, "349502500000000000000", "349664000000000000000"},
		{"aapl_extended_v11", "v11", SessionPost, "349575000000000000000", 1796863897601000000, "349505000000000000000", "349645000000000000000"},
		{"aapl_overnight_v11", "v11", SessionPost, "351500000000000000000", 1796806800000000000, "349505000000000000000", "353087600000000000000"},
		{"aapl_allhours_v8", "v8", SessionClosed, "352300000000000000000", 1796849997195000000, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			env := loadFixture(t, tt.file)
			u, err := Decode(env.FeedID, env.FullReport)
			require.NoError(t, err)
			require.Equal(t, tt.schema, u.Schema)
			require.Equal(t, tt.session, u.Session)
			require.Equal(t, e18(tt.mid), u.Mid)
			require.Equal(t, time.Unix(0, tt.lastSeen), u.LastSeen)
			require.Equal(t, time.Unix(env.ObservationsTimestamp, 0), u.Observed)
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
	env := loadFixture(t, "aapl_overnight_v11")
	on, _ := Decode(env.FeedID, env.FullReport)
	s, _ := on.Spread()
	require.InDelta(t, 0.0102, s, 0.0005)
}

const (
	v11ID = "0x000b0000000000000000000000000000000000000000000000000000000000aa"
	v8ID  = "0x00080000000000000000000000000000000000000000000000000000000000aa"
)

// fullReport wraps a blob in the fullReport ABI envelope, unsigned.
func fullReport(blob []byte) string { return signedReport([96]byte{}, blob, nil) }

// signedReport is the fullReport ABI encoding of (bytes32[3] reportContext,
// bytes reportBlob, bytes32[] rs, bytes32[] ss, bytes32 rawVs).
func signedReport(ctx [96]byte, blob []byte, sigs [][65]byte) string {
	w := func(v int) []byte { return new(big.Int).SetInt64(int64(v)).FillBytes(make([]byte, 32)) }
	n := len(sigs)
	var rs, ss []byte
	vs := make([]byte, 32)
	for i, s := range sigs {
		rs, ss, vs[i] = append(rs, s[:32]...), append(ss, s[32:64]...), s[64]
	}
	out := append([]byte{}, ctx[:]...)
	out = append(out, w(224)...)
	out = append(out, w(224+32+len(blob))...)
	out = append(out, w(224+64+len(blob)+32*n)...)
	out = append(out, vs...)
	out = append(out, w(len(blob))...)
	out = append(out, blob...)
	out = append(append(out, w(n)...), rs...)
	out = append(append(out, w(n)...), ss...)
	return "0x" + hex.EncodeToString(out)
}

// blob builds a blob whose word 0 is feedID and the rest vals.
func blob(feedID string, vals ...int64) []byte {
	id, _ := hex.DecodeString(strings.TrimPrefix(feedID, "0x"))
	b := append([]byte{}, id...)
	for _, v := range vals {
		b = append(b, new(big.Int).SetInt64(v).FillBytes(make([]byte, 32))...)
	}
	return b
}

func TestDecodeRejectsMalformed(t *testing.T) {
	ok := blob(v11ID, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 2)
	u, err := Decode(v11ID, fullReport(ok))
	require.NoError(t, err)
	require.Equal(t, SessionRegular, u.Session)
	require.Equal(t, uint64(100), u.Mid.Uint64())
	require.Equal(t, v11ID, u.FeedID)

	_, err = Decode(v11ID, fullReport(ok[:13*32]))
	require.ErrorContains(t, err, "want 448")
	_, err = Decode(v11ID, fullReport(append(append([]byte{}, ok...), make([]byte, 32)...)))
	require.ErrorContains(t, err, "want 448")
	_, err = Decode(v8ID, fullReport(ok))
	require.ErrorContains(t, err, "want 288")
	_, err = Decode("0x0009"+v11ID[6:], fullReport(ok))
	require.ErrorContains(t, err, "unknown schema")

	v8ok := blob(v8ID, 1, 1, 0, 0, 2, 7, 100, 2)
	u, err = Decode(v8ID, fullReport(v8ok))
	require.NoError(t, err)
	require.Equal(t, SessionRegular, u.Session)
	require.Equal(t, time.Unix(0, 7), u.LastSeen)

	neg := append([]byte{}, ok...)
	copy(neg[6*32:7*32], new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).Bytes())
	_, err = Decode(v11ID, fullReport(neg))
	require.ErrorContains(t, err, "mid")

	noObs := blob(v11ID, 1, 0, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, 2)
	_, err = Decode(v11ID, fullReport(noObs))
	require.ErrorContains(t, err, "observationsTimestamp")

	for _, st := range []int64{0, 9} {
		u, err = Decode(v11ID, fullReport(blob(v11ID, 1, 1, 0, 0, 2, 100, 5, 99, 0, 101, 0, 0, st)))
		require.NoError(t, err)
		require.Equal(t, SessionUnknown, u.Session)
	}

	u, err = Decode(v11ID, fullReport(blob(v11ID, 1, 1, 0, 0, 2, 0, 5, 0, 0, 101, 0, 0, 2)))
	require.NoError(t, err)
	require.True(t, u.Mid.IsZero())
	_, has := u.Spread()
	require.False(t, has)
}

var now = time.Unix(1_800_000_000, 0)

// server answers per feed ID with a status and a fullReport, and checks the
// HMAC signature.
func server(t *testing.T, user, secret string, reply map[string]func() (int, string)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.RequestURI()
		empty := sha256.Sum256(nil)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(fmt.Sprintf("GET %s %s %s %s", path, hex.EncodeToString(empty[:]), user, r.Header.Get("X-Authorization-Timestamp"))))
		if r.Header.Get("Authorization") != user || r.Header.Get("X-Authorization-Signature-SHA256") != hex.EncodeToString(mac.Sum(nil)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f, ok := reply[r.URL.Query().Get("feedID")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		code, body := f()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
}

func okBody(feedInBlob string, observed int64, lastSeenNs int64, status int64) func() (int, string) {
	return func() (int, string) {
		b := blob(feedInBlob, observed, observed, 0, 0, observed+60, 100, lastSeenNs, 99, 0, 101, 0, 0, status)
		return 200, fmt.Sprintf(`{"report":{"feedID":%q,"observationsTimestamp":%d,"fullReport":%q}}`, feedInBlob, observed, fullReport(b))
	}
}

func feed(n byte) string { return fmt.Sprintf("0x000b%060x", n) }

func TestFetchStatuses(t *testing.T) {
	obs := now.Unix() - 5
	seen := now.Add(-10 * time.Second).UnixNano()
	reply := map[string]func() (int, string){
		feed(1): okBody(feed(1), obs, seen, 2),
		feed(2): func() (int, string) { return 403, `{"error":"no"}` },
		feed(3): func() (int, string) { return 500, `oops` },
		feed(4): func() (int, string) { return 200, `{"report":` },
		feed(5): func() (int, string) { return 200, `{"report":{"feedID":"x","fullReport":""}}` },
		// The envelope says feed 6; the blob is feed 7's report.
		feed(6): func() (int, string) {
			_, body := okBody(feed(7), obs, seen, 2)()
			return 200, strings.Replace(body, feed(7), feed(6), 1)
		},
		// Future-dated reports are the caller's check (decide.Select): Fetch passes them.
		feed(8):  okBody(feed(8), now.Unix()+3600, seen, 2),
		feed(10): okBody(feed(10), obs, seen, 5),                                          // closed
		feed(11): func() (int, string) { return 200, `{"report":{"fullReport":"0xzz"}}` }, // bad hex
	}
	srv := server(t, "user-1", "s3cret", reply)
	defer srv.Close()
	c := NewAt(srv.URL, "user-1", "s3cret", 4)
	var ids []string
	for i := byte(1); i <= 12; i++ {
		ids = append(ids, strings.ToUpper(feed(i)[2:]))
	}
	got := c.Fetch(context.Background(), ids)
	require.Len(t, got, 12)
	want := map[byte]Status{1: StatusOK, 2: StatusNotEntitled, 3: StatusHTTPError, 4: StatusDecodeError, 5: StatusNoReport,
		6: StatusRejected, 8: StatusOK, 9: StatusNoReport, 10: StatusOK, 11: StatusDecodeError, 12: StatusNoReport}
	for n, s := range want {
		require.Equal(t, s, got[feed(n)].Status, "feed %d: %s", n, got[feed(n)].Detail)
	}
	require.Contains(t, got[feed(6)].Detail, feed(7))
	require.Equal(t, time.Unix(now.Unix()+3600, 0), got[feed(8)].Report.Observed)
	r := got[feed(1)].Report
	require.Equal(t, feed(1), r.FeedID)
	require.Equal(t, time.Unix(obs, 0), r.Observed)
	require.Equal(t, SessionRegular, r.Session)
	// A closed market is a report (ok, closed), never a failure.
	require.Equal(t, SessionClosed, got[feed(10)].Report.Session)
	for _, res := range got {
		require.NotContains(t, res.Detail, "s3cret")
		require.NotContains(t, res.Detail, srv.URL)
	}

	// Wrong credentials: every feed is refused, and that is not a closed market.
	bad := NewAt(srv.URL, "user-1", "wrong", 4).Fetch(context.Background(), []string{feed(1), feed(10)})
	for _, res := range bad {
		require.Equal(t, StatusNotEntitled, res.Status)
	}
}

// Every feed down (connection refused): all http_error, distinguishable from
// a closed market (ok reports with a closed session).
func TestFetchEveryFeedDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := NewAt(url, "u", "s", 2)
	got := c.Fetch(context.Background(), []string{feed(1), feed(2)})
	for _, r := range got {
		require.Equal(t, StatusHTTPError, r.Status)
		require.Equal(t, "data-streams: connection refused", r.Detail)
	}
}
