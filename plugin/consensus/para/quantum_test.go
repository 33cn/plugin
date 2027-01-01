// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"os"
	"os/exec"
	"testing"
	"time"

	chainclient "github.com/33cn/chain33/client"
	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/common/log"
	"github.com/33cn/chain33/rpc/grpcclient"
	drivers "github.com/33cn/chain33/system/consensus"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	coretest "github.com/33cn/chain33/util/testnode"
	"github.com/33cn/plugin/plugin/dapp/paracross/testnode"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/stretchr/testify/require"
)

// Both driver registries are process-global. Don't change activation heights
// for unrelated tests (including tests that start their own Chain33 node).
func TestParaQuantum(t *testing.T) {
	if os.Getenv("PARA_PQ_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestParaQuantum$", "-test.v", "-test.timeout=120s")
		cmd.Env = append(os.Environ(), "PARA_PQ_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	log.SetLogLevel("error")
	cfg := types.NewChain33Config(testnode.DefaultConfig)
	cfg.SetFork(types.ForkQuantumV1, 0)
	cfg.SetFork(types.ForkQuantumSunset, 2)
	mainCfg := coretest.GetDefaultConfig()
	mainCfg.SetFork(types.ForkQuantumV1, 0)
	const mainSunset = 7
	mainCfg.SetFork(types.ForkQuantumSunset, mainSunset)
	m := mainCfg.GetModuleConfig()
	m.Address = &address.Config{EnableHeight: map[string]int64{"pq": 0}}
	m.Crypto = &crypto.Config{EnableTypes: []string{"secp256k1", "leansphincs", "bls"}, EnableHeight: map[string]int64{"leansphincs": 0}}
	node := coretest.NewWithConfig(mainCfg, nil)
	defer node.Close()
	node.Listen()
	api := node.GetAPI()
	driver, err := crypto.Load("leansphincs", 0)
	require.NoError(t, err)
	key, err := driver.GenKey()
	require.NoError(t, err)
	reply, err := api.ExecWalletFunc("wallet", "WalletImportPrivkey", &types.ReqWalletImportPrivkey{Privkey: common.ToHex(key.Bytes()), Label: "para-pq", AddressID: types.PQAddressID})
	require.NoError(t, err)
	auth := reply.(*types.WalletAccount).Acc.Addr
	require.Equal(t, address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes()), auth)
	wait := func(tx *types.Transaction) {
		t.Helper()
		var detail *types.TransactionDetail
		require.Eventually(t, func() bool {
			d, e := api.QueryTx(&types.ReqHash{Hash: tx.Hash()})
			detail = d
			return e == nil && d.GetReceipt() != nil
		}, 12*time.Second, 50*time.Millisecond)
		require.Equal(t, int32(types.ExecOk), detail.Receipt.Ty, "%v", detail.Receipt)
	}
	submit := func(tx *types.Transaction) {
		t.Helper()
		r, err := api.SendTx(tx)
		require.NoError(t, err)
		require.True(t, r.GetIsOk(), "%s", r.GetMsg())
		wait(tx)
	}
	groupKey := "paracross-nodes-" + cfg.GetTitle()
	submit(util.CreateCoinsTx(mainCfg, node.GetGenesisKey(), node.GetHotAddress(), 10*types.DefaultCoinPrecision))
	submit(util.CreateCoinsTx(mainCfg, node.GetGenesisKey(), auth, 10*types.DefaultCoinPrecision))
	submit(util.CreateManageTx(mainCfg, node.GetHotKey(), groupKey, "add", node.GetHotAddress()))
	rpc, err := grpcclient.NewMainChainClient(cfg, m.RPC.GrpcBindAddr)
	require.NoError(t, err)
	newClient := func() *client {
		p := &client{BaseClient: &drivers.BaseClient{}, cfg: &types.Consensus{}, subCfg: &subConfig{AuthAccount: auth}, minerPrivateKey: getPrivKey(t), grpcClient: rpc}
		p.SetAPI(&quantumAPI{api, cfg})
		p.blsSignCli = newBlsClient(p, p.subCfg)
		p.commitMsgClient = newCommitMsgCli(p, p.subCfg)
		p.blockSyncClient = &blockSyncClient{paraClient: p}
		p.commitMsgClient.onWalletStatus(&types.WalletStatus{})
		require.Equal(t, int32(1), p.commitMsgClient.minerSwitch)
		require.Nil(t, p.commitMsgClient.privateKey)
		return p
	}
	a, b := newClient(), newClient()
	blocks := replayMiners(t, cfg, mainCfg, node, a, b)
	var acts []*pt.ParacrossCommitAction
	for _, block := range blocks {
		acts = append(acts, &pt.ParacrossCommitAction{Status: &pt.ParacrossNodeStatus{Title: cfg.GetTitle(), Height: block.Height, BlockHash: block.Hash(cfg), MainBlockHash: block.MainHash, MainBlockHeight: block.MainHeight, PreBlockHash: block.ParentHash, PreStateHash: zeroHash[:], StateHash: zeroHash[:]}})
	}
	// Submit genesis under the pre-sunset identity. Only the main chain's
	// height governs admission, even though para miners have already switched.
	old := newCommitMsgCli(b, &subConfig{AuthAccount: node.GetHotAddress()})
	old.privateKey = node.GetHotKey()
	old.setInitChainHeight(3)
	legacy, _, err := old.createCommitMsgTxs(acts[:1])
	require.NoError(t, err)
	require.True(t, legacy.CheckSign(4))
	require.Equal(t, node.GetHotAddress(), legacy.From())
	require.NoError(t, old.sendCommitTxOut(legacy))
	wait(legacy)
	_, _, err = a.commitMsgClient.createCommitMsgTxs(acts[1:2])
	require.ErrorIs(t, err, pt.ErrParaNodeAddrNotExisted)
	submit(util.CreateManageTx(mainCfg, node.GetHotKey(), groupKey, "delete", node.GetHotAddress()))
	submit(util.CreateManageTx(mainCfg, node.GetHotKey(), groupKey, "add", auth))
	_, _, err = old.createCommitMsgTxs(acts[1:2])
	require.ErrorIs(t, err, types.ErrQuantumSunset)
	for i, batch := range [][]*pt.ParacrossCommitAction{acts[1:2], acts[2:]} {
		c := a.commitMsgClient
		if i == 1 {
			c = newClient().commitMsgClient
		} // restart: same wallet identity, no private key export
		c.setInitChainHeight(3)
		require.NoError(t, c.GetProperFeeRate())
		tx, n, err := c.createCommitMsgTxs(batch)
		require.NoError(t, err)
		require.Equal(t, int64(len(batch)), n)
		require.NoError(t, tx.Check(mainCfg, mainSunset, mainCfg.GetMinTxFeeRate(), mainCfg.GetMaxTxFee(mainSunset)))
		require.NoError(t, c.sendCommitTxOut(tx))
		members := []*types.Transaction{tx}
		if n > 1 {
			g, err := tx.GetTxGroup()
			require.NoError(t, err)
			members = g.Txs
		}
		for _, member := range members {
			require.True(t, member.CheckSign(mainSunset))
			require.Equal(t, auth, member.From())
			require.Equal(t, mainCfg.GetChainID(), member.ChainID)
			wait(member)
		}
		stat, err := api.QueryChain(&types.ChainExecutor{Driver: pt.ParaX, FuncName: "GetTitle", Param: types.Encode(&types.ReqString{Data: cfg.GetTitle()})})
		require.NoError(t, err)
		require.Equal(t, batch[n-1].Status.Height, stat.(*pt.ParacrossStatus).Height)
	}
	testCommitFees(t, mainCfg, key, a.commitMsgClient, acts[0])
	testMainFirst(t, newClient(), acts[1:3])
}

