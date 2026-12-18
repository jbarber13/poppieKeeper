package evm

import (
	"fmt"
	"regexp"
)

// credentialPath matches the secret-bearing portion of an RPC URL.
// Providers embed the API key directly in the path
// (rpc.ankr.com/bsc/<key>, <id>.quiknode.pro/<key>/, alchemy.com/v2/<key>).
//
// go-ethereum surfaces the full endpoint URL in transport errors
// (`Post "https://...": context deadline exceeded`). Those errors are
// wrapped into quorum failures, logged, and were forwarded verbatim to
// Discord, publishing live credentials. The URLs come from Secret
// Manager, so they must not reach logs at all.
var credentialPath = regexp.MustCompile(
	`(https?://[^/\s"]*(?:ankr\.com|quiknode\.pro|quicknode\.com|alchemy\.com|infura\.io|blastapi\.io|nodereal\.io|chainstack\.com|blockpi\.network|drpc\.org|getblock\.io|moralis\.io)[^/\s"]*/)[A-Za-z0-9/_-]{8,}`)

// sanitizeErr strips RPC credentials from an error's text while keeping
// the provider host, which is the part that identifies which endpoint
// failed. Returns nil unchanged so callers can wrap it directly.
func sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := credentialPath.ReplaceAllString(msg, "${1}<redacted>")
	if clean == msg {
		return err
	}
	return fmt.Errorf("%s", clean)
}

// SanitizeURL redacts credentials in a single endpoint URL, for logging.
func SanitizeURL(url string) string {
	return credentialPath.ReplaceAllString(url, "${1}<redacted>")
}
