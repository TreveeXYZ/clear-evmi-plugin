package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	exporter "github.com/evmi-cloud/go-evm-indexer/pkg/exporter"
)

// --- registry upserts ---

func ensureReserve(tx *sql.Tx, chainID uint64, addr, kind string, block uint64) error {
	_, err := tx.Exec(`INSERT INTO clear_reserves (chain_id, address, kind, first_block, last_block)
VALUES ($1, $2, $3, $4, $4)
ON CONFLICT (chain_id, address) DO UPDATE SET last_block = GREATEST(clear_reserves.last_block, EXCLUDED.last_block)`,
		chainID, addr, kind, block)
	return err
}

func ensureCurve(tx *sql.Tx, chainID uint64, addr string, block uint64) error {
	_, err := tx.Exec(`INSERT INTO clear_curve_pools (chain_id, address, first_block, last_block)
VALUES ($1, $2, $3, $3)
ON CONFLICT (chain_id, address) DO UPDATE SET last_block = GREATEST(clear_curve_pools.last_block, EXCLUDED.last_block)`,
		chainID, addr, block)
	return err
}

func ensureIou(tx *sql.Tx, chainID uint64, addr string, block uint64) error {
	_, err := tx.Exec(`INSERT INTO clear_iou_tokens (chain_id, address, last_block)
VALUES ($1, $2, $3)
ON CONFLICT (chain_id, address) DO UPDATE SET last_block = GREATEST(clear_iou_tokens.last_block, EXCLUDED.last_block)`,
		chainID, addr, block)
	return err
}

// ensureToken registers an ERC20 in clear_tokens, reading its name/symbol/decimals
// off the chain the first time it is seen. It is called wherever a token address
// ENTERS the schema — a reserve's assets and their IOUs (AssetAdded), a reserve's
// own LP token and its token set (NewClearReserve), a Curve pool's LP token and
// the coins it pairs (PoolDeployed / Plain- & MetaPoolDeployed).
//
// The row is claimed first, and only the writer that actually inserted it goes on
// to spend an RPC round trip: a token already listed costs one indexed no-op
// INSERT and nothing else, which is what makes this safe to call from a hot path.
// The claim lives in the caller's transaction, so if the event later fails it
// rolls back with everything else and the token is fetched again on redelivery —
// no half-written row survives.
//
// hints are the fields the discovery event already carries; a complete set skips
// the fetch, and anything the getters do not answer falls back to them.
func (e *clearExporter) ensureToken(tx *sql.Tx, chainID uint64, addr string, block uint64, hints tokenMeta) error {
	addr = normAddr(addr)
	if addr == "" || isZeroAddr(addr) {
		return nil
	}

	var first sql.NullInt64
	if block > 0 {
		first = sql.NullInt64{Int64: int64(block), Valid: true}
	}
	res, err := tx.Exec(`INSERT INTO clear_tokens (chain_id, address, first_block)
VALUES ($1, $2, $3) ON CONFLICT (chain_id, address) DO NOTHING`, chainID, addr, first)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	created := n > 0

	meta := hints
	if created && e.rpc != nil && !meta.complete() {
		// A request-level failure is returned rather than swallowed: it fails the
		// event, the claim rolls back with it, and EVMI redelivers — otherwise a
		// blank row would stand for good and never be retried.
		fetched, err := fetchTokenMeta(e.rpc, addr)
		if err != nil {
			return fmt.Errorf("token %s: %w", addr, err)
		}
		meta = fetched.withFallback(hints)
	}
	if !created && meta.empty() {
		return nil // already known, and this call has nothing to add
	}

	// Patch only what is still missing, so a later event can fill a gap the
	// getters left — a token whose name()/symbol()/decimals() revert still gets
	// its decimals from the AssetAdded that names it, whichever came first.
	return exec(tx, `UPDATE clear_tokens SET
  name     = COALESCE(name, NULLIF($3::text, '')),
  symbol   = COALESCE(symbol, NULLIF($4::text, '')),
  decimals = COALESCE(decimals, $5)
WHERE chain_id = $1 AND address = $2`,
		chainID, addr, meta.name, meta.symbol, meta.decimals)
}

// ensureTokens registers a list of tokens, skipping empty/zero entries.
func (e *clearExporter) ensureTokens(tx *sql.Tx, chainID uint64, addrs []string, block uint64) error {
	for _, addr := range addrs {
		if err := e.ensureToken(tx, chainID, addr, block, tokenMeta{}); err != nil {
			return err
		}
	}
	return nil
}

func exec(tx *sql.Tx, q string, args ...any) error {
	_, err := tx.Exec(q, args...)
	return err
}

// nullNum wraps a numeric arg for a nullable NUMERIC/BIGINT column.
func nullNum(args map[string]string, key string) sql.NullString {
	if v, ok := args[key]; ok && v != "" {
		return sql.NullString{String: v, Valid: true}
	}
	return sql.NullString{}
}

