package rgb20

import (
	"bytes"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A1：提现 PSBT/consignment 的收款方与资产合约必须绑定到用户 invoice，不能只比字符串。
//
// 场景：恶意协调者用自己的 invoice 构建 PSBT/consignment（把资产付给攻击者脚本），但下发的
// payload.RecipientInvoice 填用户真实 invoice。签名节点解析链上 pending 的 TargetAddress 得到
// 用户收款脚本，必须拒绝这笔收款脚本不符的交付。

func buildWithdrawPSBTPayingTo(t *testing.T, sealOutpoint string, recipientScript []byte, recipientValue int64) []byte {
	t.Helper()
	tss := (&fakeBridge{}).TSSPkScript()
	return buildWithdrawPSBT(t, sealOutpoint, tss, 5000,
		wire.NewTxOut(0, []byte{txscript.OP_RETURN, 0x01}),
		wire.NewTxOut(recipientValue, recipientScript),
		wire.NewTxOut(4000, tss),
	)
}

func Test_WithdrawValidate_RejectsAttackerRecipientScript(t *testing.T) {
	const withdraw = int64(500000)
	userScript := []byte{0x51}
	attackerScript := []byte{0x52}
	psbtBytes := buildWithdrawPSBTPayingTo(t, coverageSealOutpoint, attackerScript, 546)

	mock := NewMockSidecar()
	v := anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
		anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 200000})
	v.RecipientSealScript = attackerScript
	mock.ValidateResp = []*pb.ConsignmentValidation{v}
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		ExpectedRecipientSeal: userScript,
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "recipient seal script")

	// Even if the consignment claims the user script, the PSBT output paying the attacker is refused.
	v2 := anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
		anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 200000})
	mock.ValidateResp = []*pb.ConsignmentValidation{v2}
	err = adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		ExpectedRecipientSeal: userScript,
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "recipient output script")
}

func Test_WithdrawValidate_RejectsAssetContractMismatch(t *testing.T) {
	const withdraw = int64(500000)
	psbtBytes := buildAnchoredWithdrawPSBT(t, coverageSealOutpoint)
	mock := NewMockSidecar()
	v := anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
		anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 200000})
	v.AssetId = "rgb:attacker-asset"
	mock.ValidateResp = []*pb.ConsignmentValidation{v}
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "asset contract")

	// Opened seals claiming another contract are refused too.
	v2 := anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
		anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 200000})
	v2.OpenedSeals[0].AssetId = "rgb:attacker-asset"
	mock.ValidateResp = []*pb.ConsignmentValidation{v2}
	err = adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "opened seal")
}

func Test_WithdrawValidate_EmptyExpectedRecipientSealIsFailClosed(t *testing.T) {
	psbtBytes := buildAnchoredWithdrawPSBT(t, coverageSealOutpoint)
	mock := NewMockSidecar()
	mock.ValidateResp = []*pb.ConsignmentValidation{
		anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
			anchoredSeal{vout: 1, amount: 500000}, anchoredSeal{vout: 2, amount: 200000}),
	}
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        500000,
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: 500000,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "recipient seal script")
	require.Empty(t, mock.validateRequests(), "an empty expected seal must be refused before asking the sidecar")

	err = adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        500000,
		ExpectedInvoiceAmount: 500000,
		ExpectedRecipientSeal: []byte{0x51},
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "asset contract id")
}

// 正常路径：收款脚本、合约 id、金额全部匹配时通过，且侧车收到的是非空 expected_recipient_seal。
func Test_WithdrawValidate_NormalRecipientBindingPasses(t *testing.T) {
	const withdraw = int64(500000)
	psbtBytes := buildAnchoredWithdrawPSBT(t, coverageSealOutpoint)
	mock := NewMockSidecar()
	mock.ValidateResp = []*pb.ConsignmentValidation{
		anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint},
			anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 200000}),
	}
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	require.NoError(t, adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		ExpectedPayout:        withdraw,
		ExpectedInvoiceAmount: withdraw,
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		MinSyncedHeight:       100,
		FeeRate:               1,
	}))
	reqs := mock.validateRequests()
	require.Len(t, reqs, 1)
	require.True(t, bytes.Equal([]byte{0x51}, reqs[0].ExpectedRecipientSeal),
		"withdraw validation must pin the sidecar recipient seal to the invoice script")
}

// ResolveWithdrawInvoice：解析 invoice，拒绝合约不符 / 无 witness script / 空 invoice。
func Test_ResolveWithdrawInvoice(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	mock.ParseInvoiceResp = &pb.ParsedInvoiceResponse{
		ContractId: mockSidecarAssetID, WitnessScript: []byte{0x51}, Amount: 123,
	}
	b, err := adapter.ResolveWithdrawInvoice("rgb:invoice", mockSidecarAssetID)
	require.NoError(t, err)
	require.Equal(t, []byte{0x51}, b.RecipientSealScript)
	require.Equal(t, int64(123), b.Amount)

	mock.ParseInvoiceResp.ContractId = "rgb:other"
	_, err = adapter.ResolveWithdrawInvoice("rgb:invoice", mockSidecarAssetID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "contract")

	// Missing contract id is rejected.
	mock.ParseInvoiceResp = &pb.ParsedInvoiceResponse{WitnessScript: []byte{0x51}, Amount: 123}
	_, err = adapter.ResolveWithdrawInvoice("rgb:invoice", mockSidecarAssetID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "contract id")

	// Missing / zero / negative amount is rejected.
	for _, amount := range []int64{0, -1} {
		mock.ParseInvoiceResp = &pb.ParsedInvoiceResponse{
			ContractId: mockSidecarAssetID, WitnessScript: []byte{0x51}, Amount: amount,
		}
		_, err = adapter.ResolveWithdrawInvoice("rgb:invoice", mockSidecarAssetID)
		require.Error(t, err)
		require.Contains(t, err.Error(), "positive amount")
	}

	mock.ParseInvoiceResp = &pb.ParsedInvoiceResponse{ContractId: mockSidecarAssetID} // no witness script
	_, err = adapter.ResolveWithdrawInvoice("rgb:invoice", mockSidecarAssetID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "witness script")

	_, err = adapter.ResolveWithdrawInvoice("", mockSidecarAssetID)
	require.Error(t, err)

	// Decode sanity guard for PSBT helper.
	_, err = psbt.NewFromRawBytes(bytes.NewReader(buildAnchoredWithdrawPSBT(t, coverageSealOutpoint)), false)
	require.NoError(t, err)
}
