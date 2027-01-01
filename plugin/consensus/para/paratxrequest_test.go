// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package para

import (
	"testing"

	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/common/log"
	"github.com/stretchr/testify/mock"

	apimocks "github.com/33cn/chain33/client/mocks"
	_ "github.com/33cn/chain33/system"
	drivers "github.com/33cn/chain33/system/consensus"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/plugin/plugin/dapp/paracross/testnode"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/stretchr/testify/assert"
)

func init() {
	//types.Init("user.p.para.", nil)
	log.SetLogLevel("info")
}

func getPrivKey(t *testing.T) crypto.PrivKey {
	pk, err := common.FromHex("6da92a632ab7deb67d38c0f6560bcfed28167998f6496db64c258d5e8393a81b")
	assert.Nil(t, err)

	secp, err := crypto.Load(types.GetSignName("", types.SECP256K1), -1)
	assert.Nil(t, err)

	priKey, err := secp.PrivKeyFromBytes(pk)
	assert.Nil(t, err)
	return priKey
}

func mockCommitMain(rpc *typesmocks.Chain33Client, account string) {
	rpc.On("GetChainConfig", mock.Anything, mock.Anything).Return(&types.ChainConfigInfo{ChainID: 33, MinTxFeeRate: 100000}, nil)
	rpc.On("GetFork", mock.Anything, mock.Anything).Return(&types.Int64{Data: types.MaxHeight}, nil)
	rpc.On("GetLastHeader", mock.Anything, mock.Anything).Return(&types.Header{Height: 10}, nil)
	rpc.On("QueryChain", mock.Anything, mock.Anything).Return(&types.Reply{IsOk: true, Msg: types.Encode(&types.ReplyConfig{Value: account})}, nil)
}

func TestCalcCommitMsgTxs(t *testing.T) {
	cfg := types.NewChain33Config(testnode.DefaultConfig)
	api := new(apimocks.QueueProtocolAPI)
	api.On("GetConfig", mock.Anything).Return(cfg, nil)
	para := &client{BaseClient: &drivers.BaseClient{}}
	para.SetAPI(api)

	para.subCfg = new(subConfig)

	priKey := getPrivKey(t)
	client := &commitMsgClient{
		privateKey:  priKey,
		authAccount: address.PubKeyToAddr(0, priKey.PubKey().Bytes()),
		paraClient:  para,
	}
	para.commitMsgClient = client
	rpc := &typesmocks.Chain33Client{}
	mockCommitMain(rpc, client.authAccount)
	para.grpcClient = rpc
	nt1 := &pt.ParacrossNodeStatus{
		Height: 1,
		Title:  cfg.GetTitle(),
	}
	nt2 := &pt.ParacrossNodeStatus{
		Height: 2,
		Title:  cfg.GetTitle(),
	}
	commit1 := &pt.ParacrossCommitAction{Status: nt1}
	notify := []*pt.ParacrossCommitAction{commit1}
	tx, count, err := client.createCommitMsgTxs(notify)
	assert.Nil(t, err)
	assert.Equal(t, int64(1), count)
	assert.NotNil(t, tx)

	commit1 = &pt.ParacrossCommitAction{Status: nt2}
	notify = append(notify, commit1)
	tx, count, err = client.createCommitMsgTxs(notify)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), count)
	assert.NotNil(t, tx)

	group, err := tx.GetTxGroup()
	assert.NoError(t, err)
	assert.True(t, group.CheckSign(10))
	assert.Equal(t, client.authAccount, group.Txs[1].From())

}

//func TestGetConsensusStatus(t *testing.T) {
//	chain33Cfg := types.NewChain33Config(testnode.DefaultConfig)
//
//	api := new(apimocks.QueueProtocolAPI)
//	api.On("GetConfig", mock.Anything).Return(chain33Cfg, nil)
//	para := &client{BaseClient: &drivers.BaseClient{}}
//
//	para.subCfg = new(subConfig)
//	grpcClient := &typesmocks.Chain33Client{}
//	//grpcClient.On("GetFork", mock.Anything, &types.ReqKey{Key: []byte("ForkBlockHash")}).Return(&types.Int64{Data: 1}, errors.New("err")).Once()
//	para.grpcClient = grpcClient
//
//	client := &commitMsgClient{
//		paraClient: para,
//	}
//	para.commitMsgClient = client
//
//	block := &types.Block{
//		Height:     1,
//		MainHeight: 10,
//	}
//	getMockLastBlock(para, block)
//
//	status := &pt.ParacrossStatus{
//		Height: 1,
//	}
//
//	api.On("QueryChain", mock.Anything, mock.Anything, mock.Anything).Return(status, nil).Once()
//	detail := &types.BlockDetail{Block: block}
//	details := &types.BlockDetails{Items: []*types.BlockDetail{detail}}
//
//	api.On("GetBlocks", mock.Anything).Return(details, nil).Once()
//
//	para.SetAPI(api)
//	ret, err := client.getSelfConsensusStatus()
//
//	assert.Nil(t, err)
//	assert.Equal(t, int64(1), ret.Height)
//}

