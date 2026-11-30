// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

import (
	"strings"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	drivers "github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	pty "github.com/33cn/plugin/plugin/dapp/trade/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newTradeFixCfg() *types.Chain33Config {
	return types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "Title=\"local\"", "Title=\"chain33\"", 1))
}

func newTradeFixDriver(cfg *types.Chain33Config, height int64, stateDB dbm.KV, localDB dbm.KVDB) drivers.Driver {
	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig", mock.Anything).Return(cfg, nil)
	driver := newTrade()
	driver.SetAPI(api)
	driver.SetEnv(height, 1539918074, 1539918074)
	driver.SetStateDB(stateDB)
	driver.SetLocalDB(localDB)
	return driver
}

func applyTradeFixReceipt(stateDB dbm.KV, receipt *types.Receipt) {
	for _, kv := range receipt.KV {
		stateDB.Set(kv.Key, kv.Value)
	}
}

func saveTradeFixExecAccount(t *testing.T, cfg *types.Chain33Config, kvdb dbm.KV, exec, symbol, addr string, balance int64) *account.DB {
	var acc *account.DB
	if exec == "coins" {
		acc = account.NewCoinsAccount(cfg)
		acc.SetDB(kvdb)
	} else {
		var err error
		acc, err = account.NewAccountDB(cfg, exec, symbol, kvdb)
		require.Nil(t, err)
	}
	acc.SaveExecAccount(address.ExecAddress("trade"), &types.Account{Balance: balance, Addr: addr})
	return acc
}

