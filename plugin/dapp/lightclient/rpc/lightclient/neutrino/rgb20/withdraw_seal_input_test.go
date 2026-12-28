package rgb20

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
)

type extraPsbtInput struct {
	outpoint      string
	script        []byte
	value         int64
	witnessScript []byte
}

// buildAnchoredWithdrawPSBTWithExtraInput builds a valid tapret-layout withdrawal PSBT whose
// inputs are the base coverage seal (TSS script) plus extra (e.g. a TSS change seal or the
// pool seal). Total input value stays 5000 sats so the fee checks pass.
func buildAnchoredWithdrawPSBTWithExtraInput(t *testing.T, baseOutpoint string, extra extraPsbtInput) []byte {
	t.Helper()
	tss := (&fakeBridge{}).TSSPkScript()
	baseOp, err := wire.NewOutPointFromString(baseOutpoint)
	require.NoError(t, err)
	extraOp, err := wire.NewOutPointFromString(extra.outpoint)
	require.NoError(t, err)

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(baseOp, nil, nil))
	tx.AddTxIn(wire.NewTxIn(extraOp, nil, nil))
	tx.AddTxOut(tapretHostOut(546))
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x51}))
	tx.AddTxOut(wire.NewTxOut(3454, tss))
	tx.AddTxOut(burnCommitmentOut(t, []byte("chain33-withdraw-hash")))

	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo = &wire.TxOut{Value: 5000 - extra.value, PkScript: tss}
	p.Inputs[1].WitnessUtxo = &wire.TxOut{Value: extra.value, PkScript: extra.script}
	if len(extra.witnessScript) > 0 {
		p.Inputs[1].WitnessScript = extra.witnessScript
	}
	attachTapretHostMeta(t, p)
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return buf.Bytes()
}

// Test_WithdrawValidate_RegisteredSealInputMustBeClosed covers F2: a PSBT input that is a
// registered RGB seal must be closed in the consignment; otherwise a coordinator could drag a
// known seal (TSS change seal, pool seal, user seal) into the transaction without spending its
// RGB state.
func Test_WithdrawValidate_RegisteredSealInputMustBeClosed(t *testing.T) {
	const (
		baseOutpoint  = coverageSealOutpoint
		extraOutpoint = "2222222222222222222222222222222222222222222222222222222222222222:1"
		withdraw      = int64(5000)
	)

	tss := (&fakeBridge{}).TSSPkScript()
	pool := (&fakeBridge{}).RgbSealPoolPkScript()
	require.NotEmpty(t, pool)

	cases := []struct {
		name         string
		extra        extraPsbtInput
		closedSeals  []string
		registerBase bool
		wantErr      string
	}{
		{
			name: "extra TSS change seal not closed is rejected",
			extra: extraPsbtInput{
				outpoint: extraOutpoint,
				script:   tss,
				value:    500,
			},
			closedSeals: []string{baseOutpoint},
			wantErr:     "registered rgb seal but is not closed",
		},
		{
			name: "extra pool seal not closed is rejected",
			extra: extraPsbtInput{
				outpoint:      extraOutpoint,
				script:        pool,
				value:         500,
				witnessScript: []byte{0x51},
			},
			closedSeals: []string{baseOutpoint},
			wantErr:     "registered rgb seal but is not closed",
		},
		{
			name: "legit closed seals still pass",
			extra: extraPsbtInput{
				outpoint:      extraOutpoint,
				script:        pool,
				value:         500,
				witnessScript: []byte{0x51},
			},
			closedSeals:  []string{baseOutpoint, extraOutpoint},
			registerBase: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			psbtBytes := buildAnchoredWithdrawPSBTWithExtraInput(t, baseOutpoint, tc.extra)
			mock := NewMockSidecar()
			mock.ValidateResp = []*pb.ConsignmentValidation{
				anchoredConsignment(t, psbtBytes, 2000, tc.closedSeals,
					anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 2000}),
			}
			adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
			defer cleanup()

			require.NoError(t, adapter.seals.Add(&Seal{
				Outpoint:    extraOutpoint,
				AssetSymbol: "RGB20_USDT",
				Amount:      1000,
				Status:      SealStatusMinted,
			}))
			if tc.registerBase {
				require.NoError(t, adapter.seals.Add(&Seal{
					Outpoint:    baseOutpoint,
					AssetSymbol: "RGB20_USDT",
					Amount:      5000,
					Status:      SealStatusMinted,
				}))
			}

			err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
				ExpectedRecipientSeal: []byte{0x51},
				ExpectedAssetID:       mockSidecarAssetID,
				ExpectedInvoiceAmount: withdraw,
				Psbt:                  psbtBytes,
				Consignment:           []byte("consignment"),
				ExpectedAmount:        withdraw,
				MinSyncedHeight:       100,
				FeeRate:               1,
			})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
			}
		})
	}
}

