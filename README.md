# Poppie keeper

One long-lived Go process that pushes stock prices (Chainlink Data Streams equity price x the issuer's
on-chain multiplier) to the PoppieEulerOracle on Arbitrum, and runs the D21 emergency asset freeze. The
requirements live in the contracts repo (`Keeper.md` K-1..K-75, `Monitor.md` section 5); this repo is the
implementation. Deployed on Fly.io as `poppie-arb-keeper` (Arbitrum test instance C).

## Layout

```
cmd/poppie/           main and subcommands
cmd/monitor/          the security watcher (Monitor.md) and, with freeze keys, the D21 freeze service
internal/profile/     embedded per-deployment profile (profiles/<name>.json): addresses, assets, every threshold
internal/state/       state.json (schema 1) and the operator log; file store (flock + generation CAS) or GCS store
internal/decide/      pure decisions: code table, session select, stock gate, guards, skip streaks, holds
internal/issuer/      Issuer interface and registry
internal/reality/     Reality rToken issuer: registry events, book, multiplier gate, reader
internal/datastreams/ Data Streams fetch, decode, feed binding, DON signature verification
internal/quotes/      D11 second source: Alpaca market data, the profile's feed (latest trade per name)
internal/chain/       RPC client (block-hash pinned reads), log follower, oracle ABI, sender, signers, DON configs
internal/alert/       severity routing, dedupe, log and Discord sinks
internal/keeper/      the service: main loop, push cycle, D21, /status, /healthz
internal/authority/   post-quantum authority signer and keeper-account digest
internal/monitor/     the watcher: alert catalogue, expected state (manifest and configuration), state diff, routing
internal/freeze/      the D21 freeze service: P1 pause with renewals, hub borrow-cap freeze
deploy/               Dockerfile and fly.toml (keeper)
deploy/monitor/       Dockerfile and fly.toml (monitor)
test/arbfork/         end-to-end scenarios on an anvil fork of Arbitrum
```

## Running

```
make build                     # bin/poppie
make check                     # gofmt, vet, staticcheck, govulncheck, race tests (what CI runs)
make test                      # race tests
make test-fork                 # fork scenarios: anvil, forge, ARB_RPC_URL or ALCHEMY_API_KEY in .env
```

`make test-fork` is the reproducible local end-to-end run: it forks Arbitrum, deploys an oracle, and drives the
real service (follower, push cycles, D21, operator log, HTTP) against fake Data Streams and a fake Alpaca.
`make smoke-alpaca` (not in CI) fetches every profile ticker from the real Alpaca IEX feed with the `.env`
credentials and fails if any ticker is missing; it logs names whose last trade is older than 15 min.

To run the binary against an anvil fork of the live instance, fork Arbitrum (`anvil --fork-url $ARB_RPC_URL`),
point `POPPIE_RPC_URL` at it and use the instance's keeper key (the keeper refuses to start unless the signer is
`oracle.keeper()` and the profile's `expected_keeper` or one of its optional `standby_keepers`; a listed standby takes
over after `setKeeper` without a new build, K-59B):

```
export POPPIE_PROFILE=arbitrum-c POPPIE_RPC_URL=http://127.0.0.1:8545 POPPIE_STATE_DIR=./.state \
       POPPIE_LISTEN=127.0.0.1:8080 KEEPER_PRIVATE_KEY=... STREAMS_USER_ID=... STREAMS_SECRET=...
bin/poppie config validate
bin/poppie state init --ack-bootstrap --operator you --reason "local fork"
bin/poppie run
curl -s 127.0.0.1:8080/status
```

## Environment

Only endpoints and secrets; everything else is in the profile. Secrets are unset after they are read.

| Variable | |
|---|---|
| `POPPIE_PROFILE` | embedded profile name (`arbitrum-c`) |
| `POPPIE_RPC_URLS` | Arbitrum read endpoints, comma separated (the read quorum, K-71; secrets: may carry API keys); transactions go to all of them. `POPPIE_RPC_URL` is the one-endpoint form (set one of the two) |
| `POPPIE_LOG_RPC_URL` | `eth_getLogs` endpoint (K-72), default the first read endpoint |
| `POPPIE_STATE_DIR` | state directory for the file store, default `/data` |
| `GOOGLE_APPLICATION_CREDENTIALS` | service-account key for the GCS state store |
| `KEEPER_PRIVATE_KEY` or `POPPIE_KMS_KEY_NAME` | signer: local key (deployed) or a GCP KMS key version |
| `STREAMS_USER_ID`, `STREAMS_SECRET` | Chainlink Data Streams credentials |
| `ALPACA_KEY`, `ALPACA_SECRET` | Alpaca market data credentials (the D11 second source; both or neither) |
| `POPPIE_DISCORD_WEBHOOK` | pager for page-class alerts (optional in the test tier) |
| `POPPIE_LISTEN` | HTTP address for `/status` and `/healthz`, default `:8080` |
| `POPPIE_LOG_LEVEL` | `DEBUG`, `INFO` (default), `WARN`, `ERROR` |

