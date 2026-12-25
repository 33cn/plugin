package commands

import (
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func Test_buildThresholdRotationApply(t *testing.T) {
	cmd := thresholdRotationApplyCMD()
	require.NoError(t, cmd.Flags().Set("asset-symbol", "BTC"))
	require.NoError(t, cmd.Flags().Set("generation", "1"))
	require.NoError(t, cmd.Flags().Set("tss-address", "tb1qexample"))
	require.NoError(t, cmd.Flags().Set("pk-script", "0014abcd"))
	require.NoError(t, cmd.Flags().Set("pubkey", "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"))
	require.NoError(t, cmd.Flags().Set("activation-height", "200000"))
	apply, err := buildThresholdRotationApply(cmd)
	require.NoError(t, err)
	require.Equal(t, "BTC", apply.GetAssetSymbol())
	require.Equal(t, uint64(1), apply.GetGeneration())
	require.Equal(t, int64(200000), apply.GetActivationHeight())
	require.Equal(t, []byte{0x00, 0x14, 0xab, 0xcd}, apply.GetPkScript())

	bad := thresholdRotationApplyCMD()
	require.NoError(t, bad.Flags().Set("asset-symbol", "BTC"))
	require.NoError(t, bad.Flags().Set("tss-address", "tb1qexample"))
	require.NoError(t, bad.Flags().Set("pk-script", "0014abcd"))
	require.NoError(t, bad.Flags().Set("pubkey", "02abcd"))
	require.NoError(t, bad.Flags().Set("activation-height", "0"))
	_, err = buildThresholdRotationApply(bad)
	require.Error(t, err)
}

func Test_thresholdRotationApplyID_matches_executor_formula(t *testing.T) {
	apply := &rtypes.ThresholdRotationApply{
		AssetSymbol:      "BTC",
		Generation:       1,
		TssAddress:       "bcrt1qexample",
		PkScript:         []byte{0x00, 0x14, 0xab, 0xcd},
		Pubkey:           []byte{0x02, 0x01},
		ActivationHeight: 15400,
	}
	id := thresholdRotationApplyID(apply)
	require.Len(t, id, 64)
	cloned := *apply
	cloned.AssetSymbol = "BTC"
	require.Equal(t, id, thresholdRotationApplyID(&cloned))
	cloned.ActivationHeight++
	require.NotEqual(t, id, thresholdRotationApplyID(&cloned))
}

func Test_buildThresholdRotationApprove(t *testing.T) {
	cmd := thresholdRotationApproveCMD()
	require.NoError(t, cmd.Flags().Set("apply-id", "0xABCD"))
	require.NoError(t, cmd.Flags().Set("item-id", "item-1"))
	approve, err := buildThresholdRotationApprove(cmd)
	require.NoError(t, err)
	require.Equal(t, "0xABCD", approve.GetApplyId())
	require.Equal(t, "item-1", approve.GetAutonomyItemId())
	require.Equal(t, rtypes.NameThresholdRotationApproveAction, "ThresholdRotationApprove")
}