// sell order frozen amount TotalBoardlot*AmountPerBoardlot int64 overflow must be rejected after ForkTradeFixOverflow
func TestTradeFixSellOverflow(t *testing.T) {
	cfg := newTradeFixCfg()
	height := int64(10)
	execAddr := address.ExecAddress("trade")
	total := int64(10000000000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	accToken := saveTradeFixExecAccount(t, cfg, kvdb, "token", "TEST", string(Nodes[0]), total)
	driver := newTradeFixDriver(cfg, height, kvdb, kvdb)

	// nominal total (2^32+1)*2^32 overflows int64 and wraps to 2^32
	sell := &pty.TradeSellTx{
		TokenSymbol:       "TEST",
		AssetExec:         "token",
		AmountPerBoardlot: 1 << 32,
		TotalBoardlot:     (1 << 32) + 1,
		MinBoardlot:       0,
		PricePerBoardlot:  2,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	assert.Equal(t, types.ErrInvalidParam, err, "overflow sell order must be rejected after fork")

	acc := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total, acc.Balance)
	assert.Equal(t, int64(0), acc.Frozen)

	// normal sell order is not affected
	sell = &pty.TradeSellTx{
		TokenSymbol:       "TEST",
		AssetExec:         "token",
		AmountPerBoardlot: 100,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  2,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err = pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	receipt, err := driver.Exec(tx, 0)
	require.Nil(t, err, "normal sell order must succeed after fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc = accToken.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total-100*100, acc.Balance)
	assert.Equal(t, int64(100*100), acc.Frozen)
}

// buy limit order frozen amount PricePerBoardlot*TotalBoardlot int64 overflow must be rejected after ForkTradeFixOverflow
func TestTradeFixBuyLimitOverflow(t *testing.T) {
	cfg := newTradeFixCfg()
	height := int64(10)
	execAddr := address.ExecAddress("trade")
	total := int64(10000000000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	accBty := saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[0]), total)
	driver := newTradeFixDriver(cfg, height, kvdb, kvdb)

	// nominal cost 2^32*(2^32+1) overflows int64 and wraps to 2^32
	buy := &pty.TradeBuyLimitTx{
		TokenSymbol:       "TEST",
		AssetExec:         "paracross", // skip token exist check
		AmountPerBoardlot: 2,
		TotalBoardlot:     (1 << 32) + 1,
		MinBoardlot:       0,
		PricePerBoardlot:  1 << 32,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeBuyLimitTx(cfg, buy)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	assert.Equal(t, types.ErrInvalidParam, err, "overflow buy limit order must be rejected after fork")

	acc := accBty.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total, acc.Balance)
	assert.Equal(t, int64(0), acc.Frozen)

	// normal buy limit order is not affected
	buy = &pty.TradeBuyLimitTx{
		TokenSymbol:       "TEST",
		AssetExec:         "paracross",
		AmountPerBoardlot: 2,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  100,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err = pty.CreateRawTradeBuyLimitTx(cfg, buy)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	receipt, err := driver.Exec(tx, 0)
	require.Nil(t, err, "normal buy limit order must succeed after fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc = accBty.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total-100*100, acc.Balance)
	assert.Equal(t, int64(100*100), acc.Frozen)
}

// checkPrice/notSameAsset were wrongly called with PriceExec as the symbol argument,
// after ForkTradeFixOverflow PriceSymbol must be validated instead
func TestTradeFixPriceSymbolArg(t *testing.T) {
	cfg := newTradeFixCfg()
	height := int64(10)
	total := int64(10000000000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[0]), total)
	driver := newTradeFixDriver(cfg, height, kvdb, kvdb)

	// same asset order: sell bty priced in bty, must be rejected by notSameAsset
	sell := &pty.TradeSellTx{
		TokenSymbol:       "bty",
		AssetExec:         "coins",
		AmountPerBoardlot: 100,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  1,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	assert.Equal(t, pty.ErrAssetAndPriceSame, err, "same asset sell order must be rejected after fork")

	// price exec set but price symbol missing, must be rejected by checkPrice
	sell = &pty.TradeSellTx{
		TokenSymbol:       "bty",
		AssetExec:         "coins",
		AmountPerBoardlot: 100,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  1,
		PriceExec:         "coins",
		PriceSymbol:       "",
	}
	tx, err = pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	assert.Equal(t, types.ErrInvalidParam, err, "order with empty price symbol must be rejected after fork")

	// same asset buy limit order must be rejected as well
	buy := &pty.TradeBuyLimitTx{
		TokenSymbol:       "bty",
		AssetExec:         "coins",
		AmountPerBoardlot: 2,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  100,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err = pty.CreateRawTradeBuyLimitTx(cfg, buy)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	assert.Equal(t, pty.ErrAssetAndPriceSame, err, "same asset buy limit order must be rejected after fork")
}

// before ForkTradeFixOverflow the old vulnerable behavior must be kept for consensus
func TestTradeFixPreForkBehavior(t *testing.T) {
	cfg := newTradeFixCfg()
	cfg.SetDappFork(pty.TradeX, pty.ForkTradeFixOverflowX, int64(100))
	height := int64(99)
	execAddr := address.ExecAddress("trade")
	total := int64(10000000000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	accToken := saveTradeFixExecAccount(t, cfg, kvdb, "token", "TEST", string(Nodes[0]), total)
	saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[0]), total)
	driver := newTradeFixDriver(cfg, height, kvdb, kvdb)

	// overflow sell order is accepted before the fork, frozen amount wraps to 2^32
	sell := &pty.TradeSellTx{
		TokenSymbol:       "TEST",
		AssetExec:         "token",
		AmountPerBoardlot: 1 << 32,
		TotalBoardlot:     (1 << 32) + 1,
		MinBoardlot:       0,
		PricePerBoardlot:  2,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	receipt, err := driver.Exec(tx, 0)
	require.Nil(t, err, "overflow sell order keeps old behavior before fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, int64(1<<32), acc.Frozen, "frozen amount wraps to 2^32 before fork")

	// same asset order is accepted before the fork
	sell = &pty.TradeSellTx{
		TokenSymbol:       "bty",
		AssetExec:         "coins",
		AmountPerBoardlot: 100,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  1,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err = pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	_, err = driver.Exec(tx, 0)
	require.Nil(t, err, "same asset sell order keeps old behavior before fork")
}

// normal sell/buy/revoke flow must not be affected by ForkTradeFixOverflow
func TestTradeFixNormalFlow(t *testing.T) {
	cfg := newTradeFixCfg()
	height := int64(10)
	execAddr := address.ExecAddress("trade")
	total := int64(100000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	accToken := saveTradeFixExecAccount(t, cfg, kvdb, "token", "TEST", string(Nodes[0]), total)
	accBty := saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[1]), total)
	driver := newTradeFixDriver(cfg, height, kvdb, kvdb)

	sell := &pty.TradeSellTx{
		TokenSymbol:       "TEST",
		AssetExec:         "token",
		AmountPerBoardlot: 100,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  2,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeSellTx(cfg, sell)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	receipt, err := driver.Exec(tx, 0)
	require.Nil(t, err)
	applyTradeFixReceipt(kvdb, receipt)

	var sellOrder pty.SellOrder
	require.Nil(t, types.Decode(receipt.KV[len(receipt.KV)-1].Value, &sellOrder))
	sellID := sellOrder.SellID[len("mavl-trade-sell-"):]

	// buy 5 boardlots
	buy := &pty.TradeBuyTx{SellID: sellID, BoardlotCnt: 5}
	tx, err = pty.CreateRawTradeBuyTx(cfg, buy)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyB)
	require.Nil(t, err)
	receipt, err = driver.Exec(tx, 0)
	require.Nil(t, err, "buy must succeed after fork")
	applyTradeFixReceipt(kvdb, receipt)

	require.Nil(t, types.Decode(receipt.KV[len(receipt.KV)-1].Value, &sellOrder))
	assert.Equal(t, int64(5), sellOrder.SoldBoardlot)

	// revoke the remaining order
	revoke := &pty.TradeRevokeTx{SellID: sellID}
	tx, err = pty.CreateRawTradeRevokeTx(cfg, revoke)
	require.Nil(t, err)
	tx, err = signTx(tx, PrivKeyA)
	require.Nil(t, err)
	receipt, err = driver.Exec(tx, 0)
	require.Nil(t, err, "revoke must succeed after fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total-5*100, acc.Balance)
	assert.Equal(t, int64(0), acc.Frozen)
	assert.Equal(t, total-5*2, accBty.LoadExecAccount(string(Nodes[1]), execAddr).Balance)
}

func execTradeFixTx(t *testing.T, driver drivers.Driver, tx *types.Transaction, privKey string) (*types.Receipt, error) {
	t.Helper()
	signed, err := signTx(tx, privKey)
	require.Nil(t, err)
	return driver.Exec(signed, 0)
}

// tradeBuy must reject a fill whose payment or token amount product overflows,
// even when the malformed sell order was created before ForkTradeFixOverflow.
func TestTradeBuyOverflowOfPreForkSellOrder(t *testing.T) {
	cases := []struct {
		name   string
		amount int64
		price  int64
	}{
		{"amountPerBoardlot", 1 << 32, 2},
		{"pricePerBoardlot", 2, 1 << 32},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTradeFixCfg()
			cfg.SetDappFork(pty.TradeX, pty.ForkTradeFixOverflowX, int64(100))
			execAddr := address.ExecAddress("trade")
			total := int64(10000000000)
			boardlots := (int64(1) << 32) + 1

			_, ldb, kvdb := util.CreateTestDB()
			defer ldb.Close()

			accToken := saveTradeFixExecAccount(t, cfg, kvdb, "token", "TEST", string(Nodes[0]), total)
			accBty := saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[1]), total)

			preFork := newTradeFixDriver(cfg, 99, kvdb, kvdb)
			sell := &pty.TradeSellTx{
				TokenSymbol:       "TEST",
				AssetExec:         "token",
				AmountPerBoardlot: tc.amount,
				TotalBoardlot:     boardlots,
				MinBoardlot:       0,
				PricePerBoardlot:  tc.price,
				PriceExec:         "coins",
				PriceSymbol:       "bty",
			}
			tx, err := pty.CreateRawTradeSellTx(cfg, sell)
			require.Nil(t, err)
			receipt, err := execTradeFixTx(t, preFork, tx, PrivKeyA)
			require.Nil(t, err, "malformed sell order is accepted before the fork")
			applyTradeFixReceipt(kvdb, receipt)

			var sellOrder pty.SellOrder
			require.Nil(t, types.Decode(receipt.KV[len(receipt.KV)-1].Value, &sellOrder))

			sellerBefore := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
			buyerBefore := accBty.LoadExecAccount(string(Nodes[1]), execAddr)

			postFork := newTradeFixDriver(cfg, 100, kvdb, kvdb)
			buy := &pty.TradeBuyTx{
				SellID:      sellOrder.SellID[len("mavl-trade-sell-"):],
				BoardlotCnt: boardlots,
			}
			tx, err = pty.CreateRawTradeBuyTx(cfg, buy)
			require.Nil(t, err)
			_, err = execTradeFixTx(t, postFork, tx, PrivKeyB)
			assert.Equal(t, types.ErrInvalidParam, err, "overflowing fill must be rejected after the fork")

			sellerAfter := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
			buyerAfter := accBty.LoadExecAccount(string(Nodes[1]), execAddr)
			assert.Equal(t, sellerBefore.Balance, sellerAfter.Balance, "seller balance must not change")
			assert.Equal(t, sellerBefore.Frozen, sellerAfter.Frozen, "seller frozen must not change")
			assert.Equal(t, buyerBefore.Balance, buyerAfter.Balance, "buyer balance must not change")
			assert.Equal(t, buyerBefore.Frozen, buyerAfter.Frozen, "buyer frozen must not change")

			stored, err := getSellOrderFromID([]byte(sellOrder.SellID), kvdb)
			require.Nil(t, err)
			assert.Equal(t, int64(0), stored.SoldBoardlot, "rejected fill must not advance the order")
		})
	}
}

// tradeSellMarket must reject filling a buy order whose payment or token amount
// product overflows; the guard is the only protection for buy orders created
// before ForkTradeFixOverflow.
func TestTradeSellMarketOverflowForkGate(t *testing.T) {
	cases := []struct {
		name   string
		amount int64
		price  int64
	}{
		{"pricePerBoardlot", 1, 1 << 32},
		{"amountPerBoardlot", 1 << 32, 2},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTradeFixCfg()
			cfg.SetDappFork(pty.TradeX, pty.ForkTradeFixOverflowX, int64(100))
			execAddr := address.ExecAddress("trade")
			total := int64(10000000000)
			boardlots := (int64(1) << 32) + 1

			// setup creates the malformed buy order at pre-fork height 99.
			setup := func() (dbm.KVDB, *pty.BuyLimitOrder, *account.DB, *account.DB) {
				_, ldb, kvdb := util.CreateTestDB()
				t.Cleanup(func() { ldb.Close() })

				accBty := saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[1]), total)
				accToken := saveTradeFixExecAccount(t, cfg, kvdb, "paracross", "TEST", string(Nodes[0]), total)
				driver := newTradeFixDriver(cfg, 99, kvdb, kvdb)

				buy := &pty.TradeBuyLimitTx{
					TokenSymbol:       "TEST",
					AssetExec:         "paracross", // skip token exist check
					AmountPerBoardlot: tc.amount,
					TotalBoardlot:     boardlots,
					MinBoardlot:       0,
					PricePerBoardlot:  tc.price,
					PriceExec:         "coins",
					PriceSymbol:       "bty",
				}
				tx, err := pty.CreateRawTradeBuyLimitTx(cfg, buy)
				require.Nil(t, err)
				receipt, err := execTradeFixTx(t, driver, tx, PrivKeyB)
				require.Nil(t, err, "malformed buy limit order is accepted before the fork")
				applyTradeFixReceipt(kvdb, receipt)

				var buyOrder pty.BuyLimitOrder
				require.Nil(t, types.Decode(receipt.KV[len(receipt.KV)-1].Value, &buyOrder))
				return kvdb, &buyOrder, accBty, accToken
			}

			// before the fork the overflowing fill keeps the old behavior
			kvdb, buyOrder, _, _ := setup()
			preFork := newTradeFixDriver(cfg, 99, kvdb, kvdb)
			sellMarket := &pty.TradeSellMarketTx{
				BuyID:       buyOrder.BuyID[len("mavl-trade-buy-"):],
				BoardlotCnt: boardlots,
			}
			tx, err := pty.CreateRawTradeSellMarketTx(cfg, sellMarket)
			require.Nil(t, err)
			_, err = execTradeFixTx(t, preFork, tx, PrivKeyA)
			require.Nil(t, err, "overflowing fill keeps old behavior before the fork")

			// after the fork the same fill is rejected and leaves both sides untouched
			kvdb, buyOrder, accBty, accToken := setup()
			buyerBefore := accBty.LoadExecAccount(string(Nodes[1]), execAddr)
			sellerBefore := accToken.LoadExecAccount(string(Nodes[0]), execAddr)

			postFork := newTradeFixDriver(cfg, 100, kvdb, kvdb)
			sellMarket = &pty.TradeSellMarketTx{
				BuyID:       buyOrder.BuyID[len("mavl-trade-buy-"):],
				BoardlotCnt: boardlots,
			}
			tx, err = pty.CreateRawTradeSellMarketTx(cfg, sellMarket)
			require.Nil(t, err)
			_, err = execTradeFixTx(t, postFork, tx, PrivKeyA)
			assert.Equal(t, types.ErrInvalidParam, err, "overflowing fill must be rejected after the fork")

			buyerAfter := accBty.LoadExecAccount(string(Nodes[1]), execAddr)
			sellerAfter := accToken.LoadExecAccount(string(Nodes[0]), execAddr)
			assert.Equal(t, buyerBefore.Balance, buyerAfter.Balance, "buyer balance must not change")
			assert.Equal(t, buyerBefore.Frozen, buyerAfter.Frozen, "buyer frozen must not change")
			assert.Equal(t, sellerBefore.Balance, sellerAfter.Balance, "seller balance must not change")
			assert.Equal(t, sellerBefore.Frozen, sellerAfter.Frozen, "seller frozen must not change")

			stored, err := getBuyOrderFromID([]byte(buyOrder.BuyID), kvdb)
			require.Nil(t, err)
			assert.Equal(t, int64(0), stored.BoughtBoardlot, "rejected fill must not advance the order")
		})
	}
}

