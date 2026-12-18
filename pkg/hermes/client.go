// Package hermes is a minimal client for the Pyth Hermes price API. It
// fetches the latest parsed prices for a batch of feed ids in one request.
package hermes

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/holiman/uint256"
	"resty.dev/v3"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// PriceUpdate is one parsed Pyth price.
type PriceUpdate struct {
	// FeedID is the normalized (lowercase, no 0x) feed id.
	FeedID string
	// Price is the raw price integer; the human price is Price * 10^Expo.
	// Pyth prices for equities/crypto are positive; negative prices are
	// rejected by this client.
	Price *uint256.Int
	// Conf is the confidence interval at the same scale as Price.
	Conf *uint256.Int
	// Expo is the power-of-ten exponent (typically negative, e.g. -8).
	Expo int32
	// PublishTime is the unix timestamp of the price.
	PublishTime int64
}

// Client fetches the latest prices for a set of Pyth feed ids.
type Client struct {
	http *resty.Client
	log  *slog.Logger
}

// New constructs the Hermes client, resolving the optional API key secret.
func New(log *slog.Logger, cfg *config.Config, provider secrets.Provider) (*Client, error) {
	c := resty.New().SetBaseURL(cfg.HermesBaseURL)
	c.SetRetryCount(4). // up to 5 total attempts
				SetRetryWaitTime(500 * time.Millisecond).
				SetRetryMaxWaitTime(8 * time.Second).
				AddRetryConditions(func(r *resty.Response, err error) bool {
			if err != nil {
				return true
			}
			sc := r.StatusCode()
			return sc == 429 || sc == 502 || sc == 503 || sc == 504
		})

	hasKey := cfg.HermesAPIKeySecretName != ""
	if hasKey {
		key, err := provider.GetSecret(context.Background(), cfg.HermesAPIKeySecretName)
		if err != nil {
			return nil, fmt.Errorf("resolve hermes api key: %w", err)
		}
		c.SetAuthToken(key)
	}
	log = log.With(slog.String("component", "hermes"))
	log.Debug("hermes client ready",
		slog.String("base_url", cfg.HermesBaseURL),
		slog.Bool("auth", hasKey),
	)
	return &Client{http: c, log: log}, nil
}

// NewWithBaseURL constructs a client without secrets, for tests. An
// optional logger enables debug tracing; defaults to slog.Default().
func NewWithBaseURL(baseURL string, logger ...*slog.Logger) *Client {
	log := slog.Default()
	if len(logger) > 0 {
		log = logger[0]
	}
	return &Client{
		http: resty.New().SetBaseURL(baseURL),
		log:  log.With(slog.String("component", "hermes")),
	}
}

// latestResponse mirrors GET /v2/updates/price/latest.
type latestResponse struct {
	Parsed []struct {
		ID    string `json:"id"`
		Price struct {
			Price       string `json:"price"`
			Conf        string `json:"conf"`
			Expo        int32  `json:"expo"`
			PublishTime int64  `json:"publish_time"`
		} `json:"price"`
	} `json:"parsed"`
}

func (c *Client) GetLatestPrices(ctx context.Context, feedIDs []string) (map[string]PriceUpdate, error) {
	if len(feedIDs) == 0 {
		return map[string]PriceUpdate{}, nil
	}
	q := url.Values{}
	for _, id := range feedIDs {
		q.Add("ids[]", id)
	}
	q.Set("parsed", "true")

	c.log.DebugContext(ctx, "fetching pyth prices",
		slog.String("op", "hermes_fetch"),
		slog.Int("feeds", len(feedIDs)),
	)
	start := time.Now()
	var out latestResponse
	res, err := c.http.R().
		SetContext(ctx).
		SetQueryParamsFromValues(q).
		SetResult(&out).
		Get("/v2/updates/price/latest")
	if err != nil {
		return nil, perrors.New(perrors.KindHermes, true, fmt.Errorf("hermes request: %w", err))
	}
	if res.IsStatusFailure() {
		return nil, perrors.Newf(perrors.KindHermes, true, "hermes status %d: %s", res.StatusCode(), res.String())
	}
	c.log.InfoContext(ctx, "hermes response received",
		slog.String("op", "hermes_fetch"),
		slog.Int("status", res.StatusCode()),
		slog.Int("parsed", len(out.Parsed)),
		slog.Duration("duration", time.Since(start)),
	)

	prices := make(map[string]PriceUpdate, len(out.Parsed))
	for _, p := range out.Parsed {
		id := NormalizeFeedID(p.ID)
		price, err := parsePositiveDecimal(p.Price.Price)
		if err != nil {
			return nil, perrors.Newf(perrors.KindHermes, false, "feed %s: bad price %q: %v", id, p.Price.Price, err)
		}
		conf, err := parseUnsignedDecimal(p.Price.Conf)
		if err != nil {
			return nil, perrors.Newf(perrors.KindHermes, false, "feed %s: bad conf %q: %v", id, p.Price.Conf, err)
		}
		prices[id] = PriceUpdate{
			FeedID:      id,
			Price:       price,
			Conf:        conf,
			Expo:        p.Price.Expo,
			PublishTime: p.Price.PublishTime,
		}
		c.log.DebugContext(ctx, "pyth price parsed",
			slog.String("op", "hermes_fetch"),
			slog.String("feed_id", id),
			slog.String("price", price.Dec()),
			slog.Int("expo", int(p.Price.Expo)),
			slog.String("conf", conf.Dec()),
			slog.Int64("publish_time", p.Price.PublishTime),
			slog.Int64("publish_age_seconds", time.Now().Unix()-p.Price.PublishTime),
		)
	}

	// Missing feeds are logged but not fatal: with per-session feeds a
	// single absent id should degrade one session of one asset, not the
	// whole run. Session selection treats absence as not-live and the
	// monitor's staleness checks catch persistent gaps.
	for _, want := range feedIDs {
		if _, ok := prices[NormalizeFeedID(want)]; !ok {
			c.log.WarnContext(ctx, "feed missing from hermes response",
				slog.String("op", "hermes_fetch"),
				slog.String("error_kind", "hermes_feed_missing"),
				slog.String("feed_id", want),
			)
		}
	}
	return prices, nil
}

// NormalizeFeedID lowercases and strips the 0x prefix.
func NormalizeFeedID(id string) string {
	return strings.ToLower(strings.TrimPrefix(id, "0x"))
}

func parsePositiveDecimal(s string) (*uint256.Int, error) {
	v, err := parseUnsignedDecimal(s)
	if err != nil {
		return nil, err
	}
	if v.IsZero() {
		return nil, fmt.Errorf("zero value")
	}
	return v, nil
}

func parseUnsignedDecimal(s string) (*uint256.Int, error) {
	if strings.HasPrefix(s, "-") {
		return nil, fmt.Errorf("negative value")
	}
	return uint256.FromDecimal(s)
}