func TestSendCommitMsg(t *testing.T) {
	cfg := types.NewChain33Config(testnode.DefaultConfig)
	api := new(apimocks.QueueProtocolAPI)
	api.On("GetConfig", mock.Anything).Return(cfg, nil)
	para := &client{BaseClient: &drivers.BaseClient{}}
	para.SetAPI(api)

	grpcClient := &typesmocks.Chain33Client{}
	//grpcClient.On("GetFork", mock.Anything, &types.ReqKey{Key: []byte("ForkBlockHash")}).Return(&types.Int64{Data: 1}, errors.New("err")).Once()
	para.grpcClient = grpcClient
	commitCli := new(commitMsgClient)
	commitCli.paraClient = para
	commitCli.quit = make(chan struct{})

	commitCli.minerSwitch = 1
	commitCli.authAccountIn.Store(true)
	commitCli.privateKey = getPrivKey(t)
	commitCli.authAccount = address.PubKeyToAddr(0, commitCli.privateKey.PubKey().Bytes())
	mockCommitMain(grpcClient, commitCli.authAccount)
	tx, _, err := commitCli.createCommitMsgTxs([]*pt.ParacrossCommitAction{{Status: &pt.ParacrossNodeStatus{Title: cfg.GetTitle(), Height: 1}}})
	if !assert.NoError(t, err) {
		return
	}
	sent := make(chan struct{}, 2)
	grpcClient.On("SendTransaction", mock.Anything, tx).Run(func(mock.Arguments) { sent <- struct{}{} }).Return(nil, types.ErrNotFound).Once()
	grpcClient.On("SendTransaction", mock.Anything, tx).Run(func(mock.Arguments) { sent <- struct{}{} }).Return(&types.Reply{IsOk: true}, nil).Once()
	commitCli.paraClient.wg.Add(1)
	commitCli.sendMsgCh = make(chan *types.Transaction, 1)
	go commitCli.sendCommitMsg()
	defer func() { close(commitCli.quit); para.wg.Wait() }()
	commitCli.pushCommitTx(tx)
	for i := 0; i < 2; i++ {
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatal("commit not sent/retried")
		}
	}
}

func TestVerifyMainBlocks(t *testing.T) {
	hash0 := []byte("0")
	hash1 := []byte("1")
	hash2 := []byte("2")
	hash3 := []byte("3")
	//hash4 := []byte("4")
	//hash5 := []byte("5")
	hash6 := []byte("6")

	header1 := &types.Header{
		ParentHash: hash0,
		Hash:       hash1,
	}
	block1 := &types.ParaTxDetail{
		Type:   types.AddBlock,
		Header: header1,
	}

	header2 := &types.Header{
		ParentHash: hash1,
		Hash:       hash2,
	}
	block2 := &types.ParaTxDetail{
		Type:   types.AddBlock,
		Header: header2,
	}

	header3 := &types.Header{
		ParentHash: hash2,
		Hash:       hash3,
	}
	block3 := &types.ParaTxDetail{
		Type:   types.AddBlock,
		Header: header3,
	}

	//del3
	header4 := &types.Header{
		ParentHash: hash2,
		Hash:       hash3,
	}
	block4 := &types.ParaTxDetail{
		Type:   types.DelBlock,
		Header: header4,
	}
	//del2
	header5 := &types.Header{
		ParentHash: hash1,
		Hash:       hash2,
	}
	block5 := &types.ParaTxDetail{
		Type:   types.DelBlock,
		Header: header5,
	}

	header6 := &types.Header{
		ParentHash: hash1,
		Hash:       hash6,
	}
	block6 := &types.ParaTxDetail{
		Type:   types.AddBlock,
		Header: header6,
	}

	mainBlocks := &types.ParaTxDetails{
		Items: []*types.ParaTxDetail{block1, block2, block3, block4, block5, block6},
	}

	err := verifyMainBlocks(hash0, mainBlocks)
	assert.Equal(t, nil, err)
}