// nullInt is nullNum for a small integer arg (an ERC20 `decimals`), NULL when the
// arg is absent or not a plain number.
func nullInt(args map[string]string, key string) sql.NullInt64 {
	v, err := strconv.ParseInt(strings.TrimSpace(args[key]), 10, 64)
	if err != nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

// --- ERC20 Transfer (reserve LP / IOU / curve LP), routed by contract kind ---

func handleTransfer(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	from := normAddr(firstArg(log.Args, "from", "sender"))
	to := normAddr(firstArg(log.Args, "to", "receiver"))
	val := firstArg(log.Args, "value")
	if val == "" {
		return nil
	}
	owner := normAddr(log.Address)
	block := log.BlockNumber
	chainID := log.ChainId

	var balTable, keyCol, parentTable string
	switch k {
	case baseReserveKind, metaReserveKind:
		if err := ensureReserve(tx, chainID, owner, k.reserveType(), block); err != nil {
			return err
		}
		balTable, keyCol, parentTable = "clear_reserve_lp_balances", "reserve", "clear_reserves"
	case iouKind:
		if err := ensureIou(tx, chainID, owner, block); err != nil {
			return err
		}
		balTable, keyCol, parentTable = "clear_iou_balances", "token", "clear_iou_tokens"
	case curveKind:
		if err := ensureCurve(tx, chainID, owner, block); err != nil {
			return err
		}
		balTable, keyCol, parentTable = "clear_curve_lp_balances", "pool", "clear_curve_pools"
	default:
		return nil // Transfer on an unclassified contract — ignore.
	}

	supplyCol := "lp_supply"
	if k == iouKind {
		supplyCol = "total_supply"
	}
	addSupply := func(delta string) error {
		if err := exec(tx, "UPDATE "+parentTable+" SET "+supplyCol+" = "+supplyCol+" + $3, last_block = $4 WHERE chain_id = $1 AND address = $2",
			chainID, owner, delta, block); err != nil {
			return err
		}
		// Mirror IOU supply onto its reserve-asset registry row (1 IOU per asset).
		if k == iouKind {
			return exec(tx, "UPDATE clear_reserve_assets SET iou_supply = iou_supply + $3 WHERE chain_id = $1 AND iou = $2", chainID, owner, delta)
		}
		return nil
	}

	// An IOU's supply is the debt its reserve owes, and the reserve's NAV is
	// net of it. The IOUMinted / IOURedeemed handlers snapshot the reserve
	// before this Transfer lands, so the day's row would carry the gross
	// figure as NAV if the mint were the last event of the day: snapshot
	// again once the supply is in.
	//
	// A reserve's own share is normally left alone: its mint or burn comes just
	// ahead of the flow event of the same transaction, which snapshots with
	// both in. Not so when the Transfer came through a source that watches the
	// routers (see recordTransfer): that source has its own cursor, so the
	// Transfer can land after the flow event, or after later events of the
	// reserve. Then the supply is snapshotted here as well.
	resnapshot := func() error {
		switch k {
		case iouKind:
			var reserve string
			err := tx.QueryRow("SELECT reserve FROM clear_reserve_assets WHERE chain_id = $1 AND iou = $2 LIMIT 1", chainID, owner).Scan(&reserve)
			if err != nil || reserve == "" {
				return nil // an IOU no reserve-asset row claims yet: nothing to value
			}
			return resnapshotReserveValue(tx, reserve, log)
		case baseReserveKind, metaReserveKind:
			if classify(log.ContractName) != unknownKind {
				return nil // the reserve's own source: the flow event snapshots
			}
			return resnapshotReserveValue(tx, owner, log)
		}
		return nil
	}

	switch {
	case isZeroAddr(from): // mint
		if err := adjustBalance(tx, chainID, balTable, keyCol, owner, to, val, block); err != nil {
			return err
		}
		if err := addSupply(val); err != nil {
			return err
		}
		return resnapshot()
	case isZeroAddr(to): // burn
		if err := adjustBalance(tx, chainID, balTable, keyCol, owner, from, neg(val), block); err != nil {
			return err
		}
		if err := addSupply(neg(val)); err != nil {
			return err
		}
		return resnapshot()
	default: // transfer
		if err := adjustBalance(tx, chainID, balTable, keyCol, owner, from, neg(val), block); err != nil {
			return err
		}
		return adjustBalance(tx, chainID, balTable, keyCol, owner, to, val, block)
	}
}

// --- reserve physical token balances (base reserves only) ---
//
// clear_reserve_token_balances reconstructs the reserve's real ERC20 holdings from
// the token flows carried by its events. Only base reserves are tracked: their
// assets come from AssetAdded positioned in assetList order, which is what makes a
// Deposit/Withdraw `amounts[i]` resolvable to a token. A meta reserve also emits
// AssetAdded (one per leg, since the "add some logs" contract change), so its legs
// ARE registered — but its balanced Deposit/Withdraw carry named scalars
// (baseLpIn/nativeIn, baseLpOut/nativeOut) instead of a positional amounts array,
// with nothing in the event tying a scalar to a leg address. Its physical holdings
// are therefore still not reconstructed.

// reserveAssetsByPosition returns the reserve's assets keyed by their assetList
// index, so a Deposit/Withdraw `amounts[i]` can be routed to the right token.
func reserveAssetsByPosition(tx *sql.Tx, chainID uint64, reserve string) (map[int]string, error) {
	rows, err := tx.Query(`SELECT position, asset FROM clear_reserve_assets WHERE chain_id = $1 AND reserve = $2 AND position IS NOT NULL`, chainID, reserve)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var pos int
		var asset string
		if err := rows.Scan(&pos, &asset); err != nil {
			return nil, err
		}
		out[pos] = asset
	}
	return out, rows.Err()
}

