# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

An **EVMI exporter plugin** for the **Clear DeFi protocol** — an ordinary Go program (`package main`, plain `go build`), not a `-buildmode=plugin` shared object. EVMI launches it as a **subprocess** and calls it over gRPC via [hashicorp/go-plugin](https://github.com/hashicorp/go-plugin), so its toolchain and dependency versions are its own business and a panic here kills only this process. It consumes a pipeline's decoded EVM logs *in block order* and materializes protocol state into PostgreSQL. **Every table figure is derived purely from events** — the only RPC the plugin makes is on Curve pool *discovery* (see the host API note below), never per event.

It implements `exporter.Exporter` (`Name`/`Init`/`NewLogEvent`/`Close`) plus the optional `exporter.Configurable` (`ConfigSchema`, which EVMI extracts at install time by running the binary once, and validates each exporter's `pluginConfig` against) from `github.com/evmi-cloud/go-evm-indexer/pkg/exporter`; `func main()` hands the implementation to `exporter.Serve`, which blocks until EVMI disconnects. Two constraints follow from the subprocess model: the `main` package must live at the **repo root** (that is the path EVMI clones and builds), and **nothing may be written to stdout** — stdout is the handshake/gRPC channel, so all logging goes to stderr via the standard library `log` package (EVMI captures it into its own log).

## Commands

```bash
# Plain go build — the repo root is the build target EVMI itself uses.
go build -o clear-defi .

go vet ./...
go test ./...                    # unit tests only (helpers_test.go, curve_test.go — the latter
                                 # covers the Transfer binding and pool-address resolution
                                 # against an httptest stand-in for the RPC node)
go test ./... -run TestClassify  # a single test

# Integration test — requires a real Postgres (uses NUMERIC / JSONB / GREATEST / ON CONFLICT;
# SQLite won't do). It DROPs all clear_* tables first, so point it at a scratch DB.
CLEAR_DEFI_POSTGRES_DSN='postgres://evmi:evmi@localhost:5432/evmi?sslmode=disable' \
  go test ./... -run TestReplayProtocol -v

# Bump the SDK (the one compatibility surface left: EVMI rejects a plugin built against an
# incompatible protocol version at handshake, naming the mismatch). NOTE the indexer's
# release tags are `0.3.0`, not `v0.3.0` — not valid Go module versions, so `go list -m
# -versions` shows none of them and `@0.3.0` does not resolve. Map the release to its
# commit and pin the pseudo-version:
#   git ls-remote --tags --refs https://github.com/evmi-cloud/go-evm-indexer.git
go get -u github.com/evmi-cloud/go-evm-indexer && go mod tidy
```

Dependencies are `lib/pq`, the EVMI SDK, and [`lmittmann/w3`](https://github.com/lmittmann/w3)
(chain access — RPC client, ABI bindings; it pulls in go-ethereum). Note `go get -u` will raise the
`go` directive, so bump deliberately and keep the Dockerfile's `GO_IMAGE` in step with it.

Pub/Sub notifications are NOT this plugin's job: the generic `gcp-pubsub` exporter plugin
(github.com/evmi-cloud/go-evm-indexer-plugins, backed up at TreveeXYZ/go-evm-indexer-plugins) runs
as a second exporter on the same pipeline and publishes every log with filterable attributes
(`eventName`, `contractName`, `address`, `chainId`). This plugin stays a pure materializer. Note
the two exporters advance independent cursors: a Pub/Sub message can precede this plugin's
materialization of the same event — consumers must not read `clear_*` expecting the event that
woke them to already be there.

`.github/workflows/` follows the org-wide chain: `ci.yml` (vet + build + full test suite against a
Postgres service container, on every PR), `build.yml` (builds and stores the release image on a
GitHub release — deploys nothing) and `deploy.yml` (human-triggered rollout/rollback of a chosen
version). The `Dockerfile` builds the **production EVMI image**: the indexer server compiled from
our pinned fork (`TreveeXYZ/go-evm-indexer`, same commit the SDK is pinned to) plus this plugin's
source baked in as a local git repo with warmed module/build caches — EVMI's only plugin source is
`git clone` + `go build` at startup, so the first boot performs that one build fully offline
(`gitUrl: "file:///opt/clear-evmi-plugin"`). Config is mounted at runtime via `CONFIG_FILE_PATH`.

`autoload.config.json` wires the entire EVMI deployment declaratively (ABIs, blockchain, log store, pipeline, sources, plugin, exporter). Its `plugins` entry is `{name, description, gitUrl, gitRef}` — git is the only supported source and the build target is always the repo root, so there is no package path to configure. See README for the placeholders to replace before use.

## Architecture and invariants

The whole pipeline is small (`main.go`, `registry.go`, `dispatch.go`, `schema.go`, `db.go`, `handlers.go`, plus `host.go`/`curve.go` for the one path that reaches out of the process) but three cross-cutting rules make it work; understand these before changing any handler.

**1. Routing is by address, via a registry — classification by ABI name happens at most once per contract.** `NewLogEvent` (`main.go`) resolves a log's `contractKind` by looking its **address** up in an in-memory registry (`clearExporter.registry`), not by re-deriving it from the ABI name on every event. The registry is seeded on `Init` from `pluginConfig.contracts` (`[{address, kind}]`, `kind` ∈ base_reserve/meta_reserve/iou/curve/oracle/factory/curve_deployer/curve_factory) and reloaded from the `clear_contracts` table, so contracts discovered on earlier runs survive restarts (`registry.go`: `seedContracts`/`loadRegistry`/`resolveKind`/`trackContract`). On the **first sight** of an unregistered address, `resolveKind` falls back to `classify()` (the case-insensitive substring matcher in `db.go`: `…Oracle…`, `…Curve…Factory…`/`…StableSwap…Factory…`, `…Deployer…`, `…Reserve…Factory…`, `…Base…Reserve`, `…Meta…Reserve`, `…IOU…`, `…Curve…`/`…StableSwap…`/`…Pool…` — **order matters**, the deployer/factory names also contain "pool"/"reserve"/"curve"), caches the result, and persists a `source='dynamic'` row — so `classify()` runs once per address, never per event.

**Discovery events register contracts eagerly**, each inside the handling tx: `dispatchReserve` calls `trackContract(iou, iouKind)` on `AssetAdded` (both reserve types spawn IOUs); `handleNewClearReserve` registers the reserve the `ClearReserveFactory` announces, with the kind from its `reserveType` enum; `handlePoolDeployed` registers the pool the `ClearCurvePoolDeployer` announces; `handleCurvePoolDeployed` registers the pool the `CurveStableSwapFactoryNG` announces (address resolved over RPC — see below). `clear_contracts` (PK `(chain_id, address)`) is the source of truth; source ABIs still need sensible names for the first-sight fallback, and a new contract type means extending `classify()` **and** `kindFromString`/`contractKind.String()`. Untracked addresses are ignored (their event id is still marked processed).

Registering an address only fixes its **routing** — evmi still has to deliver its logs, which needs a pipeline source for it. `autoload.config.json` runs each reserve and the pool deployer as `FACTORY` sources so their children are auto-sourced; the `ClearReserveFactory` can't be one (a factory source spawns a single child ABI, and it deploys both reserve types), so reserves need their own source entries. Curve pools no longer need one either — the plugin creates their source itself (below).

> **Host API use (SDK ≥ 0.3.0) — `host.go`.** `Context.Host` is a reverse channel from the plugin back into EVMI: `Blockchain()` (chain info + the `RpcUrl` the indexer polls), `CreateLogSource()` (register a contract to index as a child of an existing source, idempotent per `(Parent, Address)`), and `UpsertAbi`/`GetAbi`/`GetAbiByID`/`ListAbis`. The plugin uses exactly two of them, on the Curve factory path only (see "Curve pool discovery" below); it is **nil on older servers**, and every use is behind a nil check that degrades to a stderr warning, so the plugin still runs unchanged on a pre-host-API server. Still unused, if wanted later: `handleNewClearReserve` already resolves the reserve address *and* its base/meta kind, so it could `CreateLogSource` the reserve itself (parent = `log.SourceId`, ABI per kind) and retire the hand-written per-reserve source entries in `autoload.config.json` — the exact gap the two-child-ABI problem above leaves open. The RPC endpoint would also make meta-reserve balance tracking possible (see that limitation below), which is a bigger change than discovery and deliberately not attempted.

**2. Exactly-once via a processed-events ledger.** EVMI delivery is at-least-once. `NewLogEvent` (`main.go`) opens a transaction, does `INSERT INTO clear_processed_events (id) ... ON CONFLICT DO NOTHING`, and if the row already existed (RowsAffected == 0) it **rolls back and does nothing** — the log was already applied. Only new ids reach `dispatch()`. This is what keeps balance arithmetic (which is *additive*, `balance = balance + delta`) from double-counting on a restart/redelivery. Every handler runs inside this one transaction (`tx`); never open a second DB connection or commit mid-handler. The `id` is evmi's stable `chainId:block:logIndex`.

**3. Two write styles, deliberately different.**
   - **Balances & supplies are cumulative deltas** — ERC20 `Transfer` is decomposed into mint (from zero addr → +supply), burn (to zero addr → −supply), or transfer (−from/+to), and `adjustBalance` upserts `balance + delta`. These are correct *only* if indexing starts at/before the contract's first event; starting mid-history yields negative balances (documented limitation).
   - **History rows are idempotent inserts** — swaps, activity, curve liquidity all use `INSERT ... ON CONFLICT (id) DO NOTHING`, keyed by the event id. Safe to reapply.

`dispatch()` in `dispatch.go` is a method on `*clearExporter` that routes by the already-resolved `contractKind` into a **per-contract dispatcher** (`dispatchReserve`/`dispatchIOU`/`dispatchCurve`/`dispatchOracle`/`dispatchFactory`/`dispatchCurveDeployer`/`dispatchCurveFactory`), each of which switches only over the events its contract emits; unhandled events (Approval, Paused/Unpaused, AuthorityUpdated, the adapter's `PriceIdSet`/`OracleUpdated`/`MaxPriceAgeUpdated`, the routers' own events) fall through and are ignored. Adding an event = add a `case` to the relevant per-contract dispatcher + a handler in `handlers.go` + (usually) a column/table in `schema.go`. Adding a whole contract type also touches the registry (`classify`, `kindFromString`, `contractKind.String()`) and `dispatch`.

The ABIs in `autoload.config.json` are generated from the contracts repo's deployed artifacts (`ignition/deployments/chain-*/artifacts/*.json`) and are event-only. When the contracts change their logs, regenerate them from those artifacts rather than hand-editing — a missing event is silent (evmi just never decodes it).

## Conventions that matter

- **Multi-chain: every table carries `chain_id`.** One database can hold state for more than one chain, so `chain_id` (from `log.ChainId`, or `ctx.ChainId` in `Init`) is on every table and is threaded into every INSERT/UPDATE/WHERE/`ON CONFLICT` and every cross-table join. For entity/address-keyed tables (`clear_reserves`, all `*_balances`, `clear_reserve_assets`, `clear_reserve_token_balances`, `clear_oracle_prices`, `clear_curve_pools`, `clear_reserve_value_history`, `clear_reserve_settings`, `clear_protocol_config`, `clear_contracts`) `chain_id` is **part of the PRIMARY KEY** — the same address can exist on two chains (deterministic CREATE2), so it must not collide. History tables keyed by the event `id` (already `chainId:block:logIndex`, globally unique) keep `id` as the sole PK and carry `chain_id` only as a filter column. Helpers (`ensureReserve`/`ensureCurve`/`ensureIou`/`adjustBalance`/`adjustTokenBalance`/`bumpReserve`/`reserveAssetsByPosition`/`applyReserveAmounts`) all take `chainID uint64`. Note: adding `chain_id` changed existing PKs, and `CREATE TABLE IF NOT EXISTS` won't migrate a pre-existing table — an existing deployment needs a real migration (or drop the `clear_*` tables on a scratch DB).
- **Tracked-contracts registry** — `clear_contracts (chain_id, address) → (kind, source, first_block)` is the routing registry (see invariant 1). `source='config'` rows come from `pluginConfig.contracts` at `Init` (config wins over a prior dynamic row); `source='dynamic'` rows are added at runtime (`trackContract`/`resolveKind`) with `ON CONFLICT DO NOTHING` so the first writer's row stands. The in-memory `registry` is a per-chain `map[address]contractKind` guarded by a mutex.
- **Addresses** are always lowercased via `normAddr` before use as a key (evmi emits mixed-case checksummed hex). The zero address is the ERC20 mint/burn counterparty (`isZeroAddr`).
- **Solidity vs Vyper arg names**: the same field is named differently across contracts (`from`/`to` vs `sender`/`receiver`). `firstArg(args, keys...)` returns the first present key — this is why Curve (Vyper) transfers and reserve (Solidity) transfers both work through one `handleTransfer`.
- **Amounts** are `NUMERIC` (uint256-safe) throughout; helpers (`num`, `numOrZero`, `nullNum`, `neg`) coerce possibly-absent string args into decimal strings/`sql.NullString`.
- **Array ABI args have TWO renderings and both must be accepted** (`splitArrayArg` in `db.go`). Which one arrives depends on the server: a real JSON array (`["1","2"]`) from a server that serializes array args, or Go's `fmt.Sprint` form (`[1 2]`, `[0xAbC… 0xDeF…]`) from one whose `formatArgValue` has no slice case and falls through to `fmt.Sprint`. The current indexer (0.3.0) does the latter — its own test asserts `formatArgValue([]*big.Int{1,2}) == "[1 2]"` — so this is the live behaviour, not an edge case. The `fmt.Sprint` form is **not JSON**: passing it straight to a `JSONB` column fails with `pq: invalid input syntax for type json`, and `json.Unmarshal` on it fails outright. `splitArrayArg` tries JSON first (so `["1","2"]` is never split on whitespace) and falls back to whitespace splitting, keeping numbers as literal text so a uint256 never goes through `float64`. Three args depend on it: reserve `Deposit`/`Withdraw` `amounts[]`, Curve `token_amounts`/`fees`, and `NewClearReserve` `tokens[]`. For the `JSONB` columns, `jsonArrayArg` normalizes either form into a canonical JSON array of strings.
- `schema.go` holds the entire DDL as one `const schema` string, applied on `Init` when `autoMigrate` (config, default true). All tables are `CREATE TABLE IF NOT EXISTS`; changing the schema of an existing table needs a real migration, not an edit here.

## Reserve physical token balances

`clear_reserve_token_balances (reserve, asset) → balance` reconstructs a reserve's **`accountedBalance(asset)`** purely from event token-flows — distinct from the LP/NAV figures in `clear_reserves`. Since the audit the contracts value themselves on `accountedBalance`, not raw `balanceOf`: every entry point moves tokens through `_pullAsset`/`_pushAsset` (`_pullLeg`/`_pushLeg` on the meta), and a plain transfer stays quarantined until governance calls `recognizeDonation`, which emits `DonationRecognized(asset|leg, units)`. So the reconstruction is exact, not an approximation of `balanceOf`. **Both reserve types are tracked.** Every event that moves an underlying token is applied as a signed delta (`adjustTokenBalance`): `Deposit`/`Withdraw`, `SingleAsset*` (deposit +amount−fee; withdraw −(amountOut+fee)), `Rebalanced`/`Swap` (+in/−out), `IOUMinted`/`IOURedeemed` (±amount, 1:1 backing), `FlashLoan` (+fee only — principal round-trips in-tx), `DonationRecognized` (+units).

Every event but `Deposit`/`Withdraw` names its token outright (`asset`, `tokenIn`/`tokenOut`, `token`, `leg`) and is identical across the two reserve types, so it needs no mapping. `Deposit`/`Withdraw` differ, and that is the whole of the difference:

- a **base** reserve carries a positional `amounts[]` aligned with the contract's append-only `assetList`, so `clear_reserve_assets.position` (assigned from the asset count at `AssetAdded` time) maps `amounts[i]` back to its token (`applyReserveAmounts`);
- a **meta** reserve carries named per-leg scalars instead (`baseLpIn`/`nativeIn`, `baseLpOut`/`nativeOut`) and names no address, so the legs are resolved first (`metaLegs` → `applyMetaAmounts`). The **BaseLP leg is the one whose asset IS a base reserve** — a lookup against `clear_reserves.kind = 'base'`, not a convention, so it does not depend on the order `AssetAdded` was emitted in; position order (native first) is only the fallback when the base reserve is not indexed. Either leg resolving empty makes `adjustTokenBalance` a no-op rather than mis-attributing an amount.

Exact only when indexing starts at the reserve's deployment (no missed flow, no missed `AssetAdded`). The plugin does not reconstruct the underlying tokens' own ERC20 `Transfer`s (those aren't reserve events).

`clear_reserve_assets.iou_supply` mirrors each asset's IOU `total_supply`: the IOU `Transfer` mint/burn path in `handleTransfer` updates both `clear_iou_tokens` (keyed by IOU address) and the registry row (`WHERE iou = <addr>`) in lockstep, so per-asset IOU supply is available without a join. `clear_iou_tokens.treasury_fees` sums the treasury's cut of each mint — only `ClearIOUMinted` carries that split (the paired `Transfer`s show the combined movement), so it is the one IOU event handled besides `Transfer`.

## Oracle state

`clear_oracle_prices` is **one row per asset** (PK = `asset`), folding events from two contracts (both classify as `oracleKind` — name contains "oracle"):
- **ClearOracle** — `OracleConfigured` (enabled, asset/oracle decimals, `price_ttl`, `redemption_price`, and sets `oracle` = the ClearOracle address), `ClearOracleRateChanged` (`price`), `ClearOracleRedemptionPriceChanged` (`redemption_price`).
- **PythOracleAdapter** — `PriceUpdated` (`price`), `AssetMaxConfidenceBpsUpdated` (`max_confidence_bps`, the per-asset Pyth confidence cap; NULL = the adapter's global default).
- **`ClearOraclePriceInvalidated`** (governance, audit I-07) zeroes `price` and NULLs `publish_time`, mirroring the contract (reads revert until a fresh update); config and `redemption_price` stay. Global events (`MaxConfidenceBpsUpdated`, `PythUpdated`, `ClearOracleSequencerCheckEnabled`) are ignored.

`publish_time` is Pyth's own timestamp for the price (the `publishTime` arg of `PriceUpdated`), i.e. when the feed published it rather than when it landed on-chain — so staleness can be judged against the source, not just against inclusion.

`last_refresh` is the **last refresh date**: every oracle handler stamps it with `log.BlockTimestamp` (block-header unix seconds — needs an EVMI server new enough to populate that field; see the pinned module version in `go.mod`), and `last_block` gets the same event's block number. The refresh cycle emits `ClearOracleRateChanged` (inside `updateCustomOraclePrice`) *and* the adapter's `PriceUpdated` in the same tx; both fold into the asset's row. Each handler upserts only its own columns (`INSERT … ON CONFLICT (asset) DO UPDATE`) so the row is created or patched in any order — except `handleOraclePublish` deliberately does **not** touch `oracle` (its `log.Address` is the adapter, not the ClearOracle). `parseBool` in `handlers.go` decodes the indexed `enabled` arg across the string forms evmi may emit.

## Reserve governance settings

`clear_reserve_settings` is **one row per reserve**, folded from the `set*` events both reserve types emit (`FlashFeeUpdated`, `BaseQuoteFeeBpsUpdated`, `SingleAssetFeeBpsUpdated`, `RedemptionProximityBpsUpdated`, `IouDistributionUpdated`, `BaseQuoteDistributionUpdated`, `SwapSpreadBpsUpdated`, plus base-only `RebalanceTriggerBpsUpdated` and meta-only `RebalanceDeviationBpsUpdated`). The audited contracts dropped `ConfigUpdated` (the factory pointer is immutable) and `DepositWeightToleranceBpsUpdated`; their columns are dropped on migration. `handleReserveSettings` takes a flat list of column/value pairs from the dispatcher and builds the upsert via the shared `upsertPatch` (also used by `clear_curve_deployer_config`), so each event patches **only its own columns** and the row can be created or updated in any order.

The parameter reference is `RESERVE-SETTINGS.md` in the contracts repo. Two things follow from it: a column is **NULL until its setter is first called** — the contract defaults are not emitted at `initialize`, so absence means "still at the default", not zero; and parameters fixed at `initialize` (`targetBaseLpBps`, the asset set) never appear here — the meta legs' target weights arrive through `AssetAdded` as `clear_reserve_assets.weight` instead.

## Factory and pool-deployer state

- **`clear_protocol_config`** — one row per `ClearReserveFactory` (which *is* the `IClearFactory` every reserve points at): `treasury` (from `NewTreasury`), `curve_pool_deployer` (from `CurvePoolDeployerUpdated`) and each clone type's current implementation + the version the factory bumped it to (`New{BaseReserve,MetaReserve,IOU}Implementation`). Same patch-only-your-columns upsert shape as the settings table.
- **`clear_curve_deployer_config`** — one row per `ClearCurvePoolDeployer`: the Curve factory it deploys through (`FactoryUpdated`) and the pool parameters (`PoolParamsUpdated`: amplification, fee, offpeg multiplier, MA window, implementation idx).
- **`clear_reserves`** gains `name`/`symbol`/`implementation`/`reserve_index`/`tokens`/`factory` from `NewClearReserve`. They stay NULL for a reserve seen only through its own logs (indexing started after deployment, or the factory isn't a source).
- **`clear_curve_pools`** gains `reserve`/`base_pool`/`coin`/`is_base_pool`/`deployer` from `PoolDeployed`, which links every deployer-built pool back to the reserve it serves. `coin == 0` marks the reserve's plain base pool (there `pool == basePool`); it is stored as `is_base_pool = true` with `coin` NULL. Otherwise the pool is a metapool pairing `coin` — an asset's IOU, or a meta reserve's native token / native IOU — against `base_pool`.

## Token directory (`clear_tokens`)

One row per ERC20 the protocol touches, keyed `(chain_id, address)`, with `name`/`symbol`/`decimals`. `ensureToken` (`handlers.go`) is called wherever a token address **enters** the schema — `handleAssetAdded` (a reserve's asset, the IOU minted against it, and the reserve's own LP token), `handleNewClearReserve` (the reserve LP + its `tokens[]`), `handlePoolDeployed` and `handleCurvePoolDeployed` (the pool's LP token + the coins it pairs).

Three things make it cheap and safe to call from those paths:

- **Claim first, fetch second.** It does `INSERT … ON CONFLICT DO NOTHING` and only the writer that actually inserted the row spends an RPC round trip (`fetchTokenMeta`, one batch of `name()`/`symbol()`/`decimals()`), so a token already listed costs one indexed no-op INSERT. The claim lives in the caller's transaction, so a later failure rolls it back and the token is fetched again on redelivery — no half-written row survives.
- **Hints from the event.** `AssetAdded` states the asset's `decimals` and `NewClearReserve` the reserve's `name`/`symbol`; those are passed as `tokenMeta` hints. A **complete** set of hints skips the fetch entirely (that is how a Curve pool's LP token costs nothing — its metadata was just read back by `fetchCurvePool`).
- **Patch, never overwrite.** The update is `COALESCE(existing, new)` on every column, and a call with hints runs it even when the row already exists. So whichever site sees the token first keeps its answer, and a later event can fill a gap the getters left — a token whose `name()`/`symbol()` revert (bytes32-era ERC20s) still gets its `decimals` from the `AssetAdded` that names it, in either order.

Same best-effort rule as the pool metadata: a getter that reverts leaves its column NULL, only a request-level failure fails the event. With no RPC endpoint configured, rows still appear with whatever the discovery events carried. A token only reachable through flow events (a swap's `tokenIn` on a reserve whose `AssetAdded` predates the start block) is **not** registered — the same start-at-deployment caveat as the balances.

## Curve pool discovery (`curve.go`, `host.go`) — the one path that leaves the process

`CurveStableSwapFactoryNG` catches every pool deployed through Curve's own factory, not just the ones `ClearCurvePoolDeployer` built. Its two deployment events — `PlainPoolDeployed(coins[], A, fee, deployer)` and `MetaPoolDeployed(coin, base_pool, A, fee, deployer)` — **do not carry the address of the pool they created** (`deploy_plain_pool`/`deploy_metapool` return it, they never log it). So no EVMI `FACTORY` source can spawn the child; the factory is a plain `CONTRACT` source and `handleCurvePoolDeployed` does the work:

1. **Resolve the address from the deployment transaction's receipt.** Every StableSwap-NG pool fires `Transfer(0x0, msg.sender, 0)` at the end of its constructor, and `msg.sender` there is the factory (the pool is made with `create_from_blueprint`) — so the pool is the emitter of the **last such log before the deploy event** in the same tx (`resolveDeployedPool`). Chosen over reading `pool_list`/`pool_count`, because it needs **no archive node** (the index the pool got is historical state; the receipt is not) and it stays exact when one tx deploys several pools — which `ClearCurvePoolDeployer` does.
2. **Read back what no log carries** (`fetchCurvePool`): `name`/`symbol`/`decimals` from the pool, and `get_coins`/`get_decimals`/`get_implementation_address`/`is_meta` from the factory's registry view — as **one batched request**, since this is the endpoint the indexer polls. All **best-effort**: w3 fills in every call that succeeded and reports the rest through `w3.CallErrors` (a slice parallel to the calls), so a getter that reverts warns and leaves *only its own* column NULL. The coin list falls back to the event's own args (`eventCoins`). Careful when adding a field: read it out **only** if its slot in `CallErrors` is nil, or a zero value ends up masquerading as data.
3. **Register the pool** in `clear_contracts` (`curveKind`) and in `clear_curve_pools` / `clear_curve_pool_coins`, writing **only its own columns** (COALESCE on `deployer`/`base_pool`/`coin`) so the reserve linkage `PoolDeployed` writes in the same tx survives whichever handler lands second.
4. **`Host.CreateLogSource`** it as a child of the factory source (`Parent = log.SourceId`, `StartBlock = log.BlockNumber`), which is what makes the pool's own events start arriving. Idempotent per `(Parent, Address)`, so a redelivery never duplicates. The ABI id comes from `GetAbi(curvePoolAbi)`, falling back to `UpsertAbi` with the pool ABI embedded in `host.go`.

Error policy matters here: a **transport** failure returns an error, which rolls the tx back (the processed-events claim with it) so EVMI redelivers the block; an **unresolvable** pool (receipt read fine, no candidate) only warns, since retrying cannot help. No host / no RPC endpoint → warn and skip, i.e. the pre-host-API behaviour.

Chain access is [`lmittmann/w3`](https://github.com/lmittmann/w3): `w3.Dial` in `Init` (closed in `Close`), `eth.TxReceipt`/`eth.CallFunc` for the two RPC methods used, and `w3.MustNewFunc`/`w3.MustNewEvent` for ABI bindings written as Solidity signatures — no generated bindings, no hand-rolled ABI coding. Calls always run at `latest`: everything read is fixed at deployment, so no archive node is assumed. **`curve.go` is the only file that knows about w3/go-ethereum types** — it hands the rest of the plugin the same lowercase-hex and decimal-string values the schema uses, which is why `handlers.go` never sees a `common.Address`.

Config: `rpcUrl` (default = `Host.Blockchain().RpcUrl`), `curvePoolAbi` (default `CurveStableSwapNG`), `indexCurvePools` (default true).

## Who traded: `tx_from` and `clear_token_transfers`

A reserve's events name `msg.sender` and the recipient, and for anything sent through
`ClearBatchRouter` or `ClearAlphaFeeRouter` both are the router. Two additions carry the person:

- **`tx_from`** (`log.TransactionFrom`, lowercased, NULL when the server sends none) on
  `clear_reserve_swaps`, `clear_reserve_activity`, `clear_curve_swaps`, `clear_curve_liquidity` and
  on every transfer. The signer is the trader only when a wallet calls the router itself.
- **`clear_token_transfers`**, written by `recordTransfer` from `NewLogEvent`, **before** the log is
  routed by its contract: every `Transfer` delivered, whatever emitted it, tracked or not, keyed by
  the event id. A router holds nothing between calls, so outside account → router is what that
  account paid and router → outside account is what it received, exact for any route. The plugin
  takes no list of routers: readers (clear-app-api) know them and tell an outside account from a
  hop's own movement by the other side being in `clear_contracts` or the zero address.

What reaches the table is decided by the sources. A token the protocol issues has its own source,
so every transfer of it arrives. A plain stablecoin has none: `autoload.config.json` and
`deploy/config.prod.json` carry four `TOPIC` sources on the `Transfer` topic (ABI `ERC20Transfer`),
two per router, filtered on the sender (`topicFilters: [router]`) or the receiver
(`["", router]`), each address left-padded to 32 bytes. A new router is two more sources.

Three things follow, and they bite:

- **A log can arrive under an ABI name that says nothing about its contract.** A transfer of a
  tracked token that touches a router matches the token's source and a router source; the log store
  keeps it once, under whichever read it first. Routing is by address, so it is applied once either
  way — but `resolveKind` must not remember "unknown" off a `Transfer`, or a token first seen
  through a router source would be hidden from its own source until the next restart.
- **Those transfers can arrive late.** Each source has its own export cursor, so a share minted to
  the router can land after the flow event of its transaction, or after later events of the
  reserve. `handleTransfer` therefore snapshots the reserve on a mint or burn that came through a
  router source (`classify(log.ContractName) == unknownKind`), and `resnapshotReserveValue` rewrites
  the reserve's latest row under that row's own block when it is already past the transfer's. A
  share transfer from the reserve's own source still does not snapshot (see below).
- **The plugin is never handed a log twice**, so a column or table added later stays empty for
  what was already processed. `scripts/backfill-transfers.sh` fills `clear_token_transfers`,
  `tx_from` and `amounts` from the indexer's log store (`evm_logs`), idempotently; it has to say
  what `recordTransfer` and `setActivityAmounts` say, so change them together.

`clear_reserve_activity.amounts` (JSONB, `[{"asset","amount"}]`, zero amounts left out) is what a
base reserve's balanced `Deposit`/`Withdraw` moved per asset: the event's positional `amounts[]`
resolved through `clear_reserve_assets.position`, which the row's scalar columns cannot hold. NULL
on every other action; a meta reserve's two legs are in `amount` (BaseLP) and `amount2` (native).
`asset2` is the token `amount2` is in on a rebalance (its `tokenOut`), which a reserve of more than
two assets does not let a reader infer.

## Block times (`clear_blocks`)

One row per block the plugin was handed any log from: `(chain_id, block_number) → block_timestamp`,
the header's unix seconds (`log.BlockTimestamp`). The swap, activity and liquidity tables carry a
block number and no time; readers (clear-app-api) date a row by looking its block up here, exactly,
where they used to take the nearest earlier oracle or value-history row (up to tens of minutes off).
`recordBlock` (`main.go`) writes it inside the log's transaction, once per block: `lastBlock`
remembers the block only after that transaction commits. The oracle's price writes reach the plugin
too, so the newest row is also how far the indexer has delivered. Rows from before the table existed
come from `scripts/backfill-blocks.sh` (reads `evm_logs`, adds only).

## Time-series / history tables (for charting)

- **`clear_oracle_price_history`** — **every** price update, one row per `ClearOracleRateChanged`, keyed by event `id` (`ON CONFLICT (id) DO NOTHING`, redelivery-safe). Recorded in `handleOracleRate`, *not* in `handleOraclePublish`, to avoid a duplicate point per refresh (every price write funnels through `ClearOracleRateChanged`).
- **`clear_reserve_value_history`** — **daily** granularity, PK `(reserve, day)` where `day` is the UTC date of the block timestamp: `total_assets` (gross), `iou_debt`, `nav` (= gross − debt, the denominator the contract prices LP shares with) and `total_supply`. All four are read from the `clear_reserve_values` view (below). `snapshotReserveValue` upserts the day's row; the `ON CONFLICT … WHERE existing.block_number <= EXCLUDED.block_number` guard keeps the highest-block snapshot, so each row is that day's **end-of-day** value. It's called at the end of **every** reserve flow handler (deposit/withdraw/single/rebalance/swap/IOU/flash), for both reserve types, *after* that event's balance/supply mutations, so each snapshot is internally consistent. It is deliberately **not** called from `handleTransfer` for a reserve's own share: every reserve LP mint/burn is paired with a flow event in the same block, and snapshotting at the bare `Transfer` would capture new supply against stale assets. The two exceptions: an IOU's mint or burn (its supply is the reserve's debt, and `IOUMinted`/`IOURedeemed` snapshot before that `Transfer` lands), and a share mint or burn that came through a router source (see above).

  A meta reserve's row only moves when the **meta** reserve emits something. Its value depends on the base reserve's NAV, so between two meta events a base-side move leaves the stored figure stale until the meta's next flow event — inherent to event-driven snapshots, not a gap in the deltas.

## Reserve valuation (`clear_reserve_par_values`, `clear_reserve_values`)

Two SQL views in `schema.go`, mirroring each contract's own value views. Two layers, because a meta reserve's BaseLP leg is priced off the **base** reserve's NAV/share and redemption price, and the base therefore has to be valued first. They are `DROP`ped and recreated on every migration, since `CREATE OR REPLACE VIEW` refuses a column change.

- **`clear_reserve_par_values`** values every leg at par (`Σ balance·10^(18−decimals)`) and every IOU supply at par. That IS the definition for a base reserve (`ClearBaseReserve.totalAssets`/`totalIOUDebt`/`totalReserveValue`); for a meta reserve it is only an intermediate. Base rows also carry `avg_redemption` (`averagePriceAndRedemptionPrice`): each asset's redemption price weighted by its **net** par balance (balance − IOU supply, floored at 0).
- **`clear_reserve_values`** is the figure each contract reports. A base reserve passes through. Since the audit a meta reserve values **both legs and both IOU supplies on the redemption basis** (`ClearMetaReserve._legValueOf`): native = `units·10^(18−dec)·redemption·1e10/1e18`; BaseLP = `convertToRedemptionValue` = `trunc(units·(nav+1)/(supply+1))·avg_redemption/1e18` (the `+1`/`+1` virtual offset included).

Redemption prices come from `clear_oracle_prices.redemption_price` (8-dec oracle units; the contracts scale by `ORACLE_PRICE_SCALE = 1e10`). An asset missing from that table is taken at **par** (1e18) so a deployment without the ClearOracle source still gets the par figures. Consequence: a meta reserve's snapshot also goes stale on an oracle redemption-price change until its next event.

Two details are load-bearing: multiply before dividing, and `trunc()` each quotient where the contract divides — that reproduces the contract's integer arithmetic exactly instead of drifting by a rounding step. And the layering is safe from recursion because `ClearMetaReserve.baseReserve` is typed `IClearBaseReserve`: a meta reserve never sits on another meta.
