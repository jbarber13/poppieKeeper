// Package chainlink provides a client for Chainlink Data Streams. The
// client fetches the latest report per feed ID and decodes the RWA
// Standard (v8) and RWA Advanced (v11) schemas: mid price, market status,
// the mid's last-update time and (v11) best bid and ask. Select picks the
// feed to price from, following Chainlink's 24/5 US Equities guide.
package chainlink

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/holiman/uint256"
	"resty.dev/v3"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// Client fetches prices from Chainlink Data Streams.
type Client struct {
	log      *slog.Logger
	http     *resty.Client
	user     string // username UUID — goes in Authorization header
	password string // HMAC signing secret
	apiKey   string // API key UUID — purpose TBD
}

// SessionStatus is the normalized market session status, mapped from
// Chainlink's raw schema-specific values at decode time so the rest of
// the codebase never deals with raw ints or schema differences.
type SessionStatus string

const (
	SessionUnknown   SessionStatus = "unknown"   // cannot determine
	SessionPremarket SessionStatus = "premarket" // 4:00–9:30 AM ET
	SessionRegular   SessionStatus = "regular"   // 9:30 AM–4:00 PM ET
	SessionPost      SessionStatus = "post"      // 4:00–8:00 PM ET
	SessionOvernight SessionStatus = "overnight" // 8:00 PM–4:00 AM ET
	SessionClosed    SessionStatus = "closed"    // weekends, holidays
)

// IsOpen returns true when prices are available for pushing.
func (s SessionStatus) IsOpen() bool {
	switch s {
	case SessionPremarket, SessionRegular, SessionPost, SessionOvernight:
		return true
	default:
		return false
	}
}

// PriceUpdate is one decoded Chainlink Data Streams price.
type PriceUpdate struct {
	// FeedID is the hex-encoded feed ID (with 0x prefix).
	FeedID string
	// MidPrice is the 18-decimal midPrice.
	MidPrice *uint256.Int
	// Session is the normalized market session status.
	Session SessionStatus
	// Schema is "v8" or "v11" — preserved for debugging/logging.
	Schema string
	// ObservationsTimestamp is the unix timestamp of the report. It
	// advances on every report, even when the mid has not changed: use
	// LastSeen for the mid's staleness.
	ObservationsTimestamp int64
	// LastSeen is when the mid price last changed (v11
	// lastSeenTimestampNs, v8 lastUpdateTimestamp). Chainlink's guide
	// uses it, not ObservationsTimestamp, to detect a frozen price.
	LastSeen time.Time
	// Bid and Ask are the v11 best bid and ask (18 decimals); nil for v8.
	// Either may be zero when Chainlink has no confident value.
	Bid, Ask *uint256.Int
}

// Spread returns (ask - bid) / mid, and false when it cannot be computed
// (v8, a zero bid or ask, a crossed book, or a zero mid).
func (p PriceUpdate) Spread() (float64, bool) {
	if p.Bid == nil || p.Ask == nil || p.MidPrice == nil || p.Bid.IsZero() || p.Ask.IsZero() || p.MidPrice.IsZero() || p.Ask.Lt(p.Bid) {
		return 0, false
	}
	d := new(uint256.Int).Sub(p.Ask, p.Bid)
	return d.Float64() / p.MidPrice.Float64(), true
}

// MarketOpen returns true when the session indicates prices are available.
func (p PriceUpdate) MarketOpen() bool { return p.Session.IsOpen() }

// mapMarketStatus converts raw Chainlink marketStatus ints into our
// SessionStatus, handling the v8/v11 schema differences at the boundary.
func mapMarketStatus(raw uint32, isV8 bool) SessionStatus {
	if isV8 {
		// v8: 0=unknown, 1=closed, 2=open
		switch raw {
		case 2:
			return SessionRegular
		case 1:
			return SessionClosed
		default:
			return SessionUnknown
		}
	}
	// v11 24/5 US Equities: 0=unknown, 1=premarket, 2=regular,
	//                        3=post, 4=overnight, 5=closed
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
	default:
		return SessionUnknown
	}
}

