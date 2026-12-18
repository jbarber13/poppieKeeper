#!/usr/bin/env python3
"""Generate the Arbitrum Reality asset list: every rToken whose underlying equity
has a production Chainlink Data Streams feed on Arbitrum. Coverage is the listing
rule; liquidity is not considered, except that tickers in EXCLUDE have no exit at all
(Reality's RFQ never trades them) and are left out.

Writes:
  --out-json  ../poppieOracle/deployments/arbitrum-reality-assets.json
              (shared list read by the deploy/listing scripts and the admin UI)
  --out-profile-assets
              the keeper profile's "assets" array (internal/profile/profiles/<name>.json):
              the --manifest's hub collateral with issuer "reality" and not retired, with
              these feed IDs. Paste it over the profile's assets and run `go test ./internal/profile`.
  --review    a TSV for a human check of rToken name vs equity (symbol match only)

Sources:
  rTokens:   every BeaconProxy of Reality's beacon (BeaconUpgraded logs, Etherscan v2
             logs API, ARBISCAN_API_KEY), then symbol/name/totalSupply by Multicall3.
  Feeds:     Chainlink's Arbitrum directory (production feeds only): the three
             session feeds (v11: Regular/Extended/Overnight hours) and the single
             all-hours feed (v8: EquityPrice / EquityPrice-Timestamped / RefPrice-Timestamped).
  --probe:   reads every feed once with the Streams keys in --env (STREAMS_USER_ID,
             STREAMS_SECRET; never printed) and records which ones the keys can read.

Usage:
  scripts/v2/gen_arbitrum_reality.py --env .env --keys ../poppieOracle/.env --probe \
     --manifest ../poppieOracle/deployments/arbitrum-c.json --out-profile-assets assets.json \
     --out-json ../poppieOracle/deployments/arbitrum-reality-assets.json --review /tmp/reality-review.tsv
"""
import argparse, collections, datetime, hashlib, hmac, json, re, sys, time, urllib.request

UA = {"User-Agent": "poppie-gen/0.1", "content-type": "application/json"}
BEACON = "0x9a570740faf9c77255e389a7bccb7d460a5f4948"
TOPIC_BEACON_UPGRADED = "0x1cf3b03a6cf19fa2baba4df148e9dcabedea7f8a5c07840e207e5c089be95d3e"
MULTICALL3 = "0xca11bde05977b3631167028862be2a173976ca11"
DIRECTORY = "https://reference-data-directory.vercel.app/feeds-ethereum-mainnet-arbitrum-1.json"
SESSION = {"Streams-RegularHoursEquityPrice": "reg", "Streams-ExtendedHoursEquityPrice": "ext",
           "Streams-OvernightHoursEquityPrice": "on"}
SINGLE = ("Streams-EquityPrice-Timestamped", "Streams-EquityPrice", "RefPrice-Timestamped")

# Tickers left out despite feed coverage, with the reason. Each has no exit: Reality's RFQ
# does not trade them (poppieOracle docs/issuerResearch/Reality.md). A name removed here that is
# already listed on an instance is retired by c-reality-only.sh (caps 0, oracle asset paused).
EXCLUDE = {
    "USO": "publicly traded partnership: Reality offers no trading in PTPs (Alpaca), RFQ inactive (RE-21)",
}


def load_env(path):
    env = {}
    for line in open(path, encoding="utf-8"):
        line = line.strip().rstrip("\r")
        if "=" in line and not line.startswith("#"):
            k, v = line.split("=", 1)
            env[k.strip()] = v.strip().strip('"').strip("'")
    return env


def get_json(url, body=None, headers=UA, tries=6):
    last = None
    for _ in range(tries):
        try:
            req = urllib.request.Request(url, data=body, headers=headers)
            return json.load(urllib.request.urlopen(req, timeout=60))
        except Exception as e:  # noqa: BLE001 - retried, then raised
            last = e
            time.sleep(2)
    raise SystemExit(f"{url.split('?')[0]}: {last}")


def rtokens(api_key):
    """Every Reality rToken: one BeaconUpgraded(beacon) log per BeaconProxy."""
    topic1 = "0x" + BEACON[2:].rjust(64, "0")
    out, frm = {}, 0
    while True:
        u = (f"https://api.etherscan.io/v2/api?chainid=42161&module=logs&action=getLogs&fromBlock={frm}"
             f"&toBlock=latest&topic0={TOPIC_BEACON_UPGRADED}&topic0_1_opr=and&topic1={topic1}"
             f"&page=1&offset=1000&apikey={api_key}")
        r = get_json(u)["result"]
        if not isinstance(r, list):
            raise SystemExit(f"etherscan: {r}")
        for log in r:
            out.setdefault(log["address"].lower(), int(log["blockNumber"], 16))
        if len(r) < 1000:
            return out
        frm = int(r[-1]["blockNumber"], 16)
        time.sleep(0.25)


