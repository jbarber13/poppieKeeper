# poppie

> **Branch `v2`:** also holds the Arbitrum v2 keeper, the public reference
> implementation of the Arbitrum keeper (not the production build); see
> [`V2.md`](V2.md). The production requirements live in poppieOracle
> `docs/production/` (github.com/gfx-labs/poppie-oracle). This README
> describes the v1 BSC keeper.

Keeper infrastructure for `PoppieEulerOracle`: fetches asset prices
(Chainlink Data Streams per asset; Pyth Hermes where configured), applies the
per-asset Ondo shares multiplier, and pushes
validated 18-decimal prices on-chain via `keeperPushPrices`. Includes
per-asset pause support via the Ondo halt gate, a health monitor, and a
halt latch that freezes pushes until human intervention.

## Deployments

| Environment | Chain | Oracle | Keeper |
|-------------|-------|--------|--------|
| dev | BSC (56) | [`0x8cCFe4A49614DE7F3204D436b254fC874De9AC76`](https://bscscan.com/address/0x8cCFe4A49614DE7F3204D436b254fC874De9AC76) (per `pkg/chains/dev.go`) | `0x9e77D62f664cb1ebe40C0629841e69Dbf7f646e1` (GCP KMS HSM) |

25 Ondo GM tokens configured (BSC production asset set). Contracts
verified on BSCScan.

## Programs

| Binary | Role | Deployment |
|--------|------|------------|
| `cmd/push` | One-shot price push | Cloud Run Job, triggered by Cloud Scheduler |
| `cmd/monitor` | One-shot health checks (read-only, no signer) | Cloud Run Job, triggered by Cloud Scheduler |
| `cmd/push-local` / `cmd/monitor-local` | Same, for local development | Env-var secrets + local private key + `.env` file |

Each chain is a **separate Cloud Run Job** selected by `POPPIE_CHAIN`.
Cloud Scheduler triggers job executions on a cron schedule.

## Push flow

1. Check the **halt latch** — if latched, refuse to run and emit ERROR
   (continuous alerting until a human clears it).
2. **Preflight**: verify keeper address matches on-chain, check keeper
   balance against warn/min thresholds.
3. Batch-fetch Pyth prices from Hermes for **every enabled trading
   session** (reg/pre/post/overnight feeds, one request).
4. Batch-read on-chain asset state via Multicall3 (`getAssetConfig`).
5. Check the **Ondo halt gate** (`/v1/status/assets`) — call
   `pauseAssets` on-chain for assets with active `ASSET_PAUSED` events.
   Fails open on API errors.
6. Per asset:
   - Skip if paused on-chain (paused assets are included in the push —
     the contract auto-unpauses on a valid in-band push after admin sets
     a reference price).
   - Select the **freshest live session price** (publish time within
     `POPPIE_FEED_FRESHNESS`); no live session → asset holds still.
   - Fetch the shares multiplier: **Ondo GM API** primary, on-chain
     `getSValue(address)` fallback.
   - Compute `price = pyth * 10^(18+expo) * multiplier / 1e18` in pure
     uint256 math.
   - Preflight both on-chain guards locally (per-push circuit breaker +
     cumulative deviation cap); skip assets that would revert.
7. Sign `keeperPushPrices` with GCP KMS HSM, submit, wait for receipt.
8. Record success/failure in the halt latch (streak counter trips the
   latch after N consecutive failures; on-chain reverts trip immediately).

## Pause / unpause flow

```
Ondo halt gate → keeper calls pauseAssets → price zeroed on-chain
  → admin reviews, calls adminSetPrice (reference) → still paused
  → keeper's next push validates against reference → auto-unpauses
```

The keeper cannot unpause without admin setting a non-zero reference
price first (lastPrice is zeroed on pause). The first post-pause price
is validated against both guards.

## Monitor checks

| Check | Severity |
|-------|----------|
| `asset_not_configured` | error |
| `price_stale` (>80% of `maxPriceAge` warn, >100% error) | warning/error |
| `guard_proximity` (>70% of CB/cumCap warn, breached error) | warning/error |
| `keeper_balance_critical` (below min) | error |
| `keeper_balance_low` (below warn, above min) | warning |

All findings are structured JSON log entries shaped for GCP Cloud
Logging (`severity`/`message` keys). Log-based alerting policies fire
on them.

## Configuration

**In-code** (`pkg/chains/`): chains, assets, feed IDs, multiplier types,
guard thresholds, balance thresholds. Financial configuration that must
go through code review and a rebuild to change.

**Environment** (`POPPIE_*` env vars): deployment concerns — which chain,
which GCP project, which KMS key, operational overrides. See
`.env.example`.

Startup fails fast on any invalid configuration.

## Infrastructure

GCP, managed by Pulumi (the `infra/` stack is not part of this public snapshot):
- **Cloud Run Jobs** (push + monitor per chain, one execution at a time)
- **Cloud Scheduler** (cron triggers)
- **KMS** (HSM secp256k1 signing key per chain — key never leaves HSM)
- **Secret Manager** (RPC URLs, API keys)
- **Cloud Build** (CI: `ko` builds on push to main, auto-deploys)
- **Monitoring** (log-based alerts, security dashboard, invocation
  cadence alerts)

## CI

Pushes to `main` trigger Cloud Build:
1. `ko build ./cmd/push ./cmd/monitor` (Go binary → distroless container)
2. Push to Artifact Registry (`:SHA` + `:latest`)
3. Cloud Run Jobs pick up `:latest` on next execution

## Development

```sh
# local development (reads .env file)
go run ./cmd/push-local
go run ./cmd/monitor-local

# unit tests
go test ./pkg/...

# integration tests (deploys real contracts to Anvil)
go test ./test/integration/
```