type quantumAPI struct {
	chainclient.QueueProtocolAPI
	cfg *types.Chain33Config
}

func (a *quantumAPI) GetConfig() *types.Chain33Config { return a.cfg }

func replayMiners(t *testing.T, cfg, mainCfg *types.Chain33Config, node *coretest.Chain33Mock, a, b *client) []*types.Block {
	t.Helper()
	genesis := &types.Block{MainHash: node.GetBlock(0).Hash(mainCfg), StateHash: zeroHash[:]}
	var reference []*types.Block
	for _, p := range []*client{a, b, a} {
		chain := []*types.Block{genesis}
		for h := int64(1); h <= 3; h++ {
			main := node.GetBlock(h)
			block, err := p.blockSyncClient.buildBlock(chain[h-1], &pt.ParaLocalDbBlock{MainHash: main.Hash(mainCfg), MainHeight: h, BlockTime: main.BlockTime})
			require.NoError(t, err)
			detail := &types.BlockDetail{Block: block, Receipts: []*types.ReceiptData{{Ty: types.ExecOk}}}
			require.NoError(t, p.CheckBlock(chain[h-1], detail))
			miner := block.Txs[0]
			require.True(t, miner.CheckSign(h))
			if h == 1 {
				old := miner.Clone()
				old.Signature = nil
				old.Fee = 0
				require.NoError(t, old.SetRealFee(cfg.GetMinTxFeeRate()))
				require.NoError(t, old.SignTx(types.SECP256K1, getPrivKey(t)))
				require.Equal(t, types.Encode(old), types.Encode(miner))
			} else {
				require.Equal(t, types.EncodeSignID(types.PQCryptoID, types.PQAddressID), miner.Signature.Ty)
				fee, err := miner.GetRealFee(cfg.GetMinTxFeeRate())
				require.NoError(t, err)
				require.GreaterOrEqual(t, miner.Fee, fee)
				miner.ChainID++
				require.ErrorIs(t, p.CheckBlock(chain[h-1], detail), types.ErrTxChainID)
				miner.ChainID--
				miner.Signature.Signature[0] ^= 1
				require.ErrorIs(t, p.CheckBlock(chain[h-1], detail), types.ErrSign)
				miner.Signature.Signature[0] ^= 1
				changed := miner.Clone()
				changed.Fee++
				k, err := pqMinerKey(h)
				require.NoError(t, err)
				require.NoError(t, changed.SignTx(miner.Signature.Ty, k))
				block.Txs[0] = changed
				require.ErrorIs(t, p.CheckBlock(chain[h-1], detail), types.ErrInvalidParam)
				block.Txs[0] = miner
				block.MainHeight++
				require.ErrorIs(t, p.CheckBlock(chain[h-1], detail), types.ErrInvalidParam)
				block.MainHeight--
			}
			if reference != nil {
				require.Equal(t, types.Encode(reference[h].Txs[0]), types.Encode(miner))
				require.Equal(t, reference[h].TxHash, block.TxHash)
				require.Equal(t, reference[h].Hash(cfg), block.Hash(cfg))
			}
			chain = append(chain, block)
		}
		reference = chain
	}
	return reference
}

