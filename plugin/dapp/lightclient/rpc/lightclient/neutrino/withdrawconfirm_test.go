package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/33cn/chain33/system/crypto/tss"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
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

// testWithdrawConfirmAsset models the ORIGINAL withdrawal transaction payload as returned by
// QueryTransaction: Exec_Withdraw only writes the active generation into consensus state
// (PendingTx / state payload), so the original payload's Generation stays 0.
func testWithdrawConfirmAsset() *rtypes.WithdrawAsset {
	return &rtypes.WithdrawAsset{
		Amount:          100,
		DestinationAddr: "rgb:invoice",
		AssetSymbol:     rtypes.RGB20USDTSymbol,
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
		confirm, testWithdrawConfirmPending(3), testWithdrawConfirmAsset(), testWithdrawConfirmRGB20Info())
	require.NoError(t, err)
	require.Equal(t, confirm.GetTxHash(), burnHash)
	require.Equal(t, btcTxid, gotTxid)
	require.Equal(t, consignmentHash, gotConsignment)
	require.Equal(t, uint64(3), claim.Generation, "claim generation must come from pending state, not the original payload")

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

	// An empty consignment hash is rejected: RGB20 confirms must bind a 32-byte consignment hash.
	emptyConfirm := &rtypes.ConfirmTx{TxHash: confirm.GetTxHash(), BtcTxProof: proof}
	_, _, _, _, err = newWithdrawConfirmSignPayload(
		emptyConfirm, testWithdrawConfirmPending(3), testWithdrawConfirmAsset(), testWithdrawConfirmRGB20Info())
	require.ErrorContains(t, err, "consignment hash must be 32 bytes")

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

	_, _, _, err = parseWithdrawConfirmClaim(testWithdrawConfirmClaim(t, txid, nil, 0))
	require.ErrorContains(t, err, "consignment hash: empty")

	badCases := map[string]*withdrawConfirmSignPayload{
		"nil":                     nil,
		"invalid burn hex":        {BurnTxHash: "zz", BtcTxid: hex.EncodeToString(txid)},
		"short burn":              {BurnTxHash: hex.EncodeToString(txid[:31]), BtcTxid: hex.EncodeToString(txid)},
		"long burn":               {BurnTxHash: hex.EncodeToString(append(txid, 1)), BtcTxid: hex.EncodeToString(txid)},
		"invalid btc txid hex":    {BurnTxHash: hex.EncodeToString(txid), BtcTxid: "zz", ConsignmentHash: hex.EncodeToString(consignment)},
		"short btc txid":          {BurnTxHash: hex.EncodeToString(txid), BtcTxid: hex.EncodeToString(txid[:31]), ConsignmentHash: hex.EncodeToString(consignment)},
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
	withdraw := testWithdrawConfirmAsset()
	info := testWithdrawConfirmRGB20Info()
	require.Zero(t, withdraw.GetGeneration(), "original payload carries no generation")
	require.NoError(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash, pending, withdraw, info))

	// The original payload's Generation is irrelevant (always 0 after rotation); pending is the
	// state truth even if some client filled a different payload-level generation.
	otherPayloadGen := proto.Clone(withdraw).(*rtypes.WithdrawAsset)
	otherPayloadGen.Generation = 99
	require.NoError(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, consignmentHash,
		pending, otherPayloadGen, info))

	// empty consignment hash is rejected
	emptyConsignment := make([]byte, 0)
	require.ErrorContains(t, verifyWithdrawConfirmClaim(claim, burn, btcTxid, emptyConsignment,
		pending, withdraw, info), "consignment hash must be 32 bytes")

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
		{"withdraw amount mismatch", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			w.Amount++
		}, "amount mismatch"},
		{"pending asset symbol mismatch", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			i.AssetSymbol = "OTHER_ASSET"
		}, "asset symbol mismatch"},
		{"not rgb20 asset", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			i.AssetKind = uint32(rtypes.CrossChainAssetBtc)
		}, "not an RGB20"},
		{"bad btc txid length", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			_ = tx
		}, "btc txid must be 32 bytes"},
		{"bad consignment length", func(c *withdrawConfirmSignPayload, b, tx, ch []byte, p *rtypes.PendingTx, w *rtypes.WithdrawAsset, i *rtypes.CrossChainInfo) {
			_ = ch
		}, "consignment hash must be 32 bytes"},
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
	return newWithdrawConfirmNotifyWithSigners(t, claim, nonce, []string{"peer-a", "peer-b", "peer-c"})
}

