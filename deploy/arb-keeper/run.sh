#!/bin/sh
# Container entrypoint: the same keeper as scripts/v2/local/arb-keeper-c.sh (LOOP=1), env-driven.
# Env (fly.toml [env]): RPC, INTERVAL (default 1800)
# Oracle address and expected state: the deployment manifest /etc/poppie/arbitrum-c.json (POPPIE_MANIFEST, copied
# into the image from deploy/arb-keeper/arbitrum-c.json). The keeper refuses to start on a chain id mismatch or
# missing contracts, and pages when the oracle drifts from it (manifest_drift).
# Assets: the compiled-in Reality list (pkg/issuers/reality); each name is priced from a readable Data
# Streams feed serving the current session that passes the input checks (chainlink.Select, POP-108:
# report and mid age, zero mid, spread; POPPIE_MID_STALENESS_*, POPPIE_MAX_SPREAD_* override the
# defaults). Unentitled feeds are skipped.
# Secrets: STREAMS_USER_ID, STREAMS_SECRET, and one signer (POP-110):
#   real GCP KMS (preferred): POPPIE_KMS_KEY_NAME=<key version> + GOOGLE_APPLICATION_CREDENTIALS
#     (a service account limited to roles/cloudkms.signer + publicKeyViewer on that key). Production
#     runs on Cloud Run with workload identity instead (POP-77); this path is for the test keeper.
#   kms-emu (legacy, test only): KEEPER_PRIVATE_KEY, a raw key held in Fly secrets.
# The second source is vendor-emu's Alpha Vantage echo: the D11 gate checks nothing (test-only limit;
# production needs a real vendor, docs/production/Keeper.md). With none configured the keeper refuses to start.
set -eu
: "${RPC:?}" "${STREAMS_USER_ID:?}" "${STREAMS_SECRET:?}"
mkdir -p "$STATE_DIR/logs"
[ -f "$STATE_DIR/corp-actions.json" ] || echo '[]' >"$STATE_DIR/corp-actions.json"
if [ -n "${POPPIE_KMS_KEY_NAME:-}" ]; then
  KMS_KEY_NAME=$POPPIE_KMS_KEY_NAME KMS_ENDPOINT=
  : "${GOOGLE_APPLICATION_CREDENTIALS:?real KMS needs GOOGLE_APPLICATION_CREDENTIALS}"
else
  : "${KEEPER_PRIVATE_KEY:?set POPPIE_KMS_KEY_NAME (real KMS) or KEEPER_PRIVATE_KEY (kms-emu)}"
  echo "WARNING: legacy kms-emu signer with a raw KEEPER_PRIVATE_KEY (test only)" >&2
  KMS_KEY_NAME=projects/local/locations/local/keyRings/poppie/cryptoKeys/keeper/cryptoKeyVersions/1
  KMS_ENDPOINT=127.0.0.1:9011
fi
export POPPIE_CHAINLINK_USER_SECRET=streams-user-id POPPIE_CHAINLINK_PASSWORD_SECRET=streams-secret

if [ -n "$KMS_ENDPOINT" ]; then
  KMS_EMU_KEY="$KEEPER_PRIVATE_KEY" KMS_EMU_KEY_NAME=$KMS_KEY_NAME KMS_EMU_ADDR=$KMS_ENDPOINT KMS_EMU_CONTROL=127.0.0.1:9012 \
    kms-emu >>"$STATE_DIR/logs/kms-emu.log" 2>&1 &
fi
VENDOR_EMU_PRIMARY=live VENDOR_EMU_SESSION=auto vendor-emu >>"$STATE_DIR/logs/vendor-emu.log" 2>&1 &
STATE_DIR="$STATE_DIR" statusd &
unset KEEPER_PRIVATE_KEY POPPIE_KMS_KEY_NAME
sleep 3

while true; do
  ts=$(date -u +%Y%m%dT%H%M%SZ)
  POPPIE_ENV=dev POPPIE_CHAIN=arbitrum POPPIE_MANIFEST=/etc/poppie/arbitrum-c.json POPPIE_RPC_URL_ARBITRUM="$RPC" \
    POPPIE_KMS_KEY_NAME=$KMS_KEY_NAME POPPIE_KMS_ENDPOINT="$KMS_ENDPOINT" POPPIE_HALT_DIR="$STATE_DIR" \
    POPPIE_ALPHAVANTAGE_API_KEY_SECRET=emu-av-key EMU_AV_KEY=local POPPIE_ALPHAVANTAGE_URL=http://127.0.0.1:9022 \
    POPPIE_CORP_ACTIONS_FILE="$STATE_DIR/corp-actions.json" \
    pushv2-emu >"$STATE_DIR/logs/push-$ts.log" 2>&1 && rc=0 || rc=$?
  echo "$(date -u +%FT%TZ) run exit $rc"
  # keep the last 200 run logs
  ls -1t "$STATE_DIR"/logs/push-*.log 2>/dev/null | tail -n +201 | xargs -r rm -f
  sleep "${INTERVAL:-1800}"
done