// applyReserveAmounts adjusts each underlying-token balance from a Deposit/Withdraw
// `amounts` array, aligned with assetList order. `negate` flips the sign for
// withdrawals. An index whose asset is unknown (AssetAdded missed because indexing
// started late) is skipped — its balance would be wrong anyway.
// metaLegs resolves a meta reserve's two legs to their asset addresses. The
// BaseLP leg is the one whose asset IS a base reserve — a lookup rather than a
// convention, so it does not depend on the order AssetAdded happened to be
// emitted in. Position order (native first, then BaseLP) is the fallback for a
// reserve whose base leg is not indexed yet. Either may come back empty; the
// caller's adjustTokenBalance then no-ops rather than mis-attributing an amount.
func metaLegs(tx *sql.Tx, chainID uint64, reserve string) (native, baseLp string, err error) {
	rows, err := tx.Query(`SELECT a.asset, (r.address IS NOT NULL) AS is_base_lp
FROM clear_reserve_assets a
LEFT JOIN clear_reserves r
  ON r.chain_id = a.chain_id AND r.address = a.asset AND r.kind = 'base'
WHERE a.chain_id = $1 AND a.reserve = $2
ORDER BY a.position`, chainID, reserve)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()

	var ordered []string
	for rows.Next() {
		var asset string
		var isBaseLp bool
		if err := rows.Scan(&asset, &isBaseLp); err != nil {
			return "", "", err
		}
		ordered = append(ordered, asset)
		if isBaseLp {
			baseLp = asset
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}

	switch {
	case baseLp != "":
		for _, asset := range ordered {
			if asset != baseLp {
				native = asset
				break
			}
		}
	case len(ordered) == 2:
		native, baseLp = ordered[0], ordered[1]
	}
	return native, baseLp, nil
}

// applyMetaAmounts moves a meta reserve's two legs by the named scalars its
// Deposit/Withdraw carries (baseLpIn/nativeIn, baseLpOut/nativeOut). Unlike the
// base reserve's positional `amounts[]`, nothing in the event names an address,
// so the legs are resolved from clear_reserve_assets first.
func applyMetaAmounts(tx *sql.Tx, chainID uint64, reserve string, args map[string]string, negate bool, block uint64) error {
	native, baseLp, err := metaLegs(tx, chainID, reserve)
	if err != nil {
		return err
	}
	nativeAmt := numOrZero(firstArg(args, "nativeIn", "nativeOut"))
	baseLpAmt := numOrZero(firstArg(args, "baseLpIn", "baseLpOut"))
	if negate {
		nativeAmt, baseLpAmt = neg(nativeAmt), neg(baseLpAmt)
	}
	if err := adjustTokenBalance(tx, chainID, reserve, native, nativeAmt, block); err != nil {
		return err
	}
	return adjustTokenBalance(tx, chainID, reserve, baseLp, baseLpAmt, block)
}

func applyReserveAmounts(tx *sql.Tx, chainID uint64, reserve, amountsArg string, negate bool, block uint64) error {
	amounts, err := splitArrayArg(amountsArg)
	if err != nil {
		return fmt.Errorf("amounts array: %w", err)
	}
	if len(amounts) == 0 {
		return nil
	}
	byPos, err := reserveAssetsByPosition(tx, chainID, reserve)
	if err != nil {
		return err
	}
	for i, amt := range amounts {
		asset := byPos[i]
		if asset == "" {
			continue
		}
		delta := amt
		if negate {
			delta = neg(amt)
		}
		if err := adjustTokenBalance(tx, chainID, reserve, asset, delta, block); err != nil {
			return err
		}
	}
	return nil
}

// setActivityAmounts stores, on the activity row of a base reserve's balanced
// deposit or withdrawal, what moved per asset: the event's positional amounts[]
// resolved to their tokens, as [{"asset","amount"}] in the tokens' own units.
// Positions the registry cannot name and zero amounts are left out; nothing to
// say leaves the column NULL.
func setActivityAmounts(tx *sql.Tx, log exporter.LogEvent, reserve, amountsArg string) error {
	amounts, err := splitArrayArg(amountsArg)
	if err != nil {
		return fmt.Errorf("amounts array: %w", err)
	}
	if len(amounts) == 0 {
		return nil
	}
	byPos, err := reserveAssetsByPosition(tx, log.ChainId, reserve)
	if err != nil {
		return err
	}
	type leg struct {
		Asset  string `json:"asset"`
		Amount string `json:"amount"`
	}
	legs := make([]leg, 0, len(amounts))
	for i, amt := range amounts {
		if asset := byPos[i]; asset != "" && strings.Trim(amt, "0") != "" {
			legs = append(legs, leg{Asset: asset, Amount: amt})
		}
	}
	if len(legs) == 0 {
		return nil
	}
	raw, err := json.Marshal(legs)
	if err != nil {
		return err
	}
	return exec(tx, `UPDATE clear_reserve_activity SET amounts = $2::jsonb WHERE id = $1`, log.Id, string(raw))
}

// snapshotReserveValue writes the reserve's daily value point for charting:
// total_assets = Σ balance*10^(18-decimals) (par-valued gross holdings, 18-dec —
// the contract's totalAssets()) and total_supply (LP supply), bucketed by the UTC
// day of the block timestamp. One row per (reserve, day); the guard keeps the
// highest-block snapshot so each day holds its end-of-day value. Base reserves
// only. Call it after this event's balances/supply are applied.
func snapshotReserveValue(tx *sql.Tx, reserve string, log exporter.LogEvent) error {
	return snapshotReserveValueAt(tx, log.ChainId, reserve, log.BlockNumber, log.BlockTimestamp)
}

// resnapshotReserveValue snapshots a reserve after a supply change that may have
// reached the plugin behind later events of the same reserve. The day's row keeps
// the highest block it has seen, so a snapshot dated at an older block would be
// dropped and the row would keep the supply it was taken with. The figures are
// always the state as it stands, so when the reserve already has a later row,
// that row is the one rewritten, under its own block.
func resnapshotReserveValue(tx *sql.Tx, reserve string, log exporter.LogEvent) error {
	block, ts := log.BlockNumber, log.BlockTimestamp
	var lastBlock, lastTs sql.NullInt64
	err := tx.QueryRow(`SELECT block_number, block_timestamp FROM clear_reserve_value_history
WHERE chain_id = $1 AND reserve = $2 ORDER BY block_number DESC LIMIT 1`, log.ChainId, reserve).Scan(&lastBlock, &lastTs)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && lastBlock.Valid && lastTs.Valid && uint64(lastBlock.Int64) > block {
		block, ts = uint64(lastBlock.Int64), uint64(lastTs.Int64)
	}
	return snapshotReserveValueAt(tx, log.ChainId, reserve, block, ts)
}

func snapshotReserveValueAt(tx *sql.Tx, chainID uint64, reserve string, block, ts uint64) error {
	_, err := tx.Exec(`INSERT INTO clear_reserve_value_history
(chain_id, reserve, day, block_number, block_timestamp, total_assets, iou_debt, nav, total_supply)
SELECT v.chain_id, v.address, (to_timestamp($2) AT TIME ZONE 'UTC')::date, $3, $2,
       v.gross_assets, v.iou_debt, v.nav, v.lp_supply
FROM clear_reserve_values v
WHERE v.chain_id = $4 AND v.address = $1
ON CONFLICT (chain_id, reserve, day) DO UPDATE SET
  block_number = EXCLUDED.block_number,
  block_timestamp = EXCLUDED.block_timestamp,
  total_assets = EXCLUDED.total_assets,
  iou_debt = EXCLUDED.iou_debt,
  nav = EXCLUDED.nav,
  total_supply = EXCLUDED.total_supply
WHERE clear_reserve_value_history.block_number <= EXCLUDED.block_number`,
		reserve, ts, block, chainID)
	if err != nil {
		return err
	}
	return snapshotReserveAssets(tx, chainID, reserve, block, ts)
}

// snapshotReserveAssets is the per-asset companion of snapshotReserveValue:
// one row per (reserve, asset, day) with the balance and IOU supply as they
// stand, valued with the same expressions clear_reserve_values uses — par for
// a token (at its redemption price when the oracle has one), the base
// reserve's NAV per share for a bLP leg.
func snapshotReserveAssets(tx *sql.Tx, chainID uint64, reserve string, block, ts uint64) error {
	_, err := tx.Exec(`INSERT INTO clear_reserve_asset_history
(chain_id, reserve, asset, day, block_number, block_timestamp, decimals, balance, iou_supply, value, iou_value)
SELECT a.chain_id, a.reserve, a.asset, (to_timestamp($2) AT TIME ZONE 'UTC')::date, $3, $2,
       a.decimals, COALESCE(b.balance, 0), COALESCE(a.iou_supply, 0),
       CASE WHEN base.address IS NULL
            THEN TRUNC(COALESCE(b.balance, 0) * POWER(10::numeric, 18 - COALESCE(a.decimals, 18))
                       * COALESCE(o.redemption_price * 10000000000, 1000000000000000000) / 1000000000000000000)
            ELSE TRUNC(TRUNC(COALESCE(b.balance, 0) * (base.nav + 1) / (base.lp_supply + 1)) * base.avg_redemption / 1000000000000000000)
       END,
       CASE WHEN base.address IS NULL
            THEN TRUNC(COALESCE(a.iou_supply, 0) * POWER(10::numeric, 18 - COALESCE(a.decimals, 18))
                       * COALESCE(o.redemption_price * 10000000000, 1000000000000000000) / 1000000000000000000)
            ELSE TRUNC(TRUNC(COALESCE(a.iou_supply, 0) * (base.nav + 1) / (base.lp_supply + 1)) * base.avg_redemption / 1000000000000000000)
       END
FROM clear_reserve_assets a
LEFT JOIN clear_reserve_token_balances b ON b.chain_id = a.chain_id AND b.reserve = a.reserve AND b.asset = a.asset
LEFT JOIN clear_reserve_par_values base ON base.chain_id = a.chain_id AND base.address = a.asset AND base.kind = 'base'
LEFT JOIN clear_oracle_prices o ON o.chain_id = a.chain_id AND o.asset = a.asset
WHERE a.chain_id = $4 AND a.reserve = $1
ON CONFLICT (chain_id, reserve, asset, day) DO UPDATE SET
  block_number = EXCLUDED.block_number,
  block_timestamp = EXCLUDED.block_timestamp,
  decimals = EXCLUDED.decimals,
  balance = EXCLUDED.balance,
  iou_supply = EXCLUDED.iou_supply,
  value = EXCLUDED.value,
  iou_value = EXCLUDED.iou_value
WHERE clear_reserve_asset_history.block_number <= EXCLUDED.block_number`,
		reserve, ts, block, chainID)
	return err
}

// --- reserve events ---

func insertActivity(tx *sql.Tx, log exporter.LogEvent, reserve, action, caller, receiver, asset, amount, amount2, fee, lp string) error {
	return exec(tx, `INSERT INTO clear_reserve_activity
(id, chain_id, reserve, block_number, log_index, tx_hash, action, caller, receiver, asset, amount, amount2, fee, lp, tx_from)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, reserve, log.BlockNumber, log.LogIndex, log.TransactionHash, action,
		nullEmpty(caller), nullEmpty(receiver), nullEmpty(asset), amount, amount2, fee, lp,
		nullEmpty(normAddr(log.TransactionFrom)))
}

// recordTransfer keeps an ERC20 Transfer in clear_token_transfers. The token is
// whatever contract emitted the log: a reserve share, an IOU or a pool share the
// plugin tracks (every transfer of those arrives, from the token's own source), or
// a plain stablecoin, of which only the transfers into or out of a Clear router
// arrive (the sources that watch the routers ask the node for nothing else). The
// plugin does not need to know which addresses are routers: readers tell a
// router's transfers apart, and an outside account from a hop's own movement.
// Zero-value transfers say nothing and are left out.
func recordTransfer(tx *sql.Tx, log exporter.LogEvent) error {
	if log.EventName != "Transfer" {
		return nil
	}
	from := normAddr(firstArg(log.Args, "from", "sender", "src", "_from"))
	to := normAddr(firstArg(log.Args, "to", "receiver", "dst", "_to"))
	val := firstArg(log.Args, "value", "amount", "wad", "_value")
	if from == "" || to == "" || strings.Trim(val, "0") == "" {
		return nil
	}
	var ts sql.NullInt64
	if log.BlockTimestamp > 0 {
		ts = sql.NullInt64{Int64: int64(log.BlockTimestamp), Valid: true}
	}
	return exec(tx, `INSERT INTO clear_token_transfers
(id, chain_id, block_number, log_index, block_timestamp, tx_hash, tx_from, token, from_address, to_address, amount)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, log.BlockNumber, log.LogIndex, ts, log.TransactionHash,
		nullEmpty(normAddr(log.TransactionFrom)), normAddr(log.Address), from, to, val)
}

func nullEmpty(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func bumpReserve(tx *sql.Tx, chainID uint64, reserve, kind, col, delta string, block uint64) error {
	if err := ensureReserve(tx, chainID, reserve, kind, block); err != nil {
		return err
	}
	return exec(tx, "UPDATE clear_reserves SET "+col+" = "+col+" + $3, last_block = $4 WHERE chain_id = $1 AND address = $2",
		chainID, reserve, delta, block)
}

func handleReserveDeposit(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	lp := firstArg(a, "metaLpMinted", "lpMinted")
	if err := insertActivity(tx, log, reserve, "deposit",
		normAddr(a["caller"]), normAddr(a["receiver"]), "",
		firstArg(a, "baseLpIn", "lpMinted"), num(a, "nativeIn"), "0", numOrZero(lp)); err != nil {
		return err
	}
	// A base reserve carries a positional amounts[] aligned with its assetList; a
	// meta reserve carries named per-leg scalars instead (see applyMetaAmounts).
	if k == metaReserveKind {
		if err := applyMetaAmounts(tx, log.ChainId, reserve, a, false, log.BlockNumber); err != nil {
			return err
		}
	} else {
		if err := applyReserveAmounts(tx, log.ChainId, reserve, a["amounts"], false, log.BlockNumber); err != nil {
			return err
		}
		if err := setActivityAmounts(tx, log, reserve, a["amounts"]); err != nil {
			return err
		}
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "total_deposits", numOrZero(lp), log.BlockNumber)
}

func handleReserveWithdraw(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	lp := firstArg(a, "metaLpBurned", "lpBurned")
	if err := insertActivity(tx, log, reserve, "withdraw",
		normAddr(a["caller"]), normAddr(a["receiver"]), "",
		firstArg(a, "baseLpOut", "lpBurned"), num(a, "nativeOut"), "0", numOrZero(lp)); err != nil {
		return err
	}
	if k == metaReserveKind {
		if err := applyMetaAmounts(tx, log.ChainId, reserve, a, true, log.BlockNumber); err != nil {
			return err
		}
	} else {
		if err := applyReserveAmounts(tx, log.ChainId, reserve, a["amounts"], true, log.BlockNumber); err != nil {
			return err
		}
		if err := setActivityAmounts(tx, log, reserve, a["amounts"]); err != nil {
			return err
		}
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "total_withdrawals", numOrZero(lp), log.BlockNumber)
}

func handleSingleAssetDeposit(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	lp := firstArg(a, "metaLpMinted", "lpMinted")
	if err := insertActivity(tx, log, reserve, "single_deposit",
		normAddr(a["caller"]), normAddr(a["receiver"]), normAddr(a["asset"]),
		num(a, "amountIn"), "0", num(a, "fee"), numOrZero(lp)); err != nil {
		return err
	}
	// amountIn pulled in; fee forwarded to treasury — net (amountIn - fee) stays.
	// Both reserve types name the asset here, so both are tracked.
	asset := normAddr(a["asset"])
	if err := adjustTokenBalance(tx, log.ChainId, reserve, asset, num(a, "amountIn"), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, asset, neg(num(a, "fee")), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "total_deposits", numOrZero(lp), log.BlockNumber)
}

func handleSingleAssetWithdraw(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	lp := firstArg(a, "metaLpBurned", "lpBurned")
	if err := insertActivity(tx, log, reserve, "single_withdraw",
		normAddr(a["caller"]), normAddr(a["receiver"]), normAddr(a["asset"]),
		num(a, "amountOut"), "0", num(a, "fee"), numOrZero(lp)); err != nil {
		return err
	}
	// amountOut sent to receiver and fee to treasury both leave the reserve.
	asset := normAddr(a["asset"])
	if err := adjustTokenBalance(tx, log.ChainId, reserve, asset, neg(num(a, "amountOut")), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, asset, neg(num(a, "fee")), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "total_withdrawals", numOrZero(lp), log.BlockNumber)
}

func handleRebalanced(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["tokenIn"]), num(a, "amountIn"), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["tokenOut"]), neg(num(a, "amountOut")), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	if err := insertActivity(tx, log, reserve, "rebalance",
		normAddr(a["caller"]), normAddr(a["recipient"]), normAddr(a["tokenIn"]),
		num(a, "amountIn"), num(a, "amountOut"), "0", "0"); err != nil {
		return err
	}
	// amount2 is paid in tokenOut, which a reserve of more than two assets does
	// not let a reader infer from tokenIn.
	return exec(tx, `UPDATE clear_reserve_activity SET asset2 = $2 WHERE id = $1`, log.Id, nullEmpty(normAddr(a["tokenOut"])))
}

