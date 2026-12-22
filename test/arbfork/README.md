Arbitrum fork scenarios for the keeper service (`make test-fork`). `src/PoppieEulerOracle.sol` and
`src/interfaces/` are copies of poppieOracle `src/` (commit 7100ec8, CRLF stripped); keep them in sync. The
internal/chain anvil tests build the same sources. Tests need `ARB_RPC_URL` (or `ALCHEMY_API_KEY` in `.env`),
`anvil` and `forge`; `ARBFORK_VERBOSE=1` streams the keeper's logs. `testdata/GovernorAccessControlEmergency.json`
is the forge artifact of evk-periphery `GovernorAccessControlEmergency` (commit 96b83f8, solc 0.8.24), deployed by
`TestFreezeInstanceC`. `ARBFORK_TIMING=1` runs the slow D21 timing measurement (`TestFreezeTiming`, about 20 min;
writes `timing.json` and `timing.md` to the absolute directory `TIMING_OUT`) and `TestDrillRPCBlackhole`.