func newWithdrawConfirmNotifyWithSigners(t *testing.T, claim *withdrawConfirmSignPayload, nonce uint64,
	signers []string) *ltypes.TssSignNotify {
	t.Helper()
	payload, err := json.Marshal(claim)
	require.NoError(t, err)
	return &ltypes.TssSignNotify{
		TxType:       transactionTypeRgbxWithdrawConfirm,
		Payload:      payload,
		Signers:      signers,
		SessionNonce: nonce,
	}
}

func Test_handleWithdrawConfirmSign_validationGates(t *testing.T) {
	btcTx, proof := testWithdrawConfirmBtcTx(t)
	_ = btcTx
	burn := testWithdrawConfirmBurnHash()
	pending := testWithdrawConfirmPending(2)
	withdraw := testWithdrawConfirmAsset()
	info := testWithdrawConfirmRGB20Info()
	txid, err := withdrawConfirmBtcTxid(&rtypes.ConfirmTx{TxHash: burn, BtcTxProof: proof})
	require.NoError(t, err)
	consignment := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)
	claim := testWithdrawConfirmClaim(t, txid, consignment, 2)

	newClient := func(chain *typesmocks.Chain33Client, store *memSignedPaymentStore) *neutrinoClient {
		if store == nil {
			store = &memSignedPaymentStore{}
			require.NoError(t, store.PutSignedPayout(burn, txid, consignment, []string{"peer-a", "peer-b", "peer-c"}))
		}
		return &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: store}
	}

	t.Run("invalid burn hash rejected before chain query", func(t *testing.T) {
		bad := *claim
		bad.BurnTxHash = "00"
		client := newClient(&typesmocks.Chain33Client{}, &memSignedPaymentStore{})
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, &bad, 1))
		require.ErrorContains(t, err, "invalid withdraw confirm burn tx hash")
	})

	t.Run("empty consignment hash rejected before chain query", func(t *testing.T) {
		bad := testWithdrawConfirmClaim(t, txid, nil, 2)
		client := newClient(&typesmocks.Chain33Client{}, &memSignedPaymentStore{})
		ts := &tssService{client: client}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, bad, 1))
		require.ErrorContains(t, err, "consignment hash: empty")
	})

	t.Run("final burn refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, withdrawFinalSettled, nil)
		ts := &tssService{client: newClient(chain, nil)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "already final on chain: settled")
	})

	t.Run("final state query error fails closed", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", errors.New("rpc down"))
		ts := &tssService{client: newClient(chain, nil)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "read withdraw final state: rpc down")
	})

	t.Run("non-rgb20 asset refused", func(t *testing.T) {
		btcInfo := testWithdrawConfirmRGB20Info()
		btcInfo.AssetKind = uint32(rtypes.CrossChainAssetBtc)
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, btcInfo, "", nil)
		ts := &tssService{client: newClient(chain, nil)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "not an RGB20")
	})

	t.Run("open burn passes final gate and requires session nonce", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		ts := &tssService{client: newClient(chain, nil)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 0))
		require.ErrorContains(t, err, "no session nonce")
		require.NotContains(t, err.Error(), "final")
	})

	t.Run("missing signed payout record refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		ts := &tssService{client: newClient(chain, &memSignedPaymentStore{})}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "no matching signed payout record")
	})

	t.Run("legacy marker only refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		store := &memSignedPaymentStore{signed: map[string]bool{string(burn): true}}
		ts := &tssService{client: newClient(chain, store)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "no matching signed payout record")
	})

	t.Run("fake btc txid refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		fakeTxid := bytes.Repeat([]byte{0xee}, 32)
		allowStore := &memSignedPaymentStore{}
		require.NoError(t, allowStore.PutSignedPayout(burn, fakeTxid, consignment, []string{"peer-a", "peer-b", "peer-c"}))
		ts := &tssService{client: newClient(chain, allowStore)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "no matching signed payout record")
	})

	t.Run("fake consignment hash refused", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		fakeCons := bytes.Repeat([]byte{0xdd}, rtypes.ConsignmentHashLen)
		store := &memSignedPaymentStore{}
		require.NoError(t, store.PutSignedPayout(burn, txid, fakeCons, []string{"peer-a", "peer-b", "peer-c"}))
		ts := &tssService{client: newClient(chain, store)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "no matching signed payout record")
	})

	t.Run("signed payout read error fails closed", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		store := &memSignedPaymentStore{readPayoutErr: errors.New("db down")}
		ts := &tssService{client: newClient(chain, store)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "read signed payout record: db down")
	})

	t.Run("recorded signer set differing from notify signers still passes payout gate", func(t *testing.T) {
		// A payout retry may produce a different valid signer set than the local record; a
		// participant holding an earlier exact-triple record must not refuse the confirm.
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		store := &memSignedPaymentStore{}
		require.NoError(t, store.PutSignedPayout(burn, txid, consignment, []string{"peer-x", "peer-y", "peer-z"}))
		ts := &tssService{client: newClient(chain, store)}
		notify := newWithdrawConfirmNotifyWithSigners(t, claim, 0, []string{"peer-a", "peer-b", "peer-c"})
		err := ts.handleWithdrawConfirmSign(notify)
		require.ErrorContains(t, err, "no session nonce")
		require.NotContains(t, err.Error(), "no matching signed payout record")
		require.NotContains(t, err.Error(), "signers do not match")
	})

	t.Run("retry with different signer subset passes payout gate", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		ts := &tssService{client: newClient(chain, nil)}
		notify := newWithdrawConfirmNotifyWithSigners(t, claim, 0, []string{"peer-a", "peer-b"})
		err := ts.handleWithdrawConfirmSign(notify)
		require.ErrorContains(t, err, "no session nonce")
		require.NotContains(t, err.Error(), "no matching signed payout record")
	})

	t.Run("legacy record without signer set passes payout gate", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		store := &memSignedPaymentStore{}
		require.NoError(t, store.PutSignedPayout(burn, txid, consignment, nil))
		ts := &tssService{client: newClient(chain, store)}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 0))
		require.ErrorContains(t, err, "no session nonce")
	})

	t.Run("matching signer set in any order reaches generation validation", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		n := newClient(chain, nil)
		ts := &tssService{
			client: n,
			cfg:    tssConfig{Threshold: 1},
			materialsByGen: map[uint64]*generationKeyMaterial{
				2: {
					Generation: 2,
					DKG:        &cggmp.DKGResult{Bks: map[string]*tss.BK{"other": {}}},
					Refresh:    &cggmp.RefreshResult{Share: []byte{0x01}},
				},
			},
		}
		notify := newWithdrawConfirmNotifyWithSigners(t, claim, 1, []string{"peer-c", "peer-a", "peer-b"})
		err := ts.handleWithdrawConfirmSign(notify)
		require.ErrorContains(t, err, "invalid signers for generation 2")
	})

	t.Run("original payload generation 0 signs with pending generation", func(t *testing.T) {
		chain := newWithdrawConfirmTestChain(t, pending, withdraw, info, "", nil)
		n := newClient(chain, nil)
		// Only pending generation 2 is present: the signer must select it (and reach the signer
		// combination check for generation 2), never the original payload's generation 0.
		ts := &tssService{
			client: n,
			cfg:    tssConfig{Threshold: 1},
			materialsByGen: map[uint64]*generationKeyMaterial{
				2: {
					Generation: 2,
					DKG:        &cggmp.DKGResult{Bks: map[string]*tss.BK{"other": {}}},
					Refresh:    &cggmp.RefreshResult{Share: []byte{0x01}},
				},
			},
		}
		err := ts.handleWithdrawConfirmSign(newWithdrawConfirmNotify(t, claim, 1))
		require.ErrorContains(t, err, "invalid signers for generation 2")
	})
}

