package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func testWithdrawConfirmBurnHash() []byte {
	return bytes.Repeat([]byte{0x11}, rtypes.OperationIDLen)
}

func testWithdrawConfirmBtcTx(t *testing.T) (*wire.MsgTx, *rtypes.BtcTxProof) {
	t.Helper()
	tx := wire.NewMsgTx(wire.TxVersion)
	opRet, err := txscript.NullDataScript(append([]byte("rgbx:withdraw:"), testWithdrawConfirmBurnHash()...))
	require.NoError(t, err)
	tx.AddTxOut(wire.NewTxOut(0, opRet))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSizeStripped()))
	require.NoError(t, tx.SerializeNoWitness(buf))
	return tx, &rtypes.BtcTxProof{TxData: buf.Bytes()}
}

func testWithdrawConfirmRGB20Info() *rtypes.CrossChainInfo {
	return &rtypes.CrossChainInfo{
		AssetSymbol: rtypes.RGB20USDTSymbol,
		TssAddress:  "tb1qtestdkgaddress",
		Pubkey:      bytes.Repeat([]byte{0x02}, 33),
		AssetKind:   uint32(rtypes.CrossChainAssetRgb20),
		Precision:   rtypes.MaxPrecision,
	}
}

func testWithdrawConfirmPending(generation uint64) *rtypes.PendingTx {
	return &rtypes.PendingTx{
		ActionType:  rtypes.TyWithdrawAsset,
		TxHash:      testWithdrawConfirmBurnHash(),
		Amount:      100,
		AssetSymbol: rtypes.RGB20USDTSymbol,
		Generation:  generation,
	}
}

func testWithdrawConfirmAsset(generation uint64) *rtypes.WithdrawAsset {
	return &rtypes.WithdrawAsset{
		Amount:          100,
		DestinationAddr: "rgb:invoice",
		AssetSymbol:     rtypes.RGB20USDTSymbol,
		Generation:      generation,
	}
}

func testWithdrawConfirmClaim(t *testing.T, txid []byte, consignment []byte, generation uint64) *withdrawConfirmSignPayload {
	t.Helper()
	return &withdrawConfirmSignPayload{
		BurnTxHash:      hex.EncodeToString(testWithdrawConfirmBurnHash()),
		BtcTxid:         hex.EncodeToString(txid),
		ConsignmentHash: hex.EncodeToString(consignment),
		Generation:      generation,
	}
}

// Test_withdrawConfirmSignDigestAgreement pins the bridge-side digest derivation to the same
// bytes the executor verifies: (burnTxHash, btcTx.TxHash().CloneBytes(), consignmentHash),
// and proves a DER signature verifies with the btcec path used by verifyGroupSignature.
func Test_withdrawConfirmSignDigestAgreement(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	btcTx, proof := testWithdrawConfirmBtcTx(t)
	consignmentHash := bytes.Repeat([]byte{0xab}, rtypes.ConsignmentHashLen)
	confirm := &rtypes.ConfirmTx{
		TxHash:          testWithdrawConfirmBurnHash(),
		BtcTxProof:      proof,
		ConsignmentHash: consignmentHash,
	}
	btcTxid, err := withdrawConfirmBtcTxid(confirm)
	require.NoError(t, err)
	txHash := btcTx.TxHash()
	require.Equal(t, txHash.CloneBytes(), btcTxid, "BTC txid must be chainhash internal bytes")

	claim, burnHash, gotTxid, gotConsignment, err := newWithdrawConfirmSignPayload(
		confirm, testWithdrawConfirmPending(3), testWithdrawConfirmAsset(3), testWithdrawConfirmRGB20Info())
	require.NoError(t, err)
	require.Equal(t, confirm.GetTxHash(), burnHash)
	require.Equal(t, btcTxid, gotTxid)
	require.Equal(t, consignmentHash, gotConsignment)

	parsedBurn, parsedTxid, parsedConsignment, err := parseWithdrawConfirmClaim(claim)
	require.NoError(t, err)
	require.Equal(t, burnHash, parsedBurn)
	require.Equal(t, btcTxid, parsedTxid)
	require.Equal(t, consignmentHash, parsedConsignment)

	// Bridge signer and on-chain verifier both call rtypes.WithdrawConfirmSignDigest.
	digest := rtypes.WithdrawConfirmSignDigest(parsedBurn, parsedTxid, parsedConsignment)
	require.Equal(t, digest, rtypes.WithdrawConfirmSignDigest(burnHash, btcTxid, consignmentHash))
	sig := ecdsa.Sign(priv, digest).Serialize()
	parsedSig, err := ecdsa.ParseDERSignature(sig)
	require.NoError(t, err)
	require.True(t, parsedSig.Verify(digest, priv.PubKey()), "executor verifyGroupSignature must accept bridge signature")

	// Empty consignment hash is a distinct signed message.
	emptyConfirm := &rtypes.ConfirmTx{TxHash: confirm.GetTxHash(), BtcTxProof: proof}
	emptyClaim, _, _, emptyConsignment, err := newWithdrawConfirmSignPayload(
		emptyConfirm, testWithdrawConfirmPending(3), testWithdrawConfirmAsset(3), testWithdrawConfirmRGB20Info())
	require.NoError(t, err)
	require.Empty(t, emptyConsignment)
	require.Empty(t, emptyClaim.ConsignmentHash)
	require.NotEqual(t, digest,
		rtypes.WithdrawConfirmSignDigest(burnHash, btcTxid, emptyConsignment))

	// The proof parser uses the same strict rules as the executor.
	parsed, err := btcproof.ParseTxStrict(proof.TxData)
	require.NoError(t, err)
	require.Equal(t, txHash, parsed.TxHash())
}

