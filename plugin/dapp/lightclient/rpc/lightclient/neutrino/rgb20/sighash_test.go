package rgb20

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

func checkWithdrawSighash(t *testing.T, adapter *Adapter, psbtBytes []byte) error {
	t.Helper()
	return adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
		Psbt:                  psbtBytes,
		Consignment:           []byte("consignment"),
		ExpectedRecipientSeal: []byte{0x51},
		ExpectedAssetID:       mockSidecarAssetID,
		ExpectedAmount:        10,
		ExpectedInvoiceAmount: 10,
	})
}

func checkSweepSighash(adapter *Adapter, psbtBytes []byte) error {
	return adapter.ValidateSweepPsbt(&ValidateSweepRequest{Psbt: psbtBytes, FeeRate: 2})
}

func checkConsolidateSighash(adapter *Adapter, psbtBytes []byte) error {
	return adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        psbtBytes,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  []string{"aa:0"},
		Amount:      1,
		FeeRate:     1,
	})
}

func psbtWithSighash(t *testing.T, ht txscript.SigHashType) []byte {
	t.Helper()
	p, err := psbt.NewFromRawBytes(bytes.NewReader(buildTestPSBT(t)), false)
	require.NoError(t, err)
	require.NotEmpty(t, p.Inputs)
	p.Inputs[0].SighashType = ht
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return buf.Bytes()
}

var forbiddenSighashTypes = []txscript.SigHashType{
	txscript.SigHashNone,
	txscript.SigHashSingle,
	txscript.SigHashAll | txscript.SigHashAnyOneCanPay,
	txscript.SigHashNone | txscript.SigHashAnyOneCanPay,
	txscript.SigHashSingle | txscript.SigHashAnyOneCanPay,
}

func TestValidatePsbtRejectsNonAllSighashTypes(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	for _, ht := range forbiddenSighashTypes {
		psbtBytes := psbtWithSighash(t, ht)
		require.ErrorContains(t, checkWithdrawSighash(t, adapter, psbtBytes), "sighash",
			"withdraw must reject sighash type %#x", ht)
		require.ErrorContains(t, checkSweepSighash(adapter, psbtBytes), "sighash",
			"sweep must reject sighash type %#x", ht)
		require.ErrorContains(t, checkConsolidateSighash(adapter, psbtBytes), "sighash",
			"consolidate must reject sighash type %#x", ht)
	}
}

func TestValidatePsbtSighashTypesAcceptsDefaultAndAll(t *testing.T) {
	mock := NewMockSidecar()
	adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
	defer cleanup()

	for _, ht := range []txscript.SigHashType{0, txscript.SigHashAll} {
		// The sighash check itself must pass; the minimal PSBT then fails later validation,
		// but never with a sighash error.
		err := checkSweepSighash(adapter, psbtWithSighash(t, ht))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sighash", "sighash type %#x must be allowed", ht)
	}
}