func testCommitFees(t *testing.T, cfg *types.Chain33Config, key crypto.PrivKey, c *commitMsgClient, act *pt.ParacrossCommitAction) {
	t.Helper()
	id := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
	rate := cfg.GetMinTxFeeRate() * 2
	for _, bad := range []int32{types.PQCryptoID, types.EncodeSignID(types.SECP256K1, types.PQAddressID), types.ED25519} {
		_, err := pt.CreateRawCommitTxForSign(cfg.GetChainID(), act, pt.ParaX, rate, bad)
		require.ErrorIs(t, err, types.ErrNotSupport)
	}
	for _, target := range []int{7999, 8000} {
		// Pad a real Commit inside the protobuf, not outside the signed envelope.
		status := &pt.ParacrossNodeStatus{Title: act.Status.Title, BlockHash: zeroHash[:]}
		var tx *types.Transaction
		pad := 0
		for attempt := 0; attempt < 6; attempt++ {
			status.TxResult = make([]byte, pad)
			var err error
			tx, err = pt.CreateRawCommitTxForSign(cfg.GetChainID(), &pt.ParacrossCommitAction{Status: status}, pt.ParaX, rate, id)
			require.NoError(t, err)
			tx.Nonce = 1
			require.NoError(t, tx.SignTx(id, key))
			delta := target - len(types.Encode(tx))
			if delta == 0 {
				break
			}
			pad += delta
			require.GreaterOrEqual(t, pad, 0)
		}
		require.Len(t, types.Encode(tx), target)
		require.True(t, tx.CheckSign(7))
		fee, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		require.Equal(t, int64(target/1000+1)*rate, fee)
		require.NoError(t, tx.Check(cfg, 7, rate, tx.Fee))
		require.ErrorIs(t, tx.Check(cfg, 7, rate, tx.Fee-1), types.ErrTxFeeTooHigh)
		tx.Fee = fee - 1
		require.ErrorIs(t, tx.Check(cfg, 7, rate, 0), types.ErrTxFeeTooLow)
	}
	for _, hint := range []bool{false, true} {
		first, err := pt.CreateRawCommitTx4MainChain(cfg, act, pt.ParaX, 0)
		require.NoError(t, err)
		second, err := pt.CreateRawCommitTx4MainChain(cfg, act, pt.ParaX, 0)
		require.NoError(t, err)
		if hint {
			second.Signature = &types.Signature{Ty: id}
		}
		group, err := types.CreateTxGroup([]*types.Transaction{first, second}, cfg.GetMinTxFeeRate())
		require.NoError(t, err)
		require.NoError(t, group.SignN(0, types.SECP256K1, getPrivKey(t)))
		before := types.Encode(group.Tx())
		response, err := c.paraClient.GetAPI().ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{Addr: c.authAccount, TxHex: common.ToHex(before), Expire: "120s", Index: 2})
		require.Equal(t, before, types.Encode(group.Tx()))
		if !hint {
			require.ErrorIs(t, err, types.ErrTxFeeTooLow)
			// Signing the entire underquoted group is allowed to reprice it.
			all, err := c.walletSignCommit(group.Tx())
			require.NoError(t, err)
			rebuilt, err := all.GetTxGroup()
			require.NoError(t, err)
			require.True(t, rebuilt.CheckSign(7))
			require.Greater(t, rebuilt.Txs[0].Fee, first.Fee)
			require.NotEqual(t, first.Header, rebuilt.Txs[0].Header)
			require.NoError(t, all.Check(cfg, 7, cfg.GetMinTxFeeRate(), 0))
			continue
		}
		require.NoError(t, err)
		data, err := common.FromHex(response.(*types.ReplySignRawTx).TxHex)
		require.NoError(t, err)
		var carrier types.Transaction
		require.NoError(t, types.Decode(data, &carrier))
		mixed, err := carrier.GetTxGroup()
		require.NoError(t, err)
		require.True(t, mixed.CheckSign(6))
		require.Equal(t, types.Encode(first), types.Encode(mixed.Txs[0]))
		require.Equal(t, c.authAccount, mixed.Txs[1].From())
		require.NoError(t, carrier.Check(cfg, 6, cfg.GetMinTxFeeRate(), 0))
		require.ErrorIs(t, carrier.Check(cfg, 7, cfg.GetMinTxFeeRate(), 0), types.ErrQuantumSunset)
	}
}
