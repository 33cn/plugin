package ethereum

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestLegacyBridgeSourceReceipt(t *testing.T) {
	l := types.Log{BlockNumber: 1, Address: common.HexToAddress("0x12"), Topics: []common.Hash{common.HexToHash("0x13")}, Index: 1}
	r := &Relayer4Ethereum{bridgeBankAddr: l.Address, bridgeBankEventLockSig: l.Topics[0].Hex()}
	require.Error(t, r.validateBridgeLog(l, nil))
	receipt := &types.Receipt{BlockNumber: big.NewInt(1), Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{&l}}
	require.NoError(t, r.validateBridgeLog(l, receipt))
	changed := l
	changed.Data = []byte{1}
	require.Error(t, r.validateBridgeLog(changed, receipt))
	changed = l
	changed.Removed = true
	require.Error(t, r.validateBridgeLog(changed, receipt))
	receipt.Logs = append(receipt.Logs, &l)
	require.ErrorContains(t, r.validateBridgeLog(l, receipt), "multiple")
}