func handleFlashLoan(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	// Principal is lent and returned within the tx; only the fee stays in the reserve.
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["token"]), num(a, "fee"), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return insertActivity(tx, log, reserve, "flash_loan",
		normAddr(a["initiator"]), normAddr(a["receiver"]), normAddr(a["token"]),
		num(a, "amount"), "0", num(a, "fee"), "0")
}

// handleDonationRecognized books tokens that reached the reserve without an entry
// point (a plain transfer). The reserve values only its accountedBalance, and
// recognizeDonation is the one path that folds such a balance into it — so this is
// the inflow that keeps clear_reserve_token_balances equal to accountedBalance.
// The base reserve names the token `asset`, the meta reserve `leg`.
func handleDonationRecognized(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	asset := normAddr(firstArg(a, "asset", "leg"))
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, asset, num(a, "units"), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return insertActivity(tx, log, reserve, "donation", "", "", asset, num(a, "units"), "0", "0", "0")
}

func handleIOUMinted(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	amount := num(a, "amount")
	if err := insertActivity(tx, log, reserve, "iou_minted",
		normAddr(a["caller"]), normAddr(a["receiver"]), normAddr(a["asset"]),
		amount, "0", "0", "0"); err != nil {
		return err
	}
	// mintIOU pulls `amount` of the underlying into the reserve (1:1 backing).
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["asset"]), amount, log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "iou_minted", amount, log.BlockNumber)
}

