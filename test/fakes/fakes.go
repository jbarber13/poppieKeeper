// Package fakes provides controllable HTTP stand-ins for the v2 keeper's
// external data sources, speaking each vendor's wire format so the real
// clients and decoders run unmodified:
//
//   - DataStreams: Chainlink Data Streams /api/v1/reports/latest with
//     ABI-encoded v11 (24/5 equities) or v8 reports;
//   - AlphaVantage: REALTIME_BULK_QUOTES (schema from AV's sample);
//   - Polygon: single-ticker snapshot;
//   - Backed: xStocks public API (multiplier and asset list).
package fakes

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- Chainlink Data Streams ---

// Market status values in v11 reports.
const (
	StatusUnknown   = 0
	StatusPremarket = 1
	StatusRegular   = 2
	StatusPost      = 3
	StatusOvernight = 4
	StatusClosed    = 5
)

type feed struct {
	price    *big.Int // 18 dp
	obs      int64
	status   uint32
	opts     ReportOpts
	httpCode int
}

// ReportOpts overrides a report's mid-update time and v11 bid/ask. The
// zero value means: the mid updated at the observation time, and bid =
// ask = mid (zero spread).
type ReportOpts struct {
	LastSeen time.Time // mid last changed; zero = observation time
	Bid, Ask *big.Int  // 18 dp; nil = the mid
}

// DataStreams fakes the Data Streams REST API.
type DataStreams struct {
	*httptest.Server
	mu    sync.Mutex
	feeds map[string]*feed
	// Latency is added per request.
	Latency time.Duration
	Calls   int
}

func NewDataStreams() *DataStreams {
	d := &DataStreams{feeds: map[string]*feed{}}
	d.Server = httptest.NewServer(http.HandlerFunc(d.serve))
	return d
}

// Price18 converts a float USD price to 18 dp.
func Price18(p float64) *big.Int {
	b, _ := new(big.Float).Mul(big.NewFloat(p), big.NewFloat(1e18)).Int(nil)
	return b
}

// Set sets a feed's price (18 dp), observation time and market status.
func (d *DataStreams) Set(feedID string, price *big.Int, obs time.Time, status uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.feeds[strings.ToLower(feedID)] = &feed{price: price, obs: obs.Unix(), status: status}
}

// SetOpts sets a feed's mid-update time and bid/ask for its next reports
// (after Set, which clears them). Used to fake a frozen mid or a wide
// spread.
func (d *DataStreams) SetOpts(feedID string, o ReportOpts) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.feeds[strings.ToLower(feedID)]; ok {
		f.opts = o
	}
}

// Fail makes a feed return an HTTP error code (0 clears).
func (d *DataStreams) Fail(feedID string, code int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.feeds[strings.ToLower(feedID)]; ok {
		f.httpCode = code
	}
}

func (d *DataStreams) serve(w http.ResponseWriter, r *http.Request) {
	time.Sleep(d.Latency)
	d.mu.Lock()
	d.Calls++
	id := strings.ToLower(r.URL.Query().Get("feedID"))
	f, ok := d.feeds[id]
	d.mu.Unlock()
	if r.Header.Get("Authorization") == "" || r.Header.Get("X-Authorization-Signature-SHA256") == "" {
		http.Error(w, "unauthorized", 401)
		return
	}
	if !ok {
		http.Error(w, "feed not found", 404)
		return
	}
	if f.httpCode != 0 {
		http.Error(w, "injected", f.httpCode)
		return
	}
	full := EncodeReportWith(id, f.price, f.obs, f.status, f.opts)
	writeJSON(w, map[string]any{"report": map[string]any{
		"feedID": id, "validFromTimestamp": f.obs, "observationsTimestamp": f.obs,
		"fullReport": "0x" + hex.EncodeToString(full),
	}})
}

func word(v *big.Int) []byte {
	b := make([]byte, 32)
	if v.Sign() < 0 {
		v = new(big.Int).Add(v, new(big.Int).Lsh(big.NewInt(1), 256))
	}
	v.FillBytes(b)
	return b
}

func u(v int64) []byte { return word(big.NewInt(v)) }