// New creates a Chainlink Data Streams client.
func New(log *slog.Logger, cfg *config.Config, provider secrets.Provider) (*Client, error) {
	user, err := provider.GetSecret(context.Background(), cfg.ChainlinkUserSecretName)
	if err != nil {
		return nil, fmt.Errorf("resolve chainlink username: %w", err)
	}
	password, err := provider.GetSecret(context.Background(), cfg.ChainlinkPasswordSecretName)
	if err != nil {
		return nil, fmt.Errorf("resolve chainlink password: %w", err)
	}
	var apiKey string
	if cfg.ChainlinkAPIKeySecretName != "" {
		apiKey, err = provider.GetSecret(context.Background(), cfg.ChainlinkAPIKeySecretName)
		if err != nil {
			log.Warn("failed to resolve chainlink api key — continuing without it",
				slog.String("component", "chainlink"),
				slog.String("error", err.Error()),
			)
		}
	}

	baseURL := cfg.ChainlinkBaseURL
	if baseURL == "" {
		baseURL = "https://api.dataengine.chain.link"
	}

	c := resty.New().
		SetBaseURL(baseURL).
		SetTimeout(15 * time.Second).
		SetRetryCount(4). // up to 5 total attempts
		SetRetryWaitTime(500 * time.Millisecond).
		SetRetryMaxWaitTime(8 * time.Second).
		AddRetryConditions(func(r *resty.Response, err error) bool {
			if err != nil {
				return true
			}
			sc := r.StatusCode()
			return sc == 429 || sc == 502 || sc == 503 || sc == 504
		})

	log.Debug("chainlink data streams client ready",
		slog.String("component", "chainlink"),
		slog.String("base_url", baseURL),
	)

	return &Client{
		log:      log.With(slog.String("component", "chainlink")),
		http:     c,
		user:     user,
		password: password,
		apiKey:   apiKey,
	}, nil
}

// bulkResponse is the /api/v1/reports/bulk response.
type bulkResponse struct {
	Reports []reportEnvelope `json:"reports"`
}

// latestResponse is the /api/v1/reports/latest response.
type latestResponse struct {
	Report reportEnvelope `json:"report"`
}

type reportEnvelope struct {
	FeedID                string `json:"feedID"`
	ValidFromTimestamp    int64  `json:"validFromTimestamp"`
	ObservationsTimestamp int64  `json:"observationsTimestamp"`
	FullReport            string `json:"fullReport"`
}

// GetLatestPrices fetches the latest price for each feed ID.
// Returns a map keyed by normalized feed ID (lowercase, with 0x prefix).
// Uses per-feed /api/v1/reports/latest calls (the bulk endpoint may
// reject the entire batch if any feed is unauthorized).
func (c *Client) GetLatestPrices(ctx context.Context, feedIDs []string) (map[string]PriceUpdate, error) {
	if len(feedIDs) == 0 {
		return nil, nil
	}

	result := make(map[string]PriceUpdate, len(feedIDs))
	for _, feedID := range feedIDs {
		if update, ok, _ := c.fetchOne(ctx, feedID); ok {
			result[normalizeFeedID(feedID)] = update
		}
	}

	c.log.DebugContext(ctx, "chainlink prices fetched",
		slog.String("op", "chainlink_fetch"),
		slog.Int("requested", len(feedIDs)),
		slog.Int("received", len(result)),
	)
	return result, nil
}

