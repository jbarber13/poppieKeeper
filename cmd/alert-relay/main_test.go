package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func jsonEntry(t *testing.T, fields map[string]any) *loggingpb.LogEntry {
	t.Helper()
	s, err := structpb.NewStruct(fields)
	require.NoError(t, err)
	return &loggingpb.LogEntry{
		Payload: &loggingpb.LogEntry_JsonPayload{JsonPayload: s},
	}
}

// The `error` field carries the underlying cause and is separate from
// `message`. Dropping it produced alerts like "failed to fetch oracle
// events" with no indication of why.
func TestFormatEntryIncludesUnderlyingError(t *testing.T) {
	e := jsonEntry(t, map[string]any{
		"message": "failed to fetch oracle events",
		"error":   "rpc: filter logs: context deadline exceeded",
		"check":   "onchain_events",
	})

	got := formatEntry(e)

	assert.Contains(t, got, "failed to fetch oracle events")
	assert.Contains(t, got, "context deadline exceeded", "underlying cause must survive")
	assert.Contains(t, got, "[onchain_events]")
}

// Real quorum failures span multiple lines (one per endpoint). Each entry
// must stay a single bullet so the Discord message stays readable.
func TestFormatEntryCollapsesMultilineErrors(t *testing.T) {
	e := jsonEntry(t, map[string]any{
		"message": "failed to read keeper address",
		"error": "rpc: no quorum for eth_call: 0/3 endpoints agree\n" +
			"endpoint 1: context deadline exceeded\n" +
			"endpoint 2: context deadline exceeded",
		"check": "keeper_balance",
	})

	got := formatEntry(e)

	assert.NotContains(t, got, "\n", "multi-line errors must be collapsed")
	assert.Contains(t, got, "no quorum for eth_call")
}

// Tags should identify the failing component without duplicating fields.
func TestFormatEntryTags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{
			name:   "check only",
			fields: map[string]any{"message": "boom", "check": "halt"},
			want:   "[halt] boom",
		},
		{
			name:   "error_kind only",
			fields: map[string]any{"message": "reverted", "error_kind": "tx_revert"},
			want:   "[tx_revert] reverted",
		},
		{
			name:   "asset included for per-asset findings",
			fields: map[string]any{"message": "stale", "check": "price_stale", "asset": "TSLAon"},
			want:   "[price_stale/TSLAon] stale",
		},
		{
			name:   "no tags",
			fields: map[string]any{"message": "plain"},
			want:   "plain",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatEntry(jsonEntry(t, tc.fields)))
		})
	}
}

// An error already embedded in the message must not be repeated.
func TestFormatEntryDoesNotDuplicateError(t *testing.T) {
	e := jsonEntry(t, map[string]any{
		"message": "push failed: out of gas",
		"error":   "out of gas",
	})

	assert.Equal(t, "push failed: out of gas", formatEntry(e))
}

// Entries with no usable message are skipped rather than emitting an
// empty bullet.
func TestFormatEntrySkipsEmpty(t *testing.T) {
	assert.Empty(t, formatEntry(jsonEntry(t, map[string]any{"check": "halt"})))
	assert.Empty(t, formatEntry(&loggingpb.LogEntry{}))
}

// Cloud Run emits plain-text entries (startup, platform messages).
func TestFormatEntryTextPayload(t *testing.T) {
	e := &loggingpb.LogEntry{
		Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "container failed to start"},
	}
	assert.Equal(t, "container failed to start", formatEntry(e))
}

// Long chain errors must be truncated, but well past the old 200-char
// limit that cut off the useful part.
func TestFormatEntryTruncatesLongErrors(t *testing.T) {
	long := ""
	for i := 0; i < 100; i++ {
		long += "endpoint failure detail "
	}
	e := jsonEntry(t, map[string]any{"message": long})

	got := formatEntry(e)

	assert.LessOrEqual(t, len(got), maxEntryLen+3, "must respect maxEntryLen (+ellipsis)")
	assert.Greater(t, len(got), 200, "must keep more than the old 200-char limit")
}

// RPC URLs come from Secret Manager with the provider API key in the
// path, and they appear verbatim in quorum errors. Quoting raw errors
// published live credentials into Discord.
func TestRedactSecretsStripsRPCKeys(t *testing.T) {
	in := `failed: endpoint 0: Post "https://rpc.ankr.com/bsc/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": context deadline exceeded ` +
		`endpoint 1: Post "https://fake-example-domain.bsc.quiknode.pro/0123456789abcdef0123456789abcdef01234567/": timeout ` +
		`endpoint 2: Post "https://bnb-mainnet.g.alchemy.com/v2/-FakeKey_0123456789Zz": timeout`

	got := redactSecrets(in)

	// no credential material survives
	assert.NotContains(t, got, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	assert.NotContains(t, got, "0123456789abcdef0123456789abcdef01234567")
	assert.NotContains(t, got, "-FakeKey_0123456789Zz")

	// but the host stays: knowing which endpoint failed is the point
	assert.Contains(t, got, "rpc.ankr.com")
	assert.Contains(t, got, "quiknode.pro")
	assert.Contains(t, got, "alchemy.com")
	assert.Contains(t, got, "context deadline exceeded")
}

// Redaction must not mangle the incident console link, which is not a
// secret and is the main way to pivot into Cloud Logging.
func TestRedactSecretsKeepsConsoleURL(t *testing.T) {
	in := "https://console.cloud.google.com/monitoring/alerting/incidents/abc"
	assert.Equal(t, in, redactSecrets(in), "short console paths must survive")
}

// Redaction applies to every path to Discord, including the fallback for
// unparseable payloads.
func TestDiscordMessageRedactsRawPayloadFallback(t *testing.T) {
	r := &relay{}
	raw := []byte(`not json, contains https://rpc.ankr.com/bsc/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef`)

	got := r.discordMessage(t.Context(), raw)

	assert.NotContains(t, got, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	assert.Contains(t, got, "<redacted>")
}

func TestAuthorized(t *testing.T) {
	r := &relay{authToken: "s3cret"}
	cases := []struct {
		name string
		set  func(*http.Request)
		want bool
	}{
		{"bearer", func(q *http.Request) { q.Header.Set("Authorization", "Bearer s3cret") }, true},
		{"raw header", func(q *http.Request) { q.Header.Set("Authorization", "s3cret") }, true},
		{"basic auth", func(q *http.Request) { q.SetBasicAuth("user", "s3cret") }, true},
		{"wrong bearer", func(q *http.Request) { q.Header.Set("Authorization", "Bearer nope") }, false},
		{"prefix of token", func(q *http.Request) { q.Header.Set("Authorization", "Bearer s3cre") }, false},
		{"wrong basic", func(q *http.Request) { q.SetBasicAuth("user", "nope") }, false},
		{"missing", func(*http.Request) {}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			tc.set(req)
			assert.Equal(t, tc.want, r.authorized(req))
		})
	}
}

func TestAuthorizedRejectsEmptyConfiguredToken(t *testing.T) {
	r := &relay{authToken: ""}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer ")
	assert.False(t, r.authorized(req))
}
