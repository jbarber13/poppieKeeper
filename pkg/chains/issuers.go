package chains

import (
	"fmt"
	"slices"
	"sort"

	"github.com/oku-trade/poppie/pkg/config"
)

// IssuerDef is the chain-config side of an issuer module (pkg/issuers/*):
// its asset type, compiled-in assets per chain, asset validation and
// dev-only overrides. Modules register themselves in init; a chain lists
// the ones it uses in Chain.Issuers. The keeper side (the multiplier gate)
// is registered separately in pkg/issuer.
type IssuerDef struct {
	Name string
	Type MultiplierType
	// Assets returns the module's compiled-in assets for a chain (nil if
	// the issuer has none there).
	Assets func(chain string) []Asset
	// ValidateAsset checks issuer-specific fields of one asset.
	ValidateAsset func(ch *Chain, a Asset) error
	// DevOverrides applies dev-only rehearsal overrides (optional).
	DevOverrides func(c *config.Config, ch *Chain) error
}

var issuerDefs = map[string]IssuerDef{}

// RegisterIssuer is called from each issuer module's init.
func RegisterIssuer(d IssuerDef) {
	if d.Name == "" || d.Type == "" {
		panic("chains.RegisterIssuer: name and type are required")
	}
	if _, dup := issuerDefs[d.Name]; dup {
		panic("chains.RegisterIssuer: duplicate issuer " + d.Name)
	}
	if _, dup := issuerByType(d.Type); dup {
		panic("chains.RegisterIssuer: duplicate multiplier type " + string(d.Type))
	}
	issuerDefs[d.Name] = d
}

// RegisteredIssuers returns the names of the linked-in issuer modules.
func RegisteredIssuers() []string {
	out := make([]string, 0, len(issuerDefs))
	for n := range issuerDefs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func issuerByType(t MultiplierType) (IssuerDef, bool) {
	for _, d := range issuerDefs {
		if d.Type == t {
			return d, true
		}
	}
	return IssuerDef{}, false
}

func (ch *Chain) listsIssuer(name string) bool { return slices.Contains(ch.Issuers, name) }

// Assemble returns ch with every listed issuer's compiled-in assets for
// the chain appended (after any assets compiled into the chain itself).
// It fails if a listed issuer is not linked into the binary: import
// pkg/issuers/all (or the module) in the entry point.
func Assemble(ch Chain) (Chain, error) {
	assets := append([]Asset(nil), ch.Assets...)
	for _, name := range ch.Issuers {
		def, ok := issuerDefs[name]
		if !ok {
			return Chain{}, fmt.Errorf("chain %s lists issuer %q, which is not linked into this binary (linked: %v)",
				ch.Name, name, RegisteredIssuers())
		}
		if def.Assets != nil {
			assets = append(assets, def.Assets(ch.Name)...)
		}
	}
	ch.Assets = assets
	return ch, nil
}

// IssuerForType returns the name of the linked-in issuer module that owns
// a multiplier type.
func IssuerForType(t MultiplierType) (string, bool) {
	d, ok := issuerByType(t)
	return d.Name, ok
}
