#!/usr/bin/env bash
# One-off: fill clear_blocks, the time of every block, for the logs the indexer
# stored before the plugin wrote that table. The plugin never sees a log twice,
# so without this the rows already in the swap, activity and liquidity tables
# would keep being dated by an estimate.
#
# It reads the indexer's log store (evm_logs) and writes the plugin's database,
# in one transaction. It only ever adds: a block already there is left alone.
# Running it twice changes nothing.
#
# Run it AFTER the plugin version that creates clear_blocks has started once
# (it migrates the schema on start). The plugin may be running meanwhile.
#
#   EVMI_DB_DSN=postgres://...   the indexer's log store (read)
#   CLEAR_DB_DSN=postgres://...  the plugin's database (write)
#
#   scripts/backfill-blocks.sh           # dry run: prints the counts, writes nothing
#   scripts/backfill-blocks.sh --apply   # writes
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

# One row per block, with the time its header carries. A log stored with no
# time (0) dates nothing.
psql "$EVMI_DB_DSN" -X -q -v ON_ERROR_STOP=1 -c "\copy (SELECT chain_id, block_number, MAX(block_timestamp) FROM evm_logs WHERE block_timestamp > 0 GROUP BY chain_id, block_number) TO '$tmp/blocks.csv' WITH (FORMAT csv)"

echo "blocks read from the indexer: $(wc -l < "$tmp/blocks.csv")"

psql "$CLEAR_DB_DSN" -X -q -At -v ON_ERROR_STOP=1 <<SQL
BEGIN;

CREATE TEMP TABLE bf_blocks (chain_id BIGINT, block_number BIGINT, block_timestamp BIGINT) ON COMMIT DROP;
\copy bf_blocks FROM '$tmp/blocks.csv' WITH (FORMAT csv)

\echo blocks added:
WITH i AS (
    INSERT INTO clear_blocks (chain_id, block_number, block_timestamp)
    SELECT chain_id, block_number, block_timestamp FROM bf_blocks
    ON CONFLICT DO NOTHING
    RETURNING 1
) SELECT count(*) FROM i;

\echo swaps still without a dated block:
SELECT count(*) FROM clear_reserve_swaps s
WHERE NOT EXISTS (SELECT 1 FROM clear_blocks b WHERE b.chain_id = s.chain_id AND b.block_number = s.block_number);

\echo activity rows still without a dated block:
SELECT count(*) FROM clear_reserve_activity a
WHERE NOT EXISTS (SELECT 1 FROM clear_blocks b WHERE b.chain_id = a.chain_id AND b.block_number = a.block_number);

\echo
\echo $end
$end;
SQL

if [ "$end" = "ROLLBACK" ]; then
  echo "dry run: nothing was written. Run again with --apply to write."
fi
