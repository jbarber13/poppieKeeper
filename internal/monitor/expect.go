package monitor

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/internal/profile"
)

//go:embed profiles/*.json
var files embed.FS

// Config is the monitor configuration (Monitor.md 2.4): what the manifest
// does not hold.
type Config struct {
	Comment    string           `json:"_comment"`
	Name       string           `json:"name"`
	Governor   *common.Address  `json:"governor"`
	Safes      []Safe           `json:"safes"`
	FreezeKeys []common.Address `json:"freeze_keys"`
	// GuardianKeys are the freeze keys that must hold P1 GUARDIAN_ROLE (the
	// rest are cap keys).
	GuardianKeys  []common.Address `json:"guardian_keys,omitempty"`
	StandbyKeeper *common.Address  `json:"standby_keeper"`
	RFQPayout     common.Address   `json:"rfq_payout"`
	// ConfigFlags are the hubs' expected EVK config flags (bit 0:
	// CFG_DONT_SOCIALIZE_DEBT).
	ConfigFlags uint32 `json:"config_flags"`
	// PinDepth: the watcher scans and reads at head minus this many blocks
	// (default 2; the keeper's follower.pin_depth does not apply). It acts
	// on first sight (Monitor.md 2.3); a deeper reorg is rewound and rescanned.
	PinDepth *uint64 `json:"pin_depth,omitempty"`
	// Poll is the log poll period (default 1 s).
	Poll profile.Duration `json:"poll,omitzero"`
	// DeadReads: an endpoint that fails this many reads in a row alerts M-86 (default 3).
	DeadReads int64 `json:"dead_endpoint_reads,omitempty"`
	// FreezeFloorWei: M-82 floor for a freeze key (a pause costs about 0.00002 ETH);
	// default the keeper's balance floor.
	FreezeFloorWei string `json:"freeze_balance_floor_wei,omitempty"`
}

// FreezeFloor is the M-82 balance floor of a freeze key.
func (c Config) FreezeFloor(def *big.Int) *big.Int {
	if v, ok := new(big.Int).SetString(c.FreezeFloorWei, 10); ok {
		return v
	}
	return def
}

// Pin is the watcher's pin depth.
func (c Config) Pin() uint64 {
	if c.PinDepth == nil {
		return 2
	}
	return *c.PinDepth
}

// PollEvery is the watcher's log poll period.
func (c Config) PollEvery() time.Duration {
	if c.Poll.Duration == 0 {
		return time.Second
	}
	return c.Poll.Duration
}

// Dead is the number of failed reads in a row that makes an endpoint dead.
func (c Config) Dead() int64 {
	if c.DeadReads == 0 {
		return 3
	}
	return c.DeadReads
}

// Safe is one watched Safe. Critical marks the Oracle Safe and MS_OPS (M-76, M-80).
type Safe struct {
	Address  common.Address `json:"address"`
	Label    string         `json:"label"`
	Critical bool           `json:"critical"`
}

// Manifest is the part of the deployment manifest the monitor reads.
type Manifest struct {
	Deployment struct {
		DeployBlock uint64 `json:"deployBlock"`
	} `json:"deployment"`
	External struct {
		USDC    common.Address `json:"usdc"`
		USD     common.Address `json:"usd"`
		Factory common.Address `json:"eVaultFactory"`
	} `json:"external"`
	Roles struct {
		OracleAdmin    common.Address             `json:"oracleAdmin"`
		OracleKeeper   common.Address             `json:"oracleKeeper"`
		AdapterAdmin   common.Address             `json:"adapterAdmin"`
		RouterGovernor common.Address             `json:"routerGovernor"`
		VaultGovernor  common.Address             `json:"vaultGovernor"`
		P1             map[string]*common.Address `json:"P1"`
	} `json:"roles"`
	Oracle struct {
		Address      common.Address `json:"address"`
		Adapter      common.Address `json:"adapter"`
		MaxPriceAge  uint64         `json:"maxPriceAge"`
		AnchorWindow uint64         `json:"anchorWindow"`
	} `json:"oracle"`
	Router        common.Address `json:"router"`
	USDCUSDOracle common.Address `json:"usdcUsdOracle"`
	IRM           struct {
		Address common.Address `json:"address"`
	} `json:"irm"`
	P1 struct {
		Address common.Address `json:"address"`
	} `json:"p1"`
	Bands map[string]Band `json:"bands"`
	Hubs  []Hub           `json:"hubs"`
}

