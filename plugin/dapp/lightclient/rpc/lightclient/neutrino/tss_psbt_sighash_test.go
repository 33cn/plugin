package neutrino

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Defense-in-depth: signPsbtWithSigners must refuse any input whose sighash type is not
// SIGHASH_ALL (or the unset default), before computing the digest or invoking the signer.
// NONE/SINGLE/ANYONECANPAY signatures do not commit to the validated inputs/outputs, so a
// coordinator could mutate the transaction after collecting threshold signatures.
func TestSignPsbtWithSigners_rejectsNonAllSighashTypes(t *testing.T) {
	f := newP2WSHSignFixture(t)
	outs := []*wire.TxOut{wire.NewTxOut(f.value-1000, f.mainPoolScript)}
	op := wire.OutPoint{Hash: f.fundingTx.TxHash(), Index: 0}
	svc := f.newSigningService(t)
	baseSignFn := f.signFn()

	for _, ht := range []txscript.SigHashType{
		txscript.SigHashNone,
		txscript.SigHashSingle,
		txscript.SigHashAll | txscript.SigHashAnyOneCanPay,
		txscript.SigHashNone | txscript.SigHashAnyOneCanPay,
		txscript.SigHashSingle | txscript.SigHashAnyOneCanPay,
	} {
		p, _ := psbtFor(t, []psbtInputSpec{{
			outpoint:      op,
			pkScript:      f.pkScript,
			value:         f.value,
			witnessScript: f.witnessScript,
		}}, outs)
		p.Inputs[0].SighashType = ht
		calls := 0
		signFn := func(generation uint64, sigHash []byte, session string) *signResult {
			calls++
			return baseSignFn(generation, sigHash, session)
		}
		_, err := svc.signPsbtWithSigners(p, []string{"self"}, 1, signFn)
		require.ErrorContains(t, err, "sighash", "sighash type %#x must be rejected", ht)
		require.Zero(t, calls, "invalid sighash must be rejected before invoking the signer")
	}
}

func TestSignPsbtWithSigners_acceptsExplicitSigHashAll(t *testing.T) {
	f := newP2WSHSignFixture(t)
	outs := []*wire.TxOut{wire.NewTxOut(f.value-1000, f.mainPoolScript)}
	op := wire.OutPoint{Hash: f.fundingTx.TxHash(), Index: 0}
	p, _ := psbtFor(t, []psbtInputSpec{{
		outpoint:      op,
		pkScript:      f.pkScript,
		value:         f.value,
		witnessScript: f.witnessScript,
	}}, outs)
	p.Inputs[0].SighashType = txscript.SigHashAll

	signed, err := f.newSigningService(t).signPsbtWithSigners(p, []string{"self"}, 1, f.signFn())
	require.NoError(t, err)
	sp, err := psbt.NewFromRawBytes(bytes.NewReader(signed), false)
	require.NoError(t, err)
	tx, err := psbt.Extract(sp)
	require.NoError(t, err)
	require.Equal(t, byte(txscript.SigHashAll), tx.TxIn[0].Witness[0][len(tx.TxIn[0].Witness[0])-1])
	require.NoError(t, verifyInputWithEngine(t, tx, 0, f.pkScript, f.value))
}
