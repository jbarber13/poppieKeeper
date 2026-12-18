// statusd serves the keeper's state and recent runs as JSON on Fly's private network, for the
// admin UI's Keeper page (liteUi admin/server.mjs KEEPER_STATUS_URL). Read-only; dev/test only.
//
//	GET /status -> {enabled, state, halt, runs[]} (same shape as admin/server.mjs keeperStatus)
package main

import (
	"bufio"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type run struct {
	File     string           `json:"file"`
	At       string           `json:"at"`
	Pushed   []string         `json:"pushed"`
	Skipped  []map[string]any `json:"skipped"`
	Alerts   any              `json:"alerts"`
	Duration any              `json:"duration,omitempty"`
	Txs      []map[string]any `json:"txs"`
	Errors   []map[string]any `json:"errors"`
}

func readJSON(p string) any {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}

func parseRun(path string) run {
	name := filepath.Base(path)
	r := run{File: name, At: strings.TrimSuffix(strings.TrimPrefix(name, "push-"), ".log"), Skipped: []map[string]any{}, Txs: []map[string]any{}, Errors: []map[string]any{}}
	f, err := os.Open(path)
	if err != nil {
		return r
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if p, ok := m["pushed"].([]any); ok {
			r.Pushed = []string{}
			for _, x := range p {
				if s, ok := x.(string); ok {
					r.Pushed = append(r.Pushed, s)
				}
			}
			if sk, ok := m["skipped"].([]any); ok {
				for _, x := range sk {
					if s, ok := x.(map[string]any); ok {
						r.Skipped = append(r.Skipped, s)
					}
				}
			}
			r.Alerts, r.Duration = m["alerts"], m["duration"]
		}
		if m["message"] == "transaction confirmed" {
			r.Txs = append(r.Txs, map[string]any{"hash": m["tx_hash"], "block": m["block"], "gas": m["gas_used"]})
		}
		sev, _ := m["severity"].(string)
		if kind, ok := m["error_kind"].(string); ok && kind != "not_configured" && (sev == "ERROR" || sev == "WARNING") && len(r.Errors) < 30 {
			r.Errors = append(r.Errors, map[string]any{"sev": sev, "kind": kind, "message": m["message"], "asset": m["asset"]})
		}
	}
	return r
}

func main() {
	dir := os.Getenv("STATE_DIR")
	http.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		files, _ := filepath.Glob(filepath.Join(dir, "logs", "push-*.log"))
		sort.Sort(sort.Reverse(sort.StringSlice(files)))
		if len(files) > 10 {
			files = files[:10]
		}
		runs := []run{}
		for _, f := range files {
			runs = append(runs, parseRun(f))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled": true,
			"state":   readJSON(filepath.Join(dir, "state-arbitrum.json")),
			"halt":    readJSON(filepath.Join(dir, "halt-arbitrum.json")),
			"runs":    runs,
		})
	})
	addr := os.Getenv("STATUS_ADDR")
	if addr == "" {
		addr = "[::]:8080" // Fly private network (6PN) is IPv6
	}
	log.Fatal(http.ListenAndServe(addr, nil))
}
