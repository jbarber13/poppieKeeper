// SPDX-License-Identifier: MIT
pragma solidity 0.8.24;

/// @notice Interface for PoppieEulerOracleV2, reconstructed from the
///         implementation for integration testing.
interface IPoppieEulerOracleV2 {
    struct AssetConfig {
        bool configured;
        uint256 circuitBreakerThreshold;
        uint256 cumulativeDeviationCap;
        int256 lastPrice;
        uint256 lastPriceTimestamp;
        int256 anchorPrice;
        uint256 anchorTimestamp;
    }

    event OracleDeployed(address admin, address keeper, uint256 maxPriceAge);
    event PricesRefreshed(address[] assets);
    event AssetConfigured(address asset);
    event CircuitBreakerThresholdSet(address asset, uint256 threshold);
    event AdminPriceForced(address asset, int256 price);
    event MaxPriceAgeUpdated(uint256 oldMaxPriceAge, uint256 newMaxPriceAge);
    event KeeperUpdated(address oldKeeper, address newKeeper);
    event AdminUpdated(address oldAdmin, address newAdmin);

    function admin() external view returns (address);
    function keeper() external view returns (address);
    function maxPriceAge() external view returns (uint256);

    function getPrice(address asset) external view returns (int256);
    function getAssetConfig(address asset) external view returns (AssetConfig memory);

    function keeperPushPrices(address[] calldata assets, int256[] calldata prices) external;

    function configureAssets(
        address[] calldata assets,
        uint256[] calldata circuitBreakerThresholds
    ) external;

    function setCircuitBreakerThreshold(address asset, uint256 threshold) external;
    function adminSetPrice(address asset, int256 price) external;
    function adminSetPrices(address[] calldata assets, int256[] calldata prices) external;
    function setMaxPriceAge(uint256 newMaxPriceAge) external;
    function setKeeper(address newKeeper) external;
    function setAdmin(address newAdmin) external;
}
