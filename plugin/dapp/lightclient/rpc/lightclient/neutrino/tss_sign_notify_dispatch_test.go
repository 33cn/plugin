package neutrino

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"

	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	dispatchTestSelf    = "self"
	dispatchTestPeer    = "peer-2"
	dispatchTestSession = uint64(1)
)

func dispatchTestSigners() []string { return []string{dispatchTestSelf, dispatchTestPeer} }

func dispatchTestMaterial(t *testing.T) *generationKeyMaterial {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	return &generationKeyMaterial{
		Generation: 0,
		DKG: &cggmp.DKGResult{
			PubX: priv.PubKey().X().Bytes(),
			PubY: priv.PubKey().Y().Bytes(),
			Bks:  bksFromRanks(map[string]uint32{dispatchTestSelf: 0, dispatchTestPeer: 1}),
		},
		Refresh:   &cggmp.RefreshResult{Share: []byte{0x01}},
		PublicKey: priv.PubKey(),
		PkScript:  bumpTestPoolScript(),
	}
}

// dispatchTestService wires a tssService that would complete a signing round if it were entered,
// and counts how many sign tasks reached the signing worker.
func dispatchTestService(t *testing.T, n *neutrinoClient) (*tssService, *int32, func()) {
	t.Helper()
	if n == nil {
		n = &neutrinoClient{
			ctx:            context.Background(),
			signedPayments: &memSignedPaymentStore{},
			neutrinoCfg:    neutrino.Config{ChainParams: chaincfg.RegressionNetParams},
			cfg:            config{Tss: tssConfig{Threshold: 2}},
		}
	}
	svc := newTssService(n)
	svc.cfg.Threshold = 2
	svc.selfPeerId = dispatchTestSelf
	svc.currentGen = 0
	svc.materialsByGen = map[uint64]*generationKeyMaterial{0: dispatchTestMaterial(t)}
	svc.dkgCompleted.Store(true)

	var tasks int32
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case task := <-svc.signTaskCh:
				atomic.AddInt32(&tasks, 1)
				task.result <- &signResult{sig: []byte{0x30, 0x01}}
			case <-stop:
				return
			}
		}
	}()
	cleanup := func() {
		close(stop)
		<-done
	}
	return svc, &tasks, cleanup
}

func dispatchWalletDB(t *testing.T, n *neutrinoClient) func() {
	t.Helper()
	_, db, err := openWalletDB(t.TempDir(), "btcwallet.db")
	if err != nil {
		t.Skipf("walletdb unavailable: %v", err)
	}
	n.neutrinoCfg.Database = db
	return func() { _ = db.Close() }
}

func dispatchPendingTx(burn []byte) *rtypes.PendingTx {
	return &rtypes.PendingTx{
		ActionType:    rtypes.TyWithdrawAsset,
		Amount:        100_000,
		FeeRate:       1,
		TxHash:        burn,
		AssetSymbol:   rtypes.BTCSymbol,
		TargetAddress: bumpTestAddress,
		TxBlockHeight: 10,
	}
}

func newDispatchChain(t *testing.T, pending *rtypes.PendingTx, bumpItem *rtypes.BumpWithdrawFeeItem) *typesmocks.Chain33Client {
	t.Helper()
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryTransaction", mock.Anything, mock.Anything).
		Return(&types.TransactionDetail{Height: 5, Index: 3}, nil)
	chain.On("GetLastHeader", mock.Anything, mock.Anything).
		Return(&types.Header{Height: 100}, nil)
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			switch in.GetFuncName() {
			case "GetPendingTx":
				return &types.Reply{IsOk: true, Msg: types.Encode(pending)}, nil
			case "ListBumpWithdrawFeeRequests":
				items := []*rtypes.BumpWithdrawFeeItem{}
				if bumpItem != nil {
					items = append(items, bumpItem)
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&rtypes.BumpWithdrawFeeList{Items: items})}, nil
			default:
				t.Fatalf("unexpected chain query %q", in.GetFuncName())
				return nil, nil
			}
		}, nil)
	return chain
}

func newDispatchNotify(t *testing.T, txType string, tx *wire.MsgTx, amounts []int64, burn []byte) *ltypes.TssSignNotify {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, tx.SerializeNoWitness(&buf))
	return &ltypes.TssSignNotify{
		TxType:       txType,
		Payload:      burn,
		BtcTxData:    buf.Bytes(),
		InputAmounts: amounts,
		Signers:      dispatchTestSigners(),
		SessionNonce: dispatchTestSession,
	}
}

func publishDispatchNotify(svc *tssService, notify *ltypes.TssSignNotify) {
	svc.handleSignNotify(&types.TopicData{
		Topic: tssSignNotifyTopic,
		Data:  types.Encode(notify),
	})
}

// dispatchValidWithdrawTx builds a withdrawal-shaped tx paying the pending amount to the test
// target address, with a fee matching feeRate 1.
func dispatchValidWithdrawTx(t *testing.T, burn []byte) (*wire.MsgTx, []int64) {
	t.Helper()
	destAddr, err := btcutil.DecodeAddress(bumpTestAddress, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	destScript, err := txscript.PayToAddrScript(destAddr)
	require.NoError(t, err)
	opScript, err := txscript.NullDataScript(append([]byte(withdrawOpReturnPrefix), burn...))
	require.NoError(t, err)

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x51}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(0, opScript))
	tx.AddTxOut(wire.NewTxOut(100_000, destScript))
	fee := int64(tx.SerializeSize()+108) * 1
	return tx, []int64{100_000 + fee}
}

