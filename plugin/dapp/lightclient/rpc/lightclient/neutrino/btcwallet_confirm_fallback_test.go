package neutrino

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/lightninglabs/neutrino/headerfs"
	"github.com/stretchr/testify/require"
)

/*
 * 提现确认原先只依赖钱包的通知流：广播时 pending 的 blockHeight=-1，只有钱包通知把它填上。
 * 通知流一旦停摆（neutrino rescan 退出），确认数永远是 0，chain33 的 burn 永远不 Confirm，
 * 哪怕 payout 已在链上深处。这里用节点 RPC 兜底，并断言兜底只在"未确认"时生效。
 */

func newConfirmTestWallet(bestHeight int32) *btcWallet {
	return &btcWallet{
		client:        &neutrinoClient{bestBlock: &headerfs.BlockStamp{Height: bestHeight}},
		pendingTxs:    make(map[btcPendingKey]*btcPendingTx),
		requiredConfs: 1,
		depositChan:   make(chan *btcPendingTx, 8),
		withdrawChan:  make(chan *btcPendingTx, 8),
	}
}

func minePendingTx(height int32) *btcPendingTx {
	return &btcPendingTx{
		txType:      transactionTypeWithdraw,
		blockHeight: -1,
	}
}

func TestUpdateTransactionConfirmationsFallsBackToNodeRPC(t *testing.T) {
	b := newConfirmTestWallet(100)
	txHash := chainhash.Hash{0x01}
	pending := minePendingTx(0)
	b.pendingTxs[withdrawPendingKey(txHash)] = pending

	blockHash, err := chainhash.NewHashFromStr("0000000000000000000000000000000000000000000000000000000000000002")
	require.NoError(t, err)

	queried := 0
	b.txVerboseFn = func(h *chainhash.Hash) (*btcjson.TxRawResult, error) {
		queried++
		require.Equal(t, txHash, *h)
		return &btcjson.TxRawResult{BlockHash: blockHash.String(), Confirmations: 5}, nil
	}
	b.blockVerboseFn = func(h *chainhash.Hash) (*btcjson.GetBlockVerboseResult, error) {
		require.Equal(t, *blockHash, *h)
		return &btcjson.GetBlockVerboseResult{Height: 90}, nil
	}

	b.updateTransactionConfirmations()

	require.Equal(t, 1, queried)
	require.Equal(t, int32(90), pending.blockHeight)
	require.Equal(t, *blockHash, pending.blockHash)
	require.Equal(t, int32(11), pending.confirmations, "confirmations = tip - height + 1")
	require.True(t, pending.notified)
	require.Len(t, b.withdrawChan, 1, "reaching requiredConfs must notify exactly once")

	// Second round: already notified, must not query or notify again.
	b.updateTransactionConfirmations()
	require.Equal(t, 1, queried)
	require.Len(t, b.withdrawChan, 1)
}

func TestUpdateTransactionConfirmationsIgnoresUnminedTx(t *testing.T) {
	b := newConfirmTestWallet(100)
	txHash := chainhash.Hash{0x02}
	pending := minePendingTx(0)
	b.pendingTxs[withdrawPendingKey(txHash)] = pending

	b.txVerboseFn = func(*chainhash.Hash) (*btcjson.TxRawResult, error) {
		return &btcjson.TxRawResult{BlockHash: "", Confirmations: 0}, nil
	}

	b.updateTransactionConfirmations()

	require.Equal(t, int32(-1), pending.blockHeight)
	require.Equal(t, int32(0), pending.confirmations)
	require.False(t, pending.notified)
	require.Empty(t, b.withdrawChan)
}

func TestResolvePendingBlockThrottlesNodeQueries(t *testing.T) {
	b := newConfirmTestWallet(100)
	pending := minePendingTx(0)
	txHash := chainhash.Hash{0x03}

	queried := 0
	b.txVerboseFn = func(*chainhash.Hash) (*btcjson.TxRawResult, error) {
		queried++
		return &btcjson.TxRawResult{}, nil
	}

	b.resolvePendingBlockFromChain(txHash, pending)
	b.resolvePendingBlockFromChain(txHash, pending)
	require.Equal(t, 1, queried, "a second call inside pendingResolveInterval must not hit the node")

	pending.nextResolveAt = time.Now().Add(-time.Second)
	b.resolvePendingBlockFromChain(txHash, pending)
	require.Equal(t, 2, queried)
}

func TestResolvePendingBlockSkipsConfirmedEntries(t *testing.T) {
	b := newConfirmTestWallet(100)
	pending := minePendingTx(0)
	pending.blockHeight = 42

	queried := 0
	b.txVerboseFn = func(*chainhash.Hash) (*btcjson.TxRawResult, error) {
		queried++
		return &btcjson.TxRawResult{}, nil
	}

	b.resolvePendingBlockFromChain(chainhash.Hash{0x04}, pending)
	require.Equal(t, 0, queried, "the wallet notification path wins when it already filled the height")
}

func TestWarnIfNotifyStreamStalledOnlyWhenPendingAndLagging(t *testing.T) {
	b := newConfirmTestWallet(100)
	b.processedHeight = 90

	// No pending: no alarm, even though the wallet lags.
	b.warnIfNotifyStreamStalled()
	require.True(t, b.notifyStalledLoggedAt.IsZero())

	b.pendingTxs[withdrawPendingKey(chainhash.Hash{0x05})] = minePendingTx(0)
	b.warnIfNotifyStreamStalled()
	require.False(t, b.notifyStalledLoggedAt.IsZero())

	// Throttled: a second call inside the interval does not move the timestamp.
	first := b.notifyStalledLoggedAt
	b.warnIfNotifyStreamStalled()
	require.Equal(t, first, b.notifyStalledLoggedAt)

	// Caught up: no new alarm.
	b.notifyStalledLoggedAt = time.Time{}
	b.processedHeight = 99
	b.warnIfNotifyStreamStalled()
	require.True(t, b.notifyStalledLoggedAt.IsZero())
}
