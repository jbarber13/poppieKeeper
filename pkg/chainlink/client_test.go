package chainlink

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"encoding/json"

	"github.com/joho/godotenv"
	"resty.dev/v3"
)

var live = flag.Bool("live", false, "run live integration tests against Chainlink Data Streams")

func isLive() bool { return *live }

// TestFetchLive calls the real Chainlink Data Streams API.
// Run with: go test ./pkg/chainlink/ -run TestFetchLive -v -live
func TestFetchLive(t *testing.T) {
	if !isLive() {
		t.Skip("skipping live test — pass -live flag")
	}

	// Load .env from repo root
	_ = godotenv.Load("../../.env")

	user := os.Getenv("POPPIE_CHAINLINK_USERNAME")
	password := os.Getenv("POPPIE_CHAINLINK_PASSWORD")
	if user == "" || password == "" {
		t.Fatal("POPPIE_CHAINLINK_USERNAME and POPPIE_CHAINLINK_PASSWORD must be set in .env")
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	c := &Client{
		log:      log,
		http:     resty.New().SetBaseURL("https://api.dataengine.chain.link").SetTimeout(15 * time.Second),
		user:     user,
		password: password,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	equities := []string{
		"AAPL", "AMD", "AMZN", "BABA", "COIN", "CRCL", "GOOGL", "INTC",
		"META", "MRVL", "MSFT", "MSTR", "MU", "NFLX", "NVDA", "ORCL",
		"QCOM", "QQQ", "RKLB", "SNDK", "SPY", "SQQQ", "TQQQ", "TSLA", "TSM",
	}

	t.Run("list_feeds", func(t *testing.T) {
		// First get raw response to see structure
		var raw interface{}
		resp, err := c.doGet(ctx, "/api/v1/feeds", &raw)
		if err != nil {
			t.Fatalf("list feeds: %v", err)
		}
		if resp.IsStatusFailure() {
			t.Fatalf("list feeds status %d: %s", resp.StatusCode(), resp.String())
		}

		// Parse feeds from the response structure
		var feeds []feed
		switch v := raw.(type) {
		case map[string]interface{}:
			// Response is an object — look for a feeds array inside
			t.Logf("response keys: %v", mapKeys(v))
			if arr, ok := v["feeds"]; ok {
				if b, err2 := json.Marshal(arr); err2 == nil {
					json.Unmarshal(b, &feeds)
				}
			}
		case []interface{}:
			if b, err2 := json.Marshal(v); err2 == nil {
				json.Unmarshal(b, &feeds)
			}
		default:
			t.Logf("raw response: %s", resp.String()[:500])
		}
		t.Logf("total feeds: %d", len(feeds))

		found := 0
		for _, f := range feeds {
			for _, e := range equities {
				if strings.Contains(strings.ToUpper(f.Name), e) || strings.Contains(strings.ToUpper(f.Description), e) {
					t.Logf("  MATCH: name=%-30s id=%s", f.Name, f.FeedID)
					found++
					break
				}
			}
		}
		t.Logf("matched %d/%d target equities", found, len(equities))

		if testing.Verbose() {
			for _, f := range feeds {
				t.Logf("  feed: name=%-40s id=%s", f.Name, f.FeedID)
			}
		}
	})

	t.Run("probe_feeds", func(t *testing.T) {
		// Fetch latest report for each feed to identify what it is
		var feedsList []feed
		{
			var raw interface{}
			resp, err := c.doGet(ctx, "/api/v1/feeds", &raw)
			if err != nil || resp.IsStatusFailure() {
				t.Fatalf("list feeds failed")
			}
			if m, ok := raw.(map[string]interface{}); ok {
				if b, err2 := json.Marshal(m["feeds"]); err2 == nil {
					json.Unmarshal(b, &feedsList)
				}
			}
		}

		for _, f := range feedsList {
			path := "/api/v1/reports/latest?feedID=" + f.FeedID
			var resp latestResponse
			r, err := c.doGet(ctx, path, &resp)
			if err != nil {
				t.Logf("  %s: error: %v", f.FeedID, err)
				continue
			}
			if r.IsStatusFailure() {
				t.Logf("  %s: status %d", f.FeedID, r.StatusCode())
				continue
			}
			update, err := decodeReport(resp.Report)
			if err != nil {
				t.Logf("  %s: decode error: %v", f.FeedID, err)
				continue
			}
			price := update.MidPrice.Float64() / 1e18
			t.Logf("  %s: midPrice=$%.4f  session=%s  schema=%s  ts=%d", f.FeedID, price, update.Session, update.Schema, update.ObservationsTimestamp)
		}
	})
}

type feed struct {
	FeedID      string `json:"feedID"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

func mapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