func Test_parseWithdrawConfirmClaim(t *testing.T) {
	txid := bytes.Repeat([]byte{0x22}, 32)
	consignment := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)

	burn, gotTxid, gotConsignment, err := parseWithdrawConfirmClaim(
		testWithdrawConfirmClaim(t, txid, consignment, 2))
	require.NoError(t, err)
	require.Equal(t, testWithdrawConfirmBurnHash(), burn)
	require.Equal(t, txid, gotTxid)
	require.Equal(t, consignment, gotConsignment)

	_, _, gotConsignment, err = parseWithdrawConfirmClaim(testWithdrawConfirmClaim(t, txid, nil, 0))
	require.NoError(t, err)
	require.Empty(t, gotConsignment)

	badCases := map[string]*withdrawConfirmSignPayload{
		"nil":                     nil,
		"invalid burn hex":        {BurnTxHash: "zz", BtcTxid: hex.EncodeToString(txid)},
		"short burn":              {BurnTxHash: hex.EncodeToString(txid[:31]), BtcTxid: hex.EncodeToString(txid)},
		"long burn":               {BurnTxHash: hex.EncodeToString(append(txid, 1)), BtcTxid: hex.EncodeToString(txid)},
		"invalid btc txid hex":    {BurnTxHash: hex.EncodeToString(txid), BtcTxid: "zz"},
		"short btc txid":          {BurnTxHash: hex.EncodeToString(txid), BtcTxid: hex.EncodeToString(txid[:31])},
		"invalid consignment hex": {BurnTxHash: hex.EncodeToString(txid), BtcTxid: hex.EncodeToString(txid), ConsignmentHash: "zz"},
		"short consignment hash":  {BurnTxHash: hex.EncodeToString(txid), BtcTxid: hex.EncodeToString(txid), ConsignmentHash: hex.EncodeToString(txid[:31])},
		"long consignment hash":   {BurnTxHash: hex.EncodeToString(txid), BtcTxid: hex.EncodeToString(txid), ConsignmentHash: hex.EncodeToString(append(txid, 1))},
	}
	for name, claim := range badCases {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := parseWithdrawConfirmClaim(claim)
			require.Error(t, err)
		})
	}
}