// Band is one LTV and guard band.
type Band struct {
	BorrowLTV  uint64 `json:"borrowLtv"`
	LiqLTV     uint64 `json:"liqLtv"`
	BreakerBps uint64 `json:"breakerBps"`
	CumCapBps  uint64 `json:"cumCapBps"`
}

// Hub is one hub with its collateral.
type Hub struct {
	ID         string         `json:"id"`
	Address    common.Address `json:"address"`
	HookOps    uint32         `json:"hookOps"`
	EscrowHook struct {
		Target *common.Address `json:"target"`
		Ops    uint32          `json:"ops"`
	} `json:"escrowHook"`
	SupplyCapUSDC   uint64         `json:"supplyCapUsdc"`
	BorrowCapUSDC   uint64         `json:"borrowCapUsdc"`
	InterestFeeBps  uint64         `json:"interestFeeBps"`
	MaxLiqDiscount  uint64         `json:"maxLiqDiscountBps"`
	LiqCoolOffSec   uint64         `json:"liqCoolOffSec"`
	FeeReceiver     common.Address `json:"feeReceiver"`
	EscrowCapTokens uint64         `json:"escrowCapTokens"`
	P1              struct {
		FeeBps      uint64          `json:"feeBps"`
		LimitUSDC6  uint64          `json:"limitUsdc6"`
		WindowSec   uint64          `json:"windowSec"`
		Flash       uint64          `json:"flash"`
		FeeReceiver *common.Address `json:"feeReceiver"`
	} `json:"p1"`
	Collateral []Collateral `json:"collateral"`
}

// Collateral is one collateral of a hub.
type Collateral struct {
	Symbol    string         `json:"symbol"`
	Asset     common.Address `json:"asset"`
	Escrow    common.Address `json:"escrow"`
	Band      string         `json:"band"`
	Seeded    bool           `json:"seeded"`
	Retired   string         `json:"retired"`
	CapTokens *uint64        `json:"capTokens"`
}

// Role is what a watched address is.
type Role string

const (
	RoleOracle   Role = "oracle"
	RoleAdapter  Role = "adapter"
	RoleRouter   Role = "router"
	RoleHub      Role = "hub"
	RoleEscrow   Role = "escrow"
	RoleP1       Role = "p1"
	RoleGovernor Role = "governor"
	RoleSafe     Role = "safe"
	RoleUSDC     Role = "usdc"
	RoleToken    Role = "token" // a listed Reality token
	RoleBeacon   Role = "beacon"
	RoleRegistry Role = "registry"
)

// Expect is the expected state: manifest, monitor configuration and keeper
// profile joined, with every watched address's role and label.
type Expect struct {
	M       Manifest
	C       Config
	Profile *profile.Profile
	roles   map[common.Address]Role
	labels  map[common.Address]string
	coll    map[common.Address]Collateral // by asset and by escrow
	hubOf   map[common.Address]Hub        // by hub and by escrow
	safes   map[common.Address]Safe
	poppie  map[common.Address]bool // hubs, escrows, P1, Safes, fee receivers, RFQ payout (M-85, M-100)
}

// Load reads the embedded manifest and monitor configuration for p.
func Load(p *profile.Profile) (*Expect, error) {
	raw, err := files.ReadFile("profiles/" + p.Name + ".manifest.json")
	if err != nil {
		return nil, fmt.Errorf("monitor: no manifest embedded for %s", p.Name)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("monitor: manifest %s: %w", p.Name, err)
	}
	raw, err = files.ReadFile("profiles/" + p.Name + ".json")
	if err != nil {
		return nil, fmt.Errorf("monitor: no configuration embedded for %s", p.Name)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("monitor: configuration %s: %w", p.Name, err)
	}
	return NewExpect(m, c, p)
}