// EncodeReport builds a fullReport: (bytes32[3] ctx, bytes blob,
// bytes32[] rs, bytes32[] ss, bytes32 rawVs). The schema follows the feed
// ID prefix: 0x0008 -> v8 (9 words), otherwise v11 (14 words).
func EncodeReport(feedID string, price *big.Int, obs int64, status uint32) []byte {
	return EncodeReportWith(feedID, price, obs, status, ReportOpts{})
}

// EncodeReportWith is EncodeReport with the mid-update time and bid/ask
// set by o.
func EncodeReportWith(feedID string, price *big.Int, obs int64, status uint32, o ReportOpts) []byte {
	seen := obs * 1e9
	if !o.LastSeen.IsZero() {
		seen = o.LastSeen.UnixNano()
	}
	bid, ask := price, price
	if o.Bid != nil {
		bid = o.Bid
	}
	if o.Ask != nil {
		ask = o.Ask
	}
	fid, _ := hex.DecodeString(strings.TrimPrefix(feedID, "0x"))
	fidWord := make([]byte, 32)
	copy(fidWord, fid)
	var blob []byte
	if strings.HasPrefix(strings.ToLower(feedID), "0x0008") {
		// v8: feedId, validFrom, obs, nativeFee, linkFee, expiresAt,
		// lastUpdateTimestamp(ns), midPrice, marketStatus(0 unknown,1 closed,2 open)
		st := int64(1)
		if status >= StatusPremarket && status <= StatusOvernight {
			st = 2
		}
		for _, w := range [][]byte{fidWord, u(obs), u(obs), u(0), u(0), u(obs + 86400), u(seen), word(price), u(st)} {
			blob = append(blob, w...)
		}
	} else {
		for _, w := range [][]byte{fidWord, u(obs), u(obs), u(0), u(0), u(obs + 86400), word(price), u(seen),
			word(bid), u(0), word(ask), u(0), word(price), u(int64(status))} {
			blob = append(blob, w...)
		}
	}
	var out []byte
	out = append(out, make([]byte, 96)...) // report context
	headLen := int64(32 * 7)               // ctx(3) + 3 offsets + rawVs
	blobOff := headLen
	rsOff := blobOff + 32 + int64(len(blob))
	ssOff := rsOff + 32
	out = append(out, u(blobOff)...)
	out = append(out, u(rsOff)...)
	out = append(out, u(ssOff)...)
	out = append(out, make([]byte, 32)...) // rawVs
	out = append(out, u(int64(len(blob)))...)
	out = append(out, blob...)
	out = append(out, u(0)...) // rs len
	out = append(out, u(0)...) // ss len
	return out
}

// --- Second sources ---

// Quote is a fake vendor quote.
type Quote struct {
	Price float64
	Time  time.Time
}

type quoteBook struct {
	mu     sync.Mutex
	quotes map[string]Quote
	fail   int // HTTP status to return for every request; 0 = healthy
	Calls  int
}

func (b *quoteBook) Set(ticker string, price float64, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.quotes[strings.ToUpper(ticker)] = Quote{price, at}
}

func (b *quoteBook) Delete(ticker string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.quotes, strings.ToUpper(ticker))
}

func (b *quoteBook) Fail(code int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = code
}

func (b *quoteBook) get(t string) (Quote, bool, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Calls++
	q, ok := b.quotes[strings.ToUpper(t)]
	return q, ok, b.fail
}

var newYork, _ = time.LoadLocation("America/New_York")

// AlphaVantage fakes REALTIME_BULK_QUOTES. Like the real API, it returns
// "close" (regular-session price) and "extended_hours_quote"; the fake
// puts the live price in close during 09:30-16:00 ET and in
// extended_hours_quote otherwise.
type AlphaVantage struct {
	*httptest.Server
	quoteBook
}