def _enc_aggregate3(calls):
    elems = [bytes(12) + bytes.fromhex(t[2:]) + (1).to_bytes(32, "big") + (96).to_bytes(32, "big")
             + len(d).to_bytes(32, "big") + d + bytes((-len(d)) % 32) for t, d in calls]
    offs, cur = [], 32 * len(elems)
    for e in elems:
        offs.append(cur.to_bytes(32, "big"))
        cur += len(e)
    return (bytes.fromhex("82ad56cb") + (32).to_bytes(32, "big") + len(elems).to_bytes(32, "big")
            + b"".join(offs) + b"".join(elems))


def _dec_aggregate3(h):
    b = bytes.fromhex(h[2:])
    base = int.from_bytes(b[0:32], "big")
    n = int.from_bytes(b[base:base + 32], "big")
    out = []
    for i in range(n):
        o = base + 32 + int.from_bytes(b[base + 32 + 32 * i:base + 64 + 32 * i], "big")
        ok = int.from_bytes(b[o:o + 32], "big")
        do = o + int.from_bytes(b[o + 32:o + 64], "big")
        ln = int.from_bytes(b[do:do + 32], "big")
        out.append((ok, b[do + 32:do + 32 + ln]))
    return out


def _str(b):
    if len(b) >= 64:
        n = int.from_bytes(b[32:64], "big")
        return b[64:64 + n].decode(errors="ignore")
    return b.rstrip(b"\0").decode(errors="ignore")


def token_info(rpc, addrs, block):
    sel = {"symbol": bytes.fromhex("95d89b41"), "name": bytes.fromhex("06fdde03"),
           "supply": bytes.fromhex("18160ddd")}
    info = {}
    for i in range(0, len(addrs), 150):
        chunk = addrs[i:i + 150]
        calls = [(a, d) for a in chunk for d in sel.values()]
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "eth_call",
                           "params": [{"to": MULTICALL3, "data": "0x" + _enc_aggregate3(calls).hex()}, hex(block)]}).encode()
        r = get_json(rpc, body)
        if "result" not in r:
            raise SystemExit(f"multicall: {r}")
        res = _dec_aggregate3(r["result"])
        for j, a in enumerate(chunk):
            (o1, s), (o2, n), (o3, t) = res[3 * j:3 * j + 3]
            info[a] = {"symbol": _str(s) if o1 else "", "name": _str(n) if o2 else "",
                       "supply": int.from_bytes(t, "big") if o3 and t else 0}
    return info


def directory_feeds(path):
    cl = json.load(open(path)) if path else get_json(DIRECTORY, headers={"User-Agent": UA["User-Agent"]})
    feeds = collections.defaultdict(dict)
    for x in cl:
        fid, name = x.get("feedId"), x.get("name", "")
        if not fid or not name.endswith("-mainnet-production"):
            continue
        m = re.match(r"([A-Z0-9.]+)/USD-(.*)-mainnet-production$", name)
        if not m:
            continue
        t, kind = m.group(1).replace(".", ""), m.group(2)
        if kind in SESSION:
            feeds[t][SESSION[kind]] = fid.lower()
        elif kind in SINGLE:
            # Prefer the timestamped variant when a ticker has several.
            if "single" not in feeds[t] or kind == SINGLE[0]:
                feeds[t]["single"] = fid.lower()
    return feeds


def probe(user, secret, fid):
    """True if the keys can read the feed. Retries HTTP 429 / 5xx and network errors (Cloudflare 504s happen)."""
    path = "/api/v1/reports/latest?feedID=" + fid
    for attempt in range(5):
        ts = str(int(time.time() * 1000))
        msg = f"GET {path} {hashlib.sha256(b'').hexdigest()} {user} {ts}"
        sig = hmac.new(secret.encode(), msg.encode(), hashlib.sha256).hexdigest()
        h = {"User-Agent": UA["User-Agent"], "Authorization": user, "X-Authorization-Timestamp": ts,
             "X-Authorization-Signature-SHA256": sig}
        try:
            urllib.request.urlopen(urllib.request.Request("https://api.dataengine.chain.link" + path, headers=h), timeout=20)
            return True
        except urllib.error.HTTPError as e:
            if e.code in (401, 403, 404):
                return False
            if e.code != 429 and e.code < 500 or attempt == 4:
                raise
        except (urllib.error.URLError, TimeoutError):
            if attempt == 4:
                raise
        time.sleep(1 + 2 * attempt)


