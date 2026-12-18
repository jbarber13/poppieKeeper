// Package monitor runs read-only health checks against the oracle, the
// keeper account, and Chainlink feeds, emitting structured log entries that
// GCP log-based alerting policies can fire on. It is deployed separately
// from the pusher and shares no runtime state with it.
package monitor

import (
	"context"
	"log/slog"
	"time"

	"cloud.google.com/go/storage"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/chainlink"
	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/halt"
	"github.com/oku-trade/poppie/pkg/ondo"
	"github.com/oku-trade/poppie/pkg/oracle"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// Module provides the *Runner.
var Module = fx.Module("monitor",
	fx.Provide(NewRunner),
)

// Severity of a check finding.
type Severity string

const (
	SeverityOK      Severity = "ok"
	SeverityWarning Severity = "warning"
	SeverityError   Severity = "error"
)

// FieldSet is the typed detail payload of a Finding: a per-check struct
// with json tags for the Report and an explicit Attrs() for structured
// logging. Typed (rather than map[string]any) so field names are
// compile-checked and cannot drift between checks, logs, and alerts.
type FieldSet interface {
	Attrs() []slog.Attr
}

// Finding is the outcome of one check on one subject.
type Finding struct {
	Check    string   `json:"check"`
	Severity Severity `json:"severity"`
	Asset    string   `json:"asset,omitempty"`
	Message  string   `json:"message"`
	Fields   FieldSet `json:"fields,omitempty"`
}

// Report summarizes one monitor cycle.
type Report struct {
	Chain    string    `json:"chain"`
	Findings []Finding `json:"findings"`
	Warnings int       `json:"warnings"`
	Errors   int       `json:"errors"`
	Duration string    `json:"duration"`
}

// Runner executes monitor cycles.
type Runner struct {
	log       *slog.Logger
	cfg       *config.Config
	chain     chains.Chain
	client    evm.Client
	chainlink chainlinkFetcher
	mult      ondo.Fetcher
	reader    *oracle.Reader
	halt      *halt.Manager
	opsBucket *storage.BucketHandle // for event cursor persistence
}

type chainlinkFetcher interface {
	GetLatestPrices(context.Context, []string) (map[string]chainlink.PriceUpdate, error)
}

// NewRunner assembles the monitor pipeline. The Runner is the only
// consumer of the Chainlink client, multiplier fetcher, and oracle reader,
// so it constructs them itself. No signer: the monitor is read-only.
func NewRunner(
	log *slog.Logger,
	cfg *config.Config,
	chain chains.Chain,
	client evm.Client,
	provider secrets.Provider,
	hm *halt.Manager,
) (*Runner, error) {
	var cl chainlinkFetcher
	if chains.NeedsPriceSource(chain.Assets, chains.PriceSourceChainlink) {
		var err error
		cl, err = chainlink.New(log, cfg, provider)
		if err != nil {
			return nil, err
		}
	}
	m, err := ondo.New(log, cfg, chain, client, provider)
	if err != nil {
		return nil, err
	}
	// ops bucket for event cursor persistence
	var bucket *storage.BucketHandle
	if cfg.OpsBucket != "" {
		sc, err := storage.NewClient(context.Background())
		if err != nil {
			log.Warn("failed to create storage client — on-chain event monitoring disabled",
				slog.String("error", err.Error()))
		} else {
			bucket = sc.Bucket(cfg.OpsBucket)
		}
	}

	return NewRunnerWith(log, cfg, chain, client, cl, m, oracle.NewReader(log, chain, client), hm, bucket), nil
}

// NewRunnerWith wires a Runner from pre-built components, for tests that
// substitute pieces of the pipeline.
func NewRunnerWith(
	log *slog.Logger,
	cfg *config.Config,
	chain chains.Chain,
	client evm.Client,
	cl chainlinkFetcher,
	m ondo.Fetcher,
	r *oracle.Reader,
	hm *halt.Manager,
	bucket *storage.BucketHandle,
) *Runner {
	return &Runner{
		log:       log.With(slog.String("component", "monitor"), slog.String("chain", chain.Name)),
		cfg:       cfg,
		chain:     chain,
		client:    client,
		chainlink: cl,
		mult:      m,
		reader:    r,
		halt:      hm,
		opsBucket: bucket,
	}
}

// Run executes all checks once. Check failures are reported as findings,
// not errors; an error return means the monitor itself could not run.
func (r *Runner) Run(ctx context.Context) (*Report, error) {
	start := time.Now()
	report := &Report{Chain: r.chain.Name}

	r.log.InfoContext(ctx, "monitor cycle starting",
		slog.String("op", "monitor"),
		slog.Int("assets", len(r.chain.Assets)),
		slog.String("oracle", r.chain.OracleAddress.Hex()),
	)

	for _, check := range []struct {
		name string
		fn   func(context.Context) []Finding
	}{
		{"halt", r.checkHalt},
		{"assets", r.checkAssets},
		{"keeper_balance", r.checkKeeperBalance},
		{"onchain_events", r.checkOnchainEvents},
	} {
		checkStart := time.Now()
		r.log.InfoContext(ctx, "running check group",
			slog.String("op", "monitor"),
			slog.String("check_group", check.name),
		)
		findings := check.fn(ctx)
		r.log.InfoContext(ctx, "check group complete",
			slog.String("op", "monitor"),
			slog.String("check_group", check.name),
			slog.Int("findings", len(findings)),
			slog.Duration("duration", time.Since(checkStart)),
		)
		report.Findings = append(report.Findings, findings...)
	}

	for _, f := range report.Findings {
		switch f.Severity {
		case SeverityWarning:
			report.Warnings++
		case SeverityError:
			report.Errors++
		}
		r.logFinding(ctx, f)
	}
	report.Duration = time.Since(start).String()
	r.log.InfoContext(ctx, "monitor cycle complete",
		slog.String("op", "monitor"),
		slog.Int("findings", len(report.Findings)),
		slog.Int("warnings", report.Warnings),
		slog.Int("errors", report.Errors),
		slog.Duration("duration", time.Since(start)),
	)
	return report, nil
}

func (r *Runner) logFinding(ctx context.Context, f Finding) {
	attrs := []any{
		slog.String("op", "monitor"),
		slog.String("check", f.Check),
	}
	if f.Asset != "" {
		attrs = append(attrs, slog.String("asset", f.Asset))
	}
	if f.Fields != nil {
		for _, a := range f.Fields.Attrs() {
			attrs = append(attrs, a)
		}
	}
	switch f.Severity {
	case SeverityError:
		r.log.ErrorContext(ctx, f.Message, attrs...)
	case SeverityWarning:
		r.log.WarnContext(ctx, f.Message, attrs...)
	default:
		r.log.DebugContext(ctx, f.Message, attrs...)
	}
}
