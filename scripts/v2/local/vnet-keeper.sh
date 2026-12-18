#!/usr/bin/env bash
# The v2 keeper against a rehearsal fork (Tenderly VNet or anvil), with long-lived emulators.
# Development and test only: the keeper key is a throwaway, the vendors are fakes.
#
#   vnet-keeper.sh start     build, start kms-emu (KEEPER_PK) and vendor-emu (fake Data Streams + AV echo)
#   vnet-keeper.sh run       one keeper run (cmd/pushv2-emu); prints pushed / skipped / alerts
#   vnet-keeper.sh price T P set the fake primary price of ticker T (the AV echo follows)
#   vnet-keeper.sh stop      stop the emulators
#
# Env:
#   RPC             fork RPC (required for run)
#   ORACLE          PoppieEulerOracle on the fork (required for run)
#   KEEPER_PK       throwaway keeper key (required for start); never a real key
#   REALITY_ASSETS  POPPIE_DEV_REALITY_ASSETS, e.g. rMOCK:AAPL:0x3b63...
#   START_BLOCK     POPPIE_DEV_REALITY_START_BLOCK (the fork block)
#   STATE_DIR       keeper state, calendar, logs (default .plan/rehearsal/keeper in the repo)
#   PRICES          initial {"AAPL": 280} (default: $STATE_DIR/prices.json)
#   SESSION         vendor-emu session (default regular)
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
SYS="$(cd "$HERE/../../.." && pwd)"
STATE_DIR="${STATE_DIR:-$SYS/.plan/rehearsal/keeper}"
KMS_KEY_NAME=projects/local/locations/local/keyRings/poppie/cryptoKeys/keeper/cryptoKeyVersions/1
mkdir -p "$STATE_DIR/bin" "$STATE_DIR/logs"
[ -f "$STATE_DIR/corp-actions.json" ] || echo '[]' >"$STATE_DIR/corp-actions.json"
TS=$(date -u +%Y%m%dT%H%M%SZ)

case "${1:-}" in
start)
  : "${KEEPER_PK:?KEEPER_PK required}"
  PRICES="${PRICES:-$STATE_DIR/prices.json}"
  [ -f "$PRICES" ] || echo '{"AAPL": 280}' >"$PRICES"
  (cd "$SYS" && go build -o "$STATE_DIR/bin/" ./cmd/kms-emu ./cmd/pushv2-emu ./cmd/vendor-emu)
  KMS_EMU_KEY="$KEEPER_PK" KMS_EMU_KEY_NAME=$KMS_KEY_NAME KMS_EMU_ADDR=127.0.0.1:9011 KMS_EMU_CONTROL=127.0.0.1:9012 \
    nohup "$STATE_DIR/bin/kms-emu" >"$STATE_DIR/logs/kms-emu.log" 2>&1 &
  echo $! >"$STATE_DIR/kms-emu.pid"
  VENDOR_EMU_PRIMARY=fake VENDOR_EMU_PRICES="$PRICES" VENDOR_EMU_SESSION="${SESSION:-regular}" \
    nohup "$STATE_DIR/bin/vendor-emu" >"$STATE_DIR/logs/vendor-emu.log" 2>&1 &
  echo $! >"$STATE_DIR/vendor-emu.pid"
  sleep 2
  curl -s 127.0.0.1:9023/prices; echo
  ;;
price)
  curl -s -X POST -d "{\"$2\": $3}" 127.0.0.1:9023/prices; echo
  ;;
stop)
  for p in kms-emu vendor-emu; do [ -f "$STATE_DIR/$p.pid" ] && kill "$(cat "$STATE_DIR/$p.pid")" 2>/dev/null || true; rm -f "$STATE_DIR/$p.pid"; done
  ;;
run)
  : "${RPC:?RPC required}" "${ORACLE:?ORACLE required}"
  set +e
  env POPPIE_ENV=dev POPPIE_CHAIN=arbitrum POPPIE_ORACLE_ADDRESS="$ORACLE" POPPIE_RPC_URL_ARBITRUM="$RPC" \
    POPPIE_DEV_REALITY_ASSETS="${REALITY_ASSETS:-}" POPPIE_DEV_REALITY_START_BLOCK="${START_BLOCK:-0}" \
    POPPIE_KMS_KEY_NAME=$KMS_KEY_NAME POPPIE_KMS_ENDPOINT=127.0.0.1:9011 \
    POPPIE_HALT_DIR="$STATE_DIR" \
    POPPIE_CHAINLINK_BASE_URL=http://127.0.0.1:9021 \
    POPPIE_CHAINLINK_USER_SECRET=emu-cl-user EMU_CL_USER=local \
    POPPIE_CHAINLINK_PASSWORD_SECRET=emu-cl-pass EMU_CL_PASS=local \
    POPPIE_ALPHAVANTAGE_API_KEY_SECRET=emu-av-key EMU_AV_KEY=local POPPIE_ALPHAVANTAGE_URL=http://127.0.0.1:9022 \
    POPPIE_CORP_ACTIONS_FILE="$STATE_DIR/corp-actions.json" \
    "$STATE_DIR/bin/pushv2-emu" >"$STATE_DIR/logs/push-$TS.log" 2>&1
  rc=$?
  set -e
  python3 - "$STATE_DIR/logs/push-$TS.log" <<'EOF'
import json, sys
for line in open(sys.argv[1]):
    try: m = json.loads(line)
    except ValueError:
        if not line.lstrip().startswith("[Fx]"): print("  ", line.rstrip()[:300])
        continue
    sev = m.get("severity") or m.get("level")
    if m.get("code") == "not_configured" or m.get("reason") == "asset not configured on oracle":
        continue
    # Expected on a rehearsal: fx lifecycle, emulator endpoints, and feeds the fake does not serve.
    if m.get("message") in ("provided", "before run", "run", "invoked", "initialized custom fxevent.Logger",
                            "chainlink feed fetch failed", "single rpc endpoint configured: no quorum protection",
                            "kms signer using a non-default endpoint without auth or TLS (local emulator only)"):
        continue
    if sev in ("ERROR", "WARN", "WARNING") or "reality" in str(m.get("message", "")).lower() or "multiplier" in str(m.get("message", "")):
        extra = {k: m[k] for k in ("asset", "error_kind", "code", "reason", "detail", "error") if m.get(k)}
        print(f"  {sev}: {m.get('message', '')} {extra}"[:400])
    if m.get("message") == "transaction confirmed":
        print("  tx:", m.get("tx_hash"), "block", m.get("block"))
    if isinstance(m.get("pushed"), list):
        sk = [s for s in (m.get("skipped") or []) if s.get("code") != "not_configured"]
        print("  pushed:", m.get("pushed"), "| skipped:", sk)
EOF
  echo "  exit $rc; log $STATE_DIR/logs/push-$TS.log"
  ;;
*) sed -n 2,20p "$0"; exit 2 ;;
esac
