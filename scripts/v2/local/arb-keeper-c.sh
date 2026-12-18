#!/usr/bin/env bash
# Keeper for Arbitrum test instance C (POP-104). REAL CHAIN unless RPC points at a fork:
# LOCAL FALLBACK ONLY: the hosted Fly keeper (deploy/arb-keeper, poppie-arb-keeper) is primary since 2026-12-04.
# Stop the Fly machine first; never run both (they share one key and nonce).
# each run sends a keeperPushPrices tx when prices move (human-only on mainnet).
#
# Assets: the compiled-in Reality list (pkg/issuers/reality, generated; coverage only). Each name is
# priced from a readable Data Streams feed serving the current session that passes the input checks
# (chainlink.Select: report and mid age, zero mid, spread; POP-108); feeds the dev keys are not
# entitled to are skipped (one warning per run).
# Second source: vendor-emu's Alpha Vantage echo, which repeats the primary price. The D11 stock-price
# gate therefore checks NOTHING until real second-source keys exist (POP-84).
#
#   scripts/v2/local/arb-keeper-c.sh                 # one run against Arbitrum One
#   LOOP=1 scripts/v2/local/arb-keeper-c.sh          # every INTERVAL seconds (default 1800)
#   RPC=http://127.0.0.1:8551 MANIFEST=<fork manifest> PRIMARY=fake PRICES=prices.json SESSION=regular \
#     scripts/v2/local/arb-keeper-c.sh               # fork rehearsal with a fake primary
#
# Env:
#   MANIFEST   deployment manifest (default: ../poppieOracle/deployments/arbitrum-c.json); the oracle address
#              comes from it and the keeper checks the chain against it (POPPIE_MANIFEST)
#   RPC        Arbitrum RPC (default: Alchemy, ALCHEMY_API_KEY from ../poppieOracle/.env)
#   PRIMARY    live (default) | fake (then PRICES = {"AAPL": 270.1, ...} and SESSION apply)
#   STATE_DIR  keeper state, halt latch, logs (default ~/.local/state/poppie-arb-c)
#   REALITY_START_BLOCK  first block of the Reality registry scan with no keeper state (fork: the fork
#              block, so the scan stays local). Default: head minus 5 days.
# The Reality registry scan needs eth_getLogs over 10k-block ranges: Alchemy's free tier allows 10, so
# use a paid RPC or the public https://arb1.arbitrum.io/rpc for RPC (POP-84).
# Keys (never printed): KEEPER_PRIVATE_KEY and STREAMS_* from oracleSystem/.env.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
SYS="$(cd "$HERE/../../.." && pwd)"
PO="$SYS/../poppieOracle"
PRIMARY="${PRIMARY:-live}"
STATE_DIR="${STATE_DIR:-$HOME/.local/state/poppie-arb-c}"
SESSION="${SESSION:-auto}"
getv() { grep -E "^$1=" "$2" | head -1 | cut -d= -f2- | tr -d '\r"'"'"' '; }
RPC="${RPC:-https://arb-mainnet.g.alchemy.com/v2/$(getv ALCHEMY_API_KEY "$PO/.env")}"
MANIFEST="${MANIFEST:-$PO/deployments/arbitrum-c.json}"
mkdir -p "$STATE_DIR/bin" "$STATE_DIR/logs"
[ -f "$STATE_DIR/corp-actions.json" ] || echo '[]' >"$STATE_DIR/corp-actions.json"
KMS_KEY_NAME=projects/local/locations/local/keyRings/poppie/cryptoKeys/keeper/cryptoKeyVersions/1

(cd "$SYS" && go build -o "$STATE_DIR/bin/" ./cmd/kms-emu ./cmd/pushv2-emu ./cmd/vendor-emu)
cd "$STATE_DIR" # no stray .env is picked up by the *-emu binaries