func handleIOURedeemed(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	amount := num(a, "amount")
	if err := insertActivity(tx, log, reserve, "iou_redeemed",
		normAddr(a["holder"]), normAddr(a["receiver"]), normAddr(a["asset"]),
		amount, "0", "0", "0"); err != nil {
		return err
	}
	// redeemIOU pays out `amount` of the underlying (par settlement, 1:1).
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["asset"]), neg(amount), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return bumpReserve(tx, log.ChainId, reserve, k.reserveType(), "iou_redeemed", amount, log.BlockNumber)
}

func handleReserveSwap(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	if err := exec(tx, `INSERT INTO clear_reserve_swaps
(id, chain_id, reserve, block_number, log_index, tx_hash, trader, token_in, token_out, recipient,
 amount_in, amount_out, iou_total, trader_iou, treasury_iou, lp_iou, tx_from)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, reserve, log.BlockNumber, log.LogIndex, log.TransactionHash,
		normAddr(a["trader"]), normAddr(a["tokenIn"]), normAddr(a["tokenOut"]), normAddr(a["recipient"]),
		num(a, "amountIn"), num(a, "amountOut"), num(a, "iouTotal"), num(a, "traderIOU"), num(a, "treasuryIOU"), num(a, "lpIOU"),
		nullEmpty(normAddr(log.TransactionFrom))); err != nil {
		return err
	}
	// amountIn of tokenIn received, amountOut of tokenOut paid out. The IOU
	// shortfall is a claim minted against NAV, not an underlying-token movement.
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["tokenIn"]), num(a, "amountIn"), log.BlockNumber); err != nil {
		return err
	}
	if err := adjustTokenBalance(tx, log.ChainId, reserve, normAddr(a["tokenOut"]), neg(num(a, "amountOut")), log.BlockNumber); err != nil {
		return err
	}
	if err := snapshotReserveValue(tx, reserve, log); err != nil {
		return err
	}
	return exec(tx, `UPDATE clear_reserves SET swap_count = swap_count + 1, last_block = $3 WHERE chain_id = $1 AND address = $2`,
		log.ChainId, reserve, log.BlockNumber)
}

func (e *clearExporter) handleAssetAdded(tx *sql.Tx, log exporter.LogEvent, k contractKind) error {
	a := log.Args
	reserve := normAddr(log.Address)
	asset := normAddr(a["asset"])
	iou := normAddr(a["iou"])
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	if iou != "" && !isZeroAddr(iou) {
		if err := ensureIou(tx, log.ChainId, iou, log.BlockNumber); err != nil {
			return err
		}
	}

	// The asset and the IOU minted against it both enter the schema here. The
	// event already states the asset's decimals, so that one field never needs a
	// getter even when the token does not implement decimals().
	if err := e.ensureToken(tx, log.ChainId, asset, log.BlockNumber, tokenMeta{decimals: nullInt(a, "decimals")}); err != nil {
		return err
	}
	if err := e.ensureToken(tx, log.ChainId, iou, log.BlockNumber, tokenMeta{}); err != nil {
		return err
	}
	if err := e.ensureToken(tx, log.ChainId, reserve, log.BlockNumber, tokenMeta{}); err != nil {
		return err
	}
	// position = current asset count for the reserve, so it mirrors the contract's
	// append-only assetList index; kept unchanged on a re-emit (assets are added once).
	//
	// `weight` is emitted by the META reserve only: each leg's target weight in bps
	// (int256 — BaseLP = targetBaseLpBps, native = its complement), fixed at
	// initialize. It is NULL for a base reserve, which values its assets at par and
	// has no target weights.
	return exec(tx, `INSERT INTO clear_reserve_assets (chain_id, reserve, asset, decimals, iou, position, weight)
VALUES ($1, $2, $3, $4, $5, (SELECT count(*) FROM clear_reserve_assets WHERE chain_id = $1 AND reserve = $2), $6)
ON CONFLICT (chain_id, reserve, asset) DO UPDATE SET
  decimals = EXCLUDED.decimals, iou = EXCLUDED.iou, weight = EXCLUDED.weight`,
		log.ChainId, reserve, asset, nullNum(a, "decimals"), nullEmpty(iou), nullNum(a, "weight"))
}

// --- curve pool events ---

func handleCurveSwap(tx *sql.Tx, log exporter.LogEvent, underlying bool) error {
	a := log.Args
	pool := normAddr(log.Address)
	if err := ensureCurve(tx, log.ChainId, pool, log.BlockNumber); err != nil {
		return err
	}
	if err := exec(tx, `INSERT INTO clear_curve_swaps
(id, chain_id, pool, block_number, log_index, tx_hash, buyer, sold_id, tokens_sold, bought_id, tokens_bought, underlying, tx_from)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, pool, log.BlockNumber, log.LogIndex, log.TransactionHash,
		normAddr(a["buyer"]), num(a, "sold_id"), num(a, "tokens_sold"),
		num(a, "bought_id"), num(a, "tokens_bought"), underlying,
		nullEmpty(normAddr(log.TransactionFrom))); err != nil {
		return err
	}
	return exec(tx, `UPDATE clear_curve_pools SET swap_count = swap_count + 1, last_block = $3 WHERE chain_id = $1 AND address = $2`,
		log.ChainId, pool, log.BlockNumber)
}

