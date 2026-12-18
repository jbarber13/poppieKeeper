---
title: Keeper
description: Push pipeline, monitor checks, and safety mechanisms
sidebar:
  order: 3
---

## Overview

The keeper system keeps on-chain oracle prices in sync with real stock markets. It has two independent components -- the push keeper and the monitor -- plus a built-in safety shutoff.

### Push Keeper

On a regular interval, the keeper checks current stock prices, verifies they look reasonable, and updates the on-chain oracle. It's fully automated -- no human intervention needed during normal operation.

The keeper fetches prices from [Chainlink Data Streams](https://data.chain.link), applies any necessary adjustments for tokenized shares, simulates the transaction to make sure it won't be rejected by the contract's safety checks, and then submits a single batched transaction covering all assets. If an individual asset's price looks problematic (too stale, or would trip a circuit breaker), that asset is simply skipped while the rest proceed normally.

### Monitor

A separate watchdog runs on the same interval checking that everything is healthy: prices are fresh, the keeper has enough funds for transaction fees, safety margins aren't too tight, and no unexpected contract changes have occurred. Problems are reported to the [alerting platform](/alerting/).

The monitor is read-only -- it never pushes prices or modifies any state. It exists purely to give the team visibility into the system's health without relying on the keeper itself to self-report problems.

### Safety Shutoff

If the keeper fails multiple times in a row, it automatically stops itself. A team member must investigate and manually restart it. This prevents the system from repeatedly pushing bad data.

The shutoff is intentionally conservative. A single transient failure (network blip, RPC timeout) will not trigger it, but three consecutive failures will (`POPPIE_HALT_FAILURE_STREAK`, default 3). Recovery requires an explicit manual command, ensuring someone has looked at the problem before the keeper resumes.

### Trading Hours

Prices are only pushed when US stock markets are open (or during extended hours for major stocks). On weekends, the system intentionally does nothing -- this is normal, not an error.

The most liquid stocks (Tier A) have price feeds for pre-market, regular, post-market, and overnight sessions, so their prices update nearly around the clock on weekdays. Less liquid stocks (Tier B) only have regular-session feeds, so they update during standard market hours. From Friday evening through Sunday evening ET, no sessions are active and the keeper skips all assets.

---

## Design Overview

### Push Pipeline

The push keeper ([`cmd/push`](https://github.com/oku-trade/poppie/tree/main/cmd/push)) runs as a [Cloud Run Job](/infrastructure/) triggered on a regular interval by Cloud Scheduler. Each run flows through a series of gates before any prices reach the chain.

First, the keeper acquires a run lock and checks the halt latch -- if either blocks, the run exits immediately. This ensures only one instance runs at a time and that a previously tripped safety shutoff is respected.

With those gates passed, the keeper fetches the latest prices from [Chainlink Data Streams](https://data.chain.link) for every supported asset, selects the best trading session for each one, applies the Ondo multiplier to produce the final price, and runs a guard preflight that simulates the on-chain safety checks off-chain. Any asset that would fail -- stale price, tripped circuit breaker, cumulative cap violation -- is dropped from the batch. The remaining assets are submitted in a single `pushPrices` transaction, signed via KMS HSM.

If the transaction fails, the keeper increments a failure streak. Once that streak crosses a threshold, the halt latch trips and all future runs are blocked until a human intervenes.

### Session Selection

Each asset has [Chainlink feed IDs mapped per trading session](/assets-sessions/) -- regular, pre-market, post-market, and overnight. Not every asset has feeds for every session; more liquid assets cover all four, while less liquid assets only have regular-session feeds.

At push time, the keeper evaluates every session that has a configured feed for a given asset and picks whichever session published the most recent price. If the best available price is older than 10 minutes, the asset is skipped entirely -- the data is too stale to push. This means the keeper automatically adapts to market hours without needing an explicit schedule: when a session is active, fresh prices flow in; when it isn't, that session's prices age out and a different session takes over (or the asset is skipped if nothing is fresh).

See the [assets and sessions page](/assets-sessions/) for the full schedule and per-asset feed mappings.

### Price Calculation

The final on-chain price for each asset is:

```
final_price = chainlink_price * ondo_multiplier
```

The Ondo multiplier converts from real stock price to tokenized share price. It is sourced from the Ondo API, with an on-chain SyntheticSharesOracle (SSO) fallback if the API is unreachable. All arithmetic uses uint256 -- no floating point at any stage.

### Safety Mechanisms

**Halt latch.** A GCS-backed kill switch. When consecutive push failures cross a threshold, the latch trips and blocks all future runs. The design philosophy is simple: stop pushing rather than risk submitting bad data. Recovery requires a human to investigate and explicitly clear the latch, ensuring someone has looked at the problem before the keeper resumes.

**Run lock.** Prevents overlapping executions. Also GCS-backed, with a TTL so that a crashed job's lock auto-expires rather than blocking all subsequent runs indefinitely.

**Guard preflight.** Before submitting anything on-chain, the keeper simulates the oracle contract's circuit breaker and cumulative cap checks locally. Assets that would cause the transaction to revert are dropped from the batch. This saves gas and prevents a single problematic asset from blocking the rest.

### Monitor

The monitor ([`cmd/monitor`](https://github.com/oku-trade/poppie/tree/main/cmd/monitor)) runs as a separate Cloud Run Job on the same interval. It is strictly read-only -- it never pushes prices or modifies any state.

The monitor checks: whether the halt latch is tripped, whether on-chain prices are stale (session-aware, so expected staleness outside market hours is downgraded to a warning rather than an error), how close current price movements are to circuit breaker thresholds, whether the keeper wallet has enough funds for gas, and whether any security-relevant contract events have occurred since the last check (admin transfers, keeper changes, pauses, threshold changes). Event scanning uses a GCS cursor to deduplicate across runs.

All findings are emitted as structured logs. Errors flow through [log-based alerting](/alerting/) to reach the team.

### Ondo Halt Gate

Before each push, the keeper queries the [Ondo](https://ondo.finance) API to check whether any assets are halted -- for example, due to a corporate action or a circuit breaker on the traditional exchange. Any asset flagged as halted is paused on-chain, preventing stale or incorrect prices from being consumed by downstream contracts.

---

## v2 Keeper (Arbitrum, branch `v2`)

> Internal testing only: the v2 keeper is a reference implementation and runs the hosted test keeper for Arbitrum test instance C. It is not the production build; the production keeper is undecided.

The v2 keeper (`pkg/pushv2`) prices token issuers through self-contained modules (`pkg/issuers/<name>`); Arbitrum lists only Reality. It reads every multiplier at one pinned block, gates the stock price against second sources, then asks the name's issuer to gate the multiplier. Each issuer module implements one interface (`pkg/issuer/issuer.go`): a per-run read, and a per-name verdict that says whether a skip is planned and whether it pages. Details and status: `V2.md`.

| Issuer | Priced asset | Multiplier | Notice of changes |
| --- | --- | --- | --- |
| xStocks (Backed) | V2 wrapper | `convertToAssets(1e18)`, checked against Backed's API | On-chain schedule (`newMultiplierActivationTime`) |
| Reality (Bitget) | The rToken itself | `uiMultiplier()` | On-chain action registry (created ~3 days ahead) |

### Reality rules

Reality applies a split the moment its admin Safe executes the registry action, often hours before the equity market trades split-adjusted. The keeper holds the name rather than price across that gap (`pkg/issuers/reality/gate.go`).

| Situation | Keeper action |
| --- | --- |
| Split created, before its effective time | Push as usual: the multiplier and equity are read at one block and agree, and the pushed price stays correct per raw token when the split executes |
| Split past its effective time, not executed (up to 4 h) | Hold (`split_pending`), no page |
| Executed, matches the registry ratio and a calendar split, equity still pre-split | Hold (`split_regime_pending`); page if still held 2 h after the ex-date open |
| Executed, equity split-adjusted | Push (a 0% move) |
| Step with no matching executed action, more than one execution, or no unused calendar entry | Skip and page (`unexplained_multiplier_change`) |
| Past effective + 4 h and not executed | Page once; hold only if the equity already moved (`split_not_executed`) |
| Beacon implementation changed, beacon `Upgraded`, registry replaced, `rebaseIndex` ≠ 1e18 | Halt the affected names and page until reviewed. A token's first registry, set when Reality's factory creates it, is not a replacement |
| Dividend | Never a multiplier change: the ex-date drop goes through the normal gates; a dividend larger than the breaker warns ahead |

### Data Streams input checks (v2)

The v2 keeper picks its stock price with `chainlink.Select` (`pkg/chainlink/select.go`), following Chainlink's [24/5 US Equities User Guide](https://docs.chain.link/data-streams/rwa-streams/24-5-us-equities-user-guide). vendor-emu uses the same function. The BSC keeper (`pkg/push`) does not yet (POP-109).

1. **Session matching.** Each feed counts only in its own session, by its reported `marketStatus`. The regular feed is used in regular hours, the extended feed in pre- and post-market, and the overnight feed overnight. The v8 all-hours feed counts whenever it reports open, which in practice is regular hours only. Outside its own session, a v11 feed reports the *current* status with its own stale price.
2. **Checks on each in-session report**, in this order. The thresholds are placeholders until POP-43 sets them.

| Check | Field | Limit (env) | Skip code |
| --- | --- | --- | --- |
| Report age | `observationsTimestamp` | 10 min (`POPPIE_FEED_FRESHNESS`) | `no_fresh_primary` |
| Zero mid | `mid` | must be > 0 | `zero_mid` |
| Mid age | `lastSeenTimestampNs` (v8: `lastUpdateTimestamp`) | 5 / 15 / 15 min regular / extended / overnight (`POPPIE_MID_STALENESS_{REG,EXT,ON}`) | `mid_stale` |
| Spread, (ask − bid) / mid | v11 `bid`, `ask` | 1% / 3% / 5% (`POPPIE_MAX_SPREAD_{REG,EXT,ON}`); not applied when bid or ask is 0 | `wide_spread` |

   A report can be fresh while its mid is frozen. That is why the mid's own age is checked, not only the report's.
3. **Regular open.** For up to 10 min after 09:30 ET (`POPPIE_REGULAR_OPEN_GRACE`), a regular-hours mid from before the open is a planned skip (`regular_open_pending`). Chainlink's regular feed can carry the previous close for seconds to minutes after the open. After the grace period, the same report is `mid_stale`.
4. Of the reports that pass, the one whose mid changed most recently wins. If none passes, the most serious reason is reported: `zero_mid`, then `wide_spread`, `mid_stale`, `no_fresh_primary`.

If no feed serves the session:

| Situation | Skip code | Kind |
| --- | --- | --- |
| Any feed reports status 0 | `market_status_unknown` | unplanned, Warn |
| The market is open, but only another session's feed is readable (e.g. only the overnight feed is entitled) | `no_session_feed` | planned |
| Every feed reports closed (weekends, holidays) | `market_closed` | planned |

Log levels: `zero_mid` is an ERROR (it pages). `mid_stale`, `wide_spread`, `market_status_unknown` and `no_fresh_primary` are Warn, and page after `POPPIE_SKIP_PAGE_STREAK` consecutive skips. The planned codes are Info.

**Sessions the keeper does not price.** If the stock gate has no second source for the session (overnight, today), a failed overnight check reports the planned `no_second_source_for_session`, not `mid_stale`. This covers frozen overnight mids during the 20:00–21:00 ET exchange pause.

As a backstop, the stock gate refuses a non-positive primary price (`invalid_primary_price`) instead of dividing by it.