# Data Streams credentials, by the names oracleSystem/.env maps them to (values never printed)
export POPPIE_CHAINLINK_USER_SECRET=streams-user-id POPPIE_CHAINLINK_PASSWORD_SECRET=streams-secret
export STREAMS_USER_ID="$(getv STREAMS_USER_ID "$SYS/.env")" STREAMS_SECRET="$(getv STREAMS_SECRET "$SYS/.env")"

PIDS=()
trap 'for p in "${PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done' EXIT
TS=$(date -u +%Y%m%dT%H%M%SZ)
KMS_EMU_KEY="$(getv KEEPER_PRIVATE_KEY "$SYS/.env")" KMS_EMU_KEY_NAME=$KMS_KEY_NAME KMS_EMU_ADDR=127.0.0.1:9011 KMS_EMU_CONTROL=127.0.0.1:9012 \
  "$STATE_DIR/bin/kms-emu" >"$STATE_DIR/logs/kms-emu-$TS.log" 2>&1 &
PIDS+=($!)
DS_ENV=()
if [ "$PRIMARY" = fake ]; then
  : "${PRICES:?PRICES required with PRIMARY=fake}"
  DS_ENV=(POPPIE_CHAINLINK_BASE_URL=http://127.0.0.1:9021 VENDOR_EMU_PRICES="$PRICES")
fi
env "${DS_ENV[@]}" VENDOR_EMU_PRIMARY="$PRIMARY" VENDOR_EMU_SESSION="$SESSION" \
  "$STATE_DIR/bin/vendor-emu" >"$STATE_DIR/logs/vendor-emu-$TS.log" 2>&1 &
PIDS+=($!)
sleep 2

run_once() {
  local ts; ts=$(date -u +%Y%m%dT%H%M%SZ)
  set +e
  env "${DS_ENV[@]}" POPPIE_ENV=dev POPPIE_CHAIN=arbitrum POPPIE_MANIFEST="$MANIFEST" \
    POPPIE_RPC_URL_ARBITRUM="$RPC" \
    POPPIE_KMS_KEY_NAME=$KMS_KEY_NAME POPPIE_KMS_ENDPOINT=127.0.0.1:9011 \
    POPPIE_HALT_DIR="$STATE_DIR" POPPIE_DEV_REALITY_START_BLOCK="${REALITY_START_BLOCK:-0}" \
    POPPIE_ALPHAVANTAGE_API_KEY_SECRET=emu-av-key EMU_AV_KEY=local POPPIE_ALPHAVANTAGE_URL=http://127.0.0.1:9022 \
    POPPIE_CORP_ACTIONS_FILE="$STATE_DIR/corp-actions.json" \
    "$STATE_DIR/bin/pushv2-emu" >"$STATE_DIR/logs/push-$ts.log" 2>&1
  local rc=$?
  set -e
  python3 - "$STATE_DIR/logs/push-$ts.log" <<'EOF'
import json, sys
for line in open(sys.argv[1]):
    try: m = json.loads(line)
    except ValueError: continue
    sev = m.get("severity") or m.get("level")
    if sev in ("ERROR", "WARN"):
        print(f"  {sev}: {m.get('error_kind', '')} {m.get('message', '')} {m.get('reason', '') or m.get('error', '')}"[:300])
    if m.get("message") == "transaction confirmed":
        print("  tx:", m.get("tx_hash"), "block", m.get("block"), "gas", m.get("gas_used"))
    if isinstance(m.get("pushed"), list):
        from collections import Counter
        sk = Counter(s.get("code") for s in (m.get("skipped") or []))
        print("  pushed:", m.get("pushed"), "| skipped by code:", dict(sk))
EOF
  echo "$(date -u +%FT%TZ) exit $rc; log $STATE_DIR/logs/push-$ts.log"
  return $rc
}

if [ "${LOOP:-0}" = 1 ]; then
  while true; do run_once || true; sleep "${INTERVAL:-1800}"; done
else
  run_once
fi
