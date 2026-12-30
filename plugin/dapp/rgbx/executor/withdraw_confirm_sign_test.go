package executor

import (
	"bytes"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/stretchr/testify/require"
)

// Test_checkWithdrawConfirm_rgb20ThresholdSig covers finding M1: an RGB20 withdrawal confirm
// must carry a group threshold signature over (burnTxHash, BTC payout txid, consignmentHash)
// made with the generation key that locked the withdrawal. A single guardian can no longer
// settle a burn with a self-funded minimal BTC tx.
func Test_checkWithdrawConfirm_rgb20ThresholdSig(t *testing.T) {
	require.Greater(t, rgbxCfg.MinBtcConfirmations, int64(1))
	required := uint64(rgbxCfg.MinBtcConfirmations)

	f := newB8FixtureWithWithdrawCommitment(t, true)
	f.expectTip(testB8ProofHeight + required - 1)

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	setCrossChainInfoForTest(t, f.state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, priv.PubKey().SerializeCompressed())

	burnTxHash := []byte{1, 2, 3} // matches the OP_RETURN commitment in the fixture tx
	proof := f.deposit(f.raw).TxProof
	consignmentHash := bytes.Repeat([]byte{0xab}, rtypes.ConsignmentHashLen)
	btcTxHash := f.txID.CloneBytes()

	pending := &rtypes.PendingTx{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: 100}
	setTxStatePayloadForTest(t, f.state, burnTxHash,
		&rtypes.WithdrawAsset{AssetSymbol: rtypes.RGB20USDTSymbol, Amount: 100})
	recordBurnForTest(t, f.r, f.state, rtypes.RGB20USDTSymbol, 100, burnTxHash)
	mintForTest(t, f.r, f.state, rtypes.RGB20USDTSymbol, "depositor", 100, "m1-withdraw")

	newConfirm := func() *rtypes.ConfirmTx {
		return &rtypes.ConfirmTx{
			TxHash:          burnTxHash,
			BtcTxProof:      proof,
			ConsignmentHash: consignmentHash,
		}
	}
	signDigest := func(p *btcec.PrivateKey, digest []byte) []byte {
		return ecdsa.Sign(p, digest).Serialize()
	}
	goodDigest := rtypes.WithdrawConfirmSignDigest(burnTxHash, btcTxHash, consignmentHash)

	t.Run("valid signature passes", func(t *testing.T) {
		c := newConfirm()
		c.ThresholdSig = signDigest(priv, goodDigest)
		require.NoError(t, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("empty consignment hash rejected even with a valid signature over it", func(t *testing.T) {
		emptyDigest := rtypes.WithdrawConfirmSignDigest(burnTxHash, btcTxHash, nil)
		c := newConfirm()
		c.ConsignmentHash = nil
		c.ThresholdSig = signDigest(priv, emptyDigest)
		require.Equal(t, ErrInvalidConsignmentHash, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))

		// Signature over the empty-consignment digest must not verify when a 32-byte hash is set.
		c2 := newConfirm()
		c2.ThresholdSig = c.ThresholdSig
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c2, pending))
	})

	t.Run("malformed consignment hash length rejected", func(t *testing.T) {
		for _, n := range []int{0, 1, 31, 33} {
			c := newConfirm()
			c.ConsignmentHash = bytes.Repeat([]byte{0xab}, n)
			c.ThresholdSig = signDigest(priv, goodDigest)
			require.Equal(t, ErrInvalidConsignmentHash, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
		}
	})

	t.Run("missing signature rejected", func(t *testing.T) {
		c := newConfirm()
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("malformed signature rejected", func(t *testing.T) {
		c := newConfirm()
		c.ThresholdSig = []byte{0x30, 0x01, 0x02}
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("signature from another key rejected", func(t *testing.T) {
		c := newConfirm()
		c.ThresholdSig = signDigest(otherPriv, goodDigest)
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("signature bound to burn tx hash", func(t *testing.T) {
		otherBurnDigest := rtypes.WithdrawConfirmSignDigest([]byte{1, 2, 4}, btcTxHash, consignmentHash)
		c := newConfirm()
		c.ThresholdSig = signDigest(priv, otherBurnDigest)
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("signature bound to btc txid", func(t *testing.T) {
		otherTxid := append([]byte(nil), btcTxHash...)
		otherTxid[0] ^= 0xff
		otherDigest := rtypes.WithdrawConfirmSignDigest(burnTxHash, otherTxid, consignmentHash)
		c := newConfirm()
		c.ThresholdSig = signDigest(priv, otherDigest)
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("signature bound to consignment hash", func(t *testing.T) {
		otherConsignment := bytes.Repeat([]byte{0xcd}, rtypes.ConsignmentHashLen)
		otherDigest := rtypes.WithdrawConfirmSignDigest(burnTxHash, btcTxHash, otherConsignment)
		c := newConfirm()
		c.ThresholdSig = signDigest(priv, otherDigest)
		require.Equal(t, ErrInvalidThresholdSig, f.r.checkWithdrawConfirm("tx", "confirm", c, pending))
	})

	t.Run("non-rgb20 asset must not carry a threshold signature", func(t *testing.T) {
		btcPending := &rtypes.PendingTx{AssetSymbol: "btc", Amount: 1000, TargetAddress: f.depositAddr}
		c := &rtypes.ConfirmTx{
			TxHash:       burnTxHash,
			BtcTxProof:   proof,
			ThresholdSig: signDigest(priv, goodDigest),
		}
		require.Equal(t, ErrThresholdSigNotAllowed, f.r.checkWithdrawConfirm("tx", "confirm", c, btcPending))
	})
}
