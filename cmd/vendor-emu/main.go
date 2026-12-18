// vendor-emu runs local stand-ins for the v2 keeper's market-data vendors so
// the unmodified keeper (cmd/pushv2-emu) can run against a local Arbitrum
// fork or, with real Chainlink credentials, against live Data Streams.
// Development and test only. Never deploy.
//
// Servers (each speaks the vendor's wire format; the keeper's real clients
// and decoders run unchanged):
//
//   - Data Streams (VENDOR_EMU_DS_ADDR, default 127.0.0.1:9021), only with
//     VENDOR_EMU_PRIMARY=fake. Serves /api/v1/reports/latest for every feed
//     ID of the dev Arbitrum chain's assets (its listed issuer modules;
//     VENDOR_EMU_CHAIN, default arbitrum) from an in-memory price book,
//     stamped "now".
//   - Alpha Vantage REALTIME_BULK_QUOTES echo (VENDOR_EMU_AV_ADDR, default
//     127.0.0.1:9022). Answers with the primary price, so the keeper's
//     stock-price gate always passes. THIS DISABLES THE SECOND-SOURCE SAFETY
//     CHECK; it exists only until real second-source keys are available.
//   - Control (VENDOR_EMU_CONTROL, default 127.0.0.1:9023):
//     GET /prices; POST /prices {"AAPL": 270.5, ...} (fake primary only);
//     GET /session; POST /session {"session":"regular"}.
//
// Primary (VENDOR_EMU_PRIMARY):
//
//   - fake (default): prices from VENDOR_EMU_PRICES (JSON file
//     {"AAPL": 270, ...}); tickers not in the file are not served (the keeper
//     skips them). VENDOR_EMU_SESSION=auto|premarket|regular|post|overnight|closed
//     sets the market status in reports (auto: from the New York clock).
//     VENDOR_EMU_WALK_BPS (default 0) applies a random walk of up to that
//     many bps per request, to exercise the guards.
//   - live: no Data Streams server; the echo reads real Data Streams with the
//     keeper's own env (POPPIE_CHAINLINK_USER_SECRET / _PASSWORD_SECRET and the
//     env vars they name, POPPIE_CHAINLINK_BASE_URL), taking the report the
//     keeper would price from (chainlink.Select with the keeper's policy:
//     session matching, report and mid age, zero mid, spread).
//
// Point the keeper at it:
//
//	POPPIE_CHAINLINK_BASE_URL=http://127.0.0.1:9021   (fake primary only)
//	POPPIE_ALPHAVANTAGE_URL=http://127.0.0.1:9022
//	POPPIE_ALPHAVANTAGE_API_KEY_SECRET=<any name whose env var is set>
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	env "github.com/caarlos0/env/v11"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	_ "github.com/oku-trade/poppie/pkg/issuers/all" // link every issuer module
	"github.com/oku-trade/poppie/pkg/secrets"
	"github.com/oku-trade/poppie/test/fakes"
)

func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var newYork = func() *time.Location {
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return l
}()

// livePolicy is the keeper's default Data Streams policy (POPPIE_* env
// overrides apply, as for the keeper).
var livePolicy = func() chainlink.Policy {
	c := config.DefaultConfig()
	if err := env.Parse(&c); err != nil {
		panic(err)
	}
	return chainlink.PolicyFrom(c.DataStreamsPolicy())
}()

// asset index: feed ID -> ticker, ticker -> asset.
var (
	feedTicker = map[string]string{}
	byTicker   = map[string]chains.Asset{}
)

// indexAssets builds the index from the dev chain's assembled assets
// (every issuer module the chain lists).
func indexAssets(name string) {
	ch, ok := chains.Dev[name]
	if !ok {
		fatal("VENDOR_EMU_CHAIN: unknown dev chain %q", name)
	}
	ch, err := chains.Assemble(ch)
	if err != nil {
		fatal("%v", err)
	}
	for _, a := range ch.Assets {
		t := strings.ToUpper(a.Ticker)
		if _, dup := byTicker[t]; !dup {
			byTicker[t] = a
		}
		for _, id := range a.ChainlinkFeeds.AllFeedIDs() {
			feedTicker[strings.ToLower(id)] = t
		}
	}
}

type emu struct {
	log     *slog.Logger
	mu      sync.Mutex
	prices  map[string]float64 // fake primary book (USD)
	session string             // auto or a fixed session
	walkBps float64
	live    *chainlink.Client // live primary (nil when fake)

	cacheMu sync.Mutex
	cache   map[string]cached // live primary cache, per ticker
}

