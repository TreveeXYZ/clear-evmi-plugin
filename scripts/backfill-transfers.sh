#!/usr/bin/env bash
# One-off: fill, from the logs the indexer already stored, what the plugin only
# writes for the logs it is handed from now on.
#
#   - clear_token_transfers: every Transfer already indexed. The plugin's ledger
#     (clear_processed_events) never hands it a log twice, so the transfers it
#     processed before the table existed would otherwise stay out for good.
#   - tx_from on clear_reserve_swaps, clear_reserve_activity, clear_curve_swaps
#     and clear_curve_liquidity: the account that signed the transaction.
#   - clear_reserve_activity.amounts: the per-asset amounts of a base reserve's
#     balanced deposits and withdrawals; asset2: the output token of a rebalance.
#
# It reads the indexer's log store (evm_logs) and writes the plugin's database,
# in one transaction. It only ever adds: a transfer already there is left alone,
# a column already filled is left alone. Running it twice changes nothing.
#
# Run it AFTER the plugin version that creates these columns has started once
# (it migrates the schema on start). The plugin may be running meanwhile.
#
#   EVMI_DB_DSN=postgres://...   the indexer's log store (read)
#   CLEAR_DB_DSN=postgres://...  the plugin's database (write)
#
#   scripts/backfill-transfers.sh           # dry run: prints the counts, writes nothing
#   scripts/backfill-transfers.sh --apply   # writes
set -euo pipefail

: "${EVMI_DB_DSN:?set EVMI_DB_DSN to the indexer's log store}"
: "${CLEAR_DB_DSN:?set CLEAR_DB_DSN to the plugin's database}"

end="ROLLBACK"
case "${1:-}" in
  --apply) end="COMMIT" ;;
  "") ;;
  *) echo "usage: $0 [--apply]" >&2; exit 2 ;;
esac

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# The events whose rows the plugin keeps by event id, and nothing else: the
# oracle's price writes are most of the log store and none of them is needed.
events="'Transfer','Swap','Deposit','Withdraw','SingleAssetDeposit','SingleAssetWithdraw','Rebalanced','IOUMinted','IOURedeemed','FlashLoan','DonationRecognized','TokenExchange','TokenExchangeUnderlying','AddLiquidity','RemoveLiquidity','RemoveLiquidityOne','RemoveLiquidityImbalance'"

psql "$EVMI_DB_DSN" -X -q -v ON_ERROR_STOP=1 -c "\copy (SELECT id, chain_id, block_number, log_index, block_timestamp, transaction_hash, transaction_from, address, metadata_event_name, metadata_data FROM evm_logs WHERE metadata_event_name IN ($events)) TO '$tmp/logs.csv' WITH (FORMAT csv)"

echo "logs read from the indexer: $(wc -l < "$tmp/logs.csv")"

psql "$CLEAR_DB_DSN" -X -q -At -v ON_ERROR_STOP=1 <<SQL
BEGIN;

CREATE TEMP TABLE bf_raw (
    id TEXT PRIMARY KEY, chain_id BIGINT, block_number BIGINT, log_index BIGINT,
    block_timestamp BIGINT, tx_hash TEXT, tx_from TEXT, address TEXT, event TEXT, args_text TEXT
) ON COMMIT DROP;
\copy bf_raw FROM '$tmp/logs.csv' WITH (FORMAT csv)

-- The decoded arguments are a JSON object of strings. Addresses are stored
-- lowercased by the plugin, checksummed by the indexer.
CREATE TEMP TABLE bf_logs ON COMMIT DROP AS
SELECT id, chain_id, block_number, log_index, NULLIF(block_timestamp, 0) AS block_timestamp,
       tx_hash, NULLIF(lower(btrim(tx_from)), '') AS tx_from, lower(btrim(address)) AS address, event,
       CASE WHEN args_text LIKE '{%' THEN args_text::jsonb ELSE '{}'::jsonb END AS args
FROM bf_raw;
CREATE UNIQUE INDEX ON bf_logs (id);
ANALYZE bf_logs;