def profile_assets(rows, manifest):
    """The profile's assets: the manifest's live Reality hub collateral, feeds from rows."""
    by_token = {r["token"].lower(): r for r in rows}
    out = []
    for hub in manifest["hubs"]:
        for c in hub.get("collateral", []):
            if c.get("issuer") != "reality" or c.get("retired"):
                continue
            r = by_token.get(c["token"].lower())
            if r is None:
                raise SystemExit(f'{c["symbol"]}: no Data Streams feed for {c["token"]}')
            f = r["feeds"]
            feeds = {k: v.lower() for k, v in (("reg", f["reg"]), ("ext", f["ext"]), ("on", f["on"]), ("alt", f["single"])) if v}
            out.append({"label": c["symbol"], "symbol": c["symbol"], "ticker": r["ticker"],
                        "address": c["asset"].lower(), "issuer": "reality", "feeds": feeds})
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--keys", required=True, help=".env holding ARBISCAN_API_KEY")
    ap.add_argument("--env", help=".env holding STREAMS_USER_ID / STREAMS_SECRET (for --probe)")
    ap.add_argument("--probe", action="store_true")
    ap.add_argument("--directory", help="local copy of the Chainlink Arbitrum directory JSON")
    ap.add_argument("--rpc", default="https://arb1.arbitrum.io/rpc")
    ap.add_argument("--manifest", help="instance deployment manifest (for --out-profile-assets)")
    ap.add_argument("--out-profile-assets")
    ap.add_argument("--out-json", required=True)
    ap.add_argument("--review")
    a = ap.parse_args()

    keys = load_env(a.keys)
    block = int(get_json(a.rpc, json.dumps({"jsonrpc": "2.0", "id": 1, "method": "eth_blockNumber",
                                            "params": []}).encode())["result"], 16)
    toks = rtokens(keys["ARBISCAN_API_KEY"])
    info = token_info(a.rpc, sorted(toks), block)
    feeds = directory_feeds(a.directory)

    by_ticker = collections.defaultdict(list)
    for addr, i in info.items():
        sym = i["symbol"]
        if not sym.startswith("r") or len(sym) < 2:
            continue
        by_ticker[sym[1:].upper().replace(".", "")].append((addr, i))

    rows, ambiguous, excluded = [], [], {}
    for t in sorted(feeds):
        cands = by_ticker.get(t, [])
        if not cands:
            continue
        if t in EXCLUDE:
            excluded[t] = EXCLUDE[t]
            continue
        if len(cands) > 1:
            # Several rTokens claim the ticker: keep the one with the most supply, report it.
            cands.sort(key=lambda c: -c[1]["supply"])
            ambiguous.append((t, [c[0] for c in cands]))
        addr, i = cands[0]
        f = feeds[t]
        rows.append({"symbol": i["symbol"], "ticker": t, "name": i["name"],
                     "token": addr, "supply": str(i["supply"]),
                     "feeds": {k: f.get(k, "") for k in ("reg", "ext", "on", "single")}})

    if a.probe:
        env = load_env(a.env)
        user, secret = env["STREAMS_USER_ID"], env["STREAMS_SECRET"]
        for r in rows:
            r["readable"] = {k: probe(user, secret, v) for k, v in r["feeds"].items() if v}
    readable = sum(1 for r in rows if any(r.get("readable", {}).values()))

    date = datetime.date.today().isoformat()
    doc = {
        "_comment": ("Arbitrum Reality assets: every rToken whose underlying equity has a production "
                     "Chainlink Data Streams feed on Arbitrum, less the tickers in excluded (no exit). "
                     "feeds.reg/ext/on are v11 session feeds; feeds.single is the v8 all-hours feed. "
                     "readable: whether the dev Streams keys could read each feed at generation time. "
                     "Generated by oracleSystem scripts/v2/gen_arbitrum_reality.py; do not edit by hand."),
        "issuer": "reality", "generated": date, "block": block,
        "rTokens": len(info), "equityTickers": len(feeds), "readableTickers": readable if a.probe else None,
        "excluded": excluded,
        "assets": rows,
    }
    json.dump(doc, open(a.out_json, "w"), indent=1)
    open(a.out_json, "a").write("\n")

    if a.out_profile_assets:
        if not a.manifest:
            raise SystemExit("--out-profile-assets needs --manifest")
        assets = profile_assets(rows, json.load(open(a.manifest)))
        json.dump(assets, open(a.out_profile_assets, "w"), indent=2)
        open(a.out_profile_assets, "a").write("\n")

    if a.review:
        with open(a.review, "w") as w:
            w.write("ticker\tsymbol\tname\ttoken\tsupply\treadable\n")
            for r in rows:
                w.write(f'{r["ticker"]}\t{r["symbol"]}\t{r["name"]}\t{r["token"]}\t{r["supply"]}\t'
                        f'{",".join(k for k, v in r.get("readable", {}).items() if v)}\n')
    print(f"block {block}: {len(info)} rTokens, {len(feeds)} equity tickers, {len(rows)} listed, "
          f"{readable if a.probe else '?'} readable with the dev keys; excluded: {sorted(excluded) or 'none'}; "
          f"ambiguous: {ambiguous or 'none'}",
          file=sys.stderr)


if __name__ == "__main__":
    main()
