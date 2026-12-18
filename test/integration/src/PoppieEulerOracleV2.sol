// SPDX-License-Identifier: MIT
pragma solidity 0.8.24;

import {IPoppieEulerOracleV2} from "./IPoppieEulerOracleV2.sol";

/// @title PoppieEulerOracleV2
/// @notice Singleton that stores validated prices for all Ondo assets at
///         18-decimal precision for Euler's amount-based IPriceOracle interface,
///         read by PoppieEulerAdapter via `getPrice`.
///
/// @dev    Reference copy for integration testing; canonical source lives in
///         the contracts repo.
contract PoppieEulerOracleV2 is IPoppieEulerOracleV2 {
    // --- State ---

    mapping(address => AssetConfig) internal _assetConfigs;

    address public override admin;
    address public override keeper;

    /// @notice Maximum age (seconds) of a stored price before `getPrice` reverts.
    uint256 public override maxPriceAge;

    // --- Modifiers ---

    modifier onlyAdmin() {
        require(msg.sender == admin, "PoppieEulerOracle: only admin");
        _;
    }

    modifier onlyKeeper() {
        require(msg.sender == keeper, "PoppieEulerOracle: only keeper");
        _;
    }

    // --- Constructor ---

    constructor(address _admin, address _keeper, uint256 _maxPriceAge) {
        require(_admin != address(0), "PoppieEulerOracle: zero admin");
        require(_keeper != address(0), "PoppieEulerOracle: zero keeper");

        admin = _admin;
        keeper = _keeper;
        maxPriceAge = _maxPriceAge; // intended: 3600 (1 hour)

        emit OracleDeployed(_admin, _keeper, _maxPriceAge);
    }

    // --- View Functions ---

    function getPrice(address asset) external view override returns (int256) {
        AssetConfig storage config = _assetConfigs[asset];
        int256 price = config.lastPrice;
        require(price != 0, "PoppieEulerOracle: price not initialized");

        if (maxPriceAge != 0) {
            require(
                block.timestamp - config.lastPriceTimestamp <= maxPriceAge,
                "PoppieEulerOracle: stale price"
            );
        }

        return price;
    }

    function getAssetConfig(address asset) external view override returns (AssetConfig memory) {
        return _assetConfigs[asset];
    }

    // --- Keeper Functions ---

    function keeperPushPrices(
        address[] calldata assets,
        int256[] calldata prices
    ) external override onlyKeeper {
        require(assets.length == prices.length, "PoppieEulerOracle: length mismatch");

        for (uint256 i = 0; i < assets.length; i++) {
            require(prices[i] > 0, "PoppieEulerOracle: invalid price");
            require(
                _assetConfigs[assets[i]].configured,
                "PoppieEulerOracle: asset not configured"
            );

            // Circuit breaker: reject moves larger than the per-asset threshold
            int256 oldPrice = _assetConfigs[assets[i]].lastPrice;
            if (oldPrice != 0) {
                uint256 deviation = _absDiff(prices[i], oldPrice) * 10000 / _abs(oldPrice);
                uint256 threshold = _assetConfigs[assets[i]].circuitBreakerThreshold;
                if (threshold > 0) {
                    require(
                        deviation <= threshold,
                        "PoppieEulerOracle: circuit breaker triggered"
                    );
                }
            }

            int256 anchor = _assetConfigs[assets[i]].anchorPrice;
            uint256 cumulativeCap = _assetConfigs[assets[i]].cumulativeDeviationCap;
            if (anchor != 0 && cumulativeCap > 0) {
                uint256 cumulativeDeviation = _absDiff(prices[i], anchor) * 10000 / _abs(anchor);
                require(
                    cumulativeDeviation <= cumulativeCap,
                    "PoppieEulerOracle: cumulative deviation triggered"
                );
            }

            _assetConfigs[assets[i]].lastPrice = prices[i];
            _assetConfigs[assets[i]].lastPriceTimestamp = block.timestamp;
            if (_assetConfigs[assets[i]].anchorPrice == 0) {
                _assetConfigs[assets[i]].anchorPrice = prices[i];
                _assetConfigs[assets[i]].anchorTimestamp = block.timestamp;
            }
        }

        emit PricesRefreshed(assets);
    }

    // --- Admin Functions ---

    function configureAssets(
        address[] calldata assets,
        uint256[] calldata circuitBreakerThresholds
    ) external override onlyAdmin {
        require(
            assets.length == circuitBreakerThresholds.length,
            "PoppieEulerOracle: length mismatch"
        );

        for (uint256 i = 0; i < assets.length; i++) {
            require(
                !_assetConfigs[assets[i]].configured,
                "PoppieEulerOracle: asset already configured"
            );

            _assetConfigs[assets[i]] = AssetConfig({
                configured: true,
                circuitBreakerThreshold: circuitBreakerThresholds[i],
                cumulativeDeviationCap: 0,
                lastPrice: 0,
                lastPriceTimestamp: 0,
                anchorPrice: 0,
                anchorTimestamp: 0
            });

            emit AssetConfigured(assets[i]);
        }
    }

    function setCircuitBreakerThreshold(
        address asset,
        uint256 threshold
    ) external override onlyAdmin {
        _assetConfigs[asset].circuitBreakerThreshold = threshold;
        emit CircuitBreakerThresholdSet(asset, threshold);
    }

    function adminSetPrice(address asset, int256 price) external override onlyAdmin {
        _adminSetPrice(asset, price);
    }

    function adminSetPrices(
        address[] calldata assets,
        int256[] calldata prices
    ) external override onlyAdmin {
        require(assets.length == prices.length, "PoppieEulerOracle: length mismatch");
        for (uint256 i = 0; i < assets.length; i++) {
            _adminSetPrice(assets[i], prices[i]);
        }
    }

    function setMaxPriceAge(uint256 newMaxPriceAge) external override onlyAdmin {
        emit MaxPriceAgeUpdated(maxPriceAge, newMaxPriceAge);
        maxPriceAge = newMaxPriceAge;
    }

    function setKeeper(address newKeeper) external override onlyAdmin {
        require(newKeeper != address(0), "PoppieEulerOracle: zero keeper");
        emit KeeperUpdated(keeper, newKeeper);
        keeper = newKeeper;
    }

    function setAdmin(address newAdmin) external override onlyAdmin {
        require(newAdmin != address(0), "PoppieEulerOracle: zero admin");
        emit AdminUpdated(admin, newAdmin);
        admin = newAdmin;
    }

    // --- Internal ---

    function _adminSetPrice(address asset, int256 price) internal {
        require(price > 0, "PoppieEulerOracle: invalid price");
        require(
            _assetConfigs[asset].configured,
            "PoppieEulerOracle: asset not configured"
        );

        _assetConfigs[asset].lastPrice = price;
        _assetConfigs[asset].lastPriceTimestamp = block.timestamp;
        if (_assetConfigs[asset].anchorPrice == 0) {
            _assetConfigs[asset].anchorPrice = price;
            _assetConfigs[asset].anchorTimestamp = block.timestamp;
        }

        emit AdminPriceForced(asset, price);
    }

    function _abs(int256 x) internal pure returns (uint256) {
        return x >= 0 ? uint256(x) : uint256(-x);
    }

    function _absDiff(int256 a, int256 b) internal pure returns (uint256) {
        return a >= b ? uint256(a - b) : uint256(b - a);
    }
}
