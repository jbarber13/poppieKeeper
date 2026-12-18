// Package issuer is the v2 keeper's per-issuer multiplier source. The push
// cycle (pkg/pushv2) is issuer-agnostic: for each run it asks every
// issuer to read its names at the pinned block (Prepare), then, per name,
// for non-blocking notices before the market-session test and for the
// multiplier gate after the stock-price gate.
//
// Implementations are self-contained issuer modules under pkg/issuers/
// (reality; xstocks, parked). Each registers a Module here and a
// chains.IssuerDef in its init; a chain lists the modules it uses
// (chains.Chain.Issuers) and Build constructs exactly those.
package issuer

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"time"

	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/keeperstate"
	"github.com/oku-trade/poppie/pkg/oracle"
)

// Issuer is one token issuer.
type Issuer interface {
	Name() string
	// Handles reports whether this issuer prices a.
	Handles(a chains.Asset) bool
	// Prepare does the run's reads for in.Assets (this issuer's names
	// configured on the oracle) at the pinned block. An error is an
	// infrastructure failure and fails the run; anything per name or
	// per issuer that should only skip names goes into the Run.
	Prepare(ctx context.Context, in RunInput) (Run, error)
}

// RunInput is the per-run context.
type RunInput struct {
	Assets    []chains.Asset
	Block     *big.Int
	BlockTime time.Time
	Now       time.Time
	State     *keeperstate.State
}

// Run is one issuer's state for one push cycle.
type Run interface {
	// Notices runs for every configured name before the market-session
	// test; it returns non-blocking alerts (already logged).
	Notices(ctx context.Context, a chains.Asset) []string
	// Gate is the multiplier gate for one name, after the stock gate.
	Gate(ctx context.Context, in GateInput) Verdict
	// Pushed records a landed push of a with multiplier mult.
	Pushed(a chains.Asset, mult *uint256.Int)
	// Close writes issuer state into the keeper state before it is saved.
	Close(ctx context.Context, st *keeperstate.State)
}

// GateInput is one name at gate time.
type GateInput struct {
	Asset     chains.Asset
	Name      *keeperstate.Name
	Oracle    oracle.AssetState
	Equity    *uint256.Int // primary stock price, 18 dp
	Session   gates.Session
	BlockTime time.Time
	Now       time.Time
}

// Verdict is a multiplier-gate result.
type Verdict struct {
	Pass   bool
	Code   string
	Detail string
	// Multiplier to price with (on Pass); Current is the on-chain value
	// read (for logs; may be nil).
	Multiplier *uint256.Int
	Current    *uint256.Int
	Alerts     []Alert
	// Explained describes an accepted change.
	Explained string
	// Planned: a planned skip (resets the skip streak, never pages unless
	// Page). Page: alert now (ERROR).
	Planned bool
	Page    bool
}

// Alert is a non-blocking alert on a name.
type Alert struct {
	Code string
	Page bool
}

// Deps are what an issuer module needs to build its issuer for one chain.
type Deps struct {
	Log      *slog.Logger
	Cfg      *config.Config
	Chain    chains.Chain
	Client   evm.Client
	Calendar corpactions.Calendar
}

// Module is the keeper side of one issuer module.
type Module struct {
	Name string
	New  func(Deps) (Issuer, error)
}

var modules = map[string]Module{}

// Register is called from each issuer module's init.
func Register(m Module) {
	if m.Name == "" || m.New == nil {
		panic("issuer.Register: name and constructor are required")
	}
	if _, dup := modules[m.Name]; dup {
		panic("issuer.Register: duplicate module " + m.Name)
	}
	modules[m.Name] = m
}

// Registered returns the linked-in module names.
func Registered() []string {
	out := make([]string, 0, len(modules))
	for n := range modules {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Build constructs the issuers the chain lists, in order. A listed module
// that is missing or fails to build is an error: the keeper must not run
// with names nobody can price.
func Build(d Deps) ([]Issuer, error) {
	var out []Issuer
	for _, name := range d.Chain.Issuers {
		m, ok := modules[name]
		if !ok {
			return nil, fmt.Errorf("chain %s lists issuer %q, which is not linked into this binary (linked: %v)",
				d.Chain.Name, name, Registered())
		}
		is, err := m.New(d)
		if err != nil {
			return nil, fmt.Errorf("issuer %s: %w", name, err)
		}
		out = append(out, is)
	}
	return out, nil
}
