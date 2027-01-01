// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	drivers "github.com/33cn/chain33/system/consensus"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/chain33/util"
	"github.com/33cn/plugin/plugin/dapp/paracross/testnode"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// Independent mutable registries model the interval between a main-chain
// change and the corresponding block being replayed locally.
type proofRegistry struct {
	*quantumAPI
	nodes []string
	keys  map[string]string
}

func (r *proofRegistry) QueryChain(q *types.ChainExecutor) (types.Message, error) {
	var req pt.ReqParacrossNodeInfo
	if err := types.Decode(q.Param, &req); err != nil {
		return nil, err
	}
	if req.Title != r.cfg.GetTitle() {
		return nil, types.ErrInvalidParam
	}
	switch q.FuncName {
	case "GetNodeGroupAddrs":
		return &types.ReplyConfig{Value: strings.Join(r.nodes, ",")}, nil
	case "GetNodeAddrInfo":
		return &pt.ParaNodeAddrIdStatus{BlsPubKey: r.keys[req.Addr]}, nil
	}
	return nil, types.ErrNotFound
}

type proofRPC struct {
	types.Chain33Client
	registry *proofRegistry
}

func (r proofRPC) QueryChain(_ context.Context, q *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
	val, err := r.registry.QueryChain(q)
	if err != nil {
		return nil, err
	}
	return &types.Reply{IsOk: true, Msg: types.Encode(val)}, nil
}