// GetLatestPricesConcurrent is GetLatestPrices with up to `workers`
// requests in flight. The sequential version makes one HTTPS round trip
// per feed (three per asset), which does not fit 100-500 assets in one
// run; used by the v2 pipeline.
func (c *Client) GetLatestPricesConcurrent(ctx context.Context, feedIDs []string, workers int) map[string]PriceUpdate {
	if workers < 1 {
		workers = 1
	}
	result := make(map[string]PriceUpdate, len(feedIDs))
	var mu sync.Mutex
	var denied []string
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, id := range feedIDs {
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			u, ok, deny := c.fetchOne(ctx, id)
			mu.Lock()
			if ok {
				result[normalizeFeedID(id)] = u
			} else if deny {
				denied = append(denied, normalizeFeedID(id))
			}
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	if len(denied) > 0 {
		// One line per run, not per feed: with partial entitlement most of
		// a large asset list's feeds are refused (POP-84).
		c.log.WarnContext(ctx, "chainlink feeds not readable with these credentials (entitlement)",
			slog.String("op", "chainlink_fetch"), slog.String("error_kind", "feed_not_entitled"),
			slog.Int("count", len(denied)), slog.Int("requested", len(feedIDs)))
	}
	return result
}

// fetchOne fetches and decodes one feed's latest report. Failures are
// logged and reported as !ok, never fatal. denied reports an HTTP 401/403
// (feed not entitled for these credentials), logged at debug only.
func (c *Client) fetchOne(ctx context.Context, feedID string) (_ PriceUpdate, ok, denied bool) {
	path := fmt.Sprintf("/api/v1/reports/latest?feedID=%s", feedID)
	var resp latestResponse
	r, err := c.doGet(ctx, path, &resp)
	if err != nil {
		c.log.WarnContext(ctx, "chainlink feed fetch failed",
			slog.String("op", "chainlink_fetch"),
			slog.String("feed_id", feedID),
			slog.String("error", err.Error()),
		)
		return PriceUpdate{}, false, false
	}
	if r.StatusCode() == 401 || r.StatusCode() == 403 {
		c.log.DebugContext(ctx, "chainlink feed not entitled",
			slog.String("op", "chainlink_fetch"),
			slog.String("feed_id", feedID),
			slog.Int("status", r.StatusCode()),
		)
		return PriceUpdate{}, false, true
	}
	if r.IsStatusFailure() {
		c.log.WarnContext(ctx, "chainlink feed fetch failed",
			slog.String("op", "chainlink_fetch"),
			slog.String("feed_id", feedID),
			slog.Int("status", r.StatusCode()),
		)
		return PriceUpdate{}, false, false
	}
	update, err := decodeReport(resp.Report)
	if err != nil {
		c.log.WarnContext(ctx, "failed to decode chainlink report",
			slog.String("op", "chainlink_fetch"),
			slog.String("feed_id", feedID),
			slog.String("error", err.Error()),
		)
		return PriceUpdate{}, false, false
	}
	return update, true, false
}

// doGet performs an authenticated GET request.
func (c *Client) doGet(ctx context.Context, path string, result interface{}) (*resty.Response, error) {
	timestamp := fmt.Sprintf("%d", time.Now().UnixMilli())

	// Body hash: SHA-256 of empty string for GET requests.
	emptyHash := sha256Hex([]byte(""))

	// String to sign: "METHOD PATH BODY_HASH USER_ID TIMESTAMP"
	signStr := fmt.Sprintf("GET %s %s %s %s", path, emptyHash, c.user, timestamp)
	signature := hmacSHA256Hex(c.password, signStr)

	return c.http.R().
		SetContext(ctx).
		SetResult(result).
		SetHeader("Authorization", c.user).
		SetHeader("X-Authorization-Timestamp", timestamp).
		SetHeader("X-Authorization-Signature-SHA256", signature).
		Get(path)
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func hmacSHA256Hex(secret, message string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(message))
	return hex.EncodeToString(h.Sum(nil))
}

// Report blob layouts (32-byte ABI words), per Chainlink's report schemas.
//
// RWA Advanced (v11), 14 words / 448 bytes:
//
//	[0]  bytes32 feedId
//	[1]  uint32  validFromTimestamp
//	[2]  uint32  observationsTimestamp
//	[3]  uint192 nativeFee
//	[4]  uint192 linkFee
//	[5]  uint32  expiresAt
//	[6]  int192  mid                   18-decimal USD price
//	[7]  uint64  lastSeenTimestampNs   when mid last changed (ns)
//	[8]  int192  bid
//	[9]  int192  bidVolume
//	[10] int192  ask
//	[11] int192  askVolume
//	[12] int192  lastTradedPrice       not used: unsupported as a production input since 2026-10-12
//	[13] uint32  marketStatus          0 unknown, 1 pre, 2 regular, 3 post, 4 overnight, 5 closed
//
// RWA Standard (v8), 9 words / 288 bytes:
//
//	[0] feedId  [1] validFromTimestamp  [2] observationsTimestamp
//	[3] nativeFee  [4] linkFee  [5] expiresAt
//	[6] uint64 lastUpdateTimestamp (ns)  [7] int192 midPrice
//	[8] uint32 marketStatus (0 unknown, 1 closed, 2 open)
const (
	v8Len  = 9 * 32
	v11Len = 14 * 32

	v8LastUpdate, v8Mid, v8Status                  = 6, 7, 8
	v11Mid, v11LastSeen, v11Bid, v11Ask, v11Status = 6, 7, 8, 10, 13
)

// decodeReport decodes a fullReport, the hex ABI encoding of
//
//	(bytes32[3] reportContext, bytes reportBlob, bytes32[] rs, bytes32[] ss, bytes32 rawVs)
//
// The schema comes from the feed ID's first two bytes (0x0008 = v8,
// 0x000b = v11), or from the blob length when the prefix is unknown; the
// blob must be exactly that schema's length.
func decodeReport(env reportEnvelope) (PriceUpdate, error) {
	fullReport := env.FullReport
	if strings.HasPrefix(fullReport, "0x") || strings.HasPrefix(fullReport, "0X") {
		fullReport = fullReport[2:]
	}
	data, err := hex.DecodeString(fullReport)
	if err != nil {
		return PriceUpdate{}, fmt.Errorf("hex decode: %w", err)
	}
	if len(data) < 128 {
		return PriceUpdate{}, fmt.Errorf("report too short: %d bytes", len(data))
	}
	blobOffset := new(big.Int).SetBytes(data[96:128])
	if !blobOffset.IsUint64() || blobOffset.Uint64()+32 > uint64(len(data)) {
		return PriceUpdate{}, fmt.Errorf("blob offset out of range: %s", blobOffset)
	}
	off := blobOffset.Uint64()
	blobLen := new(big.Int).SetBytes(data[off : off+32])
	blobStart := off + 32
	if !blobLen.IsUint64() || blobStart+blobLen.Uint64() > uint64(len(data)) {
		return PriceUpdate{}, fmt.Errorf("blob data out of range: start=%d len=%s total=%d", blobStart, blobLen, len(data))
	}
	blob := data[blobStart : blobStart+blobLen.Uint64()]

	var isV8 bool
	switch fid := normalizeFeedID(env.FeedID); {
	case strings.HasPrefix(fid, "0x0008"):
		isV8 = true
	case strings.HasPrefix(fid, "0x000b"):
		isV8 = false
	default:
		isV8 = len(blob) == v8Len
	}
	want, schema := v11Len, "v11"
	if isV8 {
		want, schema = v8Len, "v8"
	}
	if len(blob) != want {
		return PriceUpdate{}, fmt.Errorf("report blob is %d bytes, want %d for %s", len(blob), want, schema)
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
		n := uword(i)
		if n.Sign() == 0 || !n.IsInt64() {
			return time.Time{}
		}
		return time.Unix(0, n.Int64())
	}

	u := PriceUpdate{FeedID: normalizeFeedID(env.FeedID), Schema: schema, ObservationsTimestamp: env.ObservationsTimestamp}
	midIdx, statusIdx, seenIdx := v11Mid, v11Status, v11LastSeen
	if isV8 {
		midIdx, statusIdx, seenIdx = v8Mid, v8Status, v8LastUpdate
	}
	mid, ok := price(midIdx)
	if !ok {
		return PriceUpdate{}, fmt.Errorf("negative or overflowing mid price")
	}
	u.MidPrice = mid
	u.LastSeen = nanos(seenIdx)
	status := uword(statusIdx)
	raw := uint32(0)
	if status.IsUint64() && status.Uint64() <= 0xffffffff {
		raw = uint32(status.Uint64())
	}
	u.Session = mapMarketStatus(raw, isV8)
	if !isV8 {
		// A negative bid or ask is left nil: the spread check then skips it.
		if b, ok := price(v11Bid); ok {
			u.Bid = b
		}
		if a, ok := price(v11Ask); ok {
			u.Ask = a
		}
	}
	return u, nil
}

// normalizeFeedID lowercases and ensures 0x prefix.
func normalizeFeedID(id string) string {
	id = strings.ToLower(id)
	if !strings.HasPrefix(id, "0x") {
		id = "0x" + id
	}
	return id
}

// NormalizeFeedID is exported for use by the push pipeline.
func NormalizeFeedID(id string) string { return normalizeFeedID(id) }
