package neutrino

import (
	"bytes"
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rgb20pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// A1：签名节点必须把链上 pending 的 TargetAddress（用户 invoice）解析成收款脚本，并拒绝
// 协调者下发的"收款方是攻击者脚本、payload 却填用户 invoice"的交付。
func Test_validateRgb20WithdrawSign_RejectsAttackerRecipientScript(t *testing.T) {
	const userScriptByte = 0x51
	const attackerScriptByte = 0x52
	chain33Hash := []byte("chain33-withdraw-hash")
	pending := &rtypes.PendingTx{
		Amount:        500000,
		FeeRate:       0,
		TxBlockHeight: 100,
		TargetAddress: "rgb:user-invoice",
		AssetSymbol:   "RGB20_USDT",
	}
	claim := &rgb20.WithdrawSignPayload{
		Chain33TxHash:    chain33Hash,
		Amount:           500000,
		FeeRate:          1,
		TxBlockHeight:    100,
		RecipientInvoice: "rgb:user-invoice",
	}

	// PSBT pays the attacker's script instead of the user invoice script.
	op, err := wire.NewOutPointFromString(testRgb20SealOutpoint)
	require.NoError(t, err)
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(546, testRgb20TapretHostScript))
	tx.AddTxOut(wire.NewTxOut(546, []byte{attackerScriptByte}))
	tx.AddTxOut(wire.NewTxOut(3454, testRgb20TssScript))
	tx.AddTxOut(testRgb20BurnCommitmentOut(t, chain33Hash))
	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo = &wire.TxOut{Value: 5000, PkScript: testRgb20TssScript}
	attachTestRgb20TapretHostMeta(t, p)
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	psbtBytes := buf.Bytes()

	ts, mock, _ := newTestSignerService(t)
	mock.ParseInvoiceFn = func(_ context.Context, req *rgb20pb.ParseInvoiceRequest) (*rgb20pb.ParsedInvoiceResponse, error) {
		require.Equal(t, "rgb:user-invoice", req.Invoice)
		return &rgb20pb.ParsedInvoiceResponse{
			ContractId:    mockSidecarAssetID,
			WitnessScript: []byte{userScriptByte},
			Amount:        500000,
		}, nil
	}
	mock.ValidateResp = []*rgb20pb.ConsignmentValidation{
		rgb20Consignment(t, psbtBytes, testRgb20SealOutpoint, 500000),
	}
	_, err = ts.validateRgb20WithdrawSign(claim, psbtBytes, []byte("consignment"), pending)
	require.Error(t, err)
	require.Contains(t, err.Error(), "recipient output script")
}
