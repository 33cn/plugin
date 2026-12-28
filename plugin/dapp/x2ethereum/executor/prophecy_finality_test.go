package executor

import (
	"testing"

	"github.com/33cn/chain33/common/db"
	x2eTy "github.com/33cn/plugin/plugin/dapp/x2ethereum/types"
	"github.com/stretchr/testify/require"
)

func newFinalityTestOracle(t *testing.T, isFixFork bool) (*Oracle, db.KV) {
	t.Helper()
	stateDB, err := db.NewGoMemDB("prophecyFinality", "test", 128)
	require.NoError(t, err)
	oracle := NewOracle(stateDB, x2eTy.DefaultConsensusNeeded, isFixFork)
	for _, v := range []struct {
		addr  string
		power int64
	}{{"validator1", 7}, {"validator2", 3}} {
		receipt, err := oracle.ProcessAddValidator(v.addr, v.power)
		require.NoError(t, err)
		for _, kv := range receipt.KV {
			require.NoError(t, stateDB.Set(kv.Key, kv.Value))
		}
	}
	return oracle, stateDB
}

func finalityTestClaim(validator string) x2eTy.Eth2Chain33 {
	return x2eTy.Eth2Chain33{
		EthereumChainID:       1,
		BridgeContractAddress: "0xbridge",
		Nonce:                 7,
		IssuerDotSymbol:       "eth",
		TokenContractAddress:  "0xtoken",
		EthereumSender:        "0xsender",
		Chain33Receiver:       "receiver",
		ValidatorAddress:      validator,
		Amount:                "10",
		ClaimType:             int64(x2eTy.LockClaimType),
		Decimals:              18,
	}
}

// TestProcessClaimRejectsVoteAfterFinalized 确认分叉后已达到 Success 的 prophecy
// 不再接受迟到 validator 的投票（否则 processCompletion 会再次返回 Success 并重复铸币）。
func TestProcessClaimRejectsVoteAfterFinalized(t *testing.T) {
	oracle, _ := newFinalityTestOracle(t, true)

	claim := finalityTestClaim("validator1")
	status, err := oracle.ProcessClaim(claim)
	require.NoError(t, err)
	require.Equal(t, x2eTy.EthBridgeStatus_SuccessStatusText, status.Text)

	// 迟到的 validator2 提交相同 claim 必须被拒绝，且不修改已存状态。
	_, err = oracle.ProcessClaim(finalityTestClaim("validator2"))
	require.ErrorIs(t, err, x2eTy.ErrProphecyFinalized)

	stored, err := oracle.GetProphecy(calcProphecyID(&claim, true))
	require.NoError(t, err)
	require.Equal(t, x2eTy.EthBridgeStatus_SuccessStatusText, stored.Status.Text)
	require.Len(t, stored.ValidatorClaims, 1)
}