type cached struct {
	price float64
	obs   time.Time
	at    time.Time
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e := &emu{log: log, prices: map[string]float64{}, cache: map[string]cached{},
		session: getenv("VENDOR_EMU_SESSION", "auto")}
	if v := os.Getenv("VENDOR_EMU_WALK_BPS"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			fatal("VENDOR_EMU_WALK_BPS: %v", err)
		}
		e.walkBps = f
	}

	indexAssets(getenv("VENDOR_EMU_CHAIN", "arbitrum"))

	primary := getenv("VENDOR_EMU_PRIMARY", "fake")
	var servers []*http.Server
	switch primary {
	case "fake":
		if p := os.Getenv("VENDOR_EMU_PRICES"); p != "" {
			raw, err := os.ReadFile(p)
			if err != nil {
				fatal("read prices: %v", err)
			}
			if err := json.Unmarshal(raw, &e.prices); err != nil {
				fatal("parse prices: %v", err)
			}
		}
		e.prices = upperKeys(e.prices)
		for t := range e.prices {
			if _, ok := byTicker[t]; !ok {
				fatal("ticker %s is not an Arbitrum xStocks name with a Data Streams feed", t)
			}
		}
		servers = append(servers, serve(log, "datastreams", getenv("VENDOR_EMU_DS_ADDR", "127.0.0.1:9021"), http.HandlerFunc(e.serveDS)))
	case "live":
		cfg := &config.Config{
			ChainlinkBaseURL:            os.Getenv("POPPIE_CHAINLINK_BASE_URL"),
			ChainlinkUserSecretName:     os.Getenv("POPPIE_CHAINLINK_USER_SECRET"),
			ChainlinkPasswordSecretName: os.Getenv("POPPIE_CHAINLINK_PASSWORD_SECRET"),
		}
		cl, err := chainlink.New(log, cfg, secrets.EnvProvider{})
		if err != nil {
			fatal("live primary: %v", err)
		}
		e.live = cl
	default:
		fatal("VENDOR_EMU_PRIMARY must be fake or live")
	}
	servers = append(servers,
		serve(log, "alphavantage-echo", getenv("VENDOR_EMU_AV_ADDR", "127.0.0.1:9022"), http.HandlerFunc(e.serveAV)),
		serve(log, "control", getenv("VENDOR_EMU_CONTROL", "127.0.0.1:9023"), e.control()),
	)
	log.Warn("vendor-emu: the Alpha Vantage echo disables the second-source price check; test use only",
		"primary", primary, "tickers", len(e.prices), "session", e.session)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	for _, s := range servers {
		_ = s.Close()
	}
}

func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "vendor-emu: "+f+"\n", a...)
	os.Exit(2)
}

func upperKeys(m map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[strings.ToUpper(k)] = v
	}
	return out
}

func serve(log *slog.Logger, name, addr string, h http.Handler) *http.Server {
	s := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := s.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("%s on %s: %v", name, addr, err)
		}
	}()
	log.Info("listening", "server", name, "addr", addr)
	return s
}

// --- sessions ---

func sessionStatus(name string, now time.Time) uint32 {
	switch name {
	case "premarket":
		return fakes.StatusPremarket
	case "regular":
		return fakes.StatusRegular
	case "post":
		return fakes.StatusPost
	case "overnight":
		return fakes.StatusOvernight
	case "closed":
		return fakes.StatusClosed
	}
	// auto: US equities 24/5 by the New York clock (holidays not modelled)
	et := now.In(newYork)
	m := et.Hour()*60 + et.Minute()
	wd := et.Weekday()
	switch {
	case wd == time.Saturday, wd == time.Sunday && m < 20*60, wd == time.Friday && m >= 20*60:
		return fakes.StatusClosed
	case m >= 4*60 && m < 9*60+30:
		return fakes.StatusPremarket
	case m >= 9*60+30 && m < 16*60:
		return fakes.StatusRegular
	case m >= 16*60 && m < 20*60:
		return fakes.StatusPost
	default:
		return fakes.StatusOvernight
	}
}

// --- fake primary ---

func (e *emu) fakePrice(ticker string) (float64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.prices[ticker]
	if !ok {
		return 0, false
	}
	if e.walkBps > 0 {
		p *= 1 + (rand.Float64()*2-1)*e.walkBps/1e4
		e.prices[ticker] = p
	}
	return p, true
}

