// Package fakes provides controllable HTTP stand-ins for the keeper's
// external data sources, speaking each vendor's wire format so the real
// clients and decoders run unmodified:
//
//   - DataStreams: Chainlink Data Streams /api/v1/reports/latest with
//     ABI-encoded v11 (24/5 equities) or v8 reports;
//   - Alpaca: IEX multi-symbol snapshots (latestTrade);
package fakes

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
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
	// Tamper flips a bit of the mid after the DON signed the report.
	Tamper bool
}

// The fake DON: DONF+1 of its keys sign every report under DONDigest.
const DONF = 1

var (
	DONDigest = common.HexToHash("0x0009000000000000000000000000000000000000000000000000000000f00d01")
	donKeys   = func() []*ecdsa.PrivateKey {
		var out []*ecdsa.PrivateKey
		for i := range 4 {
			k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{0xd0, byte(i + 1)}, 32))
			if err != nil {
				panic(err)
			}
			out = append(out, k)
		}
		return out
	}()
)

// DONSigners is the fake DON's signer set.
func DONSigners() []common.Address {
	var out []common.Address
	for _, k := range donKeys {
		out = append(out, crypto.PubkeyToAddress(k.PublicKey))
	}
	return out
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
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !ok {
		http.Error(w, "feed not found", http.StatusNotFound)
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

// EncodeReport builds a fullReport signed by the fake DON: (bytes32[3] ctx,
// bytes blob, bytes32[] rs, bytes32[] ss, bytes32 rawVs). The schema
// follows the feed ID prefix: 0x0008 -> v8 (9 words), otherwise v11 (14
// words).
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
	// Report context: config digest, epoch and round, extra hash. The DON
	// signs keccak256(keccak256(blob) || context).
	ctx := append(append(DONDigest.Bytes(), u(obs)...), make([]byte, 32)...)
	h := crypto.Keccak256(crypto.Keccak256(blob), ctx)
	n := DONF + 1
	var rs, ss []byte
	vs := make([]byte, 32)
	for i, k := range donKeys[:n] {
		sig, err := crypto.Sign(h, k)
		if err != nil {
			panic(err)
		}
		rs, ss, vs[i] = append(rs, sig[:32]...), append(ss, sig[32:64]...), sig[64]
	}
	if o.Tamper {
		blob[7*32-1] ^= 1 // word 6: the v11 mid, the v8 lastUpdateTimestamp
	}
	out := append([]byte{}, ctx...)
	headLen := int64(32 * 7) // ctx(3) + 3 offsets + rawVs
	blobOff := headLen
	rsOff := blobOff + 32 + int64(len(blob))
	ssOff := rsOff + 32 + int64(len(rs))
	out = append(out, u(blobOff)...)
	out = append(out, u(rsOff)...)
	out = append(out, u(ssOff)...)
	out = append(out, vs...)
	out = append(out, u(int64(len(blob)))...)
	out = append(out, blob...)
	out = append(append(out, u(int64(n))...), rs...)
	out = append(append(out, u(int64(n))...), ss...)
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

// Alpaca fakes GET /v2/stocks/snapshots: one latestTrade per known symbol,
// unknown symbols omitted, 401 without both credential headers.
type Alpaca struct {
	*httptest.Server
	quoteBook
}

func NewAlpaca() *Alpaca {
	a := &Alpaca{quoteBook: quoteBook{quotes: map[string]Quote{}}}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("APCA-API-KEY-ID") == "" || r.Header.Get("APCA-API-SECRET-KEY") == "" {
			http.Error(w, `{"message":"forbidden."}`, http.StatusUnauthorized)
			return
		}
		out := map[string]any{}
		code := 0
		for _, t := range strings.Split(r.URL.Query().Get("symbols"), ",") {
			q, ok, c := a.get(t)
			code = c
			if ok {
				out[strings.ToUpper(t)] = map[string]any{"latestTrade": map[string]any{
					"p": q.Price, "t": q.Time.UTC().Format(time.RFC3339Nano), "x": "V", "c": []string{"@"}}}
			}
		}
		if code != 0 {
			http.Error(w, "injected", code)
			return
		}
		writeJSON(w, out)
	}))
	return a
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
