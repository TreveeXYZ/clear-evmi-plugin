package main

// schema is the full set of tables the exporter writes. Applied on Init when
// autoMigrate is enabled. All amounts are NUMERIC (uint256-safe); addresses are
// stored lowercased. `id` columns are evmi's stable "chainId:block:logIndex".
//
// Every table carries a chain_id column so one database can hold state for more
// than one chain. For entity/address-keyed tables (reserves, balances, asset and
// contract registries, oracle prices, curve pools, daily value history) chain_id
// is part of the PRIMARY KEY — the same address can exist on two chains (e.g. a
// deterministic CREATE2 deployment) and must not collide. History tables keyed by
// the event `id` are already globally unique (id embeds the chain id), so chain_id
// is a plain column there for filtering.
//
// NOTE: adding chain_id changes the primary keys of existing tables. CREATE TABLE
// IF NOT EXISTS will NOT alter a table that predates this change — an existing
// deployment needs a real migration (or a drop of the clear_* tables on a scratch
// DB, as the integration test does).
const schema = `
-- Idempotency: at-least-once delivery means a log may arrive twice; we record
-- every processed event id and skip repeats, so balance math stays exact. The id
-- already embeds the chain id, so it stays the sole primary key; chain_id is kept
-- as a column for per-chain filtering.
CREATE TABLE IF NOT EXISTS clear_processed_events (
    id       TEXT PRIMARY KEY,
    chain_id BIGINT NOT NULL
);

-- Block times: one row per block the plugin was handed a log from, with the
-- block header's unix seconds. The flow tables (swaps, activity, liquidity)
-- carry a block number and no time, so a reader dates a row here, exactly. The
-- oracle's price writes reach the plugin too, so the newest row is also how far
-- the indexer has delivered. Rows from before this table existed are filled by
-- scripts/backfill-blocks.sh, from the indexer's log store.
CREATE TABLE IF NOT EXISTS clear_blocks (
    chain_id        BIGINT NOT NULL,
    block_number    BIGINT NOT NULL,
    block_timestamp BIGINT NOT NULL,
    PRIMARY KEY (chain_id, block_number)
);
CREATE INDEX IF NOT EXISTS clear_blocks_time ON clear_blocks (chain_id, block_timestamp);

-- Tracked-contracts registry (address -> kind), the source of truth for routing.
-- The exporter looks up a log's contract by ADDRESS here instead of re-classifying
-- its ABI name on every event. Seeded from pluginConfig.contracts on Init
-- (source='config') and extended at runtime whenever a new contract is detected —
-- a reserve-spawned IOU at AssetAdded, a reserve announced by the
-- ClearReserveFactory (NewClearReserve), a Curve pool announced by the
-- ClearCurvePoolDeployer (PoolDeployed), a pool resolved off a Curve factory
-- deployment (PlainPoolDeployed / MetaPoolDeployed), or any address seen for the
-- first time (source='dynamic'). Reloaded into the in-memory registry on start so
-- discovery survives restarts. kind is one of: base_reserve, meta_reserve, iou,
-- curve, oracle, factory, curve_deployer, curve_factory.
CREATE TABLE IF NOT EXISTS clear_contracts (
    chain_id    BIGINT NOT NULL,
    address     TEXT NOT NULL,
    kind        TEXT NOT NULL,
    source      TEXT NOT NULL DEFAULT 'config',
    first_block BIGINT,
    PRIMARY KEY (chain_id, address)
);
CREATE INDEX IF NOT EXISTS clear_contracts_kind ON clear_contracts (chain_id, kind);

-- ERC20 directory: one row per token address the protocol has been seen to touch
-- — a reserve's underlying assets, the IOUs minted against them, reserve LP
-- tokens, Curve pool LP tokens and the coins those pools pair. It is filled on
-- FIRST SIGHT only (see ensureToken): the row is claimed, then name/symbol/
-- decimals are read off the token over RPC, so a token already listed costs
-- nothing. A column stays NULL when the getter reverts (a token that returns
-- bytes32 for name/symbol, say) and no RPC endpoint is configured at all leaves
-- everything but what the discovery event carried NULL.
CREATE TABLE IF NOT EXISTS clear_tokens (
    chain_id    BIGINT NOT NULL,
    address     TEXT NOT NULL,
    name        TEXT,
    symbol      TEXT,
    decimals    SMALLINT,
    first_block BIGINT,
    PRIMARY KEY (chain_id, address)
);
CREATE INDEX IF NOT EXISTS clear_tokens_symbol ON clear_tokens (chain_id, symbol);

-- Reserves (Clear base/meta reserves; the LP token IS the reserve contract).
-- name/symbol/implementation/reserve_index/tokens/factory come from the factory's
-- NewClearReserve event and are NULL for a reserve indexed from its own logs only
-- (i.e. when indexing starts after its deployment, or the factory isn't a source).
CREATE TABLE IF NOT EXISTS clear_reserves (
    chain_id          BIGINT NOT NULL,
    address           TEXT NOT NULL,
    kind              TEXT NOT NULL,
    lp_supply         NUMERIC NOT NULL DEFAULT 0,
    total_deposits    NUMERIC NOT NULL DEFAULT 0,
    total_withdrawals NUMERIC NOT NULL DEFAULT 0,
    iou_minted        NUMERIC NOT NULL DEFAULT 0,
    iou_redeemed      NUMERIC NOT NULL DEFAULT 0,
    swap_count        BIGINT  NOT NULL DEFAULT 0,
    name              TEXT,
    symbol            TEXT,
    implementation    TEXT,
    reserve_index     BIGINT,
    tokens            JSONB,
    factory           TEXT,
    first_block       BIGINT,
    last_block        BIGINT,
    PRIMARY KEY (chain_id, address)
);
-- Idempotent migrations for databases created before NewClearReserve was indexed.
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS name TEXT;
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS symbol TEXT;
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS implementation TEXT;
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS reserve_index BIGINT;
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS tokens JSONB;
ALTER TABLE clear_reserves ADD COLUMN IF NOT EXISTS factory TEXT;

-- Reserve governance parameters, one row per reserve, folded from the set* events
-- (FlashFeeUpdated, BaseQuoteFeeBpsUpdated, SingleAssetFeeBpsUpdated,
-- RedemptionProximityBpsUpdated, RebalanceTriggerBpsUpdated,
-- RebalanceDeviationBpsUpdated, IouDistributionUpdated,
-- BaseQuoteDistributionUpdated, SwapSpreadBpsUpdated). Each event patches only its
-- own column(s), so a column is NULL until its parameter is first set — the
-- contract defaults (see RESERVE-SETTINGS.md) are NOT emitted at initialize and so
-- cannot be observed from events. rebalance_trigger_bps is base-only,
-- rebalance_deviation_bps meta-only.
CREATE TABLE IF NOT EXISTS clear_reserve_settings (
    chain_id                     BIGINT NOT NULL,
    reserve                      TEXT NOT NULL,
    kind                         TEXT NOT NULL,
    flash_fee_bps                NUMERIC,
    base_quote_fee_bps           NUMERIC,
    single_asset_fee_bps         NUMERIC,
    redemption_proximity_bps     NUMERIC,
    rebalance_trigger_bps        NUMERIC,
    rebalance_deviation_bps      NUMERIC,
    iou_trader_bps               NUMERIC,
    iou_treasury_bps             NUMERIC,
    base_quote_trader_bps        NUMERIC,
    base_quote_treasury_bps      NUMERIC,
    swap_spread_min_bps          NUMERIC,
    swap_spread_max_bps          NUMERIC,
    last_block                   BIGINT,
    PRIMARY KEY (chain_id, reserve)
);
-- The audited reserves dropped ConfigUpdated (the factory pointer is immutable) and
-- the meta reserve's DepositWeightToleranceBpsUpdated (balanced deposits now settle
-- on the current composition); the meta reserve gained a rebalance deviation band.
ALTER TABLE clear_reserve_settings ADD COLUMN IF NOT EXISTS rebalance_deviation_bps NUMERIC;
ALTER TABLE clear_reserve_settings DROP COLUMN IF EXISTS config_address;
ALTER TABLE clear_reserve_settings DROP COLUMN IF EXISTS deposit_weight_tolerance_bps;

-- Protocol-wide config held by the ClearReserveFactory (which IS the
-- IClearFactory every reserve points at): the treasury (NewTreasury), the
-- ClearCurvePoolDeployer it onboards Curve venues through (CurvePoolDeployerUpdated)
-- and the current implementation of each clone type with the version the factory
-- bumped it to (New{BaseReserve,MetaReserve,IOU}Implementation). One row per factory.
CREATE TABLE IF NOT EXISTS clear_protocol_config (
    chain_id                    BIGINT NOT NULL,
    factory                     TEXT NOT NULL,
    treasury                    TEXT,
    base_reserve_implementation TEXT,
    base_reserve_version        NUMERIC,
    meta_reserve_implementation TEXT,
    meta_reserve_version        NUMERIC,
    iou_implementation          TEXT,
    iou_version                 NUMERIC,
    curve_pool_deployer         TEXT,
    last_block                  BIGINT,
    PRIMARY KEY (chain_id, factory)
);
ALTER TABLE clear_protocol_config ADD COLUMN IF NOT EXISTS curve_pool_deployer TEXT;

-- ClearCurvePoolDeployer configuration, one row per deployer: the Curve
-- StableSwap-NG factory it deploys through (FactoryUpdated) and the parameters it
-- deploys every pool with (PoolParamsUpdated). Same patch-only-your-columns shape
-- as clear_reserve_settings; NULL until the setter is first called.
CREATE TABLE IF NOT EXISTS clear_curve_deployer_config (
    chain_id              BIGINT NOT NULL,
    deployer              TEXT NOT NULL,
    curve_factory         TEXT,
    amplification         NUMERIC,
    fee                   NUMERIC,
    offpeg_fee_multiplier NUMERIC,
    ma_exp_time           NUMERIC,
    implementation_idx    NUMERIC,
    last_block            BIGINT,
    PRIMARY KEY (chain_id, deployer)
);

CREATE TABLE IF NOT EXISTS clear_reserve_lp_balances (
    chain_id   BIGINT NOT NULL,
    reserve    TEXT NOT NULL,
    holder     TEXT NOT NULL,
    balance    NUMERIC NOT NULL DEFAULT 0,
    last_block BIGINT,
    PRIMARY KEY (chain_id, reserve, holder)
);
CREATE INDEX IF NOT EXISTS clear_reserve_lp_balances_holder ON clear_reserve_lp_balances (chain_id, holder);

-- Per-reserve asset registry (from AssetAdded), including the asset's IOU token.
-- 'position' is the asset's index in the reserve's append-only assetList (== the
-- AssetAdded emission order), used to map a Deposit/Withdraw amounts[i] back to
-- its token. Both reserve types populate this: a BASE reserve emits AssetAdded once
-- per underlying asset, a META reserve once per leg (native, then BaseLP).
-- 'weight' is the leg's target weight in bps (int256) and is META-only — a base
-- reserve values its assets at par and has no target weights, so it stays NULL.
CREATE TABLE IF NOT EXISTS clear_reserve_assets (
    chain_id   BIGINT NOT NULL,
    reserve    TEXT NOT NULL,
    asset      TEXT NOT NULL,
    decimals   INT,
    iou        TEXT,
    position   INT,
    iou_supply NUMERIC NOT NULL DEFAULT 0,
    weight     NUMERIC,
    PRIMARY KEY (chain_id, reserve, asset)
);
-- Idempotent migrations for reserves indexed before these columns existed.
ALTER TABLE clear_reserve_assets ADD COLUMN IF NOT EXISTS position INT;
ALTER TABLE clear_reserve_assets ADD COLUMN IF NOT EXISTS iou_supply NUMERIC NOT NULL DEFAULT 0;
ALTER TABLE clear_reserve_assets ADD COLUMN IF NOT EXISTS weight NUMERIC;

-- Reserve's accounted ERC20 holdings, one row per underlying asset / leg,
-- reconstructed from the token flows in deposit/withdraw/single-asset/rebalance/
-- swap/IOU/flash events plus DonationRecognized. This is the contract's
-- accountedBalance(asset) — what the reserve values itself on — which equals
-- balanceOf(reserve) minus any direct transfer governance has not yet recognized.
-- Both reserve types; exact only when indexing starts at the reserve's deployment
-- (so no flow and no AssetAdded is missed).
CREATE TABLE IF NOT EXISTS clear_reserve_token_balances (
    chain_id   BIGINT NOT NULL,
    reserve    TEXT NOT NULL,
    asset      TEXT NOT NULL,
    balance    NUMERIC NOT NULL DEFAULT 0,
    last_block BIGINT,
    PRIMARY KEY (chain_id, reserve, asset)
);
CREATE INDEX IF NOT EXISTS clear_reserve_token_balances_asset ON clear_reserve_token_balances (chain_id, asset);

-- Depeg-swap history (the Swap event).
CREATE TABLE IF NOT EXISTS clear_reserve_swaps (
    id           TEXT PRIMARY KEY,
    chain_id     BIGINT NOT NULL,
    reserve      TEXT NOT NULL,
    block_number BIGINT NOT NULL,
    log_index    BIGINT NOT NULL,
    tx_hash      TEXT,
    trader       TEXT,
    token_in     TEXT,
    token_out    TEXT,
    recipient    TEXT,
    amount_in    NUMERIC,
    amount_out   NUMERIC,
    iou_total    NUMERIC,
    trader_iou   NUMERIC,
    treasury_iou NUMERIC,
    lp_iou       NUMERIC
);
CREATE INDEX IF NOT EXISTS clear_reserve_swaps_reserve_block ON clear_reserve_swaps (chain_id, reserve, block_number);
-- tx_from is the account that signed the transaction. A swap sent through a router
-- names the router as trader and recipient, so this is the only column of the row
-- that leads back to a person. NULL on rows written before the column existed.
ALTER TABLE clear_reserve_swaps ADD COLUMN IF NOT EXISTS tx_from TEXT;
CREATE INDEX IF NOT EXISTS clear_reserve_swaps_tx_from ON clear_reserve_swaps (chain_id, tx_from);
CREATE INDEX IF NOT EXISTS clear_reserve_swaps_tx_hash ON clear_reserve_swaps (chain_id, tx_hash);

-- Everything else that happens on a reserve (deposits, withdrawals, rebalances,
-- IOU mint/redeem, flash loans) as a unified activity log.
CREATE TABLE IF NOT EXISTS clear_reserve_activity (
    id           TEXT PRIMARY KEY,
    chain_id     BIGINT NOT NULL,
    reserve      TEXT NOT NULL,
    block_number BIGINT NOT NULL,
    log_index    BIGINT NOT NULL,
    tx_hash      TEXT,
    action       TEXT NOT NULL,
    caller       TEXT,
    receiver     TEXT,
    asset        TEXT,
    amount       NUMERIC,
    amount2      NUMERIC,
    fee          NUMERIC,
    lp           NUMERIC
);
CREATE INDEX IF NOT EXISTS clear_reserve_activity_reserve_block ON clear_reserve_activity (chain_id, reserve, block_number);
CREATE INDEX IF NOT EXISTS clear_reserve_activity_action ON clear_reserve_activity (chain_id, action);
-- tx_from: the account that signed the transaction (see clear_reserve_swaps).
-- amounts: what a balanced deposit or withdrawal moved on a base reserve, one
-- {"asset","amount"} per asset in the token's own units. The event carries them as
-- a positional array, which the row's scalar columns cannot hold. NULL on every
-- other action and on rows written before the column existed.
-- asset2: the token amount2 is in when the row has two, which is a rebalance's
-- tokenOut. NULL on every other action.
ALTER TABLE clear_reserve_activity ADD COLUMN IF NOT EXISTS tx_from TEXT;
ALTER TABLE clear_reserve_activity ADD COLUMN IF NOT EXISTS amounts JSONB;
ALTER TABLE clear_reserve_activity ADD COLUMN IF NOT EXISTS asset2 TEXT;
CREATE INDEX IF NOT EXISTS clear_reserve_activity_tx_from ON clear_reserve_activity (chain_id, tx_from);
CREATE INDEX IF NOT EXISTS clear_reserve_activity_tx_hash ON clear_reserve_activity (chain_id, tx_hash);

-- Every ERC20 transfer the indexer delivers. For the tokens the protocol issues
-- (reserve shares, IOUs, pool shares) that is every transfer, from the token's own
-- source. For a plain stablecoin it is only the transfers into or out of a Clear
-- router, which the sources watching the routers ask the node for.
--
-- This is the one place a routed swap can be attributed: the reserves' own events
-- name the router, but a router holds nothing between calls, so what an outside
-- account sends it is what that account paid, and what it sends an outside account
-- is what that account received, whatever the route did in between. The hops' own
-- movements (router to reserve, pool to router, IOU mints) are here too; a reader
-- tells them apart by the other side being a tracked contract or the zero address.
-- Idempotent on the event id.
CREATE TABLE IF NOT EXISTS clear_token_transfers (
    id              TEXT PRIMARY KEY,
    chain_id        BIGINT NOT NULL,
    block_number    BIGINT NOT NULL,
    log_index       BIGINT NOT NULL,
    block_timestamp BIGINT,
    tx_hash         TEXT,
    tx_from         TEXT,
    token           TEXT NOT NULL,
    from_address    TEXT NOT NULL,
    to_address      TEXT NOT NULL,
    amount          NUMERIC NOT NULL
);
CREATE INDEX IF NOT EXISTS clear_token_transfers_from ON clear_token_transfers (chain_id, from_address);
CREATE INDEX IF NOT EXISTS clear_token_transfers_to ON clear_token_transfers (chain_id, to_address);
CREATE INDEX IF NOT EXISTS clear_token_transfers_tx_from ON clear_token_transfers (chain_id, tx_from);
CREATE INDEX IF NOT EXISTS clear_token_transfers_tx_hash ON clear_token_transfers (chain_id, tx_hash);

-- IOU tokens (ERC20 clone per asset per reserve). total_supply is derived from the
-- zero-address Transfer decomposition; treasury_fees is the cumulative treasury cut
-- of every mint, which only ClearIOUMinted carries (the Transfers show the combined
-- movement, not the split).
CREATE TABLE IF NOT EXISTS clear_iou_tokens (
    chain_id      BIGINT NOT NULL,
    address       TEXT NOT NULL,
    total_supply  NUMERIC NOT NULL DEFAULT 0,
    treasury_fees NUMERIC NOT NULL DEFAULT 0,
    last_block    BIGINT,
    PRIMARY KEY (chain_id, address)
);
ALTER TABLE clear_iou_tokens ADD COLUMN IF NOT EXISTS treasury_fees NUMERIC NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS clear_iou_balances (
    chain_id   BIGINT NOT NULL,
    token      TEXT NOT NULL,
    holder     TEXT NOT NULL,
    balance    NUMERIC NOT NULL DEFAULT 0,
    last_block BIGINT,
    PRIMARY KEY (chain_id, token, holder)
);
CREATE INDEX IF NOT EXISTS clear_iou_balances_holder ON clear_iou_balances (chain_id, holder);

-- Oracle state, one row per asset. Config comes from OracleConfigured; price from
-- ClearOracleRateChanged; redemption_price from ClearOracleRedemptionPriceChanged
-- (all on the ClearOracle contract) plus the PythOracleAdapter's PriceUpdated.
-- last_refresh is the block-header timestamp (unix seconds) of the most recent
-- oracle event — the "last refresh date". last_block is the same event's block
-- number. publish_time is Pyth's own timestamp for the price (PriceUpdated), i.e.
-- when the feed published it rather than when it landed on-chain. Keyed by
-- (chain_id, asset) so both contracts fold into the same row.
CREATE TABLE IF NOT EXISTS clear_oracle_prices (
    chain_id         BIGINT NOT NULL,
    asset            TEXT NOT NULL,
    oracle           TEXT,
    enabled          BOOLEAN,
    asset_decimals   INT,
    oracle_decimals  INT,
    price_ttl        NUMERIC,
    price            NUMERIC,
    redemption_price NUMERIC,
    publish_time     BIGINT,
    last_refresh     BIGINT,
    last_block       BIGINT,
    PRIMARY KEY (chain_id, asset)
);
ALTER TABLE clear_oracle_prices ADD COLUMN IF NOT EXISTS publish_time BIGINT;
-- The PythOracleAdapter's per-asset override of the widest confidence interval
-- (conf/price, bps) it relays (AssetMaxConfidenceBpsUpdated). NULL = the adapter's
-- global default applies. A ClearOraclePriceInvalidated resets price to 0 and
-- publish_time to NULL, mirroring the contract (reads revert until a fresh update).
ALTER TABLE clear_oracle_prices ADD COLUMN IF NOT EXISTS max_confidence_bps NUMERIC;

-- Oracle price time series: one row per ClearOracleRateChanged (every price write,
-- including Pyth-driven ones, funnels through it). Append-only, for charting price
-- history. block_timestamp is the block-header unix seconds.
CREATE TABLE IF NOT EXISTS clear_oracle_price_history (
    id              TEXT PRIMARY KEY,
    chain_id        BIGINT NOT NULL,
    asset           TEXT NOT NULL,
    block_number    BIGINT NOT NULL,
    block_timestamp BIGINT,
    price           NUMERIC
);
CREATE INDEX IF NOT EXISTS clear_oracle_price_history_asset ON clear_oracle_price_history (chain_id, asset, block_number);
-- Every asset by block: the readers find the time of a block from the closest
-- timestamped row at or before it, whatever the asset.
CREATE INDEX IF NOT EXISTS clear_oracle_price_history_block ON clear_oracle_price_history (chain_id, block_number);

-- Reserve value time series (BASE reserves), DAILY granularity: one row per reserve
-- per UTC day (day = the block-timestamp's date). total_assets = Σ balance*10^(18-
-- decimals) (par-valued gross holdings, 18-dec — the contract's totalAssets()) and
-- total_supply (LP supply). Each row holds the LAST (highest-block) snapshot of that
-- day, so it's the end-of-day value. For charting TVL / supply over time.
CREATE TABLE IF NOT EXISTS clear_reserve_value_history (
    chain_id        BIGINT NOT NULL,
    reserve         TEXT NOT NULL,
    day             DATE NOT NULL,
    block_number    BIGINT,
    block_timestamp BIGINT,
    total_assets    NUMERIC,
    total_supply    NUMERIC,
    PRIMARY KEY (chain_id, reserve, day)
);
ALTER TABLE clear_reserve_value_history ADD COLUMN IF NOT EXISTS iou_debt NUMERIC;
ALTER TABLE clear_reserve_value_history ADD COLUMN IF NOT EXISTS nav NUMERIC;

-- Per-asset companion of the value history: what each reserve held of each of
-- its assets at the end of each UTC day, in the asset's own units, with the
-- IOU claim on it and both valued the way clear_reserve_values values them
-- (par for a token, the base reserve's NAV per share for a bLP leg). Written
-- by the same snapshot as the row above, so the two agree block for block.
CREATE TABLE IF NOT EXISTS clear_reserve_asset_history (
    chain_id        BIGINT NOT NULL,
    reserve         TEXT NOT NULL,
    asset           TEXT NOT NULL,
    day             DATE NOT NULL,
    block_number    BIGINT,
    block_timestamp BIGINT,
    decimals        INT,
    balance         NUMERIC,
    iou_supply      NUMERIC,
    value           NUMERIC,
    iou_value       NUMERIC,
    PRIMARY KEY (chain_id, reserve, asset, day)
);
CREATE INDEX IF NOT EXISTS clear_reserve_asset_history_asset_day ON clear_reserve_asset_history (chain_id, asset, day);

-- Curve StableSwap-NG pools (IOU secondary market; LP token IS the pool).
-- reserve/base_pool/coin/is_base_pool/deployer come from the ClearCurvePoolDeployer's
-- PoolDeployed event and stay NULL for a pool indexed from its own logs only.
-- is_base_pool marks the reserve's plain base pool (PoolDeployed carries coin = 0
-- and pool == base_pool there); otherwise the pool is a metapool pairing "coin" —
-- an asset's IOU, or a meta reserve's native token / native IOU — against base_pool.
CREATE TABLE IF NOT EXISTS clear_curve_pools (
    chain_id     BIGINT NOT NULL,
    address      TEXT NOT NULL,
    lp_supply    NUMERIC NOT NULL DEFAULT 0,
    swap_count   BIGINT  NOT NULL DEFAULT 0,
    reserve      TEXT,
    base_pool    TEXT,
    coin         TEXT,
    is_base_pool BOOLEAN,
    deployer     TEXT,
    first_block  BIGINT,
    last_block   BIGINT,
    PRIMARY KEY (chain_id, address)
);
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS reserve TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS base_pool TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS coin TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS is_base_pool BOOLEAN;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS deployer TEXT;
-- curve_factory/name/symbol/decimals/amplification/fee/implementation/is_meta/
-- coins/n_coins come from the CurveStableSwapFactoryNG deployment events
-- (PlainPoolDeployed / MetaPoolDeployed) plus the getters read back over RPC when
-- the pool address is resolved; they stay NULL for a pool indexed from its own
-- logs only. is_meta is the Curve classification (a metapool pairs one coin
-- against a base pool's LP) and is NOT is_base_pool, which marks the plain pool a
-- Clear reserve uses as its base.
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS curve_factory TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS name TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS symbol TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS decimals SMALLINT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS amplification NUMERIC;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS fee NUMERIC;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS implementation TEXT;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS is_meta BOOLEAN;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS coins JSONB;
ALTER TABLE clear_curve_pools ADD COLUMN IF NOT EXISTS n_coins SMALLINT;
CREATE INDEX IF NOT EXISTS clear_curve_pools_reserve ON clear_curve_pools (chain_id, reserve);

-- A pool's coins, one row per slot, in the pool's own coin order (position 0 is
-- coins[0]) — the ordering TokenExchange's sold_id/bought_id index into. Written
-- when the factory announces the deployment; decimals come from the factory's
-- registry view and are NULL when that getter could not be read.
CREATE TABLE IF NOT EXISTS clear_curve_pool_coins (
    chain_id BIGINT NOT NULL,
    pool     TEXT NOT NULL,
    position INT NOT NULL,
    coin     TEXT NOT NULL,
    decimals SMALLINT,
    PRIMARY KEY (chain_id, pool, position)
);
CREATE INDEX IF NOT EXISTS clear_curve_pool_coins_coin ON clear_curve_pool_coins (chain_id, coin);
CREATE TABLE IF NOT EXISTS clear_curve_lp_balances (
    chain_id   BIGINT NOT NULL,
    pool       TEXT NOT NULL,
    holder     TEXT NOT NULL,
    balance    NUMERIC NOT NULL DEFAULT 0,
    last_block BIGINT,
    PRIMARY KEY (chain_id, pool, holder)
);
CREATE INDEX IF NOT EXISTS clear_curve_lp_balances_holder ON clear_curve_lp_balances (chain_id, holder);

-- Curve swap history (TokenExchange / TokenExchangeUnderlying).
CREATE TABLE IF NOT EXISTS clear_curve_swaps (
    id            TEXT PRIMARY KEY,
    chain_id      BIGINT NOT NULL,
    pool          TEXT NOT NULL,
    block_number  BIGINT NOT NULL,
    log_index     BIGINT NOT NULL,
    tx_hash       TEXT,
    buyer         TEXT,
    sold_id       BIGINT,
    tokens_sold   NUMERIC,
    bought_id     BIGINT,
    tokens_bought NUMERIC,
    underlying    BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS clear_curve_swaps_pool_block ON clear_curve_swaps (chain_id, pool, block_number);
ALTER TABLE clear_curve_swaps ADD COLUMN IF NOT EXISTS tx_from TEXT;
CREATE INDEX IF NOT EXISTS clear_curve_swaps_buyer ON clear_curve_swaps (chain_id, buyer);
CREATE INDEX IF NOT EXISTS clear_curve_swaps_tx_hash ON clear_curve_swaps (chain_id, tx_hash);
CREATE INDEX IF NOT EXISTS clear_curve_swaps_tx_from ON clear_curve_swaps (chain_id, tx_from);

-- Curve liquidity history (Add / Remove / RemoveOne / RemoveImbalance). The
-- token_amounts/fees arrays are stored as JSON (evmi serializes uint256[] as a
-- JSON array of decimal strings).
CREATE TABLE IF NOT EXISTS clear_curve_liquidity (
    id            TEXT PRIMARY KEY,
    chain_id      BIGINT NOT NULL,
    pool          TEXT NOT NULL,
    block_number  BIGINT NOT NULL,
    log_index     BIGINT NOT NULL,
    tx_hash       TEXT,
    provider      TEXT,
    kind          TEXT NOT NULL,
    token_amounts JSONB,
    fees          JSONB,
    token_id      BIGINT,
    token_amount  NUMERIC,
    coin_amount   NUMERIC,
    invariant     NUMERIC,
    token_supply  NUMERIC
);
CREATE INDEX IF NOT EXISTS clear_curve_liquidity_pool_block ON clear_curve_liquidity (chain_id, pool, block_number);
ALTER TABLE clear_curve_liquidity ADD COLUMN IF NOT EXISTS tx_from TEXT;
CREATE INDEX IF NOT EXISTS clear_curve_liquidity_provider ON clear_curve_liquidity (chain_id, provider);
CREATE INDEX IF NOT EXISTS clear_curve_liquidity_tx_hash ON clear_curve_liquidity (chain_id, tx_hash);
CREATE INDEX IF NOT EXISTS clear_curve_liquidity_tx_from ON clear_curve_liquidity (chain_id, tx_from);

-- Reserve valuation, in normalized 18-decimal units. Two layers, because a meta
-- reserve's BaseLP leg is priced off the BASE reserve's NAV/share and redemption
-- price, and the base reserve therefore has to be valued first. Dropped and
-- recreated on every migration so a column change is not a manual step (CREATE OR
-- REPLACE VIEW refuses one).
--
-- Redemption prices come from clear_oracle_prices.redemption_price (oracle units,
-- 8 decimals — the contracts scale them by ORACLE_PRICE_SCALE = 1e10 to 18). An
-- asset the oracle tables do not know yet is taken at par (1e18), so a deployment
-- that does not index the ClearOracle still gets the par figures.
--
-- Layer 1 values every leg at par. That IS the definition for a base reserve
-- (ClearBaseReserve.totalAssets / totalIOUDebt / totalReserveValue); for a meta
-- reserve it is only an intermediate and layer 2 replaces it. It also carries the
-- base reserve's avg_redemption (averagePriceAndRedemptionPrice): the redemption
-- price of each asset weighted by its NET par balance (accounted balance minus its
-- IOU supply, floored at 0), 0 when no asset has a net balance, NULL on a meta row.
DROP VIEW IF EXISTS clear_reserve_values CASCADE;
DROP VIEW IF EXISTS clear_reserve_par_values CASCADE;
CREATE VIEW clear_reserve_par_values AS
SELECT
    r.chain_id,
    r.address,
    r.kind,
    r.lp_supply,
    COALESCE(g.value, 0) AS gross_assets,
    COALESCE(d.value, 0) AS iou_debt,
    GREATEST(COALESCE(g.value, 0) - COALESCE(d.value, 0), 0) AS nav,
    CASE WHEN r.kind <> 'base' THEN NULL
         WHEN COALESCE(w.net_par, 0) = 0 THEN 0
         ELSE trunc(w.weighted / w.net_par) END AS avg_redemption
FROM clear_reserves r
LEFT JOIN LATERAL (
    SELECT sum(b.balance * power(10::numeric, 18 - COALESCE(a.decimals, 18))) AS value
    FROM clear_reserve_token_balances b
    JOIN clear_reserve_assets a
      ON a.chain_id = b.chain_id AND a.reserve = b.reserve AND a.asset = b.asset
    WHERE b.chain_id = r.chain_id AND b.reserve = r.address
) g ON TRUE
LEFT JOIN LATERAL (
    SELECT sum(COALESCE(a.iou_supply, 0) * power(10::numeric, 18 - COALESCE(a.decimals, 18))) AS value
    FROM clear_reserve_assets a
    WHERE a.chain_id = r.chain_id AND a.reserve = r.address
) d ON TRUE
LEFT JOIN LATERAL (
    SELECT sum(n.par) AS net_par,
           sum(n.par * COALESCE(o.redemption_price * 10000000000, 1000000000000000000)) AS weighted
    FROM (
        SELECT a.chain_id, a.asset,
               GREATEST(COALESCE(b.balance, 0) - COALESCE(a.iou_supply, 0), 0)
                 * power(10::numeric, 18 - COALESCE(a.decimals, 18)) AS par
        FROM clear_reserve_assets a
        LEFT JOIN clear_reserve_token_balances b
          ON b.chain_id = a.chain_id AND b.reserve = a.reserve AND b.asset = a.asset
        WHERE a.chain_id = r.chain_id AND a.reserve = r.address
    ) n
    LEFT JOIN clear_oracle_prices o ON o.chain_id = n.chain_id AND o.asset = n.asset
) w ON r.kind = 'base';

-- Layer 2 is the figure each contract actually reports. A base reserve passes
-- through. A meta reserve values both legs — and the IOU supply against each — on
-- the redemption basis (ClearMetaReserve._legValueOf):
--   native leg: units * 10^(18-decimals) * redemption * 1e10 / 1e18
--   BaseLP leg (the leg whose asset IS a base reserve):
--               IClearBaseReserve.convertToRedemptionValue(units)
--             = convertToValue(units) * avg_redemption / 1e18, where
--               convertToValue(units) = units * (nav + 1) / (lp_supply + 1)
--               (the +1/+1 virtual offset the contract prices shares with).
-- Multiply before dividing and trunc() each quotient where the contract divides,
-- so the result matches its integer arithmetic exactly rather than drifting by a
-- rounding step. A base-side or oracle move only reaches a meta reserve's stored
-- snapshot at the meta reserve's next event (see snapshotReserveValue).
CREATE VIEW clear_reserve_values AS
SELECT
    p.chain_id,
    p.address,
    p.kind,
    p.lp_supply,
    CASE WHEN p.kind = 'meta' THEN COALESCE(m.gross_assets, 0) ELSE p.gross_assets END AS gross_assets,
    CASE WHEN p.kind = 'meta' THEN COALESCE(m.iou_debt, 0) ELSE p.iou_debt END AS iou_debt,
    CASE WHEN p.kind = 'meta'
         THEN GREATEST(COALESCE(m.gross_assets, 0) - COALESCE(m.iou_debt, 0), 0)
         ELSE p.nav END AS nav
FROM clear_reserve_par_values p
LEFT JOIN LATERAL (
    SELECT
        sum(CASE WHEN base.address IS NULL
                 THEN trunc(COALESCE(b.balance, 0) * power(10::numeric, 18 - COALESCE(a.decimals, 18))
                            * COALESCE(o.redemption_price * 10000000000, 1000000000000000000)
                            / 1000000000000000000)
                 ELSE trunc(trunc(COALESCE(b.balance, 0) * (base.nav + 1) / (base.lp_supply + 1))
                            * base.avg_redemption / 1000000000000000000)
            END) AS gross_assets,
        sum(CASE WHEN base.address IS NULL
                 THEN trunc(COALESCE(a.iou_supply, 0) * power(10::numeric, 18 - COALESCE(a.decimals, 18))
                            * COALESCE(o.redemption_price * 10000000000, 1000000000000000000)
                            / 1000000000000000000)
                 ELSE trunc(trunc(COALESCE(a.iou_supply, 0) * (base.nav + 1) / (base.lp_supply + 1))
                            * base.avg_redemption / 1000000000000000000)
            END) AS iou_debt
    FROM clear_reserve_assets a
    LEFT JOIN clear_reserve_token_balances b
      ON b.chain_id = a.chain_id AND b.reserve = a.reserve AND b.asset = a.asset
    LEFT JOIN clear_reserve_par_values base
      ON base.chain_id = a.chain_id AND base.address = a.asset AND base.kind = 'base'
    LEFT JOIN clear_oracle_prices o
      ON o.chain_id = a.chain_id AND o.asset = a.asset
    WHERE a.chain_id = p.chain_id AND a.reserve = p.address
) m ON p.kind = 'meta';
`
