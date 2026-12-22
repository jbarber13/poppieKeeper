// Package monitor is the reference security watcher (Monitor.md, POP-125,
// POP-126): it decodes every event of the watched contracts against the
// alert catalogue and the expected state, diffs the chain against the
// manifest, and hands D21 triggers to a freezer (POP-127). It holds no key.
package monitor

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Severity is a finding's level (Monitor.md 3.1); it is a field, not the log level.
type Severity int

const (
	Log Severity = iota + 1
	Alert
	Page
	AutoFreeze
)

func (s Severity) String() string {
	return [...]string{"", "log", "alert", "page", "auto-freeze"}[s]
}

func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Kind is a D21 trigger kind (Monitor.md 5.2).
type Kind string

const (
	None Kind = ""
	// F1Fallback: an AdminPriceForced on an unpaused asset. The keeper does
	// F1 in-process; a freezer may start the 30 s P1 fallback timer on it.
	F1Fallback Kind = "F1-fallback"
	F2         Kind = "F2"
)

// Row is one catalogue row (Monitor.md 4) for one emitter role and event.
type Row struct {
	ID       string
	Role     Role
	Event    string // "Name(type [indexed] name,...)"
	Sev      Severity
	Trigger  Kind
	Expected string
	Runbook  string
	// Eval decides a value-dependent row; nil applies the row as is. A row
	// that does not apply passes the event to the next row for its topic.
	Eval func(*Event) (Verdict, bool)
}

// Verdict is a row's decision for one event.
type Verdict struct {
	Sev      Severity
	Trigger  Kind
	Expected string
	Reason   string
	Target   common.Address // the asset (M-1) or hub (M-61) a freezer acts on
}

const (
	opRepayOrLiquidate = 128 | 2048
	statusInvalid      = 1
	ltvRampMin         = 72 * 3600
	ltvCutMax          = 500
)

var noIntent = "no change expected: no intent registry (MVP); recovery R15"

