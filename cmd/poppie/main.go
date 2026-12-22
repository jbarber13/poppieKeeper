// Command poppie is the Poppie keeper: the long-lived service (run), the
// operator commands on its state, signer helpers and config validation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	kms "cloud.google.com/go/kms/apiv1"

	"github.com/oku-trade/poppie/internal/chain"
	"github.com/oku-trade/poppie/internal/config"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/quotes"
)

// version is set at build time: -ldflags "-X main.version=...".
var version = "dev"

// loadProfile is replaced in tests.
var loadProfile = profile.Load

const usage = `usage:
  poppie run
  poppie state show | init --ack-bootstrap | hold | release | halt | unhalt | clear-trip
               | clear-delisted | calendar-add | calendar-use | calendar-unuse
               (init and mutations need --operator and --reason)
  poppie key address | authority-smoke
  poppie config validate [--tier production]
  poppie version

Environment: POPPIE_PROFILE, POPPIE_RPC_URLS (or POPPIE_RPC_URL), POPPIE_LOG_RPC_URL, POPPIE_STATE_DIR (/data; file store),
GOOGLE_APPLICATION_CREDENTIALS (gcs store), KEEPER_PRIVATE_KEY or POPPIE_KMS_KEY_NAME,
STREAMS_USER_ID, STREAMS_SECRET, ALPACA_KEY, ALPACA_SECRET, POPPIE_DISCORD_WEBHOOK, POPPIE_LISTEN (:8080),
POPPIE_LOG_LEVEL (INFO).
`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "poppie:", err)
		os.Exit(1)
	}
}

type usageError struct{}

func (usageError) Error() string { return "usage" }

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usageError{}
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version":
		fmt.Fprintln(out, version)
		return nil
	case "run", "state", "key", "config":
	default:
		return usageError{}
	}
	cfg, err := config.Load(os.Getenv, os.Unsetenv)
	if err != nil {
		return err
	}
	p, err := loadProfile(cfg.Profile)
	if err != nil {
		return err
	}
	switch cmd {
	case "run":
		return serve(ctx, cfg, p)
	case "state":
		return stateCmd(ctx, rest, cfg, p, out)
	case "key":
		return keyCmd(ctx, rest, cfg, p, out)
	default:
		return configCmd(rest, cfg, p, out)
	}
}

// newSigner builds the configured transaction signer.
func newSigner(ctx context.Context, cfg *config.Config, p *profile.Profile) (chain.Signer, func(), error) {
	if err := cfg.CheckSigner(); err != nil {
		return nil, nil, err
	}
	if cfg.KMSKeyName == "" {
		s, err := chain.NewLocal(cfg.PrivateKey)
		return s, func() {}, err
	}
	client, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("kms client: %w", err)
	}
	s, err := chain.NewKMS(ctx, client, cfg.KMSKeyName, p.Sender.SignTimeout.Duration)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return s, func() { client.Close() }, nil
}

// secondSources is the D11 second source: none with the stock gate off, and
// none without Alpaca credentials (every cycle then fails closed).
func secondSources(cfg *config.Config, p *profile.Profile) []quotes.Source {
	if p.StockGate.Off || cfg.AlpacaKey == "" || cfg.AlpacaSecret == "" {
		return nil
	}
	return []quotes.Source{quotes.NewAlpaca(cfg.AlpacaKey, cfg.AlpacaSecret, p.StockGate.Feed)}
}

func facts(cfg *config.Config, p *profile.Profile) keeper.Facts {
	return keeper.Facts{KMS: cfg.KMSKeyName != "", GateOff: p.StockGate.Off, SecondSources: len(secondSources(cfg, p)),
		Discord: cfg.Discord != "", Verified: !p.DataStreams.UnverifiedReports, SharedState: p.State.Store == profile.StoreGCS,
		RPCs: len(cfg.RPCURLs)}
}

func configCmd(args []string, cfg *config.Config, p *profile.Profile, out io.Writer) error {
	if len(args) == 0 || args[0] != "validate" {
		return usageError{}
	}
	fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
	tier := fs.String("tier", string(p.Tier), "tier to check against (test or production)")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError{}
	}
	fmt.Fprintf(out, "profile %s (tier %s, %d assets) sha256 %s: valid\n", p.Name, p.Tier, len(p.Assets), p.SHA256)
	switch profile.Tier(*tier) {
	case profile.TierProduction:
		gaps := keeper.Gaps(facts(cfg, p))
		fmt.Fprintf(out, "production gaps (%d):\n  - %s\n", len(gaps), strings.Join(gaps, "\n  - "))
		if len(gaps) > 0 {
			return fmt.Errorf("not ready for the production tier")
		}
	case profile.TierTest:
		r := keeper.Gaps(facts(cfg, p))
		fmt.Fprintf(out, "test tier: relaxed guarantees (%d):\n  - %s\n", len(r), strings.Join(r, "\n  - "))
	default:
		return fmt.Errorf("--tier %q: want test or production", *tier)
	}
	return nil
}

func newLogger(cfg *config.Config) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
}