// Test_ensureWithdrawConfirmSigned_btcUnchanged proves BTC-class withdrawals stay on the old
// path: no threshold signature is attached or required.
func Test_ensureWithdrawConfirmSigned_btcUnchanged(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	pending := testWithdrawConfirmPending(0)
	pending.AssetSymbol = "BTC"
	withdraw := testWithdrawConfirmAsset()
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
	chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(),
		testWithdrawConfirmRGB20Info(), "", nil)
	oldInterval := withdrawConfirmSignAttemptInterval
	withdrawConfirmSignAttemptInterval = 30 * time.Second
	defer func() { withdrawConfirmSignAttemptInterval = oldInterval }()

	burn := testWithdrawConfirmBurnHash()
	txid, err := withdrawConfirmBtcTxid(&rtypes.ConfirmTx{TxHash: burn, BtcTxProof: proof})
	require.NoError(t, err)
	consignmentHash := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)
	store := &memSignedPaymentStore{}
	require.NoError(t, store.PutSignedPayout(burn, txid, consignmentHash, []string{"peer-a", "peer-b", "peer-c"}))

	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: store}
	n.tss = &tssService{
		client:         n,
		materialsByGen: map[uint64]*generationKeyMaterial{2: {}},
	}
	confirm := &rtypes.ConfirmTx{
		ActionType:      rtypes.TyWithdrawAsset,
		TxHash:          burn,
		BtcTxProof:      proof,
		ConsignmentHash: consignmentHash,
	}
	err = n.ensureWithdrawConfirmSigned(confirm)
	require.ErrorContains(t, err, "no tss signers available for generation 2")
	require.Empty(t, confirm.GetThresholdSig(), "an RGB20 confirm must never be marked signed on failure")

	// Same burn inside the cooldown: skipped without another signing round.
	err = n.ensureWithdrawConfirmSigned(confirm)
	require.ErrorIs(t, err, errWithdrawConfirmSignCooldown)
	require.Empty(t, confirm.GetThresholdSig())
}