\echo
\echo transfers added:
WITH t AS (
    SELECT l.*,
           lower(btrim(COALESCE(NULLIF(args->>'from', ''), NULLIF(args->>'sender', ''), NULLIF(args->>'src', ''), NULLIF(args->>'_from', '')))) AS f,
           lower(btrim(COALESCE(NULLIF(args->>'to', ''), NULLIF(args->>'receiver', ''), NULLIF(args->>'dst', ''), NULLIF(args->>'_to', '')))) AS t,
           COALESCE(NULLIF(args->>'value', ''), NULLIF(args->>'amount', ''), NULLIF(args->>'wad', ''), NULLIF(args->>'_value', '')) AS v
    FROM bf_logs l
    WHERE l.event = 'Transfer'
), ins AS (
    INSERT INTO clear_token_transfers
        (id, chain_id, block_number, log_index, block_timestamp, tx_hash, tx_from, token, from_address, to_address, amount)
    SELECT id, chain_id, block_number, log_index, block_timestamp, tx_hash, tx_from, address, f, t, v::numeric
    FROM t
    WHERE f <> '' AND t <> '' AND v ~ '^[0-9]+\$' AND v ~ '[1-9]'
    ON CONFLICT (id) DO NOTHING
    RETURNING 1
)
SELECT count(*) FROM ins;

\echo signer set on reserve swaps:
WITH u AS (
    UPDATE clear_reserve_swaps s SET tx_from = l.tx_from
    FROM bf_logs l WHERE l.id = s.id AND s.tx_from IS NULL AND l.tx_from IS NOT NULL
    RETURNING 1
) SELECT count(*) FROM u;

\echo signer set on reserve activity:
WITH u AS (
    UPDATE clear_reserve_activity a SET tx_from = l.tx_from
    FROM bf_logs l WHERE l.id = a.id AND a.tx_from IS NULL AND l.tx_from IS NOT NULL
    RETURNING 1
) SELECT count(*) FROM u;

\echo signer set on pool swaps:
WITH u AS (
    UPDATE clear_curve_swaps s SET tx_from = l.tx_from
    FROM bf_logs l WHERE l.id = s.id AND s.tx_from IS NULL AND l.tx_from IS NOT NULL
    RETURNING 1
) SELECT count(*) FROM u;

\echo signer set on pool liquidity:
WITH u AS (
    UPDATE clear_curve_liquidity c SET tx_from = l.tx_from
    FROM bf_logs l WHERE l.id = c.id AND c.tx_from IS NULL AND l.tx_from IS NOT NULL
    RETURNING 1
) SELECT count(*) FROM u;

-- A base reserve's balanced deposit or withdrawal carries its amounts as an
-- array aligned with the reserve's asset positions. The indexer renders it
-- either as "[1 2]" or as ["1","2"]; both are read. Zero amounts are left out,
-- as the plugin does.
\echo per-asset amounts set on balanced deposits and withdrawals:
WITH parts AS (
    SELECT a.id, a.chain_id, a.reserve, p.amt, p.ord
    FROM clear_reserve_activity a
    JOIN bf_logs l ON l.id = a.id AND l.event IN ('Deposit', 'Withdraw')
    JOIN clear_reserves r ON r.chain_id = a.chain_id AND r.address = a.reserve AND r.kind = 'base'
    CROSS JOIN LATERAL regexp_split_to_table(
        btrim(regexp_replace(COALESCE(l.args->>'amounts', ''), '[\[\]",]', ' ', 'g')), '\s+'
    ) WITH ORDINALITY AS p(amt, ord)
    WHERE a.action IN ('deposit', 'withdraw') AND a.amounts IS NULL
), legs AS (
    SELECT p.id, jsonb_agg(jsonb_build_object('asset', ra.asset, 'amount', p.amt) ORDER BY p.ord) AS amounts
    FROM parts p
    JOIN clear_reserve_assets ra ON ra.chain_id = p.chain_id AND ra.reserve = p.reserve AND ra.position = p.ord - 1
    WHERE p.amt ~ '^[0-9]+\$' AND p.amt ~ '[1-9]'
    GROUP BY p.id
), u AS (
    UPDATE clear_reserve_activity a SET amounts = legs.amounts
    FROM legs WHERE a.id = legs.id
    RETURNING 1
) SELECT count(*) FROM u;

\echo output token set on rebalances:
WITH u AS (
    UPDATE clear_reserve_activity a SET asset2 = lower(btrim(l.args->>'tokenOut'))
    FROM bf_logs l
    WHERE l.id = a.id AND l.event = 'Rebalanced' AND a.action = 'rebalance' AND a.asset2 IS NULL
      AND COALESCE(l.args->>'tokenOut', '') <> ''
    RETURNING 1
) SELECT count(*) FROM u;

\echo
\echo $end
$end;
SQL

if [ "$end" = "ROLLBACK" ]; then
  echo "dry run: nothing was written. Run again with --apply to write."
fi
