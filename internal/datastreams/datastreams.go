// Package datastreams fetches and decodes Chainlink Data Streams reports
// (RWA Standard v8, RWA Advanced v11). Every requested feed gets a typed
// status; a report is bound to the feed it was requested for by the feed ID
// inside its blob, dated by the blob's observationsTimestamp, and checked
// against its DON's signatures by Verify.
package datastreams

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // America/New_York in any container

	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/httpx"
)

// BaseURL is the Data Streams REST endpoint.
const BaseURL = "https://api.dataengine.chain.link"

// Status is one feed's fetch outcome.
type Status string

const (
	StatusOK          Status = "ok"
	StatusNotEntitled Status = "not_entitled" // HTTP 401/403
	StatusHTTPError   Status = "http_error"   // transport error or other non-2xx
	StatusDecodeError Status = "decode_error" // malformed response or report
	StatusNoReport    Status = "no_report"    // 404 or an empty report
	// StatusRejected: the report decoded but is not bound to the request
	// (another feed ID).
	StatusRejected Status = "rejected"
	// StatusUnverified: the report failed DON signature verification, or
	// its DON could not be read (Verify).
	StatusUnverified Status = "unverified"
)

// NewYork is the America/New_York location, from the embedded tz database.
var NewYork = func() *time.Location {
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return l
}()

// Float18 converts an 18-decimal fixed-point value to float64.
func Float18(v *uint256.Int) float64 {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(v.ToBig()), big.NewFloat(1e18)).Float64()
	return f
}

// Session is the normalized market session.
type Session string

const (
	SessionUnknown   Session = "unknown"
	SessionPremarket Session = "premarket" // 04:00-09:30 ET
	SessionRegular   Session = "regular"   // 09:30-16:00 ET
	SessionPost      Session = "post"      // 16:00-20:00 ET
	SessionOvernight Session = "overnight" // 20:00-04:00 ET
	SessionClosed    Session = "closed"    // weekends, holidays
)

// IsOpen reports whether prices are published for the session.
func (s Session) IsOpen() bool {
	switch s {
	case SessionPremarket, SessionRegular, SessionPost, SessionOvernight:
		return true
	}
	return false
}

// Report is one decoded report.
type Report struct {
	FeedID string // from the blob, lowercase 0x hex
	Schema string // "v8" or "v11"
	Mid    *uint256.Int
	// Session from marketStatus.
	Session Session
	// Observed is the blob's observationsTimestamp; it advances even when the mid is frozen.
	Observed time.Time
	// LastSeen is when the mid last changed (v11 lastSeenTimestampNs, v8 lastUpdateTimestamp).
	LastSeen time.Time
	// Bid and Ask (v11 only; nil when negative or v8).
	Bid, Ask *uint256.Int

	proof *proof // the DON signatures over the blob these fields came from
}

// Spread returns (ask - bid) / mid, false when it cannot be computed.
func (r Report) Spread() (float64, bool) {
	if r.Bid == nil || r.Ask == nil || r.Mid == nil || r.Bid.IsZero() || r.Ask.IsZero() || r.Mid.IsZero() || r.Ask.Lt(r.Bid) {
		return 0, false
	}
	d := new(uint256.Int).Sub(r.Ask, r.Bid)
	return d.Float64() / r.Mid.Float64(), true
}

// Result is one feed's outcome.
type Result struct {
	Status Status
	Detail string // never holds credentials or URLs
	Report Report // when Status is ok
}

// Client fetches reports.
type Client struct {
	base, user, secret string
	http               *httpx.Client
	workers            int
}

// New returns a client for the production endpoint.
func New(user, secret string, workers int) *Client {
	return NewAt(BaseURL, user, secret, workers)
}

// NewAt is New against another base URL (tests only).
func NewAt(base, user, secret string, workers int) *Client {
	return &Client{base: strings.TrimRight(base, "/"), user: user, secret: secret,
		http: httpx.New("data-streams", 15*time.Second, 3), workers: max(1, workers)}
}