## State and operator commands

The service is the only writer of `state.json`. A missing, corrupt or unknown-schema state refuses to start;
`poppie state init --ack-bootstrap --operator NAME --reason WHY` creates it (the first cycle then accepts every
current multiplier and pages `multiplier_bootstrapped`). Operator commands append to `operator.log`; the running
service applies them within seconds and records them in the state's audit trail:

```
poppie state show
poppie state hold|release --label rAAPL --operator NAME --reason WHY
poppie state halt|unhalt --operator NAME --reason WHY
poppie state clear-trip --token 0x...|beacon --operator NAME --reason WHY
poppie state clear-delisted --token 0x... --operator NAME --reason WHY
poppie state calendar-add --ticker AAPL --type split --ex-date 2027-01-05 --ratio 4 [--amount A --note N] --operator NAME --reason WHY
poppie state calendar-use --key KEY --action 0x... --operator NAME --reason WHY
poppie state calendar-unuse --key KEY --operator NAME --reason WHY
poppie key address | key authority-smoke --key KMS_KEY_VERSION [--alg ml-dsa-44|secp256k1]
poppie config validate [--tier production]
poppie version
```

On Fly the image has no shell: `fly ssh console -C "/poppie state hold --label rAAPL --operator NAME --reason WHY"`.

The profile's `state` picks the store. Omitted (or `"store": "file"`): `state.json` and `operator.log` in
`POPPIE_STATE_DIR`. `{"store": "gcs", "bucket": B, "prefix": P}` (K-51): the objects `P/state.json` and
`P/operator.log` in bucket B, read and written with Application Default Credentials. Every write is conditional
on the object generation read before it (`ifGenerationMatch`, 0 to create), so a second writer is the same
`state conflict` as with the file store, and concurrent operator commands retry until each lands once.
Versioned backups are the bucket's object versioning (`poppie-keeper-state`: versioning on, noncurrent versions
kept 30 days); restore one by copying a noncurrent generation over `state.json`.

## D21 asset freeze and the gap-fix flow

An `AdminPriceForced` on an asset that was not paused at that block is answered with `pauseAssets([asset])` from
the keeper key (at most 5 per rolling hour; beyond that `emergency_pause_rate_limited` pages and nothing is sent).
It ignores the halt latch, the balance floor and second sources, waits while the sequencer is down, and goes before
every chunk of a push, the first included; a name it paused, or whose pause is still queued, is dropped from that push
(`operator_hold`), as is a name found paused in a re-read at the head just before its chunk; if that read fails the
chunk is not sent (`chunk_failed`). Only the reads of a running cycle are not interrupted. Queued pauses are part of the state
(`d21.pending`), so a restart sends them. A landed pause pages `emergency_pause_sent` and holds the name until an operator
releases it; an asset someone else paused first is held the same way and pages `operator_hold_set`. A legitimate price fix therefore goes:

1. pause the asset (`pauseAssets`, admin or keeper);
2. `adminSetPrice` while it is paused (a forced price on a paused asset is a re-seed, not a trigger);
3. `poppie state release --label ...`;
4. the keeper's next push (within the breaker of the re-seed) unpauses the asset on-chain.

The same holds for a new listing: `configureAssets` creates an unpaused asset, so seed it while paused
(configure, pause, `adminSetPrice`, release). `AdminPriceForced` events in blocks before the keeper's first start
are not acted on.

## Tiers

`test` (instance C) starts with one WARN listing every relaxed guarantee. `production` refuses to start while any
of these is missing; `poppie config validate --tier production` prints the list:

- a KMS signer (not a local key);
- the stock gate on with a second price source (D11: Alpaca credentials);
- two or more read RPCs (`POPPIE_RPC_URLS`, K-71);
- a shared state store (`state.store` `gcs`, K-51);
- a Discord webhook;
- Data Streams DON signature verification (K-14; on unless the profile sets `data_streams.unverified_reports`,
  which only the test tier may).

