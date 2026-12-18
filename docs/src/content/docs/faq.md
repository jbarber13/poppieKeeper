---
title: FAQ
description: Frequently asked questions about the Poppie oracle system
sidebar:
  order: 7
---

## What happens on Euler if an asset does not have an available price?

The Euler protocol requires a collateral price when a user is trying to borrow assets, withdraw collateral with an open loan, or liquidate a loan. The protocol is intentionally designed only to operate when a price is available. Users can increase their collateral at any time, and withdraw their collateral when they do not have an open loan.

## What happens in the event of a stock split?

Our monitoring infrastructure monitors Ondo and other data feeds to be alerted to stock split events days before they occur so we can stand ready to appropriately take action so the market can safely transition to the new Ondo share multiplier.

## What happens on weekends and holidays?

US stock markets are closed on weekends and federal holidays. During these periods, no new prices are available from Chainlink Data Streams, so the keeper intentionally does not push updates. The monitor reports this as expected behavior, not an error. Prices resume automatically when markets reopen.

## What happens if Chainlink returns a bad price?

Every price push must pass two on-chain safety checks before being accepted: a circuit breaker that rejects large single-step moves, and a cumulative deviation cap that rejects slow drift over time. If Chainlink Data Streams delivers a corrupted or stale price, these guards will reject it before it reaches the oracle.

## What happens if the keeper goes down?

On-chain prices become stale but remain readable. The monitor detects the staleness and alerts the team. Euler continues to function with the last known price until it exceeds the configured maximum price age, at which point the price becomes unavailable and Euler pauses operations for that asset. No user funds are at risk -- stale prices prevent new borrows and liquidations, they don't enable bad ones.

## What happens if the keeper's signing key is compromised?

The signing key lives in a hardware security module (HSM). The key material cannot be extracted -- even with full access to the cloud environment, an attacker can only request signatures, not take the key. If a compromise is suspected, the admin (a multisig in production) can immediately change the keeper address on the oracle contract, revoking the old key's authority.

## Can a single keeper push manipulate prices?

The circuit breaker limits how far any single push can move the price. The cumulative deviation cap limits how far prices can drift over a rolling window, even through many small pushes. Both thresholds are configured per asset and enforced on-chain by the contract itself -- the keeper cannot bypass them.

## How is the Ondo share multiplier sourced?

The share multiplier converts from real stock prices to tokenized share prices. It is sourced from the Ondo GM API as the primary source, with an on-chain fallback to the SyntheticSharesOracle contract. Both sources are verified to return identical values.

## What happens if an asset is halted on a traditional exchange?

The keeper monitors the Ondo GM API for halt status. If an asset is flagged as halted (e.g., due to a corporate action or exchange circuit breaker), the keeper pauses that asset on-chain. The asset is unpaused through the normal unpause flow once the halt is lifted and an admin sets a reference price.