func NewAlphaVantage() *AlphaVantage {
	a := &AlphaVantage{quoteBook: quoteBook{quotes: map[string]Quote{}}}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data []map[string]string
		code := 0
		for _, t := range strings.Split(r.URL.Query().Get("symbol"), ",") {
			q, ok, c := a.get(t)
			code = c
			if !ok {
				continue
			}
			et := q.Time.In(newYork)
			m := et.Hour()*60 + et.Minute()
			reg := et.Weekday() != time.Saturday && et.Weekday() != time.Sunday && m >= 570 && m < 960
			p := strconv.FormatFloat(q.Price, 'f', 4, 64)
			row := map[string]string{"symbol": strings.ToUpper(t), "timestamp": et.Format("2006-01-02 15:04:05.000")}
			if reg {
				row["close"], row["extended_hours_quote"] = p, ""
			} else {
				row["close"], row["extended_hours_quote"] = strconv.FormatFloat(q.Price*0.99, 'f', 4, 64), p
			}
			data = append(data, row)
		}
		if code != 0 {
			http.Error(w, "injected", code)
			return
		}
		writeJSON(w, map[string]any{"endpoint": "Realtime Bulk Quotes", "data": data})
	}))
	return a
}

// Polygon fakes the single-ticker snapshot.
type Polygon struct {
	*httptest.Server
	quoteBook
}

func NewPolygon() *Polygon {
	p := &Polygon{quoteBook: quoteBook{quotes: map[string]Quote{}}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		q, ok, code := p.get(t)
		if code != 0 {
			http.Error(w, "injected", code)
			return
		}
		if !ok {
			http.Error(w, `{"status":"NOT_FOUND"}`, 404)
			return
		}
		writeJSON(w, map[string]any{"status": "OK", "ticker": map[string]any{
			"ticker": t, "lastTrade": map[string]any{"p": q.Price, "t": q.Time.UnixNano()},
			"min": map[string]any{"c": q.Price, "t": q.Time.UnixMilli()},
		}})
	}))
	return p
}

// --- Backed xStocks API ---

// BackedMult is Backed's multiplier response.
type BackedMult struct {
	Current    float64
	New        float64
	Activation time.Time
	Reason     string
}

// Backed fakes the xStocks public API.
type Backed struct {
	*httptest.Server
	mu      sync.Mutex
	mults   map[string]BackedMult
	halted  map[string]bool
	noIssue map[string]bool
	fail    int
	Latency time.Duration
	Calls   int
	// MultCalls counts /multiplier requests.
	MultCalls int
}

func NewBacked() *Backed {
	b := &Backed{mults: map[string]BackedMult{}, halted: map[string]bool{}, noIssue: map[string]bool{}}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	return b
}

func (b *Backed) SetMultiplier(sym string, m BackedMult) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mults[sym] = m
}

func (b *Backed) SetWindDown(sym string, halted, noIssuance bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.halted[sym], b.noIssue[sym] = halted, noIssuance
}

func (b *Backed) Fail(code int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = code
}

func (b *Backed) serve(w http.ResponseWriter, r *http.Request) {
	time.Sleep(b.Latency)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Calls++
	if b.fail != 0 {
		http.Error(w, "injected", b.fail)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v2/public/assets")
	if path == "" || path == "/" {
		var nodes []map[string]any
		for sym := range b.mults {
			ops := []string{"Issuance", "Redemption", "Bridge"}
			if b.noIssue[sym] {
				ops = []string{"Redemption"}
			}
			nodes = append(nodes, map[string]any{"symbol": sym, "isTradingHalted": b.halted[sym], "allowedOperations": ops,
				"trading": map[string]any{"tradingHoursMode": "TwentyFourFive", "currentPeriod": "market", "openNow": true, "isTradingHalted": b.halted[sym]}})
		}
		writeJSON(w, map[string]any{"nodes": nodes, "page": map[string]any{"currentPage": 0, "hasNextPage": false}})
		return
	}
	if strings.HasSuffix(path, "/multiplier") {
		b.MultCalls++
		sym := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/multiplier")
		m, ok := b.mults[sym]
		if !ok {
			http.Error(w, fmt.Sprintf(`{"message":"asset %s not found"}`, sym), 404)
			return
		}
		var act any = 0
		var reason any
		if m.New != 0 {
			act = m.Activation.UTC().Format("2006-01-02T15:04:05.000Z")
			reason = m.Reason
		}
		writeJSON(w, map[string]any{"currentMultiplier": m.Current, "newMultiplier": m.New,
			"activationDateTime": act, "reason": reason})
		return
	}
	http.Error(w, "not found", 404)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
