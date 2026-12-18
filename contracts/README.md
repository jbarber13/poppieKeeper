# Contract references

Reference copies of the contracts poppie interacts with. They are **not**
compiled by this repository; the canonical source lives in the contracts
repo. Kept here so the keeper's encoding/decoding logic can be audited
against the exact interface it targets.

## PoppieEulerOracle (interface poppie depends on)

Canonical source: poppieOracle `src/interfaces/IPoppieEulerOracle.sol`
(audited v1 oracle, also deployed on Arbitrum test instance C).

```solidity
struct AssetConfig {
    bool configured;
    bool paused;
    uint16 circuitBreakerThreshold;   // bps; 0 disables
    uint16 cumulativeDeviationCap;    // bps; 0 disables
    uint40 lastPriceTimestamp;        // unix seconds
    uint40 anchorTimestamp;           // unix seconds
    uint128 lastPrice;                // 18 decimals; 0 = unseeded or paused
    uint128 anchorPrice;              // cumulative-check reference
    uint40 maxPriceAge;               // 0 = inherit global; else per-asset override
}

function getPrice(address asset) external view returns (int256);
function getAssetConfig(address asset) external view returns (AssetConfig memory);
function keeperPushPrices(address[] calldata assets, uint128[] calldata prices) external; // onlyKeeper
function pauseAssets(address[] calldata assets) external;                                 // admin or keeper
function maxPriceAge() external view returns (uint256);
function anchorWindow() external view returns (uint256);
function keeper() external view returns (address);
```

Keeper-relevant semantics:

- `keeperPushPrices` requires every price `> 0`, every asset `configured`,
  not paused and seeded (`lastPrice != 0`), the move within
  `circuitBreakerThreshold` of `lastPrice`, and the cumulative move within
  `cumulativeDeviationCap` of the anchor (which rotates every `anchorWindow`).
- `pkg/oracle/preflight.go` and `CheckGuardsAt` mirror these checks locally so
  the keeper skips assets that would revert instead of wasting gas.
- `pkg/oracle/calls.go` `decodeAssetState` depends on the `AssetConfig`
  field order above. It decodes the first 8 words and ignores the per-asset
  `maxPriceAge` (word 9). If the struct layout changes, update both.

## Ondo SyntheticSharesOracle (read-only)

```solidity
function getSValue(bytes32 assetId) external view returns (uint256); // 18 decimals
```

Used by `pkg/multiplier` to fetch the shares-per-token multiplier for GM
tokens.
