---
title: Architecture
description: System design, data flow, and security model
sidebar:
  order: 1
---

## Overview

Poppie is a price oracle system. It takes market prices from external sources and delivers them to a smart contract on the BSC blockchain, where they are consumed by the [Euler](https://euler.finance) lending protocol.

### Moving parts

There are five components:

- **Price sources** -- [Chainlink Data Streams](https://data.chain.link) (a decentralized price feed) and [Ondo](https://ondo.finance) (a fund share price API) provide the raw market data.
- **[Keeper](/keeper/)** -- Our software, running as a scheduled job in Google Cloud. It fetches prices, applies adjustments, runs safety checks, and submits the final prices to the blockchain.
- **[Oracle contract](/contracts/)** -- A smart contract on BSC that stores the prices. The Euler lending protocol reads from this contract to make its decisions.
- **Monitor** -- A separate scheduled job that watches the system's health: Are prices fresh? Is the keeper running? Is the wallet funded? Has anything unexpected happened on-chain?
- **[Alert relay](/alerting/)** -- A small service that forwards alerts from Google Cloud Monitoring to the team so the team is notified immediately.

### How data flows

Market prices flow from Chainlink Data Streams and Ondo (external price sources) through the keeper (our software running in Google Cloud) to the oracle contract on BSC (the blockchain). On a regular interval, the keeper wakes up, fetches the latest prices, checks them for anything suspicious, and writes the good ones to the contract. A separate monitor runs on the same schedule, inspects the state of everything, and alerts the team on the alerting platform if anything looks wrong.

### Safety layers

The system has multiple safety nets:

- **Price sanity checks** -- Before any price is written, the keeper checks that it has not moved suspiciously far from the last known value. If a single price jumps more than a configured threshold (for example, 10%), the push is rejected. There is also a rolling cap that prevents many small moves from accumulating into a dangerously large total deviation.
- **Hardware-secured signing key** -- The private key used to authorize blockchain transactions lives inside a hardware security module in Google Cloud. It can never be extracted, copied, or viewed by anyone, including our team. Every signing operation requires authenticated access.
- **Automatic shutdown** -- If the keeper fails repeatedly (for example, transactions keep reverting on-chain), it trips a kill switch and stops running entirely. A human must investigate and manually clear the switch before the system resumes.
- **Access control** -- All sensitive values (API keys, RPC URLs) are stored in Google Cloud Secret Manager rather than committed to code. Contract admin operations require explicit confirmation before taking effect.

---

## Technical Details

### Data flow diagram

```
Chainlink Data Streams --> [Push Keeper] --> PoppieEulerOracle (BSC)
                      |                    |
                 Ondo GM API          PoppieEulerAdapter
                      |                    |
                 GCP KMS HSM          Euler Protocol
```

### Push pipeline (step by step)

1. Cloud Scheduler triggers a Cloud Run Job on a regular interval.
2. Push keeper starts and acquires a run lock (prevents overlapping executions).
3. Checks the [halt latch](/keeper/) (GCS-backed kill switch). If tripped, the keeper refuses to run.
4. Fetches latest prices from Chainlink Data Streams for all assets.
5. Selects the best [trading session](/assets-sessions/) per asset (`reg > pre > post > overnight`) based on which Chainlink feed has a fresh price.
6. Reads on-chain asset state: last pushed price, timestamps, and deviation thresholds.
7. For each asset: fetches the Ondo shares multiplier (API call with on-chain SSO fallback), then computes final price as `chainlink_price * multiplier`.
8. Runs preflight checks:
   - **Circuit breaker**: rejects single-push deviations beyond a configured threshold (e.g., 10%).
   - **Cumulative deviation cap**: rejects pushes that would exceed the rolling total deviation from an anchor price.
9. Assets passing all checks are batched into a single [`pushPrices`](https://github.com/gfx-labs/poppie-oracle) transaction.
10. Transaction is signed via [GCP KMS](https://cloud.google.com/kms) HSM (hardware security module -- the private key never leaves the hardware).
11. Transaction is submitted to BSC and the keeper waits for confirmation.
12. On failure, the keeper increments a failure streak counter. After N consecutive failures, the halt latch trips, killing all future runs until a human clears it.

### Monitor pipeline

1. Cloud Scheduler triggers the monitor Cloud Run Job on the same interval.
2. The monitor runs check groups in sequence:
   - **Halt check**: is the halt latch tripped?
   - **Asset checks**: for each asset, checks price staleness (session-aware -- off-hours staleness produces a WARNING, live-session staleness produces an ERROR) and guard proximity (how close the current price is to the circuit breaker threshold).
   - **Balance check**: keeper wallet BNB balance against warn and min thresholds.
   - **On-chain events**: scans for security-relevant contract events (admin transfer, keeper change, pause, etc.) using a GCS-backed cursor for deduplication.
3. Findings are logged as structured JSON. GCP log-based alerting fires on `severity=ERROR`.
4. The [alert relay](/alerting/) service forwards GCP Monitoring notifications to the alerting platform.

### Security model

- **KMS HSM**: The keeper private key lives in [GCP Cloud KMS](https://cloud.google.com/kms) with HSM protection level. Key material never leaves the hardware module. Sign operations require IAM authentication.
- **Halt latch**: GCS-backed kill switch. Trips on consecutive push failures or on-chain reverts. Requires manual human intervention to clear.
- **Run lock**: Prevents overlapping push executions. Cloud Scheduler could fire while a previous run is still in progress.
- **Circuit breaker**: Per-push maximum price deviation (e.g., 10%). Rejects suspiciously large price moves in a single push.
- **Cumulative deviation cap**: Rolling window maximum total deviation from an anchor price. Prevents slow drift attacks where individually small moves accumulate into a large deviation.
- **Per-asset pause**: Admin or keeper can pause individual assets. Pausing nulls all price state on-chain. The admin must set a reference price before the keeper can auto-unpause.
- **Secret Manager**: All sensitive values (API keys, RPC URLs) are stored in GCP Secret Manager. They are never committed to code or passed as plain environment variables.