// Fetch fetches the latest report of every feed, workers at a time. The
// result has one entry per requested feed (lowercase key). Reports are not
// checked against the clock here: the caller does that with a time taken
// after every read of the cycle completed.
func (c *Client) Fetch(ctx context.Context, feedIDs []string) map[string]Result {
	out := make(map[string]Result, len(feedIDs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, c.workers)
	for _, id := range feedIDs {
		id = Normalize(id)
		mu.Lock()
		_, dup := out[id]
		out[id] = Result{}
		mu.Unlock()
		if dup {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r := c.fetchOne(ctx, id)
			mu.Lock()
			out[id] = r
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

type latestResponse struct {
	Report struct {
		FeedID     string `json:"feedID"`
		FullReport string `json:"fullReport"`
	} `json:"report"`
}

func (c *Client) fetchOne(ctx context.Context, feedID string) Result {
	path := "/api/v1/reports/latest?feedID=" + feedID
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	empty := sha256.Sum256(nil)
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write([]byte(fmt.Sprintf("GET %s %s %s %s", path, hex.EncodeToString(empty[:]), c.user, ts)))
	h := http.Header{
		"Authorization":                    {c.user},
		"X-Authorization-Timestamp":        {ts},
		"X-Authorization-Signature-SHA256": {hex.EncodeToString(mac.Sum(nil))},
	}
	var resp latestResponse
	code, err := c.http.GetJSON(ctx, c.base+path, h, &resp)
	switch {
	case err != nil && code == 0:
		return Result{Status: StatusHTTPError, Detail: err.Error()}
	case err != nil:
		return Result{Status: StatusDecodeError, Detail: err.Error()}
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return Result{Status: StatusNotEntitled, Detail: fmt.Sprintf("HTTP %d", code)}
	case code == http.StatusNotFound:
		return Result{Status: StatusNoReport, Detail: "HTTP 404"}
	case code < 200 || code > 299:
		return Result{Status: StatusHTTPError, Detail: fmt.Sprintf("HTTP %d", code)}
	case resp.Report.FullReport == "":
		return Result{Status: StatusNoReport, Detail: "empty report"}
	}
	return check(feedID, resp.Report.FullReport)
}

// check decodes a fullReport and binds it to the requested feed.
func check(feedID, fullReport string) Result {
	r, err := Decode(feedID, fullReport)
	if err != nil {
		return Result{Status: StatusDecodeError, Detail: err.Error()}
	}
	if r.FeedID != Normalize(feedID) {
		return Result{Status: StatusRejected, Detail: fmt.Sprintf("report is for feed %s", r.FeedID)}
	}
	return Result{Status: StatusOK, Report: r}
}

// Normalize lowercases and ensures the 0x prefix.
func Normalize(id string) string {
	id = strings.ToLower(id)
	if !strings.HasPrefix(id, "0x") {
		id = "0x" + id
	}
	return id
}

// Blob layouts (32-byte words), per Chainlink's schemas.
//
// v11, 14 words: [0] feedId [1] validFromTimestamp [2] observationsTimestamp
// [3] nativeFee [4] linkFee [5] expiresAt [6] int192 mid [7] uint64
// lastSeenTimestampNs [8] bid [9] bidVolume [10] ask [11] askVolume
// [12] lastTradedPrice (never used) [13] marketStatus (0 unknown, 1 pre,
// 2 regular, 3 post, 4 overnight, 5 closed).
//
// v8, 9 words: [0] feedId [1] validFrom [2] observationsTimestamp [3] [4]
// [5] expiresAt [6] lastUpdateTimestamp (ns) [7] int192 mid [8] marketStatus
// (0 unknown, 1 closed, 2 open).
const (
	v8Len  = 9 * 32
	v11Len = 14 * 32

	wFeedID, wObserved                             = 0, 2
	v8LastUpdate, v8Mid, v8Status                  = 6, 7, 8
	v11Mid, v11LastSeen, v11Bid, v11Ask, v11Status = 6, 7, 8, 10, 13
)

// Decode decodes a fullReport, the hex ABI encoding of
// (bytes32[3] reportContext, bytes reportBlob, bytes32[] rs, bytes32[] ss, bytes32 rawVs).
// The schema comes from the requested feed ID's prefix (0x0008 v8, 0x000b
// v11) and the blob must have exactly that schema's length. Decode does not
// check the signatures: Verify does.
func Decode(feedID, fullReport string) (Report, error) {
	fid := Normalize(feedID)
	var isV8 bool
	switch {
	case strings.HasPrefix(fid, "0x0008"):
		isV8 = true
	case strings.HasPrefix(fid, "0x000b"):
	default:
		return Report{}, fmt.Errorf("feed %s: unknown schema prefix", fid)
	}
	data, err := hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(fullReport, "0x"), "0X"))
	if err != nil {
		return Report{}, fmt.Errorf("hex decode: %w", err)
	}
	if len(data) < 224 {
		return Report{}, fmt.Errorf("report too short: %d bytes", len(data))
	}
	blob, err := dynamic(data, 3, 1)
	if err != nil {
		return Report{}, fmt.Errorf("report blob: %w", err)
	}
	pf, err := newProof(data, blob)
	if err != nil {
		return Report{}, err
	}
	want, schema := v11Len, "v11"
	if isV8 {
		want, schema = v8Len, "v8"
	}
	if len(blob) != want {
		return Report{}, fmt.Errorf("report blob is %d bytes, want %d for %s", len(blob), want, schema)
	}
	word := func(i int) []byte { return blob[i*32 : (i+1)*32] }
	uword := func(i int) *big.Int { return new(big.Int).SetBytes(word(i)) }
	// price reads a non-negative int192 word; ok is false when negative.
	price := func(i int) (*uint256.Int, bool) {
		w := word(i)
		if w[0]&0x80 != 0 {
			return nil, false
		}
		v, overflow := uint256.FromBig(new(big.Int).SetBytes(w))
		return v, !overflow
	}
	nanos := func(i int) time.Time {
		v := uword(i)
		if v.Sign() == 0 || !v.IsInt64() {
			return time.Time{}
		}
		return time.Unix(0, v.Int64())
	}
	obs := uword(wObserved)
	if !obs.IsInt64() || obs.Sign() == 0 {
		return Report{}, fmt.Errorf("observationsTimestamp out of range")
	}
	r := Report{FeedID: "0x" + hex.EncodeToString(word(wFeedID)), Schema: schema, Observed: time.Unix(obs.Int64(), 0), proof: pf}
	midIdx, statusIdx, seenIdx := v11Mid, v11Status, v11LastSeen
	if isV8 {
		midIdx, statusIdx, seenIdx = v8Mid, v8Status, v8LastUpdate
	}
	mid, ok := price(midIdx)
	if !ok {
		return Report{}, fmt.Errorf("negative or overflowing mid price")
	}
	r.Mid, r.LastSeen = mid, nanos(seenIdx)
	status := uword(statusIdx)
	raw := uint64(0)
	if status.IsUint64() {
		raw = status.Uint64()
	}
	r.Session = session(raw, isV8)
	if !isV8 {
		if b, ok := price(v11Bid); ok {
			r.Bid = b
		}
		if a, ok := price(v11Ask); ok {
			r.Ask = a
		}
	}
	return r, nil
}

func session(raw uint64, isV8 bool) Session {
	if isV8 {
		switch raw {
		case 2:
			return SessionRegular
		case 1:
			return SessionClosed
		}
		return SessionUnknown
	}
	switch raw {
	case 1:
		return SessionPremarket
	case 2:
		return SessionRegular
	case 3:
		return SessionPost
	case 4:
		return SessionOvernight
	case 5:
		return SessionClosed
	}
	return SessionUnknown
}
