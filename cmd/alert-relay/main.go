// poppie-alert-relay translates Google Cloud Monitoring webhook payloads
// into Discord webhook messages, enriched with the actual log entries
// that triggered the alert.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
)

type relay struct {
	discordURL string
	authToken  string
	project    string
	client     *http.Client
	logClient  *logging.Client
}

const (
	// maxLogEntries caps how many triggering log lines are quoted.
	maxLogEntries = 5
	// maxEntryLen bounds one quoted line. Chain errors (quorum failures
	// listing three endpoints) ran well past the previous 200 chars and
	// were cut before the useful part.
	maxEntryLen = 350
	// logLookback is the default window searched for triggering entries.
	logLookback = 15 * time.Minute
	// maxDiscordLen keeps the message under Discord's 2000 char limit.
	maxDiscordLen = 1900
)

type monitoringPayload struct {
	Incident *struct {
		State         string `json:"state"`
		Summary       string `json:"summary"`
		PolicyName    string `json:"policy_name"`
		ConditionName string `json:"condition_name"`
		URL           string `json:"url"`
		StartedAt     int64  `json:"started_at"`
		ResourceName  string `json:"resource_name"`
		Documentation *struct {
			Content string `json:"content"`
		} `json:"documentation"`
		Condition *struct {
			ConditionMatchedLog *struct {
				Filter string `json:"filter"`
			} `json:"conditionMatchedLog"`
		} `json:"condition"`
	} `json:"incident"`
}

