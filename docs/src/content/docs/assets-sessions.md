---
title: Assets & Sessions
description: Supported assets, trading sessions, and price calculation
sidebar:
  order: 4
---

## Overview

Poppie supports [Ondo](https://ondo.finance) Global Markets tokenized securities on BSC, covering major US stocks and ETFs like AAPL, TSLA, NVDA, SPY, and QQQ.

Prices update on a regular interval during US market hours (weekdays 4 AM to 8 PM Eastern for major stocks, 9:30 AM to 4 PM for others). On weekends, no prices are pushed -- this is expected. The system resumes automatically when markets reopen.

Most assets (Tier A) have pricing available across regular, pre-market, post-market, and overnight sessions -- 24/5 coverage (Sunday 8 PM through Friday 8 PM ET, closed on weekends). The remaining Tier B assets (RKLB, NFLX) only have pricing during regular market hours.

The on-chain price equals the stock's market price multiplied by Ondo's conversion rate (the "shares multiplier"). This conversion accounts for the ratio between real shares and tokenized shares.

---

## Technical Details

### Trading sessions

US equity markets operate in four trading sessions. [Chainlink Data Streams](https://data.chain.link) provides separate price feed IDs for each session, reflecting differences in liquidity and price discovery across extended hours.

| Session | Hours (ET) | Days |
|---------|-----------|------|
| Regular (reg) | 9:30 AM -- 4:00 PM | Mon--Fri |
| Pre-market (pre) | 4:00 AM -- 9:30 AM | Mon--Fri |
| Post-market (post) | 4:00 PM -- 8:00 PM | Mon--Fri |
| Overnight (on) | 8:00 PM -- 4:00 AM next day | Sun--Thu |

**Weekend gap:** Friday 8:00 PM ET to Sunday 8:00 PM ET -- no sessions are active and all assets are skipped. This is expected behavior. The monitor reports it as `WARNING`, not `ERROR`.

These are Chainlink's session definitions (`marketStatus`), and they are what the keeper follows. Holidays report closed.

**NYSE extended hours (from 2026-12-06).** US exchanges now trade from 9:00 PM ET Sunday to 8:00 PM ET Friday, pausing 8:00–9:00 PM ET Monday to Thursday. Chainlink kept its streams, feed IDs and session definitions unchanged.

- The overnight session still starts at 8:00 PM ET, including during the exchanges' pause.
- No feed IDs or keeper code had to change.
- On 2026-12-09 at about 8:07 PM ET, during the pause, the overnight mids were seconds old with normal spreads. They come from overnight venues, not the exchanges.
- If an overnight mid freezes in that hour, the v2 keeper's mid-age check catches it (see [Keeper](/keeper/), "Data Streams input checks").

**Weekends and holidays.** The 24/5 streams publish no prices while the market is closed. Chainlink sells separate 24/7 US Equities streams, which keep publishing an off-hours price derived from perpetual futures markets. We don't use them; availability and cost are asked in POP-106.

### Asset tiers

- **Tier A** -- Most liquid stocks and ETFs. Have Chainlink feed IDs for all 4 sessions (reg, pre, post, on). Prices can be pushed 24/5 (Sunday 8 PM through Friday 8 PM ET).
- **Tier B** -- Less liquid stocks. Only have a regular session feed ID. Prices are only pushed during regular market hours (9:30 AM -- 4:00 PM ET, Mon--Fri).

### Asset list

All assets are Ondo GM tokens on BSC. Addresses are checksummed lowercase as stored in [`pkg/chains/assets.go`](https://github.com/oku-trade/poppie/blob/main/pkg/chains/assets.go).

| # | Label | Token Address (BSC) | Tier | Sessions |
|---|-------|---------------------|------|----------|
| 1 | AAPLon | [`0x390a684ef9cade28a7ad0dfa61ab1eb3842618c4`](https://bscscan.com/address/0x390a684ef9cade28a7ad0dfa61ab1eb3842618c4) | A | reg, pre, post, on |
| 2 | AMDon | [`0x9f16e46c73b43bdb70861247d537bee4ea18f639`](https://bscscan.com/address/0x9f16e46c73b43bdb70861247d537bee4ea18f639) | A | reg, pre, post, on |
| 3 | AMZNon | [`0x4553cfe1c09f37f38b12dc509f676964e392f8fc`](https://bscscan.com/address/0x4553cfe1c09f37f38b12dc509f676964e392f8fc) | A | reg, pre, post, on |
| 4 | BABAon | [`0xd5964f3fcee8d649995ab88f04b8982539c282d2`](https://bscscan.com/address/0xd5964f3fcee8d649995ab88f04b8982539c282d2) | A | reg, pre, post, on |
| 5 | COINon | [`0xf8589b526fdd65f7f301c605a6e04f0f1b4b3620`](https://bscscan.com/address/0xf8589b526fdd65f7f301c605a6e04f0f1b4b3620) | A | reg, pre, post, on |
| 6 | CRCLon | [`0x992879cd8ce0c312d98648875b5a8d6d042cbf34`](https://bscscan.com/address/0x992879cd8ce0c312d98648875b5a8d6d042cbf34) | A | reg, pre, post, on |
| 7 | GOOGLon | [`0x091fc7778e6932d4009b087b191d1ee3bac5729a`](https://bscscan.com/address/0x091fc7778e6932d4009b087b191d1ee3bac5729a) | A | reg, pre, post, on |
| 8 | INTCon | [`0xa528caaa2f96090e379d43f90834c75df54d6e74`](https://bscscan.com/address/0xa528caaa2f96090e379d43f90834c75df54d6e74) | A | reg, pre, post, on |
| 9 | METAon | [`0xd7df5863a3e742f0c767768cdfcb63f09e0422f6`](https://bscscan.com/address/0xd7df5863a3e742f0c767768cdfcb63f09e0422f6) | A | reg, pre, post, on |
| 10 | MSFTon | [`0x6bfe75d1ad432050ea973c3a3dcd88f02e2444c3`](https://bscscan.com/address/0x6bfe75d1ad432050ea973c3a3dcd88f02e2444c3) | A | reg, pre, post, on |
| 11 | MSTRon | [`0x7313ea16493b2f55054df0131a3a14b043ec8992`](https://bscscan.com/address/0x7313ea16493b2f55054df0131a3a14b043ec8992) | A | reg, pre, post, on |
| 12 | MUon | [`0x8b6acf6041a81567f012ff6a4c6d96d5818d74bf`](https://bscscan.com/address/0x8b6acf6041a81567f012ff6a4c6d96d5818d74bf) | A | reg, pre, post, on |
| 13 | NFLXon | [`0x7048f5227b032326cc8dbc53cf3fddd947a2c757`](https://bscscan.com/address/0x7048f5227b032326cc8dbc53cf3fddd947a2c757) | B | reg |
| 14 | NVDAon | [`0xa9ee28c80f960b889dfbd1902055218cba016f75`](https://bscscan.com/address/0xa9ee28c80f960b889dfbd1902055218cba016f75) | A | reg, pre, post, on |
| 15 | ORCLon | [`0x03e4bd1ea53f1da84513da0319d1f03dd1bbcf93`](https://bscscan.com/address/0x03e4bd1ea53f1da84513da0319d1f03dd1bbcf93) | A | reg, pre, post, on |
| 16 | QQQon | [`0x0cde6936d305d5b34667fc46425e852efd73559a`](https://bscscan.com/address/0x0cde6936d305d5b34667fc46425e852efd73559a) | A | reg, pre, post, on |
| 17 | RKLBon | [`0xb4d695569236273745b4cd54b539b1b9cc1513af`](https://bscscan.com/address/0xb4d695569236273745b4cd54b539b1b9cc1513af) | B | reg |
| 18 | SNDKon | [`0x4fd67cb8cfedc718bac984b5936abe3330d0a2a4`](https://bscscan.com/address/0x4fd67cb8cfedc718bac984b5936abe3330d0a2a4) | A | reg, pre, post, on |
| 19 | SPYon | [`0x6a708ead771238919d85930b5a0f10454e1c331a`](https://bscscan.com/address/0x6a708ead771238919d85930b5a0f10454e1c331a) | A | reg, pre, post, on |
| 20 | TSLAon | [`0x2494b603319d4d9f9715c9f4496d9e0364b59d93`](https://bscscan.com/address/0x2494b603319d4d9f9715c9f4496d9e0364b59d93) | A | reg, pre, post, on |
| 21 | TSMon | [`0xc37042a7a4fa510d8884a433762ab87257b91965`](https://bscscan.com/address/0xc37042a7a4fa510d8884a433762ab87257b91965) | A | reg, pre, post, on |

**Summary:** See the tier column above for each asset's session availability.

### Chainlink Data Streams feed IDs

Each session for each asset has a separate Chainlink Data Streams feed ID. The [keeper](/keeper/) selects whichever session currently has the freshest price. Feed IDs are hardcoded in [`pkg/chains/assets.go`](https://github.com/oku-trade/poppie/blob/main/pkg/chains/assets.go).

| Label | Regular Hours | Extended Hours | Overnight |
|-------|--------------|----------------|-----------|
| AAPLon | `0x000bbd87...cff1` | `0x000b8b93...0b5b` | `0x000b313c...c0b` |
| AMDon | `0x000b122b...6849` | `0x000bdf6a...85c9` | `0x000b10cf...70fe` |
| AMZNon | `0x000bfb41...f65c` | `0x000b2544...e868` | `0x000b9bba...6693` |
| BABAon | `0x000b08f6...7b9b` | `0x000be271...a82` | `0x000be785...6384` |
| COINon | `0x000b62fc...08c9` | `0x000bf92a...655b` | `0x000bf8d8...6393` |
| CRCLon | `0x000b0f23...c490` | `0x000bb32d...7e2b` | `0x000b409e...10cc` |
| GOOGLon | `0x000b1a2a...1e97` | `0x000ba0be...0355` | `0x000b2630...cfbc` |
| INTCon | `0x000bf16a...5b30` | `0x000b83f7...f334` | `0x000b9293...7ffb` |
| METAon | `0x000bc63e...1166` | `0x000b2f98...c2ee` | `0x000bd63d...f7ef` |
| MSFTon | `0x000bc4bc...12ab` | `0x000b473f...9a9e` | `0x000bcff8...2d6a` |
| MSTRon | `0x000b60db...bbbe` | `0x000b46db...3859` | `0x000bb69c...6496` |
| MUon | `0x000bf544...981a` | `0x000baeff...db51` | `0x000b7eb9...65f5` |
| NFLXon | `0x0008e9aa...8a06` | -- | -- |
| NVDAon | `0x000b6aa0...24b9` | `0x000bb043...2145` | `0x000b4798...88a9` |
| ORCLon | `0x000bc155...8837` | `0x000b82e0...382c` | `0x000be0a2...a334` |
| QQQon | `0x000bc47f...30b7` | `0x000b6f14...7dd7` | `0x000b59dc...dc91` |
| RKLBon | `0x000bd872...25d9` | `0x000b433a...5bcd` | `0x000b3f2d...3b57` |
| SNDKon | `0x000b66cf...ec55` | `0x000b7d9a...5e05` | `0x000baa82...b43d` |
| SPYon | `0x000bc7e4...05ac` | `0x000b1a79...7301` | `0x000b0580...1bd3` |
| TSLAon | `0x000b2dbe...e13d` | `0x000b9e87...4b07` | `0x000b6755...0107` |
| TSMon | `0x000b71d0...0a5b` | `0x000b4a7e...9c8e` | `0x000bd914...a056` |

### Session selection algorithm

This section describes the BSC keeper (`pkg/push`). The v2 keeper selects feeds differently: by each feed's own session, with checks on the mid's age, the spread and a zero mid (see [Keeper](/keeper/), "Data Streams input checks"). POP-109 brings the BSC keeper in line.

1. For each asset, the keeper checks all enabled sessions (all 4 for Tier A, only reg for Tier B).
2. For each session, it looks up the Chainlink feed ID and checks if the stream has a price younger than 10 minutes (the feed freshness threshold).
3. The session with the freshest price wins.
4. If no session has a fresh price, the asset is skipped for this push cycle.
5. Priority order when multiple sessions have equally fresh prices: **reg > pre > post > on**.

### Ondo shares multiplier

The final on-chain price is:

```
on_chain_price = chainlink_stock_price * ondo_multiplier
```

The multiplier converts from the real stock price to the Ondo tokenized share price. It accounts for stock splits, corporate actions, and the initial share creation ratio.

Sources (in priority order):

1. **Ondo GM API** -- calls `https://api.gm.ondo.finance/v1/assets/all/prices/latest` with an API key. This is the primary source.
2. **On-chain SyntheticSharesOracle (SSO)** -- fallback. Reads `getSValue(address)` from contract [`0xF4Fd8a1B412633e10527454137A29Db7Aa35F15e`](https://bscscan.com/address/0xF4Fd8a1B412633e10527454137A29Db7Aa35F15e) on BSC.

Both sources have been verified to return identical values for all supported assets. The keeper uses the API as primary because it is faster and does not consume gas for a read call.