// Catalogue is the alert catalogue. Rows sharing a role and event are tried
// in order: the first that applies decides.
var Catalogue = []Row{
	{ID: "M-1", Role: RoleOracle, Event: "AdminPriceForced(address indexed asset,uint128 price)", Sev: AutoFreeze, Trigger: F1Fallback, Runbook: "R3, then R5", Eval: m1},
	{ID: "M-3", Role: RoleOracle, Event: "AdminPriceForced(address indexed asset,uint128 price)", Sev: Page, Runbook: "R2, R3", Expected: "asset paused: a re-seed; no intent registry"},
	{ID: "M-4", Role: RoleOracle, Event: "AssetThresholdsUpdated(address indexed asset,uint16 breakerBps,uint16 cumCapBps)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5, R19", Eval: m4},
	{ID: "M-5", Role: RoleOracle, Event: "AssetThresholdsUpdated(address indexed asset,uint16 breakerBps,uint16 cumCapBps)", Sev: Alert, Runbook: "Design.md Corporate actions 2", Expected: "at or below the band"},
	{ID: "M-6", Role: RoleOracle, Event: "MaxPriceAgeUpdated(uint256 oldValue,uint256 newValue)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5", Eval: m6},
	{ID: "M-7", Role: RoleOracle, Event: "AssetMaxPriceAgeUpdated(address indexed asset,uint40 oldValue,uint40 newValue)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5", Eval: m7},
	{ID: "M-8", Role: RoleOracle, Event: "AnchorWindowUpdated(uint256 oldValue,uint256 newValue)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5", Eval: m8},
	{ID: "M-9", Role: RoleOracle, Event: "KeeperUpdated(address indexed oldKeeper,address indexed newKeeper)", Sev: AutoFreeze, Trigger: F2, Runbook: "R4, R5", Eval: expect(func(e *Event) string { return "keeper " + e.Exp.M.Roles.OracleKeeper.Hex() + " (manifest)" })},
	{ID: "M-10", Role: RoleOracle, Event: "AdminTransferStarted(address indexed currentAdmin,address indexed pendingAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5", Expected: "pendingAdmin zero (no registered rotation)"},
	{ID: "M-11", Role: RoleOracle, Event: "AdminTransferred(address indexed oldAdmin,address indexed newAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5", Eval: expect(func(e *Event) string { return "admin " + e.Exp.M.Roles.OracleAdmin.Hex() + " (manifest)" })},
	{ID: "M-12", Role: RoleOracle, Event: "AssetConfigured(address indexed asset,uint16 breakerBps,uint16 cumCapBps)", Sev: Page, Runbook: "Operations.md 4.2", Eval: m12},
	{ID: "M-13", Role: RoleOracle, Event: "AssetPaused(address indexed asset)", Sev: Page, Runbook: "R4 or R5, then R2", Expected: "no pause request from a freeze service (none wired)"},
	{ID: "M-14", Role: RoleOracle, Event: "AssetUnpaused(address indexed asset)", Sev: Page, Runbook: "R2, R3", Expected: "no re-seed intent can be registered (MVP)"},
	{ID: "M-23", Role: RoleOracle, Event: "PricesRefreshed(address[] assets)", Sev: Log, Runbook: "R7, R4"},

	{ID: "M-30", Role: RoleAdapter, Event: "BaseRegistered(address indexed base,uint8 decimals)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Expected: noIntent},
	{ID: "M-31", Role: RoleAdapter, Event: "BaseUnregistered(address indexed base)", Sev: AutoFreeze, Trigger: F2, Runbook: "R9, R6", Expected: noIntent},
	{ID: "M-32", Role: RoleAdapter, Event: "AdminTransferStarted(address indexed currentAdmin,address indexed pendingAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Expected: "pendingAdmin zero"},
	{ID: "M-32", Role: RoleAdapter, Event: "AdminTransferred(address indexed oldAdmin,address indexed newAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: expect(func(e *Event) string { return "admin " + e.Exp.M.Roles.AdapterAdmin.Hex() + " (manifest)" })},
	{ID: "M-33", Role: RoleRouter, Event: "ConfigSet(address indexed asset0,address indexed asset1,address indexed oracle)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: m33},
	{ID: "M-34", Role: RoleRouter, Event: "ResolvedVaultSet(address indexed vault,address indexed asset)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: m34},
	{ID: "M-35", Role: RoleRouter, Event: "FallbackOracleSet(address indexed fallbackOracle)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: m35},
	{ID: "M-36", Role: RoleRouter, Event: "GovernorSet(address indexed oldGovernor,address indexed newGovernor)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: expect(func(e *Event) string { return "governor " + e.Exp.M.Roles.RouterGovernor.Hex() + " (manifest)" })},

	{ID: "M-40", Role: RoleHub, Event: "GovSetHookConfig(address indexed newHookTarget,uint32 newHookedOps)", Sev: AutoFreeze, Trigger: F2, Runbook: "R17, R6", Eval: m40},
	{ID: "M-41", Role: RoleEscrow, Event: "GovSetHookConfig(address indexed newHookTarget,uint32 newHookedOps)", Sev: Page, Runbook: "R17", Eval: m41},
	{ID: "M-42", Role: RoleHub, Event: ltvEvent, Sev: Page, Runbook: "R6", Eval: m42},
	{ID: "M-43", Role: RoleHub, Event: ltvEvent, Sev: Page, Runbook: "R6, R9", Eval: m43},
	{ID: "M-56", Role: RoleHub, Event: ltvEvent, Sev: Page, Runbook: "R16, R21", Expected: "no emergency LTV cut (no freeze service holds LTV_EMERGENCY_ROLE)"},
	{ID: "M-45", Role: RoleHub, Event: capsEvent, Sev: Page, Runbook: "R16, R6", Expected: "no cap change (no steward configured, no intent registry)"},
	{ID: "M-45", Role: RoleEscrow, Event: capsEvent, Sev: Page, Runbook: "R16, R6", Expected: "no cap change (no steward configured, no intent registry)"},
	{ID: "M-46", Role: RoleHub, Event: "GovSetInterestRateModel(address newInterestRateModel)", Sev: Page, Runbook: "R6", Eval: expect(func(e *Event) string { return "IRM " + e.Exp.M.IRM.Address.Hex() + " (manifest)" })},
	{ID: "M-47", Role: RoleHub, Event: "GovSetInterestFee(uint16 newFee)", Sev: Page, Runbook: "R6", Eval: expect(func(e *Event) string { return fmt.Sprintf("interest fee %d bps (manifest)", e.hub().InterestFeeBps) })},
	{ID: "M-48", Role: RoleHub, Event: "GovSetFeeReceiver(address indexed newFeeReceiver)", Sev: Page, Runbook: "R6", Eval: expect(func(e *Event) string { return "fee receiver " + e.hub().FeeReceiver.Hex() + " (manifest)" })},
	{ID: "M-49", Role: RoleHub, Event: "GovSetConfigFlags(uint32 newConfigFlags)", Sev: Page, Runbook: "R6, R18", Eval: m49},
	{ID: "M-50", Role: RoleHub, Event: "GovSetMaxLiquidationDiscount(uint16 newDiscount)", Sev: Page, Runbook: "R6", Eval: expect(func(e *Event) string {
		return fmt.Sprintf("max liquidation discount %d bps (manifest)", e.hub().MaxLiqDiscount)
	})},
	{ID: "M-51", Role: RoleHub, Event: "GovSetLiquidationCoolOffTime(uint16 newCoolOffTime)", Sev: Alert, Runbook: "R6", Eval: expect(func(e *Event) string { return fmt.Sprintf("cool-off %d s (manifest)", e.hub().LiqCoolOffSec) })},
	{ID: "M-52", Role: RoleHub, Event: "GovSetGovernorAdmin(address indexed newGovernorAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: expect(func(e *Event) string { return "governor " + e.Exp.M.Roles.VaultGovernor.Hex() + " (manifest)" })},
	{ID: "M-52", Role: RoleEscrow, Event: "GovSetGovernorAdmin(address indexed newGovernorAdmin)", Sev: AutoFreeze, Trigger: F2, Runbook: "R6", Eval: expect(func(e *Event) string { return "governor " + e.Exp.M.Roles.VaultGovernor.Hex() + " (manifest)" })},

	{ID: "M-55", Role: RoleGovernor, Event: roleGranted, Sev: Page, Runbook: "R6, R21", Expected: noIntent},
	{ID: "M-55", Role: RoleGovernor, Event: roleRevoked, Sev: Page, Runbook: "R6, R21", Eval: revoked},

	{ID: "M-60", Role: RoleP1, Event: "HubPaused(address indexed hub,uint40 until)", Sev: Page, Runbook: "R15", Eval: func(e *Event) (Verdict, bool) {
		return Verdict{Sev: Page, Target: e.addr("hub"), Expected: "a pause only by a freeze key with an open incident (logged)"}, true
	}},
	{ID: "M-61", Role: RoleP1, Event: "HubUnpaused(address indexed hub)", Sev: Page, Runbook: "R15, R3", Eval: func(e *Event) (Verdict, bool) {
		return Verdict{Sev: Page, Target: e.addr("hub"), Reason: "closes the freeze renewals for this hub"}, true
	}},
	{ID: "M-62", Role: RoleP1, Event: "HubSet(address indexed hub,uint128 limit,uint32 window,uint16 feeBps,address feeReceiver,uint8 flash)", Sev: Page, Runbook: "R6, R15", Eval: m62},
	{ID: "M-63", Role: RoleP1, Event: "DebtCapSet(address indexed hub,uint256 cap)", Sev: Page, Runbook: "R6", Expected: "debtCap 0 (Monitor.md 2.4)"},
	{ID: "M-64", Role: RoleP1, Event: "Denied(address indexed account)", Sev: Page, Runbook: "R21", Expected: "no denylist use (denylister unassigned at launch)"},
	{ID: "M-65", Role: RoleP1, Event: "Undenied(address indexed account)", Sev: Page, Runbook: "R6"},
	{ID: "M-66", Role: RoleP1, Event: roleGranted, Sev: Page, Runbook: "R6, R21", Expected: noIntent},
	{ID: "M-66", Role: RoleP1, Event: roleRevoked, Sev: Page, Runbook: "R6, R21", Eval: revoked},
	{ID: "M-67", Role: RoleP1, Event: "BorrowsCounted(address indexed hub,uint256 net,uint256 used)", Sev: Alert, Runbook: "R15", Eval: m67},

	{ID: "M-75", Role: RoleSafe, Event: "AddedOwner(address owner)", Sev: Page, Runbook: "R5, R6", Expected: noIntent},
	{ID: "M-75", Role: RoleSafe, Event: "RemovedOwner(address owner)", Sev: Page, Runbook: "R5, R6", Expected: noIntent},
	{ID: "M-75", Role: RoleSafe, Event: "ChangedThreshold(uint256 threshold)", Sev: Page, Runbook: "R5, R6", Expected: noIntent},
	{ID: "M-76", Role: RoleSafe, Event: "EnabledModule(address module)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5, R6", Eval: critical},
	{ID: "M-76", Role: RoleSafe, Event: "ChangedGuard(address guard)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5, R6", Eval: critical},
	{ID: "M-77", Role: RoleSafe, Event: "ChangedFallbackHandler(address handler)", Sev: Page, Runbook: "R5, R6", Expected: noIntent},
	{ID: "M-77", Role: RoleSafe, Event: "DisabledModule(address module)", Sev: Page, Runbook: "R5, R6", Expected: noIntent},
	{ID: "M-78", Role: RoleSafe, Event: "ExecutionSuccess(bytes32 txHash,uint256 payment)", Sev: Page, Runbook: "R5, R6", Expected: "a registered Safe transaction hash (no registry: every execution is unregistered)"},
	{ID: "M-80", Role: RoleSafe, Event: "ExecutionFromModuleSuccess(address indexed module)", Sev: AutoFreeze, Trigger: F2, Runbook: "R5, R6", Eval: critical},

	{ID: "M-85", Role: RoleUSDC, Event: "Blacklisted(address indexed account)", Sev: Page, Runbook: "R6", Eval: poppieArg("account")},

	{ID: "M-90", Role: RoleToken, Event: "Delisted()", Sev: Page, Runbook: "R8, R9"},
	{ID: "M-91", Role: RoleToken, Event: "Relisted()", Sev: Page, Runbook: "R8"},
	{ID: "M-92", Role: RoleBeacon, Event: "Upgraded(address indexed implementation)", Sev: AutoFreeze, Trigger: F2, Runbook: "R8", Eval: expect(func(e *Event) string {
		return "implementation " + e.Exp.Profile.Reality.Implementation.Hex() + " (keeper profile; no pre-registration)"
	})},
	{ID: "M-93", Role: RoleToken, Event: "CorporateActionOracleSet(address indexed oldOracle,address indexed newOracle)", Sev: Page, Runbook: "R8", Eval: expect(func(e *Event) string { return "registry " + e.Exp.Profile.Reality.Registry.Hex() + " (keeper profile)" })},
	{ID: "M-94", Role: RoleRegistry, Event: "ExpirationDurationUpdated(uint256 before,uint256 after)", Sev: Page, Runbook: "R10", Eval: expect(func(e *Event) string {
		return "execution window " + e.Exp.Profile.Reality.ExecutionWindow.String() + " after (keeper profile)"
	})},
	{ID: "M-95", Role: RoleRegistry, Event: actionUpdated, Sev: Page, Runbook: "R10", Eval: m95},
	{ID: "M-98", Role: RoleRegistry, Event: actionExecuted, Sev: Alert, Runbook: "R10", Eval: m98},
	{ID: "M-97", Role: RoleRegistry, Event: actionExecuted, Sev: Page, Runbook: "R10", Eval: listedToken("token", "an executed action matching a reviewed calendar entry (no calendar in the monitor: the keeper checks it)")},
	{ID: "M-97", Role: RoleToken, Event: "UIMultiplierUpdated(uint256 oldValue,uint256 newValue,uint256 timestamp)", Sev: Page, Runbook: "R10", Eval: m97ui},
	{ID: "M-99", Role: RoleToken, Event: "Paused(address account)", Sev: Page, Runbook: "R20"},
	{ID: "M-100", Role: RoleToken, Event: "AccountFrozen(address indexed account)", Sev: Page, Runbook: "R20", Eval: poppieArg("account")},
}

const (
	ltvEvent       = "GovSetLTV(address indexed collateral,uint16 borrowLTV,uint16 liquidationLTV,uint16 initialLiquidationLTV,uint48 targetTimestamp,uint32 rampDuration)"
	capsEvent      = "GovSetCaps(uint16 newSupplyCap,uint16 newBorrowCap)"
	roleGranted    = "RoleGranted(bytes32 indexed role,address indexed account,address indexed sender)"
	roleRevoked    = "RoleRevoked(bytes32 indexed role,address indexed account,address indexed sender)"
	actionUpdated  = "ActionUpdated(bytes32 indexed id,address indexed token,bytes32 ticker,uint256 date,bytes32 category,string report,uint8 actionType,uint8 status,bytes payload)"
	actionExecuted = "ActionExecuted(bytes32 indexed id,address indexed token,bytes32 ticker,uint256 date,bytes32 category,string report,uint8 actionType,uint8 status,bytes payload)"
)

// NotBuilt are the catalogue rows this watcher does not implement, with why
// (reported by `monitor status` and /status).
var NotBuilt = []struct{ ID, Reason string }{
	{"M-2", "needs a price intent registry; without one every AdminPriceForced is M-1 or M-3"},
	{"M-15", "needs the market reference (keeper gate code and vendors): POP-127/POP-119"},
	{"M-16", "needs a failed-transaction watch: POP-119"},
	{"M-18", "needs the market reference"},
	{"M-20", "keeper log codes are the keeper's own pages (Keeper.md 3)"},
	{"M-21", "keeper halt latch: the keeper pages halt_tripped and halted"},
	{"M-25", "needs the keeper's send log"},
	{"M-26", "keeper log codes"},
	{"M-27", "keeper log codes (log only)"},
	{"M-53", "no governor timelock at launch (D12)"},
	{"M-57", "no cap steward configured: steward use pages as M-45"},
	{"M-70..M-74", "reserved: no Euler Earn vault"},
	{"M-79", "needs the Safe transaction service: POP-119"},
	{"M-81", "GCP audit logs: separate log-based policies"},
	{"M-84", "USDC depeg: needs the Chainlink USDC/USD address (POP-119)"},
	{"M-88", "external dead-man service: the watcher only sends its heartbeat"},
	{"M-96", "needs the registry action book (the keeper pages registry_duplicate_open, registry_action_unexecuted)"},
	{"M-101..M-104", "Reality public API and payout float: risk runner"},
	{"M-110..M-124", "risk metrics R1-R10 and positions: risk runner"},
}

// calls names the transaction selectors of Monitor.md 4 (for the page's decoded call).
var calls = map[string]string{
	"0x870cb18a": "adminSetPrice", "0x6cc4958c": "setAssetThresholds", "0x56447ce8": "setMaxPriceAge",
	"0xec9ed2c9": "setAssetMaxPriceAge", "0x269df179": "setAnchorWindow", "0x748747e6": "setKeeper",
	"0x75829def": "transferAdmin", "0x0e18b681": "acceptAdmin", "0x47d01058": "configureAssets", "0x9182dc57": "pauseAssets",
	"0x18e0ee37": "registerBase", "0x055d4962": "unregisterBase", "0x06c570c1": "govSetConfig", "0xd6c02926": "govSetResolvedVault",
	"0xd1a3a308": "setHookConfig", "0xd87f780f": "setCaps", "0x82203684": "pause", "0x57b001f9": "unpause", "0x1954a5cc": "setHub",
	"0xc23a601c": "delist", "0x6cb3dc90": "relist", "0x3659cfe6": "upgradeTo", "0x79c36a7f": "setActionOracle",
	"0x93898659": "setExpirationDuration", "0x536d2277": "freezeAccount", "0x8456cb59": "pause",
}

// Event is one watched log, decoded.
type Event struct {
	Log   types.Log
	Role  Role
	Label string
	Name  string
	Args  []Arg
	Err   error // undecodable: the first row for the topic applies as is
	Exp   *Expect
	tx    []types.Log // watched logs of the same transaction
	ctx   context.Context
	d     *Decoder
}

// Arg is one decoded event argument.
type Arg struct {
	Name  string
	Value any
}

func (e *Event) arg(n string) any {
	for _, a := range e.Args {
		if a.Name == n {
			return a.Value
		}
	}
	panic("monitor: no argument " + n + " in " + e.Name)
}

func (e *Event) addr(n string) common.Address { return e.arg(n).(common.Address) }

func (e *Event) b32(n string) common.Hash { return common.Hash(e.arg(n).([32]byte)) }

// u is a numeric argument, saturated to uint64.
func (e *Event) u(n string) uint64 {
	switch v := e.arg(n).(type) {
	case uint8:
		return uint64(v)
	case uint16:
		return uint64(v)
	case uint32:
		return uint64(v)
	case uint64:
		return v
	case *big.Int:
		if v.IsUint64() {
			return v.Uint64()
		}
		return ^uint64(0)
	}
	panic("monitor: argument " + n + " is not numeric")
}

func (e *Event) hub() Hub { return e.Exp.hubOf[e.Log.Address] }

func (e *Event) time() time.Time { return time.Unix(int64(e.Log.BlockTimestamp), 0).UTC() }

// Decoder classifies watched logs.
type Decoder struct {
	Exp *Expect
	// Paused reads getAssetConfig(asset).paused at a block (M-1 vs M-3). A
	// failed read counts as unpaused (fail closed).
	Paused func(ctx context.Context, asset common.Address, block common.Hash) (bool, error)
	// Actions are the registry action digests seen (M-95), owned by the state.
	Actions map[common.Hash]common.Hash
	rows    map[key][]*parsed
}

type key struct {
	role  Role
	topic common.Hash
}

type parsed struct {
	*Row
	name  string
	topic common.Hash
	args  abi.Arguments
}

// NewDecoder parses the catalogue.
func NewDecoder(exp *Expect) *Decoder {
	d := &Decoder{Exp: exp, Actions: map[common.Hash]common.Hash{}, rows: map[key][]*parsed{}}
	for i := range Catalogue {
		p := parse(&Catalogue[i])
		d.rows[key{p.Role, p.topic}] = append(d.rows[key{p.Role, p.topic}], p)
	}
	return d
}

// Topics are every watched topic0.
func (d *Decoder) Topics() []common.Hash {
	seen := map[common.Hash]bool{}
	var out []common.Hash
	for k := range d.rows {
		if !seen[k.topic] {
			seen[k.topic] = true
			out = append(out, k.topic)
		}
	}
	return out
}

// Topic0 is keccak256 of the canonical form of a catalogue signature.
func Topic0(sig string) common.Hash { return parse(&Row{Event: sig}).topic }

func parse(r *Row) *parsed {
	open := strings.IndexByte(r.Event, '(')
	p := &parsed{Row: r, name: r.Event[:open]}
	var types []string
	if body := r.Event[open+1 : len(r.Event)-1]; body != "" {
		for _, f := range strings.Split(body, ",") {
			parts := strings.Fields(f)
			t, err := abi.NewType(parts[0], "", nil)
			if err != nil {
				panic(fmt.Sprintf("monitor: catalogue %s: %v", r.Event, err))
			}
			p.args = append(p.args, abi.Argument{Name: parts[len(parts)-1], Type: t})
			types = append(types, parts[0])
		}
	}
	p.topic = crypto.Keccak256Hash([]byte(p.name + "(" + strings.Join(types, ",") + ")"))
	return p
}

// decode decodes l. The first len(topics)-1 arguments come from the topics,
// the rest from the data: indexed arguments come first in every catalogue
// event, and Safe versions differ only in which of them are indexed.
func (p *parsed) decode(l types.Log) ([]Arg, error) {
	n := len(l.Topics) - 1
	if n > len(p.args) {
		return nil, fmt.Errorf("%s: %d topics for %d arguments", p.name, len(l.Topics), len(p.args))
	}
	var out []Arg
	for i, a := range p.args[:n] {
		v, err := abi.Arguments{{Type: a.Type}}.Unpack(l.Topics[i+1].Bytes())
		if err != nil {
			return nil, fmt.Errorf("%s: topic %s: %w", p.name, a.Name, err)
		}
		out = append(out, Arg{a.Name, v[0]})
	}
	vals, err := p.args[n:].Unpack(l.Data)
	if err != nil {
		return nil, fmt.Errorf("%s: data: %w", p.name, err)
	}
	for i, a := range p.args[n:] {
		out = append(out, Arg{a.Name, vals[i]})
	}
	return out, nil
}

// Batch classifies the logs of one follower batch: a finding per log from
// a watched address with a watched topic (ID "" when no row applies, at
// log severity). Logs are grouped by transaction for rows that need it.
func (d *Decoder) Batch(ctx context.Context, logs []types.Log) []Finding {
	byTx := map[common.Hash][]types.Log{}
	for _, l := range logs {
		byTx[l.TxHash] = append(byTx[l.TxHash], l)
	}
	var out []Finding
	for _, l := range logs {
		if f, ok := d.Decode(ctx, l, byTx[l.TxHash]); ok {
			out = append(out, f)
		}
	}
	return out
}

// Decode classifies one log; tx are the watched logs of its transaction.
func (d *Decoder) Decode(ctx context.Context, l types.Log, tx []types.Log) (Finding, bool) {
	role := d.Exp.RoleOf(l.Address)
	if role == "" || len(l.Topics) == 0 || l.Removed {
		return Finding{}, false
	}
	rows := d.rows[key{role, l.Topics[0]}]
	if len(rows) == 0 {
		return Finding{}, false
	}
	e := &Event{Log: l, Role: role, Label: d.Exp.Label(l.Address), Name: rows[0].name, Exp: d.Exp, tx: tx, ctx: ctx, d: d}
	e.Args, e.Err = rows[0].decode(l)
	f := Finding{Contract: l.Address, Label: e.Label, Event: e.Name, Args: fmtArgs(e.Args), Tx: l.TxHash, LogIndex: l.Index,
		Block: l.BlockNumber, BlockTime: e.time(), Sev: Log}
	if e.Err != nil {
		r := rows[0]
		f.ID, f.Sev, f.Trigger, f.Runbook, f.Expected = r.ID, max(r.Sev, Page), r.Trigger, r.Runbook, r.Expected
		f.Reason = "undecodable, treated at the row's highest severity: " + e.Err.Error()
		return f, true
	}
	for _, r := range rows {
		v, ok := Verdict{Sev: r.Sev, Trigger: r.Trigger, Expected: r.Expected}, true
		if r.Eval != nil {
			v, ok = r.Eval(e)
		}
		if ok {
			f.ID, f.Sev, f.Trigger, f.Expected, f.Reason, f.Runbook, f.Target = r.ID, v.Sev, v.Trigger, v.Expected, v.Reason, r.Runbook, v.Target
			return f, true
		}
	}
	f.Reason = "matches the expected state: no row applies"
	return f, true
}

func fmtArgs(args []Arg) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		v := a.Value
		switch x := v.(type) {
		case [32]byte:
			v = common.Hash(x).Hex()
		case []byte:
			v = fmt.Sprintf("0x%x", x)
		case common.Address:
			v = x.Hex()
		case []common.Address:
			v = fmt.Sprintf("%d addresses", len(x))
		}
		fmt.Fprintf(&b, "%s=%v", a.Name, v)
	}
	return b.String()
}

// Row predicates (Monitor.md 4, "state-dependent severity").

func expect(f func(*Event) string) func(*Event) (Verdict, bool) {
	return func(e *Event) (Verdict, bool) {
		r := e.row()
		return Verdict{Sev: r.Sev, Trigger: r.Trigger, Expected: f(e)}, true
	}
}

// row is the first row for the event's role and topic (the headline row).
func (e *Event) row() *parsed { return e.d.rows[key{e.Role, e.Log.Topics[0]}][0] }

func m1(e *Event) (Verdict, bool) {
	v := Verdict{Sev: AutoFreeze, Trigger: F1Fallback, Target: e.addr("asset"), Expected: "no forced price (no intent registry); the keeper pauses the asset in-process (F1)"}
	if e.d.Paused == nil {
		v.Reason = "paused state not read: assumed unpaused"
		return v, true
	}
	paused, err := e.d.Paused(e.ctx, e.addr("asset"), e.Log.BlockHash)
	if err != nil {
		v.Reason = "paused read failed, assumed unpaused: " + err.Error()
		return v, true
	}
	return v, !paused
}

func bandText(b Band, ok bool) string {
	if !ok {
		return "asset not listed in the manifest"
	}
	return fmt.Sprintf("breaker <= %d bps, cumulative cap <= %d bps (band)", b.BreakerBps, b.CumCapBps)
}

func m4(e *Event) (Verdict, bool) {
	b, ok := e.Exp.Band(e.addr("asset"))
	br, cp := e.u("breakerBps"), e.u("cumCapBps")
	loose := !ok || br == 0 || br > b.BreakerBps || cp > b.CumCapBps
	return Verdict{Sev: AutoFreeze, Trigger: F2, Expected: bandText(b, ok), Reason: "thresholds loosened"}, loose
}

func m6(e *Event) (Verdict, bool) {
	v := Verdict{Sev: Alert, Expected: fmt.Sprintf("maxPriceAge %d (manifest)", e.Exp.M.Oracle.MaxPriceAge), Reason: "lowered"}
	if n := e.u("newValue"); n == 0 || n > e.u("oldValue") {
		v.Sev, v.Trigger, v.Reason = AutoFreeze, F2, "raised or set to 0 (staleness check off)"
	}
	return v, true
}

func m7(e *Event) (Verdict, bool) {
	g := e.Exp.M.Oracle.MaxPriceAge
	eff := func(v uint64) uint64 {
		if v == 0 {
			return g
		}
		return v
	}
	o, n := eff(e.u("oldValue")), eff(e.u("newValue"))
	v := Verdict{Sev: Alert, Expected: fmt.Sprintf("no per-asset override (global %d, manifest)", g), Reason: fmt.Sprintf("effective age %d -> %d (tighter or equal)", o, n)}
	if n == 0 || n > o {
		v.Sev, v.Trigger, v.Reason = AutoFreeze, F2, fmt.Sprintf("effective age %d -> %d (longer)", o, n)
	}
	return v, true
}

func m8(e *Event) (Verdict, bool) {
	v := Verdict{Sev: Page, Expected: fmt.Sprintf("anchorWindow %d (manifest)", e.Exp.M.Oracle.AnchorWindow)}
	if n := e.u("newValue"); n != 0 && n < e.u("oldValue") {
		v.Sev, v.Trigger, v.Reason = AutoFreeze, F2, "shortened: the cumulative cap resets more often"
	}
	return v, true
}

func m12(e *Event) (Verdict, bool) {
	b, ok := e.Exp.Band(e.addr("asset"))
	br, cp := e.u("breakerBps"), e.u("cumCapBps")
	v := Verdict{Sev: Alert, Expected: bandText(b, ok)}
	if !ok || br == 0 || br > b.BreakerBps || cp > b.CumCapBps {
		v.Sev, v.Reason = Page, "not an expected listing, or thresholds above the band"
	}
	return v, true
}

func m33(e *Event) (Verdict, bool) {
	m := e.Exp.M
	a0, a1, o := e.addr("asset0"), e.addr("asset1"), e.addr("oracle")
	usdc := (a0 == m.External.USDC && a1 == m.External.USD) || (a1 == m.External.USDC && a0 == m.External.USD)
	v := Verdict{Sev: AutoFreeze, Trigger: F2, Expected: "route to the adapter " + m.Oracle.Adapter.Hex() + " (USDC/USD: " + m.USDCUSDOracle.Hex() + ")"}
	if !(o == m.Oracle.Adapter && !usdc) && !(usdc && o == m.USDCUSDOracle) {
		v.Reason = "invariant violation: route not to the Poppie adapter"
	}
	return v, true
}

func m34(e *Event) (Verdict, bool) {
	c, ok := e.Exp.coll[e.addr("vault")]
	v := Verdict{Sev: AutoFreeze, Trigger: F2, Expected: "a listed escrow resolving to its asset"}
	if !ok || c.Escrow != e.addr("vault") || c.Asset != e.addr("asset") {
		v.Reason = "invariant violation: not a listed escrow of that asset"
	}
	return v, true
}

func m35(e *Event) (Verdict, bool) {
	if e.addr("fallbackOracle") == (common.Address{}) {
		return Verdict{Sev: Page, Expected: "fallback oracle zero"}, true
	}
	return Verdict{Sev: AutoFreeze, Trigger: F2, Expected: "fallback oracle zero"}, true
}

func m40(e *Event) (Verdict, bool) {
	h := e.hub()
	ok := e.addr("newHookTarget") == e.Exp.M.P1.Address && uint32(e.u("newHookedOps")) == h.HookOps
	return Verdict{Sev: AutoFreeze, Trigger: F2, Expected: fmt.Sprintf("hook P1 %s, ops %d (manifest)", e.Exp.M.P1.Address.Hex(), h.HookOps)}, !ok
}

func m41(e *Event) (Verdict, bool) {
	h := e.hub()
	var target common.Address
	if h.EscrowHook.Target != nil {
		target = *h.EscrowHook.Target
	}
	ok := e.addr("newHookTarget") == target && uint32(e.u("newHookedOps")) == h.EscrowHook.Ops
	return Verdict{Sev: Page, Expected: fmt.Sprintf("escrow hook (%s, %d)", target.Hex(), h.EscrowHook.Ops), Reason: "(0, 0) re-enables skim"}, !ok
}

func (e *Event) ltvBand() (Band, bool) {
	c, ok := e.Exp.coll[e.addr("collateral")]
	if !ok || c.Escrow != e.addr("collateral") {
		return Band{}, false
	}
	b, ok := e.Exp.M.Bands[c.Band]
	return b, ok
}

func m42(e *Event) (Verdict, bool) {
	b, ok := e.ltvBand()
	raise := !ok || e.u("borrowLTV") > b.BorrowLTV || e.u("liquidationLTV") > e.u("initialLiquidationLTV") || e.u("liquidationLTV") > b.LiqLTV
	exp := "collateral not in the manifest"
	if ok {
		exp = fmt.Sprintf("borrow LTV <= %d, liquidation LTV <= %d (band)", b.BorrowLTV, b.LiqLTV)
	}
	return Verdict{Sev: Page, Expected: exp, Reason: "LTV raised or collateral added"}, raise
}

func m43(e *Event) (Verdict, bool) {
	liq, init := e.u("liquidationLTV"), e.u("initialLiquidationLTV")
	fast := liq < init && (e.u("rampDuration") < ltvRampMin || init-liq > ltvCutMax)
	return Verdict{Sev: Page, Expected: "liquidation LTV cuts ramp over >= 72 h and <= 5 points", Reason: "liquidation LTV cut too fast or too deep"}, fast
}

func m49(e *Event) (Verdict, bool) {
	v := Verdict{Sev: Page, Expected: fmt.Sprintf("config flags %d (monitor config)", e.Exp.C.ConfigFlags)}
	if e.u("newConfigFlags")&1 == 0 && e.Exp.C.ConfigFlags&1 != 0 {
		v.Reason = "CFG_DONT_SOCIALIZE_DEBT cleared: loss sharing switched on"
	}
	return v, true
}

func m62(e *Event) (Verdict, bool) {
	h, ok := e.Exp.hubOf[e.addr("hub")]
	if !ok {
		return Verdict{Sev: Page, Expected: "a hub in the manifest"}, true
	}
	v := Verdict{Sev: Page, Expected: fmt.Sprintf("limit %d, window %d, fee %d, flash %d (manifest)", h.P1.LimitUSDC6, h.P1.WindowSec, h.P1.FeeBps, h.P1.Flash)}
	if e.u("flash") != 0 || e.u("limit") > h.P1.LimitUSDC6 {
		v.Reason = "limit raised or flash mode on"
	}
	return v, true
}

// m67 compares the window's running total (used; net is the batch's own
// borrow) with the manifest's limit. An unknown hub is logged only. Limit 0
// blocks all net borrowing (the contract reverts used > limit), so any use
// there means the manifest and the chain disagree.
func m67(e *Event) (Verdict, bool) {
	h, known := e.Exp.hubOf[e.addr("hub")]
	used, limit := e.arg("used").(*big.Int), new(big.Int).SetUint64(h.P1.LimitUSDC6)
	v := Verdict{Sev: Log, Expected: "hourly use below 80% of the limit"}
	switch {
	case !known || used.Sign() == 0:
	case limit.Sign() == 0:
		v.Sev, v.Reason = Alert, fmt.Sprintf("used %s above a zero manifest limit", used)
	case new(big.Int).Mul(used, big.NewInt(100)).Cmp(new(big.Int).Mul(limit, big.NewInt(80))) >= 0:
		v.Sev, v.Reason = Alert, fmt.Sprintf("used %s of %s", used, limit)
	}
	return v, true
}

func revoked(e *Event) (Verdict, bool) {
	v := Verdict{Sev: Page, Expected: noIntent}
	if e.Exp.FreezeKey(e.addr("account")) {
		v.Sev, v.Trigger, v.Reason = AutoFreeze, F2, "a freeze key's role revoked"
	}
	return v, true
}

func critical(e *Event) (Verdict, bool) {
	if e.Exp.CriticalSafe(e.Log.Address) {
		return Verdict{Sev: AutoFreeze, Trigger: F2, Expected: "no module or guard on the Oracle Safe or MS_OPS"}, true
	}
	return Verdict{Sev: Page, Expected: noIntent}, true
}

func poppieArg(n string) func(*Event) (Verdict, bool) {
	return func(e *Event) (Verdict, bool) {
		r := e.row()
		return Verdict{Sev: r.Sev, Expected: "no Poppie address named"}, e.Exp.Poppie(e.addr(n))
	}
}

func listedToken(n, expected string) func(*Event) (Verdict, bool) {
	return func(e *Event) (Verdict, bool) {
		return Verdict{Sev: Page, Expected: expected}, e.Exp.RoleOf(e.addr(n)) == RoleToken
	}
}

func m95(e *Event) (Verdict, bool) {
	if e.Exp.RoleOf(e.addr("token")) != RoleToken {
		return Verdict{}, false
	}
	id, digest := e.b32("id"), crypto.Keccak256Hash(e.Log.Data)
	prev, seen := e.d.Actions[id]
	e.d.Actions[id] = digest
	switch {
	case e.u("status") == statusInvalid:
		return Verdict{Sev: Alert, Expected: "action unchanged", Reason: "status Invalid: a cancellation"}, true
	case seen && prev != digest:
		return Verdict{Sev: Page, Expected: "action unchanged", Reason: "existing action re-emitted with a changed date, payload or status"}, true
	}
	return Verdict{}, false
}

func m98(e *Event) (Verdict, bool) {
	ts := e.Log.BlockTimestamp
	early := e.Exp.RoleOf(e.addr("token")) == RoleToken && ts != 0 && ts < e.u("date")
	return Verdict{Sev: Alert, Expected: "executed at or after the effective time", Reason: "executed before its effective time"}, early
}

func m97ui(e *Event) (Verdict, bool) {
	for _, l := range e.tx {
		if len(l.Topics) == 3 && l.Topics[0] == topicActionExecuted && l.Address == e.Exp.Profile.Reality.Registry &&
			common.BytesToAddress(l.Topics[2].Bytes()) == e.Log.Address {
			return Verdict{Sev: Log, Reason: "explained by the registry ActionExecuted in the same transaction"}, true
		}
	}
	return Verdict{Sev: Page, Expected: "a registry ActionExecuted in the same transaction", Reason: "multiplier changed with no executed action"}, true
}

var topicActionExecuted = Topic0(actionExecuted)