// Test_ensureWithdrawConfirmSigned_rgb20RefusesMissingConsignmentHash covers the coordinator-side
// F1 gate: an RGB20 confirm without a 32-byte consignment hash or without a matching signed
// payout record is never signed or submitted.
func Test_ensureWithdrawConfirmSigned_rgb20RefusesMissingConsignmentHash(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(),
		testWithdrawConfirmRGB20Info(), "", nil)
	burn := testWithdrawConfirmBurnHash()
	txid, err := withdrawConfirmBtcTxid(&rtypes.ConfirmTx{TxHash: burn, BtcTxProof: proof})
	require.NoError(t, err)
	consignmentHash := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)

	newTSS := func(n *neutrinoClient) {
		n.tss = &tssService{client: n, materialsByGen: map[uint64]*generationKeyMaterial{2: {}}}
	}

	t.Run("empty consignment hash refused", func(t *testing.T) {
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: &memSignedPaymentStore{}}
		newTSS(n)
		confirm := &rtypes.ConfirmTx{ActionType: rtypes.TyWithdrawAsset, TxHash: burn, BtcTxProof: proof}
		err := n.ensureWithdrawConfirmSigned(confirm)
		require.ErrorContains(t, err, "requires a 32-byte consignment hash")
		require.Empty(t, confirm.GetThresholdSig())
	})

	t.Run("missing signed payout record refused", func(t *testing.T) {
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: &memSignedPaymentStore{}}
		newTSS(n)
		confirm := &rtypes.ConfirmTx{ActionType: rtypes.TyWithdrawAsset, TxHash: burn, BtcTxProof: proof,
			ConsignmentHash: consignmentHash}
		err := n.ensureWithdrawConfirmSigned(confirm)
		require.ErrorContains(t, err, "no matching signed payout record")
		require.Empty(t, confirm.GetThresholdSig())
	})

	t.Run("wrong btc txid record refused", func(t *testing.T) {
		store := &memSignedPaymentStore{}
		require.NoError(t, store.PutSignedPayout(burn, bytes.Repeat([]byte{0xee}, 32), consignmentHash, []string{"peer-a", "peer-b", "peer-c"}))
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: store}
		newTSS(n)
		confirm := &rtypes.ConfirmTx{ActionType: rtypes.TyWithdrawAsset, TxHash: burn, BtcTxProof: proof,
			ConsignmentHash: consignmentHash}
		err := n.ensureWithdrawConfirmSigned(confirm)
		require.ErrorContains(t, err, "no matching signed payout record")
		require.Empty(t, confirm.GetThresholdSig())
	})

	t.Run("legacy record without signer set refused", func(t *testing.T) {
		store := &memSignedPaymentStore{}
		require.NoError(t, store.PutSignedPayout(burn, txid, consignmentHash, nil))
		n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: store}
		newTSS(n)
		confirm := &rtypes.ConfirmTx{ActionType: rtypes.TyWithdrawAsset, TxHash: burn, BtcTxProof: proof,
			ConsignmentHash: consignmentHash}
		err := n.ensureWithdrawConfirmSigned(confirm)
		require.ErrorContains(t, err, "missing signer set")
		require.Empty(t, confirm.GetThresholdSig())
	})
}

