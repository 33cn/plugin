package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/33cn/chain33/client"
	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type commitTestWallet struct {
	client.QueueProtocolAPI
	key            crypto.PrivKey
	addr           string
	locked, mutate bool
	calls          int
}

func (w *commitTestWallet) ExecWalletFunc(_, method string, msg types.Message) (types.Message, error) {
	switch method {
	case "WalletGetAccountList":
		return &types.WalletAccounts{Wallets: []*types.WalletAccount{{Acc: &types.Account{Addr: w.addr}}}}, nil
	case "SignRawTx":
		w.calls++
		if w.locked {
			return nil, types.ErrWalletIsLocked
		}
		req := msg.(*types.ReqSignRawTx)
		if req.Addr != w.addr || req.AddressID != pq.AddressID || req.Expire != "0" || req.Privkey != "" {
			return nil, types.ErrInvalidParam
		}
		raw, err := common.FromHex(req.TxHex)
		if err != nil {
			return nil, err
		}
		var tx types.Transaction
		if err = types.Decode(raw, &tx); err != nil {
			return nil, err
		}
		if w.mutate {
			tx.Nonce++
		}
		tx.Fee++
		if err = tx.SignTx(types.EncodeSignID(leansphincs.ID, pq.AddressID), w.key); err != nil {
			return nil, err
		}
		return &types.ReplySignRawTx{TxHex: common.ToHex(types.Encode(&tx))}, nil
	default:
		panic("unexpected wallet call: " + method)
	}
}

func TestCommitSignerPQConfigAndRotation(t *testing.T) {
	k, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(pq.AddressID, k.PubKey().Bytes())
	for _, scheme := range []string{"", "secp256k1", "unknown"} {
		_, err = configuredCommitSigner(addr, scheme, "")
		require.Error(t, err)
	}
	other, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	_, err = configuredCommitSigner(addr, leansphincs.Name, common.ToHex(other.Bytes()))
	require.Error(t, err)
	s, err := configuredCommitSigner(addr, leansphincs.Name, common.ToHex(k.Bytes()))
	require.NoError(t, err)
	require.Equal(t, leansphincs.SigSize, s.EstimatedSignatureBytes())
	tx := &types.Transaction{Execer: []byte("lightclient"), Payload: make([]byte, 404)}
	tx.Fee, err = s.EstimateFee(tx, 12345)
	require.NoError(t, err)
	require.Nil(t, tx.Signature)
	require.NoError(t, s.Sign(tx))
	require.True(t, tx.CheckSign(-1))
	require.Equal(t, addr, tx.From())
	actual, err := tx.GetRealFee(12345)
	require.NoError(t, err)
	require.GreaterOrEqual(t, tx.Fee, actual)
	s.setKey(other)
	require.Error(t, s.Sign(&types.Transaction{}))
}

func TestCommitSignerPQWalletRetry(t *testing.T) {
	k, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	w := &commitTestWallet{key: k, locked: true}
	w.addr = address.PubKeyToAddr(pq.AddressID, k.PubKey().Bytes())
	s, err := configuredCommitSigner(w.addr, leansphincs.Name, "")
	require.NoError(t, err)
	chain, _ := newSuccessfulSubmitChain(t, map[string]int64{mainChainForkRgbx: 0, types.ForkQuantumV1: 11}, 10)
	n := &neutrinoClient{ctx: context.Background(), commitSigner: s, chain33Api: w, mainChainGrpc: chain}
	require.NoError(t, s.initWalletKey(n))
	require.Nil(t, s.getKey())
	require.ErrorIs(t, n.signCommitTx(&types.Transaction{}), ErrWaitingForMainChainForkActivation)
	require.Zero(t, w.calls)
	chain, submitted := newSuccessfulSubmitChain(t, map[string]int64{mainChainForkRgbx: 0, types.ForkQuantumV1: 11}, 11)
	n.mainChainGrpc = chain
	_, db, err := openWalletDB(t.TempDir(), "pq_retry.db")
	require.NoError(t, err)
	defer db.Close()
	n.neutrinoCfg = neutrino.Config{Database: db}
	burn := bytes.Repeat([]byte{3}, 32)
	p := &rtypes.PendingTx{TxHash: burn}
	msg := &rtypes.UnlockAsset{}
	_, err = n.submitSignedUnlockTx(p, msg)
	require.ErrorIs(t, err, types.ErrWalletIsLocked)
	require.Empty(t, *submitted)
	w.locked = false
	w.mutate = true
	_, err = n.submitSignedUnlockTx(p, msg)
	require.ErrorIs(t, err, types.ErrSign)
	require.Empty(t, *submitted)
	w.mutate = false
	hash, err := n.submitSignedUnlockTx(p, msg)
	require.NoError(t, err)
	saved, err := n.loadSignedUnlockTx(burn)
	require.NoError(t, err)
	require.True(t, saved.CheckSign(-1))
	require.Equal(t, hex.EncodeToString(saved.Hash()), hash)
	w.locked = true
	require.NoError(t, n.broadcastSignedUnlockTx(saved))
	require.Len(t, *submitted, 2)
	require.Equal(t, 3, w.calls)
	chain.AssertNumberOfCalls(t, "SendTransaction", 2)
	chain.On("QueryTransaction", mock.Anything, &types.ReqHash{Hash: saved.Hash()}).Return(&types.TransactionDetail{Tx: saved, Receipt: &types.ReceiptData{Ty: types.ExecOk}}, nil)
	detail, err := n.getTxDetail(saved.Hash())
	require.NoError(t, err)
	require.Equal(t, int32(types.ExecOk), detail.Receipt.Ty)
	require.ErrorIs(t, n.signCommitTx(&types.Transaction{}), types.ErrWalletIsLocked)
}

func TestCommitSignerLegacySunset(t *testing.T) {
	forks := map[string]int64{types.ForkQuantumSunset: 10}
	chain, _ := newSuccessfulSubmitChain(t, forks, 9)
	n := &neutrinoClient{ctx: context.Background(), commitSigner: newTestCommitSigner(t), mainChainGrpc: chain}
	require.NoError(t, n.signCommitTx(&types.Transaction{Execer: []byte("lightclient")}))
	n.mainChainGrpc, _ = newSuccessfulSubmitChain(t, forks, 10)
	tx := &types.Transaction{Execer: []byte("lightclient")}
	require.ErrorIs(t, n.signCommitTx(tx), types.ErrQuantumSunset)
	require.Nil(t, tx.Signature)
}