The stock gate (D11) compares each name's Data Streams mid, before the multiplier, with Alpaca's latest trade
(`GET data.alpaca.markets/v2/stocks/snapshots?feed=iex`, all names in one request, credentials in headers; the feed is
the profile's `stock_gate.feed`, `iex` when absent). A name
passes only if the trade is within the session's `max_quote_age` and agrees within its `tolerance`; an older or
missing trade is no data and the name fails closed (`no_fresh_second_source`, pages on the second run), a
disagreement pages at once (`second_source_disagrees`), and a failed request skips every name and pages
(`second_sources_unavailable`). Sessions without a `stock_gate.sessions` entry are not priced
(`no_second_source_for_session`): `arbitrum-c` prices the regular session only, because IEX trades only 08:00-17:00
ET and so covers neither extended session nor overnight. With the gate on and no Alpaca credentials every cycle
fails with `no_second_sources` (page) and the third trips the halt latch; the keeper never falls back to the gate
off. `"stock_gate": "off"` (test tier only) prices every session on Data Streams alone and is listed at startup.

Chain reads (K-71..K-73): every pinned read (`eth_call`, multicall, balance, code, storage by EIP-1898 block hash)
and every receipt goes to all read endpoints and needs a strict majority of identical answers (three endpoints
survive one outage; two need both). The pinned block is the highest block a majority has reached minus
`follower.pin_depth`, at the hash the majority serves. An endpoint that answers differently from the majority is
logged and pages `rpc_dissent` once per cycle; a read with no majority fails the cycle `rpc_no_quorum` (counts
toward the halt latch). Every endpoint's chain ID is checked at start (one on another chain refuses to start; a
majority must answer). Transactions are broadcast to every endpoint; nonces, gas estimates and the base fee come from
the first endpoint that answers, in order. The log
scan runs on one endpoint (`POPPIE_LOG_RPC_URL`); after each range it must report the range end's hash the read
quorum agreed on, otherwise the cursor stays, `rpc_log_mismatch` pages and every name is held
(`reality_registry_incomplete`). `make smoke-rpc` probes free endpoints (2026-12-21: arb1, publicnode, drpc and
Alchemy free all serve pinned reads by hash; only arb1 serves wide `eth_getLogs`, 100k blocks for the keeper's
filter and 1M for a single address and topic; publicnode allows at most 10 addresses, drpc free 100 blocks,
Alchemy free 10 blocks).

Data Streams reports are verified off-chain (K-14, POP-123): each signature is recovered over
keccak256(keccak256(reportBlob) || reportContext) and a report needs exactly f+1 signatures by distinct signers of
its config digest. The signer set and f are read at the cycle's pinned block from the Arbitrum Verifier that the
profile's `data_streams.verifier_proxy` names for the digest (`getVerifier`; storage of `Verifier 2.0.0`, any other
version is refused). This trusts the RPC as every other chain read does. A report that fails, or whose config
cannot be read, is never priced and pages (`report_unverified`).

## Reality registry and reorgs

The log follower folds Reality's registry, token and beacon events into the state's book (POP-99). An
`ActionUpdated` for an action already in the book that changes its token, type, ratio or effective time pages
`reality_action_changed` with the old and new values (also after the action executed); a status change is a
cancellation, not a parameter change, and an update to an action never seen is a new action. An update on a token
the profile does not list is logged as `reality_action_changed_unlisted`. An update that turns a tracked rebase
into another kind cancels it (it explains no multiplier step). The gate reads the updated book at the next cycle,
so a moved effective time moves the `split_pending` hold with it.

Every applied log is journalled with the book change it made, and the state keeps follower checkpoints (one every
`follower.reorg_depth`/16 blocks, reaching `follower.reorg_depth` back; 4000 blocks, about 17 minutes, on
`arbitrum-c`). When the cursor block's hash changes, the keeper rewinds the cursor to the newest checkpoint still
canonical, undoes the journalled changes after it, pages `reorg_detected` and rescans; a log already applied is
never applied twice (keyed by transaction hash and log index). Names hold as `follower_catching_up` until the
rescan is synced. A reorg deeper than every checkpoint, or one whose checkpoints cannot be read, halts and stops the
follower as before. Pages already sent and pushes that landed on the dropped branch are not undone.

Open (no free vendor path): Ethereum mainnet support, and cross-checking Reality dividends against a second
corporate-action source.