// Test_ensureWithdrawConfirmSigned_usesRecordedSigners proves the coordinator confirm round
// reuses the signer set recorded with the signed payout record (F1) and rejects it when it is
// not a legal combination for the withdrawal's generation.
func Test_ensureWithdrawConfirmSigned_usesRecordedSigners(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(),
		testWithdrawConfirmRGB20Info(), "", nil)
	burn := testWithdrawConfirmBurnHash()
	txid, err := withdrawConfirmBtcTxid(&rtypes.ConfirmTx{TxHash: burn, BtcTxProof: proof})
	require.NoError(t, err)
	consignmentHash := bytes.Repeat([]byte{0x33}, rtypes.ConsignmentHashLen)

	store := &memSignedPaymentStore{}
	require.NoError(t, store.PutSignedPayout(burn, txid, consignmentHash, []string{"peer-b", "peer-c", "peer-d"}))
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, signedPayments: store}
	n.tss = &tssService{
		client: n,
		cfg:    tssConfig{Threshold: 3},
		materialsByGen: map[uint64]*generationKeyMaterial{
			2: {
				Generation: 2,
				DKG: &cggmp.DKGResult{Bks: bksFromRanks(map[string]uint32{
					"peer-a": 0, "peer-b": 1, "peer-c": 1, "peer-d": 1,
				})},
				Refresh: &cggmp.RefreshResult{Share: []byte{0x01}},
			},
		},
	}
	confirm := &rtypes.ConfirmTx{
		ActionType:      rtypes.TyWithdrawAsset,
		TxHash:          burn,
		BtcTxProof:      proof,
		ConsignmentHash: consignmentHash,
	}
	err = n.ensureWithdrawConfirmSigned(confirm)
	require.ErrorContains(t, err, "recorded payout signers invalid for generation 2")
	require.Empty(t, confirm.GetThresholdSig())
}

// Test_ensureWithdrawConfirmSigned_refusesFinalBurn covers the coordinator-side terminal guard.
func Test_ensureWithdrawConfirmSigned_refusesFinalBurn(t *testing.T) {
	_, proof := testWithdrawConfirmBtcTx(t)
	for _, state := range []string{withdrawFinalSettled, withdrawFinalReleased} {
		t.Run(state, func(t *testing.T) {
			chain := newWithdrawConfirmTestChain(t, testWithdrawConfirmPending(2), testWithdrawConfirmAsset(),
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