// tradeBuyLimit's overflow check and PriceSymbol validation are both gated:
// before the fork the old, permissive behavior must be preserved.
func TestTradeBuyLimitPreForkAccepted(t *testing.T) {
	cfg := newTradeFixCfg()
	cfg.SetDappFork(pty.TradeX, pty.ForkTradeFixOverflowX, int64(100))
	execAddr := address.ExecAddress("trade")
	total := int64(10000000000)

	_, ldb, kvdb := util.CreateTestDB()
	defer ldb.Close()

	accBty := saveTradeFixExecAccount(t, cfg, kvdb, "coins", "bty", string(Nodes[0]), total)
	driver := newTradeFixDriver(cfg, 99, kvdb, kvdb)

	// overflowing PricePerBoardlot*TotalBoardlot is accepted before the fork
	buy := &pty.TradeBuyLimitTx{
		TokenSymbol:       "TEST",
		AssetExec:         "paracross", // skip token exist check
		AmountPerBoardlot: 2,
		TotalBoardlot:     (1 << 32) + 1,
		MinBoardlot:       0,
		PricePerBoardlot:  1 << 32,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err := pty.CreateRawTradeBuyLimitTx(cfg, buy)
	require.Nil(t, err)
	receipt, err := execTradeFixTx(t, driver, tx, PrivKeyA)
	require.Nil(t, err, "overflowing buy limit order keeps old behavior before the fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc := accBty.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, int64(1<<32), acc.Frozen, "frozen amount wraps to 2^32 before the fork")
	assert.Equal(t, total-int64(1<<32), acc.Balance)

	// same asset buy limit is accepted before the fork
	buy = &pty.TradeBuyLimitTx{
		TokenSymbol:       "bty",
		AssetExec:         "coins",
		AmountPerBoardlot: 2,
		TotalBoardlot:     100,
		MinBoardlot:       1,
		PricePerBoardlot:  100,
		PriceExec:         "coins",
		PriceSymbol:       "bty",
	}
	tx, err = pty.CreateRawTradeBuyLimitTx(cfg, buy)
	require.Nil(t, err)
	receipt, err = execTradeFixTx(t, driver, tx, PrivKeyA)
	require.Nil(t, err, "same asset buy limit keeps old behavior before the fork")
	applyTradeFixReceipt(kvdb, receipt)

	acc = accBty.LoadExecAccount(string(Nodes[0]), execAddr)
	assert.Equal(t, total-int64(1<<32)-100*100, acc.Balance)
	assert.Equal(t, int64(1<<32)+100*100, acc.Frozen)
}