// Test_WithdrawValidate_SidecarOnlySealInputMustBeClosed covers the F2 fail-open gap: a seal
// known to the sidecar but missing from the local SealIndex must still be treated as a
// registered RGB seal and rejected when it is an extra PSBT input not closed by the consignment.
func Test_WithdrawValidate_SidecarOnlySealInputMustBeClosed(t *testing.T) {
	const (
		baseOutpoint  = coverageSealOutpoint
		extraOutpoint = "3333333333333333333333333333333333333333333333333333333333333333:1"
		withdraw      = int64(5000)
	)
	tss := (&fakeBridge{}).TSSPkScript()
	psbtBytes := buildAnchoredWithdrawPSBTWithExtraInput(t, baseOutpoint, extraPsbtInput{
		outpoint: extraOutpoint, script: tss, value: 500,
	})
	mock := NewMockSidecar()
	mock.ValidateResp = []*pb.ConsignmentValidation{
		anchoredConsignment(t, psbtBytes, 2000, []string{baseOutpoint},
			anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 2000}),
	}
	// The sidecar knows the extra seal; the local SealIndex does not.
	mock.AddSeal(&pb.SealInfo{
		Outpoint: extraOutpoint, AssetId: mockSidecarAssetID,
		AssetSymbol: "RGB20_USDT", Amount: 1000, Status: SealStatusMinted,
	})
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()
	require.False(t, adapter.seals.IsSealOutpoint(extraOutpoint), "premise: seal is sidecar-only")

	err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "registered rgb seal but is not closed")
	require.True(t, adapter.seals.IsSealOutpoint(extraOutpoint),
		"strict refresh must register sidecar-known seals")
}

// Test_WithdrawValidate_ListSealsFailureFailsClosed covers the other F2 fail-open gap:
// when the sidecar seal view cannot be read, ValidateWithdrawPsbt must reject instead of
// falling back to the partial local index.
func Test_WithdrawValidate_ListSealsFailureFailsClosed(t *testing.T) {
	const (
		baseOutpoint  = coverageSealOutpoint
		extraOutpoint = "4444444444444444444444444444444444444444444444444444444444444444:1"
		withdraw      = int64(5000)
	)
	tss := (&fakeBridge{}).TSSPkScript()
	psbtBytes := buildAnchoredWithdrawPSBTWithExtraInput(t, baseOutpoint, extraPsbtInput{
		outpoint: extraOutpoint, script: tss, value: 500,
	})
	mock := NewMockSidecar()
	mock.ListSealsErr = errors.New("seal view unavailable")
	mock.ValidateResp = []*pb.ConsignmentValidation{
		anchoredConsignment(t, psbtBytes, 2000, []string{baseOutpoint},
			anchoredSeal{vout: 1, amount: withdraw}, anchoredSeal{vout: 2, amount: 2000}),
	}
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedInvoiceAmount: withdraw,
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedAmount:        withdraw,
		MinSyncedHeight:       100,
		FeeRate:               1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refresh seal statuses")
	require.Contains(t, err.Error(), "ListSeals")
}