func Test_verifyWithdrawConfirmClaim(t *testing.T) {
	txid := bytes.Repeat([]byte{0x22}, 32)
	consignment := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)
	claim := testWithdrawConfirmClaim(t, txid, consignment, 2)
	burn, btcTxid, consignmentHash, err := parseWithdrawConfirmClaim(claim)
	require.NoError(t, err)
	pending := testWithdrawConfirmPending(2)
	withdraw := testWithdrawConfirmAsset(2)
	info := testWithdrawConfirmRGB20Info()
	require.NoError(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash, pending, withdraw, info))

	// valid with empty consignment hash
	emptyClaim := testWithdrawConfirmClaim(t, txid, nil, 2)
	emptyBurn, emptyTxid, emptyConsignment, err := parseWithdrawConfirmClaim(emptyClaim)
	require.NoError(t, err)
	require.NoError(t, verifyWithdrawConfirmClaim(emptyClaim, emptyBurn, emptyTxid, emptyConsignment,
		pending, withdraw, info))

	// nil argument guards
	require.ErrorContains(t, verifyWithdrawConfirmClaim(nil, burn, btcTxid, consignmentHash, pending, withdraw, info),
		"incomplete withdraw confirm claim")
	require.ErrorContains(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash, nil, withdraw, info),
		"incomplete withdraw confirm claim")
	require.ErrorContains(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash, pending, nil, info),
		"incomplete withdraw confirm claim")
	require.ErrorContains(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash, pending, withdraw, nil),
		"incomplete withdraw confirm claim")

	cases := []struct {
		name    string
		mutate  func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo)
		wantErr string
	}{
		{"not a withdraw action", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			p.ActionType = rtypes.TyDepositAsset
		}, "not a withdraw"},
		{"already confirmed", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			p.Confirmed = true
		}, "already confirmed"},
		{"burn hash mismatch", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			copy(b, bytes.Repeat([]byte{0x44}, 32))
		}, "burn tx hash mismatch"},
		{"claim generation mismatch", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			c.Generation++
		}, "generation mismatch"},
		{"withdraw generation mismatch", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			w.Generation++
		}, "generation mismatch"},
		{"not rgb20 asset", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			i.AssetKind = uint32(rtypes.CrossChainAssetBtc)
		}, "not an RGB20"},
		{"bad btc txid length", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			_ = tx
		}, "btc txid must be 32 bytes"},
		{"bad consignment length", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			_ = ch
		}, "consignment hash must be empty or 32 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := *claim
			p := proto.Clone(pending).(*rtypes.PendingTx)
			w := proto.Clone(withdraw).(*rtypes.WithdrawAsset)
			i := proto.Clone(info).(*rtypes.CrossChainInfo)
			bb := append([]byte(nil), burn...)
			bt := append([]byte(nil), btcTxid...)
			ch := append([]byte(nil), consignmentHash...)
			if tc.name == "bad btc txid length" {
				bt = make([]byte, 31)
			}
			if tc.name == "bad consignment length" {
				ch = make([]byte, 31)
			}
			tc.mutate(&c, bb, bt, ch, p, w, i)
			err := verifyWithdrawConfirmClaim(&c, bb, bt, ch, p, w, i)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// newWithdrawConfirmTestChain answers the chain queries performed by ensureWithdrawConfirmSigned
// and handleWithdrawConfirmSign: transaction detail (withdraw action), GetPendingTx,
// GetCrossChainInfo and GetWithdrawFinalState.
func newWithdrawConfirmTestChain(t *testing.T, pending *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset,
	info *rtypes.CrossChainInfo, finalState string, finalErr error) *typesmocks.Chain33Client {
	t.Helper()
	action := &rtypes.RgbxAction{
		Ty:    rtypes.TyWithdrawAsset,
		Value: &rtypes.RgbxAction_Withdraw{Withdraw: withdraw},
	}
	detail := &types.TransactionDetail{
		Tx:     &types.Transaction{Payload: types.Encode(action)},
		Height: 5,
		Index:  3,
	}
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryTransaction", mock.Anything, mock.Anything).Return(detail, nil)
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			switch in.GetFuncName() {
			case "GetPendingTx":
				return &types.Reply{IsOk: true, Msg: types.Encode(pending)}, nil
			case "GetCrossChainInfo":
				return &types.Reply{IsOk: true, Msg: types.Encode(info)}, nil
			case "GetWithdrawFinalState":
				if finalErr != nil {
					return nil, finalErr
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&types.ReplyString{Data: finalState})}, nil
			default:
				t.Fatalf("unexpected chain query %q", in.GetFuncName())
				return nil, nil
			}
		}, nil)
	return chain
}

func newWithdrawConfirmNotify(t *testing.T, claim *withdrawConfirmSignPayload, nonce uint64) *ltypes.TssSignNotify {
	t.Helper()
	payload, err := json.Marshal(claim)
	require.NoError(t, err)
	return &ltypes.TssSignNotify{
		TxType:       transactionTypeRgbxWithdrawConfirm,
		Payload:      payload,
		Signers:      []string{"signer-1"},
		SessionNonce: nonce,
	}
}

