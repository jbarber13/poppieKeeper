// SPDX-License-Identifier: MIT
pragma solidity 0.8.24;

/// @notice Minimal Multicall3-compatible aggregate3 for local testing.
contract MiniMulticall3 {
    struct Call3 {
        address target;
        bool allowFailure;
        bytes callData;
    }

    struct Result {
        bool success;
        bytes returnData;
    }

    function aggregate3(Call3[] calldata calls) external payable returns (Result[] memory returnData) {
        returnData = new Result[](calls.length);
        for (uint256 i = 0; i < calls.length; i++) {
            (bool ok, bytes memory ret) = calls[i].target.call(calls[i].callData);
            require(ok || calls[i].allowFailure, "Multicall3: call failed");
            returnData[i] = Result(ok, ret);
        }
    }
}

/// @notice Mock of Ondo's SyntheticSharesOracle getSValue, keyed by token
///         address (matching the live BSC deployment).
contract MockSyntheticSharesOracle {
    mapping(address => uint256) public sValues;

    function setSValue(address asset, uint256 v) external {
        sValues[asset] = v;
    }

    function getSValue(address asset) external view returns (uint256) {
        return sValues[asset];
    }
}