func dispatchTestClient(t *testing.T, chain *typesmocks.Chain33Client) *neutrinoClient {
	t.Helper()
	return &neutrinoClient{
		ctx:            context.Background(),
		mainChainGrpc:  chain,
		signedPayments: &memSignedPaymentStore{},
		neutrinoCfg:    neutrino.Config{ChainParams: chaincfg.RegressionNetParams},
		cfg:            config{Tss: tssConfig{Threshold: 2}},
	}
}

func TestHandleSignNotify_unknownTxTypeRefusedBeforeSigning(t *testing.T) {
	burn := bumpTestBurnHash()
	for _, txType := range []string{transactionTypeDeposit, "foo", ""} {
		t.Run(txType, func(t *testing.T) {
			svc, tasks, cleanup := dispatchTestService(t, nil)
			defer cleanup()
			tx, amounts := dispatchValidWithdrawTx(t, burn)
			publishDispatchNotify(svc, newDispatchNotify(t, txType, tx, amounts, burn))

			require.Zero(t, atomic.LoadInt32(tasks), "unknown TxType must never start a signing round")
			require.False(t, svc.client.hasSignedPayment(burn), "unknown TxType must not record a signed payment")
		})
	}
}

func TestHandleSignNotify_withdrawStillValidatedAndSigned(t *testing.T) {
	burn := bumpTestBurnHash()
	pending := dispatchPendingTx(burn)

	t.Run("valid withdraw signs and records", func(t *testing.T) {
		n := dispatchTestClient(t, newDispatchChain(t, pending, nil))
		defer dispatchWalletDB(t, n)()
		svc, tasks, cleanup := dispatchTestService(t, n)
		defer cleanup()

		tx, amounts := dispatchValidWithdrawTx(t, burn)
		publishDispatchNotify(svc, newDispatchNotify(t, transactionTypeWithdraw, tx, amounts, burn))

		require.Equal(t, int32(1), atomic.LoadInt32(tasks), "withdraw must still reach signing")
		require.True(t, n.hasSignedPayment(burn), "withdraw must still record the signed payment")
	})

	t.Run("invalid withdraw rejected before signing", func(t *testing.T) {
		n := dispatchTestClient(t, newDispatchChain(t, pending, nil))
		defer dispatchWalletDB(t, n)()
		svc, tasks, cleanup := dispatchTestService(t, n)
		defer cleanup()

		tx, amounts := dispatchValidWithdrawTx(t, burn)
		// Pay less than the pending amount: validation must reject it.
		tx.TxOut[len(tx.TxOut)-1].Value = 99_000
		publishDispatchNotify(svc, newDispatchNotify(t, transactionTypeWithdraw, tx, amounts, burn))

		require.Zero(t, atomic.LoadInt32(tasks), "invalid withdraw must not reach signing")
		require.False(t, n.hasSignedPayment(burn))
	})
}

func TestHandleSignNotify_bumpWithdrawStillWorks(t *testing.T) {
	burn := bumpTestBurnHash()
	item := &rtypes.BumpWithdrawFeeItem{
		TxHash: []byte("bump-request"), WithdrawalTxHash: burn, FeeRate: 10, OldFeeRate: 1,
	}
	n := dispatchTestClient(t, newDispatchChain(t, dispatchPendingTx(burn), item))
	defer dispatchWalletDB(t, n)()
	svc, tasks, cleanup := dispatchTestService(t, n)
	defer cleanup()

	tx, amounts, _ := buildBumpTx(t, burn, 10)
	prev, prevAmounts := bumpSignerPrevTx(t)
	notify := bumpSignerNotify(t, burn, item, prev, prevAmounts)
	notify.TxType = transactionTypeWithdraw
	notify.Signers = dispatchTestSigners()
	notify.SessionNonce = dispatchTestSession
	notify.InputAmounts = amounts
	var buf bytes.Buffer
	require.NoError(t, tx.SerializeNoWitness(&buf))
	notify.BtcTxData = buf.Bytes()
	publishDispatchNotify(svc, notify)

	require.Equal(t, int32(1), atomic.LoadInt32(tasks), "bump replacement must still reach signing")
	require.True(t, n.hasSignedPayment(burn), "bump replacement must still record the signed payment")
}

func TestHandleSignNotify_knownNonWithdrawTypesStillDispatched(t *testing.T) {
	burn := bumpTestBurnHash()
	tx, amounts := dispatchValidWithdrawTx(t, burn)

	t.Run("rgb20-deposit reaches its handler without signing on missing adapter", func(t *testing.T) {
		svc, tasks, cleanup := dispatchTestService(t, nil)
		defer cleanup()
		publishDispatchNotify(svc, newDispatchNotify(t, transactionTypeRgb20Deposit, tx, amounts, burn))
		require.Zero(t, atomic.LoadInt32(tasks))
		require.False(t, svc.client.hasSignedPayment(burn))
	})

	t.Run("test-sign refused when not enabled", func(t *testing.T) {
		svc, tasks, cleanup := dispatchTestService(t, nil)
		defer cleanup()
		publishDispatchNotify(svc, newDispatchNotify(t, transactionTypeTestSign, tx, amounts, burn))
		require.Zero(t, atomic.LoadInt32(tasks))
	})
}