func Test_handleWithdrawConfirmSign_validationGates(t *testing.T) {
	btcTx, proof := testWithdrawConfirmBtcTx(t)
	_ = btcTx
	burn := testWithdrawConfirmBurnHash()
	pending := testWithdrawConfirmPending(2)
	withdraw := testWithdrawConfirmAsset(2)
	info := testWithdrawConfirmRGB20Info()
	txid, err := withdrawConfirmBtcTxid(&rtypes.ConfirmTx{TxHash: burn, BtcTxProof: proof})
	require.NoError(t, err)
	claim := testWithdrawConfirmClaim(t, txid, nil, 2)

	t.Run("invalid burn hash rejected before chain query", func(t *testing.T) {
		bad := *claim
		bad.BurnTxHash = "00"
		client := &neutrinoClient{ctx: context.Background(), mainChainGrpc: &typesmocks.Chain33Client{}}
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, &bad, 1))
		require.ErrorContains(t, err, "invalid withdraw confirm burn tx hash")
	})

	t.Run("final burn refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, withdrawFinalSettled, nil)
		client := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "already final on chain: settled")
	})

	t.Run("final state query error fails closed", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", errors.New("rpc down"))
		client := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "read withdraw final state: rpc down")
	})

	t.Run("non-rgb20 asset refused", func(t *testing.T) {
		btcInfo := testWithdrawConfirmRGB20Info()
		btcInfo.AssetKind = uint32(rtypes.CrossChainAssetBtc)
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, btcInfo, "", nil)
		client := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "not an RGB20")
	})

	t.Run("open burn passes final gate and requires session nonce", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		client := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 0))
		require.ErrorContains(t, err, "no session nonce")
		require.NotContains(t, err.Error(), "final")
	})
}

// Test_ensureWithdrawConfirmSigned_btcUnchanged proves BTC-class withdrawals stay on the old
// path: no threshold signature is attached or required.
func Test_ensureWithdrawConfirmSigned_btcUnchanged(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	pending := testWithdrawConfirmPending(0)
	pending.AssetSymbol = "BTC"
	withdraw := testWithdrawConfirmAsset(0)
	withdraw.AssetSymbol = "BTC"
	info := &rtypes.CrossChainInfo{
		AssetSymbol: "BTC",
		TssAddress:  "tb1qtestdkgaddress",
		Pubkey:      bytes.Repeat([]byte{0x02}, 33),
		AssetKind:   uint32(rtypes.CrossChainAssetBtc),
	}
	chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
	confirm := &rtypes.ConfirmTx{
		ActionType: rtypes.TyWithdrawAsset,
		TxHash:     testWithdrawConfirmBurnHash(),
		BtcTxProof: proof,
	}
	require.NoError(t, n.ensureWithdrawConfirmSigned(confirm))
	require.Empty(t, confirm.GetThresholdSig())
}

// Test_ensureWithdrawConfirmSigned_rgb20FailsClosedWithoutSigners proves an RGB20 confirm is
// never left unsigned for submission: with no TSS signers it returns an error and does not set
// ThresholdSig, and consecutive retries within the cooldown do not start another signing round.
func Test_ensureWithdrawConfirmSigned_rgb20FailsClosedWithoutSigners(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(2),
		testWithdrawConfirmRGB20Info(), "", nil)
	oldInterval := withdrawConfirmSignAttemptInterval
	withdrawConfirmSignAttemptInterval = 30 * time.Second
	defer func() { withdrawConfirmSignAttemptInterval = oldInterval }()

	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
	n.tss = &tssService{
		client:         n,
		materialsByGen: map[uint64]*generationKeyMaterial{2: {}},
	}
	confirm := &rtypes.ConfirmTx{
		ActionType: rtypes.TyWithdrawAsset,
		TxHash:     testWithdrawConfirmBurnHash(),
		BtcTxProof: proof,
	}
	err := n.ensureWithdrawConfirmSigned(confirm)
	require.ErrorContains(t, err, "no tss signers available")
	require.Empty(t, confirm.GetThresholdSig(), "an RGB20 confirm must never be marked signed on failure")

	// Same burn inside the cooldown: skipped without another signing round.
	err = n.ensureWithdrawConfirmSigned(confirm)
	require.ErrorIs(t, err, errWithdrawConfirmSignCooldown)
	require.Empty(t, confirm.GetThresholdSig())
}

// Test_ensureWithdrawConfirmSigned_refusesFinalBurn covers the coordinator-side terminal guard.
func Test_ensureWithdrawConfirmSigned_refusesFinalBurn(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	for _, state := range []string{withdrawFinalSettled, withdrawFinalReleased} {
		t.Run(state, func(t *testing.T) {
			chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(2),
				testWithdrawConfirmRGB20Info(), state, nil)
			n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
			n.tss = &tssService{client: n}
			confirm := &rtypes.ConfirmTx{
				ActionType: rtypes.TyWithdrawAsset,
				TxHash:     testWithdrawConfirmBurnHash(),
				BtcTxProof: proof,
			}
			err := n.ensureWithdrawConfirmSigned(confirm)
			require.ErrorContains(t, err, "already final on chain: "+state)
			require.Empty(t, confirm.GetThresholdSig())
		})
	}
}