func handleCurveLiquidity(tx *sql.Tx, log exporter.LogEvent, kind string) error {
	a := log.Args
	pool := normAddr(log.Address)
	if err := ensureCurve(tx, log.ChainId, pool, log.BlockNumber); err != nil {
		return err
	}
	tokenAmounts, err := jsonArrayArg(a, "token_amounts", false)
	if err != nil {
		return err
	}
	fees, err := jsonArrayArg(a, "fees", false)
	if err != nil {
		return err
	}
	return exec(tx, `INSERT INTO clear_curve_liquidity
(id, chain_id, pool, block_number, log_index, tx_hash, provider, kind,
 token_amounts, fees, token_id, token_amount, coin_amount, invariant, token_supply, tx_from)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, pool, log.BlockNumber, log.LogIndex, log.TransactionHash,
		normAddr(a["provider"]), kind,
		tokenAmounts, fees,
		nullNum(a, "token_id"), nullNum(a, "token_amount"), nullNum(a, "coin_amount"),
		nullNum(a, "invariant"), nullNum(a, "token_supply"),
		nullEmpty(normAddr(log.TransactionFrom)))
}

// numOrZero normalizes an amount that may be absent to "0".
func numOrZero(v string) string {
	if v == "" {
		return "0"
	}
	return v
}

// --- oracle state (one row per asset, keyed by asset) ---
//
// The ClearOracle emits config (OracleConfigured), price (ClearOracleRateChanged)
// and redemption price (ClearOracleRedemptionPriceChanged); the PythOracleAdapter
// emits PriceUpdated. All four fold into clear_oracle_prices by asset, and each
// stamps last_refresh with the event's block timestamp (the last refresh date).
// Each handler upserts only its own columns so it can create the row or patch an
// existing one in any order.

// parseBool decodes an indexed bool arg, tolerating "true"/"false", "1"/"0" and the
// 32-byte hex word form evmi may hand back. Absent -> NULL.
func parseBool(s string) sql.NullBool {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return sql.NullBool{}
	}
	switch s {
	case "true", "1", "0x1":
		return sql.NullBool{Bool: true, Valid: true}
	case "false", "0", "0x0":
		return sql.NullBool{Bool: false, Valid: true}
	}
	if strings.HasPrefix(s, "0x") { // hex word: any non-zero digit => true
		return sql.NullBool{Bool: strings.Trim(s[2:], "0") != "", Valid: true}
	}
	return sql.NullBool{}
}

func handleOracleConfigured(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	asset := normAddr(a["asset"])
	if asset == "" {
		return nil
	}
	return exec(tx, `INSERT INTO clear_oracle_prices
(chain_id, asset, oracle, enabled, asset_decimals, oracle_decimals, price_ttl, redemption_price, last_refresh, last_block)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  oracle = EXCLUDED.oracle,
  enabled = EXCLUDED.enabled,
  asset_decimals = EXCLUDED.asset_decimals,
  oracle_decimals = EXCLUDED.oracle_decimals,
  price_ttl = EXCLUDED.price_ttl,
  redemption_price = EXCLUDED.redemption_price,
  last_refresh = EXCLUDED.last_refresh,
  last_block = EXCLUDED.last_block`,
		log.ChainId, asset, normAddr(log.Address), parseBool(a["enabled"]),
		nullNum(a, "assetDecimals"), nullNum(a, "oracleDecimals"),
		nullNum(a, "priceTTL"), nullNum(a, "redemptionPrice"), log.BlockTimestamp, log.BlockNumber)
}

func handleOracleRate(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	asset := normAddr(a["asset"])
	if asset == "" {
		return nil
	}
	if err := exec(tx, `INSERT INTO clear_oracle_prices (chain_id, asset, oracle, price, last_refresh, last_block)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  oracle = EXCLUDED.oracle, price = EXCLUDED.price,
  last_refresh = EXCLUDED.last_refresh, last_block = EXCLUDED.last_block`,
		log.ChainId, asset, normAddr(log.Address), num(a, "price"), log.BlockTimestamp, log.BlockNumber); err != nil {
		return err
	}
	// Append the price point for charting (every price write emits this event).
	return exec(tx, `INSERT INTO clear_oracle_price_history (id, chain_id, asset, block_number, block_timestamp, price)
VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (id) DO NOTHING`,
		log.Id, log.ChainId, asset, log.BlockNumber, log.BlockTimestamp, num(a, "price"))
}

func handleOracleRedemption(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	asset := normAddr(a["asset"])
	if asset == "" {
		return nil
	}
	return exec(tx, `INSERT INTO clear_oracle_prices (chain_id, asset, redemption_price, last_refresh, last_block)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  redemption_price = EXCLUDED.redemption_price,
  last_refresh = EXCLUDED.last_refresh, last_block = EXCLUDED.last_block`,
		log.ChainId, asset, num(a, "redemptionPrice"), log.BlockTimestamp, log.BlockNumber)
}

// handleOracleInvalidated mirrors invalidatePrice: governance zeroes the cached
// price and its timestamp so reads revert until a fresh update lands. The row keeps
// its config and redemption price; price drops to 0 and publish_time to NULL.
func handleOracleInvalidated(tx *sql.Tx, log exporter.LogEvent) error {
	asset := normAddr(log.Args["asset"])
	if asset == "" {
		return nil
	}
	return exec(tx, `INSERT INTO clear_oracle_prices (chain_id, asset, oracle, price, last_refresh, last_block)
VALUES ($1,$2,$3,0,$4,$5)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  oracle = EXCLUDED.oracle, price = 0, publish_time = NULL,
  last_refresh = EXCLUDED.last_refresh, last_block = EXCLUDED.last_block`,
		log.ChainId, asset, normAddr(log.Address), log.BlockTimestamp, log.BlockNumber)
}

// handleOracleMaxConfidence records the adapter's per-asset override of the widest
// Pyth confidence interval (conf/price, bps) it will relay. Like PriceUpdated it
// comes from the adapter, so `oracle` is left alone.
func handleOracleMaxConfidence(tx *sql.Tx, log exporter.LogEvent) error {
	asset := normAddr(log.Args["asset"])
	if asset == "" {
		return nil
	}
	return exec(tx, `INSERT INTO clear_oracle_prices (chain_id, asset, max_confidence_bps, last_block)
VALUES ($1,$2,$3,$4)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  max_confidence_bps = EXCLUDED.max_confidence_bps, last_block = EXCLUDED.last_block`,
		log.ChainId, asset, num(log.Args, "maxConfidenceBps"), log.BlockNumber)
}

// handleOraclePublish records the adapter's price refresh. It does not overwrite
// `oracle` — log.Address here is the adapter, not the ClearOracle. `publishTime`
// is Pyth's own timestamp for the price (when the feed published it, which is
// older than the block that pushed it on-chain), kept alongside last_refresh so
// staleness can be judged against the source rather than against inclusion.
func handleOraclePublish(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	asset := normAddr(a["asset"])
	if asset == "" {
		return nil
	}
	return exec(tx, `INSERT INTO clear_oracle_prices (chain_id, asset, price, publish_time, last_refresh, last_block)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (chain_id, asset) DO UPDATE SET
  price = EXCLUDED.price, publish_time = EXCLUDED.publish_time,
  last_refresh = EXCLUDED.last_refresh, last_block = EXCLUDED.last_block`,
		log.ChainId, asset, num(a, "price"), nullNum(a, "publishTime"), log.BlockTimestamp, log.BlockNumber)
}

// --- reserve governance settings ---
//
// Every set* function on a reserve emits its own event (see RESERVE-SETTINGS.md in
// the contracts repo). They all fold into one row per reserve in
// clear_reserve_settings, each event patching only the column(s) it carries, so the
// row is created or updated in any order and always holds the latest value of each
// parameter. Parameters fixed at initialize (targetBaseLpBps, the asset set) are not
// emitted as settings events — the meta legs' target weights come through
// AssetAdded instead (clear_reserve_assets.weight).

// handleReserveSettings upserts the reserve's settings row. colVals is a flat list
// of column/value pairs (column names are code constants, never event data).
func handleReserveSettings(tx *sql.Tx, log exporter.LogEvent, k contractKind, colVals ...string) error {
	reserve := normAddr(log.Address)
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	return upsertPatch(tx, log, "clear_reserve_settings",
		[]string{"chain_id", "reserve", "kind"}, []any{log.ChainId, reserve, k.reserveType()}, colVals...)
}

// upsertPatch inserts or patches one row of a "fold the setters" table: keyCols/
// keyArgs identify the row (the first two keys form the conflict target, any further
// ones are written on insert only), colVals is a flat column/value list. Only the
// event's own columns and last_block are refreshed on conflict, so the row can be
// created or updated in any order. Column names are code constants, never event data.
func upsertPatch(tx *sql.Tx, log exporter.LogEvent, table string, keyCols []string, keyArgs []any, colVals ...string) error {
	if len(colVals) == 0 || len(colVals)%2 != 0 {
		return fmt.Errorf("%s %s: malformed column/value list", table, log.EventName)
	}
	cols := append([]string{}, keyCols...)
	args := append([]any{}, keyArgs...)
	for i := 0; i < len(colVals); i += 2 {
		cols = append(cols, colVals[i])
		args = append(args, colVals[i+1])
	}
	cols = append(cols, "last_block")
	args = append(args, log.BlockNumber)

	ph := make([]string, len(cols))
	for i := range cols {
		ph[i] = fmt.Sprintf("$%d", i+1)
	}
	sets := make([]string, 0, len(cols)-len(keyCols))
	for _, c := range cols[len(keyCols):] {
		sets = append(sets, c+" = EXCLUDED."+c)
	}
	return exec(tx, fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)
ON CONFLICT (%s) DO UPDATE SET %s`,
		table, strings.Join(cols, ", "), strings.Join(ph, ", "),
		strings.Join(keyCols[:2], ", "), strings.Join(sets, ", ")), args...)
}