func main() {
	ctx := context.Background()
	project := os.Getenv("POPPIE_GCP_PROJECT")
	if project == "" {
		fatal("POPPIE_GCP_PROJECT is required")
	}
	secretName := os.Getenv("POPPIE_DISCORD_WEBHOOK_SECRET")
	if secretName == "" {
		secretName = "poppie-discord-webhook-url"
	}
	authToken := os.Getenv("POPPIE_RELAY_AUTH_TOKEN")
	if authToken == "" {
		fatal("POPPIE_RELAY_AUTH_TOKEN is required")
	}

	discordURL, err := readSecret(ctx, project, secretName)
	if err != nil {
		fatal("read discord webhook secret: " + err.Error())
	}

	logClient, err := logging.NewClient(ctx)
	if err != nil {
		fatal("create logging client: " + err.Error())
	}

	r := &relay{
		discordURL: strings.TrimSpace(discordURL),
		authToken:  authToken,
		project:    project,
		client:     &http.Client{Timeout: 10 * time.Second},
		logClient:  logClient,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /alert", r.handleAlert)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{Addr: ":" + port, Handler: mux}
	go func() {
		slog.Info("alert relay ready", "port", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("server failed: " + err.Error())
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	_ = logClient.Close()
}

func (r *relay) handleAlert(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(req) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	slog.Info("received alert webhook", "payload_size", len(body))

	msg := r.discordMessage(req.Context(), body)
	payload, _ := json.Marshal(map[string]any{
		"content": msg,
		"allowed_mentions": map[string]any{
			"parse": []string{},
		},
	})
	res, err := r.client.Post(r.discordURL, "application/json", bytes.NewReader(payload))
	if err != nil {
		slog.Error("failed to post to discord", "error", err.Error())
		http.Error(w, "post discord", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		respBody, _ := io.ReadAll(res.Body)
		slog.Error("discord returned error", "status", res.StatusCode, "body", string(respBody))
		http.Error(w, fmt.Sprintf("discord status %d", res.StatusCode), http.StatusBadGateway)
		return
	}
	slog.Info("alert forwarded to discord")
	w.WriteHeader(http.StatusNoContent)
}

func (r *relay) authorized(req *http.Request) bool {
	if r.authToken == "" {
		return false
	}
	auth := req.Header.Get("Authorization")
	if tokenEqual(strings.TrimPrefix(auth, "Bearer "), r.authToken) {
		return true
	}
	_, pass, ok := req.BasicAuth()
	return ok && tokenEqual(pass, r.authToken)
}

// tokenEqual compares secrets in constant time. Hashing first gives both sides
// a fixed length, so neither the content nor the length of the expected token
// leaks through timing.
func tokenEqual(got, want string) bool {
	g := sha256.Sum256([]byte(got))
	w := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

func (r *relay) discordMessage(ctx context.Context, raw []byte) string {
	// Redact at the single exit point so no path to Discord can leak
	// credentials, including the raw-payload fallback below.
	return redactSecrets(r.buildMessage(ctx, raw))
}

func (r *relay) buildMessage(ctx context.Context, raw []byte) string {
	var p monitoringPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.Incident == nil {
		return "**poppie alert**\n```json\n" + truncate(string(raw), 1800) + "\n```"
	}

	state := strings.ToUpper(p.Incident.State)
	if state == "" {
		state = "UNKNOWN"
	}

	emoji := "🔔"
	switch state {
	case "OPEN":
		emoji = "🚨"
	case "CLOSED":
		emoji = "✅"
	}

	lines := []string{
		fmt.Sprintf("%s **poppie alert: %s**", emoji, state),
		"**Policy:** " + valueOr(p.Incident.PolicyName, "unknown"),
	}

	if p.Incident.Summary != "" {
		lines = append(lines, "**Summary:** "+p.Incident.Summary)
	}

	// Quote the log entries that actually tripped the condition. The
	// policy summary alone says a threshold was crossed but never why,
	// which meant opening Cloud Logging for every page.
	logEntries := r.fetchRecentErrors(ctx, p)
	if len(logEntries) > 0 {
		lines = append(lines, "**Error logs:**")
		// A code block keeps Discord from mangling URLs and markdown in
		// the raw error text.
		block := "```\n"
		for _, entry := range logEntries {
			block += "• " + entry + "\n"
		}
		block += "```"
		lines = append(lines, block)
	} else {
		lines = append(lines, "_(no matching log entries found; see Cloud Logging)_")
	}

	if p.Incident.StartedAt > 0 {
		lines = append(lines, "**Started:** "+time.Unix(p.Incident.StartedAt, 0).UTC().Format(time.RFC3339))
	}

	if p.Incident.URL != "" {
		lines = append(lines, p.Incident.URL)
	}

	return truncate(strings.Join(lines, "\n"), maxDiscordLen)
}

// fetchRecentErrors queries Cloud Logging for the log entries that
// triggered the alert. Returns up to maxLogEntries formatted lines.
//
// Failures are logged rather than swallowed: a missing roles/logging.viewer
// grant silently degraded every notification to a bare policy summary, and
// nothing recorded why.
func (r *relay) fetchRecentErrors(ctx context.Context, p monitoringPayload) []string {
	// Prefer the alert's own log filter so the entries shown are the ones
	// that actually matched the condition. Metric-based policies (absence,
	// threshold) carry no filter, so fall back to recent job errors.
	filter := ""
	if p.Incident != nil && p.Incident.Condition != nil &&
		p.Incident.Condition.ConditionMatchedLog != nil &&
		p.Incident.Condition.ConditionMatchedLog.Filter != "" {
		filter = p.Incident.Condition.ConditionMatchedLog.Filter
	} else {
		filter = `resource.type="cloud_run_job" severity>=ERROR`
	}

	// Bound the window to the incident itself where possible. A fixed
	// 10 minute window missed the triggering entries whenever Monitoring
	// delayed the notification.
	since := time.Now().UTC().Add(-logLookback)
	if p.Incident != nil && p.Incident.StartedAt > 0 {
		started := time.Unix(p.Incident.StartedAt, 0).UTC().Add(-2 * time.Minute)
		if started.Before(since) {
			since = started
		}
	}
	filter += fmt.Sprintf(` timestamp>="%s"`, since.Format(time.RFC3339))

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	it := r.logClient.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{"projects/" + r.project},
		Filter:        filter,
		OrderBy:       "timestamp desc",
		PageSize:      maxLogEntries,
	})

	var entries []string
	for len(entries) < maxLogEntries {
		entry, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			// Most likely cause is a missing logging.viewer grant on the
			// relay service account. Surface it instead of sending an
			// unenriched alert with no explanation.
			slog.Error("failed to read log entries for alert enrichment",
				"error", err.Error(), "filter", filter, "project", r.project)
			break
		}
		if line := formatEntry(entry); line != "" {
			entries = append(entries, line)
		}
	}
	if len(entries) == 0 {
		slog.Warn("no log entries matched alert filter", "filter", filter)
	}
	return entries
}

// formatEntry renders one log entry as a Discord line, preferring the
// structured fields the poppie jobs emit.
func formatEntry(entry *loggingpb.LogEntry) string {
	if tp := entry.GetTextPayload(); tp != "" {
		return truncate(collapse(tp), maxEntryLen)
	}
	jp := entry.GetJsonPayload()
	if jp == nil {
		return ""
	}
	fields := jp.GetFields()
	str := func(k string) string {
		if v, ok := fields[k]; ok {
			return v.GetStringValue()
		}
		return ""
	}

	msg := str("message")
	// The underlying RPC/chain error lives in `error`, separate from the
	// human message. Without it the alert said "failed to fetch oracle
	// events" with no indication of why.
	if e := str("error"); e != "" && !strings.Contains(msg, e) {
		if msg == "" {
			msg = e
		} else {
			msg = msg + ": " + e
		}
	}
	if msg == "" {
		return ""
	}

	// Tag with the most specific context available.
	var tags []string
	if v := str("check"); v != "" {
		tags = append(tags, v)
	}
	if v := str("error_kind"); v != "" {
		tags = append(tags, v)
	}
	if v := str("asset"); v != "" {
		tags = append(tags, v)
	}
	if len(tags) > 0 {
		msg = "[" + strings.Join(tags, "/") + "] " + msg
	}
	return truncate(collapse(msg), maxEntryLen)
}

// collapse flattens multi-line errors (quorum failures list one endpoint
// per line) so each entry stays a single readable Discord bullet.
func collapse(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// credentialPath matches the secret-bearing portion of an RPC URL. Chain
// providers put the API key directly in the path
// (rpc.ankr.com/bsc/<key>, <id>.quiknode.pro/<key>/,
// alchemy.com/v2/<key>), and those URLs appear verbatim in quorum errors.
//
// Scoped to known RPC provider hosts on purpose. A generic "long path
// segment" rule also redacted the Cloud Monitoring incident link, which
// is not a secret and is how an on-call engineer pivots to the logs.
var credentialPath = regexp.MustCompile(
	`(https?://[^/\s"]*(?:ankr\.com|quiknode\.pro|alchemy\.com|infura\.io|blastapi\.io|nodereal\.io|chainstack\.com|blockpi\.network|drpc\.org|getblock\.io|moralis\.io|quicknode\.com)[^/\s"]*/)[A-Za-z0-9/_-]{8,}`)

// redactSecrets strips credentials from text bound for Discord.
//
// RPC URLs come straight from Secret Manager, so quoting raw errors
// published live provider API keys into a chat channel. The host is kept
// because knowing which endpoint failed is the point of the alert.
func redactSecrets(s string) string {
	return credentialPath.ReplaceAllString(s, "${1}<redacted>")
}

func readSecret(ctx context.Context, project, name string) (string, error) {
	client, err := secretmanager.NewClient(ctx)
	if err != nil {
		return "", err
	}
	defer client.Close()
	res, err := client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf("projects/%s/secrets/%s/versions/latest", project, name),
	})
	if err != nil {
		return "", err
	}
	return string(res.GetPayload().GetData()), nil
}

func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func fatal(msg string) {
	slog.Error(msg)
	os.Exit(1)
}