func TestLegacyProofRotation(t *testing.T) {
	cfg := types.NewChain33Config(testnode.DefaultConfig)
	local := &proofRegistry{quantumAPI: &quantumAPI{cfg: cfg}, keys: make(map[string]string)}
	secp, err := crypto.Load("secp256k1", -1)
	require.NoError(t, err)
	driver, err := crypto.Load("bls", -1)
	require.NoError(t, err)
	var keys []crypto.PrivKey
	var voters []*blsClient
	for i := 0; i < 4; i++ {
		key, err := secp.GenKey()
		require.NoError(t, err)
		keys = append(keys, key)
		id := address.PubKeyToAddr(0, key.PubKey().Bytes())
		voter := &blsClient{selfID: id, cryptoCli: driver}
		voter.setBlsPriKey(key.Bytes())
		voters = append(voters, voter)
		local.nodes = append(local.nodes, id)
		local.keys[id] = common.ToHex(voter.blsPubKey.Bytes())
	}
	nodes := local.nodes
	main := &proofRegistry{quantumAPI: local.quantumAPI, nodes: nodes, keys: maps.Clone(local.keys)}
	rpc := new(typesmocks.Chain33Client)
	mockCommitMain(rpc, nodes[0])
	sub := &subConfig{AuthAccount: nodes[0], Bls: &blsConfig{BlsSign: true}}
	require.NoError(t, checkProofConfig(sub, driver))
	require.ErrorIs(t, checkProofConfig(sub, secp), types.ErrNotSupport)
	sub.Bls.ProofVersion = "pq-v1"
	require.ErrorIs(t, checkProofConfig(sub, driver), types.ErrNotSupport)
	sub.Bls.ProofVersion = legacyProofVersion
	p := &client{BaseClient: &drivers.BaseClient{}, grpcClient: proofRPC{rpc, main}, subCfg: sub, caughtUp: 1, blockSyncClient: &blockSyncClient{isSyncCaughtUpAtom: 1}}
	p.SetAPI(local)
	c := newCommitMsgCli(p, sub)
	p.commitMsgClient = c
	c.privateKey = keys[0]
	c.setInitChainHeight(12)
	c.consensHeight = 10
	c.minerSwitch = 1
	c.authAccountIn.Store(true)
	c.sendMsgCh = make(chan *types.Transaction, 1)
	b := newBlsClient(p, sub)
	p.blsSignCli = b
	require.ErrorIs(t, b.rcvCommitTx(nil), types.ErrInvalidParam)
	require.ErrorIs(t, b.rcvLeaderSyncTx(nil), types.ErrInvalidParam)
	require.False(t, b.isValidNodes(nodes[0][:8]))
	makeVotes := func(i int) (*types.Transaction, []*pt.ParacrossCommitAction) {
		t.Helper()
		acts := []*pt.ParacrossCommitAction{{Status: &pt.ParacrossNodeStatus{Height: 11, Title: cfg.GetTitle()}}, {Status: &pt.ParacrossNodeStatus{Height: 12, Title: cfg.GetTitle()}}}
		require.NoError(t, voters[i].blsSign(acts))
		sender := newCommitMsgCli(p, &subConfig{AuthAccount: nodes[i]})
		sender.privateKey = keys[i]
		tx, n, err := sender.createCommitMsgTxs(acts)
		require.NoError(t, err)
		require.Equal(t, int64(2), n)
		return tx, acts
	}
	var first *types.Transaction
	for _, i := range []int{0, 0, 2, 1} {
		tx, _ := makeVotes(i)
		require.NoError(t, b.rcvCommitTx(tx))
		integrateCommits(b.commitsPool, <-b.rcvCommitTxCh)
		if i == 0 {
			first = tx
			require.Len(t, b.commitsPool[11].Addrs, 1)
		}
		if i == 2 {
			require.False(t, isMostCommitDone(4, b.commitsPool, true, nodes[0]))
			require.Empty(t, filterDoneCommits(4, b.commitsPool))
		}
	}
	require.True(t, isMostCommitDone(4, b.commitsPool, true, nodes[0]))
	done := filterDoneCommits(4, b.commitsPool)
	require.Len(t, done, 2)
	require.Len(t, done[0].Addrs, 3)
	_, err = b.aggregateCommit2Action([]string{nodes[0], nodes[1], nodes[3]}, done)
	require.ErrorIs(t, err, pt.ErrParaNodeAddrNotExisted)
	_, err = b.aggregateCommit2Action(append(nodes, nodes[0]), done)
	require.ErrorIs(t, err, types.ErrInvalidParam)
	saved := done[0].Addrs[1]
	done[0].Addrs[1] = nodes[0]
	_, err = b.aggregateCommit2Action(nodes, done)
	require.ErrorIs(t, err, types.ErrInvalidParam)
	done[0].Addrs[1] = saved
	acts, err := b.aggregateCommit2Action(nodes, done)
	require.NoError(t, err)
	require.Equal(t, nodes[:3], util.GetAddrsByBitMap(nodes, acts[0].Bls.AddrsMap))
	require.Len(t, acts[0].Bls.Sign, 96)
	require.ErrorIs(t, b.checkMainProof(nodes, first), types.ErrInvalidParam)
	c.setCurrentTx(first)
	c.currentIsVote = true
	c.sendCommitActions(acts)
	require.Len(t, c.sendMsgCh, 1, "leader must be able to replace its P2P vote with an aggregate")
	tx := <-c.sendMsgCh
	require.False(t, c.currentIsVote)
	require.NoError(t, b.checkMainProof(nodes, tx))
	require.ErrorIs(t, b.rcvCommitTx(tx), types.ErrInvalidParam, "an aggregate is not a P2P vote")
	require.ErrorIs(t, b.checkMainProof([]string{nodes[0], nodes[1], nodes[3], nodes[2]}, tx), types.ErrNotSync)
	acts[0].Bls.AddrsMap = []byte{0x87}
	require.ErrorIs(t, b.verifyAggregates(nodes, acts, b.getBlsPubKey), types.ErrInvalidParam)
	// Repricing and retry must not reuse registry data across a key change.
	old := local.keys[nodes[0]]
	replacement, err := driver.GenKey()
	require.NoError(t, err)
	main.keys[nodes[0]] = common.ToHex(replacement.PubKey().Bytes())
	require.ErrorIs(t, b.checkMainProof(nodes, tx), pt.ErrBlsSignVerify)
	local.keys[nodes[0]] = main.keys[nodes[0]]
	require.ErrorIs(t, b.rcvCommitTx(first), pt.ErrBlsSignVerify)
	_, err = b.aggregateCommit2Action(nodes, done)
	require.ErrorIs(t, err, pt.ErrBlsSignVerify)
	voters[0].blsPriKey = replacement
	fresh, _ := makeVotes(0)
	require.NoError(t, b.rcvCommitTx(fresh))
	integrateCommits(b.commitsPool, <-b.rcvCommitTxCh)
	rotated, err := b.aggregateCommit2Action(nodes, filterDoneCommits(4, b.commitsPool))
	require.NoError(t, err)
	next, _, err := c.createCommitMsgTxs(rotated)
	require.NoError(t, err)
	require.NoError(t, b.checkMainProof(nodes, next))
	local.keys[nodes[0]], main.keys[nodes[0]] = old, old
	require.NoError(t, b.checkMainProof(nodes, tx))
	require.ErrorIs(t, b.checkMainProof(nodes, next), pt.ErrBlsSignVerify)
	require.NoError(t, b.rcvCommitTx(first))
	// Distinct valid signatures on different members are not one sender.
	group, err := first.GetTxGroup()
	require.NoError(t, err)
	require.NoError(t, group.SignN(1, types.SECP256K1, keys[1]))
	require.ErrorIs(t, b.rcvCommitTx(group.Tx()), types.ErrFromAddr)
	malformed := first.Clone()
	malformed.Nonce++
	require.ErrorIs(t, b.rcvCommitTx(malformed), types.ErrTxGroupHeader)
	require.ErrorIs(t, b.rcvCommitTx(&types.Transaction{GroupCount: 2}), types.ErrTxGroupCountLessThanTwo)
	require.False(t, validLegacyProof(nil, nodes[0]))
	require.False(t, validLegacyProof(&pt.ParacrossCommitBlsInfo{Sign: make([]byte, 97), Addrs: []string{nodes[0]}}, nodes[0]))
}