// --- IOU treasury fees ---

// handleIouTreasuryFee accumulates the treasury's cut of an IOU mint. The paired
// Transfer events already move supply and balances; ClearIOUMinted is the only
// place the fee split (user amount vs treasuryFee) is visible, so it is summed
// per IOU token.
func handleIouTreasuryFee(tx *sql.Tx, log exporter.LogEvent) error {
	token := normAddr(log.Address)
	if err := ensureIou(tx, log.ChainId, token, log.BlockNumber); err != nil {
		return err
	}
	fee := num(log.Args, "treasuryFee")
	if fee == "0" {
		return nil
	}
	return exec(tx, `UPDATE clear_iou_tokens SET treasury_fees = treasury_fees + $3, last_block = $4
WHERE chain_id = $1 AND address = $2`, log.ChainId, token, fee, log.BlockNumber)
}

// --- reserve factory (ClearReserveFactory) ---

// reserveKindFromType decodes the NewClearReserve `reserveType` enum
// (0 = BASE_RESERVE, 1 = META_RESERVE), tolerating both the numeric form evmi
// emits for a uint8 enum and the symbolic spellings.
func reserveKindFromType(s string) contractKind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "0", "base_reserve", "basereserve", "base":
		return baseReserveKind
	case "1", "meta_reserve", "metareserve", "meta":
		return metaReserveKind
	}
	return unknownKind
}

// handleNewClearReserve records a reserve at its creation and registers it in the
// contract registry with the kind the factory announced — so the reserve is routed
// correctly from its very first event without being listed in pluginConfig.
// (The reserve's logs still have to be delivered: evmi needs a pipeline source for
// that address, since one FACTORY source can only spawn children of a single ABI
// and the factory deploys two different ones.)
func (e *clearExporter) handleNewClearReserve(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	reserve := normAddr(a["reserve"])
	if reserve == "" || isZeroAddr(reserve) {
		return nil
	}
	k := reserveKindFromType(a["reserveType"])
	if k == unknownKind {
		return fmt.Errorf("NewClearReserve %s: unrecognized reserveType %q", log.Id, a["reserveType"])
	}
	if err := ensureReserve(tx, log.ChainId, reserve, k.reserveType(), log.BlockNumber); err != nil {
		return err
	}
	// `tokens` is an address[]; jsonArrayArg normalizes whichever rendering the
	// server used into a JSON array for the JSONB column, lowercased to match every
	// other stored address.
	tokens, err := jsonArrayArg(a, "tokens", true)
	if err != nil {
		return err
	}
	// The reserve's LP token is the reserve itself, and the factory names it here;
	// its underlying token set enters the schema at the same time.
	if err := e.ensureToken(tx, log.ChainId, reserve, log.BlockNumber,
		tokenMeta{name: a["name"], symbol: a["symbol"]}); err != nil {
		return err
	}
	reserveTokens, err := splitArrayArg(a["tokens"])
	if err != nil {
		return fmt.Errorf("NewClearReserve %s tokens: %w", log.Id, err)
	}
	if err := e.ensureTokens(tx, log.ChainId, reserveTokens, log.BlockNumber); err != nil {
		return err
	}
	if err := exec(tx, `UPDATE clear_reserves
SET name = $3, symbol = $4, implementation = $5, reserve_index = $6, tokens = $7, factory = $8
WHERE chain_id = $1 AND address = $2`,
		log.ChainId, reserve, nullEmpty(a["name"]), nullEmpty(a["symbol"]),
		nullEmpty(normAddr(a["implementation"])), nullNum(a, "index"), tokens,
		normAddr(log.Address)); err != nil {
		return err
	}
	return e.trackContract(tx, log.ChainId, reserve, k, log.BlockNumber)
}

// handleFactoryConfig patches one column of the factory's protocol-config row
// (the factory IS the IClearFactory every reserve points at).
func handleFactoryConfig(tx *sql.Tx, log exporter.LogEvent, col, value string) error {
	if value == "" {
		return nil
	}
	return exec(tx, fmt.Sprintf(`INSERT INTO clear_protocol_config (chain_id, factory, %s, last_block)
VALUES ($1, $2, $3, $4)
ON CONFLICT (chain_id, factory) DO UPDATE SET %s = EXCLUDED.%s, last_block = EXCLUDED.last_block`,
		col, col, col), log.ChainId, normAddr(log.Address), value, log.BlockNumber)
}

// handleFactoryImplementation records an implementation upgrade (address + the
// version the factory bumped it to). Affects future deployments only.
func handleFactoryImplementation(tx *sql.Tx, log exporter.LogEvent, implCol, versionCol string) error {
	impl := normAddr(log.Args["implementation"])
	if impl == "" || isZeroAddr(impl) {
		return nil
	}
	return exec(tx, fmt.Sprintf(`INSERT INTO clear_protocol_config (chain_id, factory, %s, %s, last_block)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (chain_id, factory) DO UPDATE SET
  %s = EXCLUDED.%s, %s = EXCLUDED.%s, last_block = EXCLUDED.last_block`,
		implCol, versionCol, implCol, implCol, versionCol, versionCol),
		log.ChainId, normAddr(log.Address), impl, nullNum(log.Args, "version"), log.BlockNumber)
}

// --- curve pool deployer (ClearCurvePoolDeployer) ---

// handleCurveDeployerConfig folds the ClearCurvePoolDeployer's setters
// (FactoryUpdated, PoolParamsUpdated) into its clear_curve_deployer_config row.
func handleCurveDeployerConfig(tx *sql.Tx, log exporter.LogEvent, colVals ...string) error {
	return upsertPatch(tx, log, "clear_curve_deployer_config",
		[]string{"chain_id", "deployer"}, []any{log.ChainId, normAddr(log.Address)}, colVals...)
}

