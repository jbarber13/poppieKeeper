---
title: Smart Contracts
description: Oracle contract design, safety mechanisms, and event monitoring
sidebar:
  order: 2
---

## Overview

Two smart contracts on BSC store and serve prices. The Oracle stores the latest price for each supported tokenized stock. The Adapter translates those prices into the format that [Euler](https://euler.finance) (the lending protocol) expects.

### Safety

The contracts have built-in safety checks:

- **Single-update limit** -- If a price moves more than a set percentage in a single update, the contract rejects it. This prevents a compromised data source or bad feed from causing a sudden, large price jump.
- **Cumulative drift limit** -- If prices drift too far from a reference point over time, updates are blocked. The reference point resets automatically after a time window expires. This prevents slow-drip manipulation where many small moves accumulate into a large shift.
- **Per-asset pause** -- Individual assets can be paused instantly, nulling their price data. Unpausing requires an admin to set a known-good reference price before normal updates resume.
- **Price validation** -- Null prices are always rejected.

### Roles

**Admin** controls the system configuration: changing the keeper address, pausing or unpausing assets, setting safety thresholds, force-setting prices (for unpausing), and registering base tokens. In production, the admin will be a Safe multisig requiring multiple signers to approve any configuration change.

**[Keeper](/keeper/)** is the automated service that pushes price updates on-chain. The keeper can push prices (subject to all safety checks) and pause assets. The keeper address is backed by a hardware security module (GCP KMS HSM key).

---

## Design Overview

### Contract architecture

The system is two contracts that work together:

- [**PoppieEulerOracle**](https://github.com/gfx-labs/poppie-oracle/blob/main/src/PoppieEulerOracle.sol) is the core contract. It stores the latest price for each asset, accepts price pushes from the keeper, and enforces all safety guards (circuit breaker, cumulative deviation cap, pause logic). This is where all state lives.

- [**PoppieEulerAdapter**](https://github.com/gfx-labs/poppie-oracle/blob/main/src/PoppieEulerAdapter.sol) is a thin, read-only translator. It implements [Euler's](https://euler.finance) [ERC-7726](https://eips.ethereum.org/EIPS/eip-7726) interface so Euler vaults can query prices in the format they expect. The adapter reads from the oracle and handles decimal-scale conversion. It has no state of its own and enforces no rules -- all validation happens in the oracle.

### Storage design

Each asset's state is packed into two EVM storage slots. This keeps gas costs low since the keeper pushes prices for all supported assets in a single batch transaction.

The packed struct holds the current price, an anchor price (the reference point for cumulative deviation tracking), per-asset threshold parameters for the circuit breaker and cumulative cap, and timestamps for the last push and anchor reset. All of this fits into 2 slots by using appropriately sized integer types.

### Safety mechanisms

Two guards work together to reject bad price pushes:

- **Circuit breaker** -- Compares each incoming price against the most recent accepted price. If the single-step change exceeds the asset's configured threshold, the push is rejected outright. This catches sudden jumps from a compromised feed or bad data.

- **Cumulative deviation cap** -- Tracks how far the price has drifted from a periodically-reset anchor price. Even if every individual push is within the circuit breaker limit, the contract rejects updates that would move the price too far from the anchor. The anchor resets automatically after a configurable time window expires. This prevents slow-drip manipulation where many small moves accumulate into a large shift.

These two checks are complementary: the circuit breaker stops large single-step moves, and the cumulative cap stops series of small moves that add up. Both must pass for a price push to be accepted.

### Pause and unpause flow

Either the keeper or admin can pause individual assets instantly. Pausing nulls all stored price state for the asset, so any consumer reading a paused asset gets a null price (which Euler treats as unavailable).

Unpausing is a deliberate two-step process that requires both human and automated cooperation:

1. An admin sets a known-good reference price for the paused asset.
2. The next valid keeper push for that asset auto-unpauses it.

This design ensures an admin verifies the recovery price before the system goes live again, and that the keeper's normal safety checks validate the first post-pause price against that admin-set reference.

### Event monitoring

The oracle emits events for every security-relevant state change: admin transfers, keeper address changes, asset pauses and unpauses, threshold updates, and admin-forced price sets. The [keeper's monitoring system](/keeper/) watches these events to detect unexpected configuration changes and alert operators. This provides an audit trail and a real-time detection layer independent of the on-chain guards.

### Contract addresses (BSC Production)

| Contract | Address |
|---|---|
| PoppieEulerOracle | [`0xAE83F1A1Ea8a4e7CbcaC3551B88E22Baea25f26D`](https://bscscan.com/address/0xAE83F1A1Ea8a4e7CbcaC3551B88E22Baea25f26D) |
| PoppieEulerAdapter | [`0x92dad5eEE3245c2aD9766225Ff15beDf650646ea`](https://bscscan.com/address/0x92dad5eEE3245c2aD9766225Ff15beDf650646ea) |

### Source

[`github.com/gfx-labs/poppie-oracle`](https://github.com/gfx-labs/poppie-oracle)
