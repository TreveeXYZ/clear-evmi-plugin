package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"testing"

	exporter "github.com/evmi-cloud/go-evm-indexer/pkg/exporter"
)

// A swap sent through a router, as its logs reach the plugin: the reserve's own
// events name the router, and the transfers that touch the router are the only
// record of who paid and who received. Same gate and same scratch database as
// TestReplayProtocol.
func TestTransfersAndSigner(t *testing.T) {
	dsn := os.Getenv("CLEAR_DEFI_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set CLEAR_DEFI_POSTGRES_DSN to run the clear-defi integration test")
	}
	raw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, tbl := range allTables {
		if _, err := raw.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
			t.Fatalf("drop %s: %v", tbl, err)
		}
	}
	raw.Close()

	const (
		R = "ClearBaseReserve"
		// The ABI the sources watching the routers decode with: it names no contract.
		XFER    = "ERC20Transfer"
		router  = "0x000000000000000000000000000000000r0u7e20"
		signer  = "0x0000000000000000000000000000000000519ne2"
		lateIou = "0x00000000000000000000000000000000la7ei0u0"
	)

	e := &clearExporter{}
	cfg, _ := json.Marshal(pluginConfig{
		Dsn: dsn,
		Contracts: []contractConfig{
			{Address: reserve, Kind: "base_reserve"},
		},
	})
	if err := e.Init(exporter.Context{ExporterName: "clear-defi-test", PipelineId: 1, ChainId: 1, Config: cfg}); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer e.Close()
	db := e.db

	// Every log of a transaction carries the account that signed it.
	signed := func(l exporter.LogEvent) exporter.LogEvent {
		l.TransactionFrom = "0x0000000000000000000000000000000000519NE2" // checksummed on the wire
		l.TransactionHash = txHashOf(l.BlockNumber, 0)
		return l
	}

	logs := []exporter.LogEvent{
		mkLog(200, 0, R, reserve, "AssetAdded", map[string]string{"asset": usdc, "decimals": "6", "iou": iou1}),
		mkLog(200, 1, R, reserve, "AssetAdded", map[string]string{"asset": usdt, "decimals": "6", "iou": iou2}),
		// A balanced deposit made directly: the per-asset amounts are kept on the row.
		signed(mkLog(201, 0, R, reserve, "Transfer", map[string]string{"from": zeroAddr, "to": alice, "value": "2000"})),
		signed(mkLog(201, 1, R, reserve, "Deposit", map[string]string{"caller": alice, "receiver": alice, "lpMinted": "2000", "amounts": "[1500 500]"})),

		// Alice swaps 100 usdc for usdt through the router, signed by another account.
		signed(mkLog(202, 0, XFER, usdc, "Transfer", map[string]string{"from": alice, "to": router, "value": "100"})),
		signed(mkLog(202, 1, XFER, usdc, "Transfer", map[string]string{"from": router, "to": reserve, "value": "100"})),
		signed(mkLog(202, 2, XFER, usdt, "Transfer", map[string]string{"from": reserve, "to": router, "value": "97"})),
		signed(mkLog(202, 3, "ClearIOU", iou1, "Transfer", map[string]string{"from": zeroAddr, "to": router, "value": "2"})),
		signed(mkLog(202, 4, R, reserve, "Swap", map[string]string{
			"trader": router, "tokenIn": usdc, "tokenOut": usdt, "recipient": router,
			"amountIn": "100", "amountOut": "97", "iouTotal": "3", "traderIOU": "2", "treasuryIOU": "1", "lpIOU": "0"})),
		signed(mkLog(202, 5, XFER, usdt, "Transfer", map[string]string{"from": router, "to": alice, "value": "97"})),
		signed(mkLog(202, 6, "ClearIOU", iou1, "Transfer", map[string]string{"from": router, "to": alice, "value": "2"})),

		// A reserve share changes hands: kept as a transfer AND applied to the share
		// balances, once each.
		mkLog(204, 0, R, reserve, "Transfer", map[string]string{"from": alice, "to": bob, "value": "40"}),
		// A transfer of nothing (a Curve pool's constructor emits one) is not kept.
		mkLog(204, 1, XFER, usdc, "Transfer", map[string]string{"from": zeroAddr, "to": bob, "value": "0"}),

		// A token first seen through a router transfer, under the ABI that names
		// nothing, must still be recognized when its own source delivers a log.
		mkLog(205, 0, XFER, lateIou, "Transfer", map[string]string{"from": router, "to": bob, "value": "7"}),
		mkLog(205, 1, "ClearIOU", lateIou, "Transfer", map[string]string{"from": zeroAddr, "to": carol, "value": "11"}),
	}
	for _, l := range logs {
		if err := e.NewLogEvent(l); err != nil {
			t.Fatalf("log %s %s: %v", l.Id, l.EventName, err)
		}
	}
	// Redelivery changes nothing.
	for _, l := range logs {
		if err := e.NewLogEvent(l); err != nil {
			t.Fatalf("redelivered log %s: %v", l.Id, err)
		}
	}

	// Every block the plugin was handed a log from is dated, once, with the
	// header's time.
	if n := count(t, db, `SELECT count(*) FROM clear_blocks`); n != 5 {
		t.Errorf("clear_blocks: %d rows, want 5 (200, 201, 202, 204, 205)", n)
	}
	if n := count(t, db, `SELECT count(*) FROM clear_blocks WHERE chain_id = 1 AND block_number = 202 AND block_timestamp = $1`, int64(blockTs(202))); n != 1 {
		t.Errorf("block 202 not dated with its header time")
	}

	// Every transfer delivered, once: 1 share mint, 6 of the routed swap, 1 share
	// transfer, 2 of the late IOU.
	if n := count(t, db, `SELECT count(*) FROM clear_token_transfers`); n != 10 {
		t.Errorf("transfers: got %d, want 10", n)
	}
	eq(t, db, "what alice paid", `SELECT count(*) FROM clear_token_transfers
		WHERE token=$1 AND from_address=$2 AND to_address=$3 AND amount=100 AND tx_from=$4 AND tx_hash=$5 AND block_timestamp=$6`,
		normAddr(usdc), normAddr(alice), normAddr(router), normAddr(signer), txHashOf(202, 0), int64(blockTs(202)))
	eq(t, db, "what alice received", `SELECT count(*) FROM clear_token_transfers
		WHERE token=$1 AND from_address=$2 AND to_address=$3 AND amount=97`, normAddr(usdt), normAddr(router), normAddr(alice))
	eq(t, db, "the IOU alice kept", `SELECT count(*) FROM clear_token_transfers
		WHERE token=$1 AND from_address=$2 AND to_address=$3 AND amount=2`, normAddr(iou1), normAddr(router), normAddr(alice))
	eq(t, db, "a hop's own movement is kept too", `SELECT count(*) FROM clear_token_transfers
		WHERE token=$1 AND from_address=$2 AND to_address=$3`, normAddr(usdt), normAddr(reserve), normAddr(router))

	// The reserve's own rows name the router and carry the signer.
	eq(t, db, "swap signer", `SELECT count(*) FROM clear_reserve_swaps WHERE trader=$1 AND recipient=$1 AND tx_from=$2`,
		normAddr(router), normAddr(signer))
	eq(t, db, "deposit signer and amounts", `SELECT count(*) FROM clear_reserve_activity
		WHERE action='deposit' AND caller=$1 AND tx_from=$2
		  AND amounts = jsonb_build_array(
		        jsonb_build_object('asset', $3::text, 'amount', '1500'),
		        jsonb_build_object('asset', $4::text, 'amount', '500'))`,
		normAddr(alice), normAddr(signer), normAddr(usdc), normAddr(usdt))
	eq(t, db, "a log with no signer leaves the column empty", `SELECT count(*) FROM clear_token_transfers WHERE block_number=204 AND tx_from IS NULL`)

	// A tracked token's transfer still moves its balances, once.
	eq(t, db, "alice shares", `SELECT count(*) FROM clear_reserve_lp_balances WHERE reserve=$1 AND holder=$2 AND balance=1960`, normAddr(reserve), normAddr(alice))
	eq(t, db, "bob shares", `SELECT count(*) FROM clear_reserve_lp_balances WHERE reserve=$1 AND holder=$2 AND balance=40`, normAddr(reserve), normAddr(bob))
	// The IOU minted to the router and passed on ends up with alice.
	eq(t, db, "alice IOU", `SELECT count(*) FROM clear_iou_balances WHERE token=$1 AND holder=$2 AND balance=2`, normAddr(iou1), normAddr(alice))

	// Seen first through a router transfer, then classified by its own log.
	eq(t, db, "late IOU tracked", `SELECT count(*) FROM clear_contracts WHERE address=$1 AND kind='iou'`, normAddr(lateIou))
	eq(t, db, "late IOU supply", `SELECT count(*) FROM clear_iou_tokens WHERE address=$1 AND total_supply=11`, normAddr(lateIou))

	// A deposit through the router mints the share to the router, so that mint
	// comes through the source watching the router, on its own cursor: here it
	// lands after the deposit and after a later block of the reserve. The day's
	// row must still end on the supply as it stands.
	late := []exporter.LogEvent{
		mkLog(206, 1, R, reserve, "SingleAssetDeposit", map[string]string{
			"caller": router, "receiver": router, "asset": usdc, "amountIn": "100", "fee": "0", "lpMinted": "90"}),
		mkLog(207, 0, R, reserve, "Swap", map[string]string{
			"trader": bob, "tokenIn": usdc, "tokenOut": usdt, "recipient": bob,
			"amountIn": "10", "amountOut": "10", "iouTotal": "0", "traderIOU": "0", "treasuryIOU": "0", "lpIOU": "0"}),
		mkLog(206, 0, XFER, reserve, "Transfer", map[string]string{"from": zeroAddr, "to": router, "value": "90"}),
	}
	late = append(late, mkLog(208, 0, R, reserve, "Rebalanced", map[string]string{
		"caller": bob, "tokenIn": usdt, "tokenOut": usdc, "recipient": bob, "amountIn": "5", "amountOut": "5"}))
	for _, l := range late {
		if err := e.NewLogEvent(l); err != nil {
			t.Fatalf("log %s %s: %v", l.Id, l.EventName, err)
		}
	}
	eq(t, db, "a rebalance names its output token", `SELECT count(*) FROM clear_reserve_activity
		WHERE action='rebalance' AND asset=$1 AND asset2=$2 AND amount=5 AND amount2=5`, normAddr(usdt), normAddr(usdc))
	eq(t, db, "share supply", `SELECT count(*) FROM clear_reserves WHERE address=$1 AND lp_supply=2090`, normAddr(reserve))
	eq(t, db, "the day's row carries the supply and keeps its block", `SELECT count(*) FROM clear_reserve_value_history
		WHERE reserve=$1 AND block_number=208 AND total_supply=2090`, normAddr(reserve))
	if n := count(t, db, `SELECT count(*) FROM clear_reserve_value_history WHERE reserve=$1`, normAddr(reserve)); n != 1 {
		t.Errorf("value history rows: got %d, want 1 (one day)", n)
	}
}