// NewExpect joins and checks the three sources.
func NewExpect(m Manifest, c Config, p *profile.Profile) (*Expect, error) {
	e := &Expect{M: m, C: c, Profile: p, roles: map[common.Address]Role{}, labels: map[common.Address]string{},
		coll: map[common.Address]Collateral{}, hubOf: map[common.Address]Hub{}, safes: map[common.Address]Safe{}, poppie: map[common.Address]bool{}}
	var errs []error
	add := func(a common.Address, r Role, label string) {
		if a == (common.Address{}) {
			errs = append(errs, fmt.Errorf("monitor: %s %s: zero address", r, label))
			return
		}
		if old, ok := e.roles[a]; ok {
			errs = append(errs, fmt.Errorf("monitor: %s is both %s and %s", a.Hex(), old, r))
			return
		}
		e.roles[a], e.labels[a] = r, label
	}
	switch {
	case c.Name != p.Name:
		errs = append(errs, fmt.Errorf("monitor: configuration names itself %q, profile %q", c.Name, p.Name))
	case m.Oracle.Address != p.Oracle:
		errs = append(errs, fmt.Errorf("monitor: manifest oracle %s, profile oracle %s", m.Oracle.Address.Hex(), p.Oracle.Hex()))
	case m.Deployment.DeployBlock == 0:
		errs = append(errs, errors.New("monitor: manifest deployment.deployBlock is required"))
	case c.Pin() >= p.Follower.ReorgDepth:
		errs = append(errs, errors.New("monitor: pin_depth must be below the profile's follower.reorg_depth"))
	}
	add(m.Oracle.Address, RoleOracle, "oracle")
	add(m.Oracle.Adapter, RoleAdapter, "adapter")
	add(m.Router, RoleRouter, "router")
	add(m.P1.Address, RoleP1, "P1")
	add(m.External.USDC, RoleUSDC, "USDC")
	e.poppie[m.P1.Address] = true
	for _, h := range m.Hubs {
		add(h.Address, RoleHub, "hub "+h.ID)
		e.hubOf[h.Address] = h
		e.poppie[h.Address], e.poppie[h.FeeReceiver] = true, true
		for _, col := range h.Collateral {
			if _, ok := m.Bands[col.Band]; !ok {
				errs = append(errs, fmt.Errorf("monitor: %s: band %q not in the manifest", col.Symbol, col.Band))
			}
			add(col.Escrow, RoleEscrow, "escrow "+col.Symbol)
			e.coll[col.Escrow], e.hubOf[col.Escrow], e.poppie[col.Escrow] = col, h, true
			if col.Retired == "" {
				e.coll[col.Asset] = col
			}
		}
	}
	if c.Governor != nil {
		add(*c.Governor, RoleGovernor, "governor")
	}
	for _, s := range c.Safes {
		add(s.Address, RoleSafe, "Safe "+s.Label)
		e.safes[s.Address], e.poppie[s.Address] = s, true
	}
	e.poppie[c.RFQPayout] = true
	add(p.Reality.Beacon, RoleBeacon, "Reality beacon")
	add(p.Reality.Registry, RoleRegistry, "Reality registry")
	for _, a := range p.Assets {
		add(a.Address, RoleToken, a.Label)
	}
	delete(e.poppie, common.Address{})
	return e, errors.Join(errs...)
}

// Addresses are every watched address.
func (e *Expect) Addresses() []common.Address {
	out := make([]common.Address, 0, len(e.roles))
	for a := range e.roles {
		out = append(out, a)
	}
	return out
}

// RoleOf is a watched address's role ("" when unwatched).
func (e *Expect) RoleOf(a common.Address) Role { return e.roles[a] }

// Label names a watched address.
func (e *Expect) Label(a common.Address) string { return e.labels[a] }

// Live is the collateral listed (not retired) for asset.
func (e *Expect) Live(asset common.Address) (Collateral, bool) {
	c, ok := e.coll[asset]
	return c, ok && c.Asset == asset
}

// Band of a live asset.
func (e *Expect) Band(asset common.Address) (Band, bool) {
	c, ok := e.Live(asset)
	if !ok {
		return Band{}, false
	}
	b, ok := e.M.Bands[c.Band]
	return b, ok
}

// Poppie reports a Poppie address (M-85, M-100).
func (e *Expect) Poppie(a common.Address) bool { return e.poppie[a] }

// FreezeKey reports a configured freeze key (M-55, M-66).
func (e *Expect) FreezeKey(a common.Address) bool {
	for _, k := range e.C.FreezeKeys {
		if k == a {
			return true
		}
	}
	return false
}

// CriticalSafe reports the Oracle Safe or MS_OPS (M-76, M-80).
func (e *Expect) CriticalSafe(a common.Address) bool { return e.safes[a].Critical }
