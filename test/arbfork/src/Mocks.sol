// SPDX-License-Identifier: MIT
pragma solidity 0.8.24;

/// Stand-in for Chainlink's L2 sequencer uptime feed.
contract MockSequencerFeed {
    int256 public answer;     // 0 = up, 1 = down
    uint256 public startedAt; // when the status last changed

    function set(int256 a, uint256 s) external {
        answer = a;
        startedAt = s;
    }

    function latestRoundData() external view returns (uint80, int256, uint256, uint256, uint80) {
        return (1, answer, startedAt, block.timestamp, 1);
    }
}
