// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/33cn/chain33/common/address"
	drivers "github.com/33cn/chain33/system/consensus"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/plugin/plugin/dapp/paracross/testnode"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Real PQ wallet, local drivers already online, simulated main chain at a
// different ChainID with an earlier sunset and a tight transaction fee cap.
func testMainFirst(t *testing.T, p *client, acts []*pt.ParacrossCommitAction) {
	t.Helper()
	c := p.commitMsgClient
	cfg := p.GetAPI().GetConfig()
	c.setInitChainHeight(1)
	require.False(t, cfg.IsFork(1, types.ForkQuantumSunset))
	require.ErrorIs(t, checkProofConfig(&subConfig{AuthAccount: c.authAccount, Bls: &blsConfig{BlsSign: true}}, p.blsSignCli.cryptoCli), types.ErrNotSupport)
	const rate = 100000
	rpc := new(typesmocks.Chain33Client)
	p.grpcClient = rpc
	info := &types.ChainConfigInfo{ChainID: cfg.GetChainID() + 1, MinTxFeeRate: rate, MaxTxFee: 10 * rate}
	tip := &types.Header{Height: 99}
	list := &types.Reply{IsOk: true, Msg: types.Encode(&types.ReplyConfig{Value: c.authAccount})}
	rpc.On("GetChainConfig", mock.Anything, mock.Anything).Return(info, nil)
	rpc.On("GetLastHeader", mock.Anything, mock.Anything).Return(tip, nil)
	rpc.On("GetFork", mock.Anything, mock.MatchedBy(func(q *types.ReqKey) bool { return string(q.Key) == types.ForkQuantumV1 })).Return(&types.Int64{Data: 95}, nil)
	rpc.On("GetFork", mock.Anything, mock.MatchedBy(func(q *types.ReqKey) bool { return string(q.Key) == types.ForkQuantumSunset })).Return(&types.Int64{Data: 100}, nil)
	rpc.On("QueryChain", mock.Anything, mock.Anything).Return(list, nil)
	old := newCommitMsgCli(p, &subConfig{AuthAccount: address.PubKeyToAddr(0, getPrivKey(t).PubKey().Bytes())})
	_, err := old.mainCommitPolicy()
	require.ErrorIs(t, err, types.ErrQuantumSunset)
	tx, n, err := c.createCommitMsgTxs(acts)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Zero(t, tx.GroupCount)
	require.Empty(t, tx.Header)
	require.Empty(t, tx.Next)
	require.Equal(t, info.ChainID, tx.ChainID)
	require.True(t, tx.CheckSign(1))
	policy, err := c.mainCommitPolicy()
	require.NoError(t, err)
	require.Equal(t, int64(100), policy.mainHeight)
	require.ErrorIs(t, policy.checkSigned(tx, nil, old.authAccount), types.ErrFromAddr)
	want := tx.Clone()
	want.Nonce++
	require.ErrorIs(t, policy.checkSigned(tx, []*types.Transaction{want}, c.authAccount), types.ErrInvalidParam)
	policy.chainID--
	require.ErrorIs(t, policy.checkSigned(tx, nil, c.authAccount), types.ErrTxChainID)
	info.MaxTxFee = rate
	_, _, err = c.createCommitMsgTxs(acts)
	require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
	info.MaxTxFee = 0
	_, _, err = c.createCommitMsgTxs([]*pt.ParacrossCommitAction{{Status: acts[0].Status, Bls: &pt.ParacrossCommitBlsInfo{}}})
	require.ErrorIs(t, err, types.ErrInvalidParam)
	list.Msg = types.Encode(&types.ReplyConfig{Value: "prefix" + c.authAccount + ",other"})
	_, err = c.mainCommitPolicy()
	require.ErrorIs(t, err, pt.ErrParaNodeAddrNotExisted)
	// A main-chain rollback both invalidates the pending range and moves
	// the next admission height back to before PQ activation.
	c.updateMainConsensusHeight(3)
	c.setCurrentTx(tx)
	c.sendingHeight = 4
	tip.Height = 93
	c.updateMainConsensusHeight(1)
	require.Nil(t, c.getCurrentTx())
	require.Equal(t, int64(-1), c.sendingHeight)
	require.Len(t, c.resetCh, 1)
	_, err = c.mainCommitPolicy()
	require.ErrorIs(t, err, types.ErrNotSupport)
	list.Msg = types.Encode(&types.ReplyConfig{Value: old.authAccount})
	_, err = old.mainCommitPolicy()
	require.NoError(t, err)
}

func TestCommitReprice(t *testing.T) {
	cfg := types.NewChain33Config(testnode.DefaultConfig)
	rpc := new(typesmocks.Chain33Client)
	p := &client{BaseClient: &drivers.BaseClient{}, grpcClient: rpc}
	p.SetAPI(&quantumAPI{cfg: cfg})
	key := getPrivKey(t)
	c := newCommitMsgCli(p, &subConfig{AuthAccount: address.PubKeyToAddr(0, key.PubKey().Bytes())})
	c.privateKey = key
	c.sendMsgCh = make(chan *types.Transaction, 1)
	c.minerSwitch = 1
	c.authAccountIn.Store(true)
	c.txFeeRate = 100000
	mockCommitMain(rpc, c.authAccount)
	acts := []*pt.ParacrossCommitAction{{Status: &pt.ParacrossNodeStatus{Title: cfg.GetTitle(), Height: 1}}}
	tx, _, err := c.createCommitMsgTxs(acts)
	require.NoError(t, err)
	rpc.On("SendTransaction", mock.Anything, tx).Return(nil, status.Error(codes.Unknown, types.ErrTxFeeTooLow.Error())).Once()
	require.ErrorIs(t, c.sendCommitTxOut(tx), types.ErrTxFeeTooLow)
	rpc.On("SendTransaction", mock.Anything, tx).Return(&types.Reply{Msg: []byte(types.ErrTxFeeTooLow.Error())}, nil).Once()
	rpc.On("GetProperFee", mock.Anything, mock.Anything).Return(&types.ReplyProperFee{ProperFee: 200000}, nil).Once()
	p.wg.Add(1)
	go c.sendCommitMsg()
	defer func() { close(c.quit); p.wg.Wait() }()
	c.pushCommitTx(tx)
	select {
	case <-c.resetCh:
	case <-time.After(5 * time.Second):
		t.Fatal("fee increase did not request a rebuild")
	}
	require.Equal(t, int64(200000), atomic.LoadInt64(&c.txFeeRate))
	updated, _, err := c.createCommitMsgTxs(acts)
	require.NoError(t, err)
	require.Greater(t, updated.Fee, tx.Fee)
	require.NotEqual(t, tx.Hash(), updated.Hash())
	require.True(t, updated.CheckSign(1))
	require.True(t, types.IsParaExecName(string(updated.Execer)))
	block := &types.ParaTxDetail{TxDetails: []*types.TxDetail{{Tx: tx, Receipt: &types.ReceiptData{Ty: types.ExecOk}}}}
	require.False(t, c.checkTxIn(block, updated))
	require.True(t, c.checkTxIn(block, tx))
	c.onWalletStatus(&types.WalletStatus{IsWalletLock: true})
	require.Zero(t, atomic.LoadInt32(&c.minerSwitch))
}