// handlePoolDeployed records a Curve pool at its creation, links it back to the
// reserve it was deployed for, and registers it as a tracked curve pool so its own
// events route to dispatchCurve. `coin` is the zero address on the reserve's plain
// base pool (there `pool == basePool`); on a metapool it is the coin paired against
// the base pool — an asset's IOU, or a meta reserve's native token / native IOU.
func (e *clearExporter) handlePoolDeployed(tx *sql.Tx, log exporter.LogEvent) error {
	a := log.Args
	pool := normAddr(a["pool"])
	if pool == "" || isZeroAddr(pool) {
		return nil
	}
	if err := ensureCurve(tx, log.ChainId, pool, log.BlockNumber); err != nil {
		return err
	}
	coin := normAddr(a["coin"])
	isBase := coin == "" || isZeroAddr(coin)
	if isBase {
		coin = ""
	}
	if err := exec(tx, `UPDATE clear_curve_pools
SET reserve = $3, base_pool = $4, coin = $5, is_base_pool = $6, deployer = $7
WHERE chain_id = $1 AND address = $2`,
		log.ChainId, pool, nullEmpty(normAddr(a["reserve"])), nullEmpty(normAddr(a["basePool"])),
		nullEmpty(coin), isBase, normAddr(log.Address)); err != nil {
		return err
	}
	// The pool's LP token IS the pool, and `coin` is the asset the metapool pairs.
	if err := e.ensureTokens(tx, log.ChainId, []string{pool, coin}, log.BlockNumber); err != nil {
		return err
	}
	return e.trackContract(tx, log.ChainId, pool, curveKind, log.BlockNumber)
}

// --- curve stableswap-ng factory (CurveStableSwapFactoryNG) ---

// handleCurvePoolDeployed records a pool the Curve factory just created. Neither
// PlainPoolDeployed nor MetaPoolDeployed names the new pool, so its address is
// resolved from the deployment transaction over the chain's own RPC endpoint
// (resolveDeployedPool), the metadata that never reaches a log is read back with
// a handful of getters (fetchCurvePool), and the pool is registered with EVMI as
// a child log source of the factory — which is what makes its own events (swaps,
// liquidity, LP transfers) start being delivered to dispatchCurve.
//
// It writes only its own columns: a pool built by the ClearCurvePoolDeployer gets
// PoolDeployed in the same transaction, and the reserve linkage that event carries
// must survive whichever of the two lands second.
//
// Without an RPC endpoint (no host API and no rpcUrl in the config) the plugin
// degrades to a warning: the event is still consumed, the pool simply is not
// picked up — the pre-host-API behaviour, where pools were declared by hand.
func (e *clearExporter) handleCurvePoolDeployed(tx *sql.Tx, log exporter.LogEvent, meta bool) error {
	a := log.Args
	factory := normAddr(log.Address)

	if e.rpc == nil {
		warnf("[%s] %s %s: no rpc endpoint (host api unavailable and rpcUrl unset), pool not indexed", e.name, log.EventName, log.Id)
		return nil
	}

	// A transport error is worth retrying, so it fails the event (the tx rolls
	// back, the processed-events claim with it, and EVMI redelivers from this
	// block). A receipt that simply holds no candidate is not: warn and move on.
	pool, err := resolveDeployedPool(e.rpc, factory, log.TransactionHash, log.LogIndex)
	if err != nil {
		return fmt.Errorf("resolve deployed pool from tx %s: %w", log.TransactionHash, err)
	}
	if pool == "" {
		warnf("[%s] %s %s: no pool constructor log in tx %s, pool not indexed", e.name, log.EventName, log.Id, log.TransactionHash)
		return nil
	}

	info := fetchCurvePool(e.rpc, factory, pool)
	coins := info.coins
	if len(coins) == 0 {
		if coins, err = eventCoins(a, meta); err != nil {
			return fmt.Errorf("%s coins: %w", log.EventName, err)
		}
	}
	coinsJSON, err := jsonStrings(coins)
	if err != nil {
		return err
	}

	isMeta := meta
	if info.isMeta.Valid {
		isMeta = info.isMeta.Bool
	}
	var nCoins sql.NullInt64
	if len(coins) > 0 {
		nCoins = sql.NullInt64{Int64: int64(len(coins)), Valid: true}
	}
	// The amplification coefficient is spelled `A` in the Vyper event; accept the
	// lowercase spelling too in case a hand-written ABI normalizes it.
	amp := nullNum(a, "A")
	if !amp.Valid {
		amp = nullNum(a, "a")
	}

	if err := ensureCurve(tx, log.ChainId, pool, log.BlockNumber); err != nil {
		return err
	}
	if err := exec(tx, `UPDATE clear_curve_pools SET
  curve_factory  = $3,
  is_meta        = $4,
  amplification  = $5,
  fee            = $6,
  name           = COALESCE(NULLIF($7::text, ''), name),
  symbol         = COALESCE(NULLIF($8::text, ''), symbol),
  decimals       = COALESCE($9::smallint, decimals),
  implementation = COALESCE(NULLIF($10::text, ''), implementation),
  coins          = COALESCE($11::jsonb, coins),
  n_coins        = COALESCE($12::smallint, n_coins),
  deployer       = COALESCE(deployer, NULLIF($13::text, '')),
  base_pool      = COALESCE(base_pool, NULLIF($14::text, '')),
  coin           = COALESCE(coin, NULLIF($15::text, ''))
WHERE chain_id = $1 AND address = $2`,
		log.ChainId, pool, factory, isMeta,
		amp, nullNum(a, "fee"),
		info.name, info.symbol, info.decimals, info.implementation,
		coinsJSON, nCoins,
		normAddr(a["deployer"]), normAddr(a["base_pool"]), normAddr(a["coin"])); err != nil {
		return err
	}

	// The pool's LP token IS the pool, and its metadata was just read back, so
	// this costs no extra RPC. The coins it pairs enter the schema here too.
	if err := e.ensureToken(tx, log.ChainId, pool, log.BlockNumber,
		tokenMeta{name: info.name, symbol: info.symbol, decimals: info.decimals}); err != nil {
		return err
	}
	if err := e.ensureTokens(tx, log.ChainId, coins, log.BlockNumber); err != nil {
		return err
	}

	// The coin list is fixed at deployment, so the upsert is only there to make a
	// redelivery a no-op.
	for i, coin := range coins {
		if err := exec(tx, `INSERT INTO clear_curve_pool_coins (chain_id, pool, position, coin, decimals)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (chain_id, pool, position) DO UPDATE
SET coin = EXCLUDED.coin, decimals = COALESCE(EXCLUDED.decimals, clear_curve_pool_coins.decimals)`,
			log.ChainId, pool, i, coin, coinDecimals(info.coinDecimals, i)); err != nil {
			return err
		}
	}

	if err := e.trackContract(tx, log.ChainId, pool, curveKind, log.BlockNumber); err != nil {
		return err
	}
	return e.registerCurvePoolSource(log, pool)
}