func (e *emu) serveDS(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/api/v1/reports/latest") {
		http.Error(w, "not found", 404)
		return
	}
	if r.Header.Get("Authorization") == "" || r.Header.Get("X-Authorization-Signature-SHA256") == "" {
		http.Error(w, "unauthorized", 401)
		return
	}
	id := strings.ToLower(r.URL.Query().Get("feedID"))
	t, ok := feedTicker[id]
	if !ok {
		http.Error(w, "feed not found", 404)
		return
	}
	p, ok := e.fakePrice(t)
	if !ok {
		http.Error(w, "feed not entitled", 404)
		return
	}
	now := time.Now()
	e.mu.Lock()
	st := sessionStatus(e.session, now)
	e.mu.Unlock()
	obs := now.Unix()
	full := fakes.EncodeReport(id, fakes.Price18(p), obs, st)
	writeJSON(w, map[string]any{"report": map[string]any{
		"feedID": id, "validFromTimestamp": obs, "observationsTimestamp": obs,
		"fullReport": "0x" + hex.EncodeToString(full),
	}})
}

// --- primary lookup for the echo ---

// primary returns the current primary price and its observation time.
func (e *emu) primary(ctx context.Context, ticker string) (float64, time.Time, bool) {
	if e.live == nil {
		e.mu.Lock()
		p, ok := e.prices[ticker]
		e.mu.Unlock()
		return p, time.Now(), ok
	}
	e.cacheMu.Lock()
	c, ok := e.cache[ticker]
	e.cacheMu.Unlock()
	if ok && time.Since(c.at) < 20*time.Second {
		return c.price, c.obs, true
	}
	a, ok := byTicker[ticker]
	if !ok {
		return 0, time.Time{}, false
	}
	ups, err := e.live.GetLatestPrices(ctx, a.ChainlinkFeeds.AllFeedIDs())
	if err != nil {
		e.log.Warn("live primary fetch failed", "ticker", ticker, "error", err)
		return 0, time.Time{}, false
	}
	// the report the keeper would price from (same checks: chainlink.Select
	// with the keeper's default policy), so the echo never returns a zero,
	// frozen or wide-spread price
	best, sk := chainlink.Select(a.ChainlinkFeeds, ups, time.Now(), livePolicy)
	if sk.Code != "" {
		return 0, time.Time{}, false
	}
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(best.MidPrice.ToBig()), big.NewFloat(1e18)).Float64()
	c = cached{price: f, obs: best.LastSeen, at: time.Now()}
	e.cacheMu.Lock()
	e.cache[ticker] = c
	e.cacheMu.Unlock()
	return c.price, c.obs, true
}

// serveAV answers REALTIME_BULK_QUOTES with the primary price in both
// "close" and "extended_hours_quote", so the client reads the same price
// whichever session it infers from the timestamp.
func (e *emu) serveAV(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("function") != "REALTIME_BULK_QUOTES" {
		writeJSON(w, map[string]any{"message": "vendor-emu: only REALTIME_BULK_QUOTES"})
		return
	}
	var data []map[string]string
	for _, t := range strings.Split(r.URL.Query().Get("symbol"), ",") {
		t = strings.ToUpper(strings.TrimSpace(t))
		p, ts, ok := e.primary(r.Context(), t)
		if !ok {
			continue
		}
		s := strconv.FormatFloat(p, 'f', 4, 64)
		data = append(data, map[string]string{
			"symbol": t, "timestamp": ts.In(newYork).Format("2006-01-02 15:04:05.000"),
			"close": s, "extended_hours_quote": s,
		})
	}
	writeJSON(w, map[string]any{"endpoint": "Realtime Bulk Quotes (vendor-emu echo)", "data": data})
}

// --- control ---

func (e *emu) control() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/prices", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if e.live != nil {
				http.Error(w, "live primary: prices are not settable", 400)
				return
			}
			var in map[string]float64
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			in = upperKeys(in)
			for t, p := range in {
				if _, ok := byTicker[t]; !ok || p <= 0 {
					http.Error(w, "unknown ticker or bad price: "+t, 400)
					return
				}
			}
			e.mu.Lock()
			for t, p := range in {
				e.prices[t] = p
			}
			e.mu.Unlock()
			e.log.Info("prices updated", "prices", in)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		writeJSON(w, e.prices)
	})
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var in struct{ Session string }
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			e.mu.Lock()
			e.session = in.Session
			e.mu.Unlock()
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		writeJSON(w, map[string]any{"session": e.session, "status_now": sessionStatus(e.session, time.Now())})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
