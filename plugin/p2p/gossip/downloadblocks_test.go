// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gossip

import (
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

func newDownloadBlockTestJob(names ...string) (*DownloadJob, []*Peer) {
	peerInfos := &PeerInfos{infos: make(map[string]*types.Peer)}
	node := &Node{nodeInfo: &NodeInfo{peerInfos: peerInfos}}
	cli := &Cli{network: &P2p{node: node}}
	peers := make([]*Peer, 0, len(names))
	for _, name := range names {
		peer := &Peer{node: node, name: name, isclose: 1}
		peers = append(peers, peer)
		peerInfos.infos[name] = &types.Peer{
			Name:   name,
			Header: &types.Header{Height: 100},
		}
	}
	return NewDownloadJob(cli, peers), peers
}

func newDownloadBlockTestInv(height int64) *types.Inventory {
	return &types.Inventory{Ty: msgBlock, Height: height}
}

func waitDownloadBlockResult(t *testing.T, done <-chan []*types.Inventory) []*types.Inventory {
	t.Helper()
	select {
	case invs := <-done:
		return invs
	case <-time.After(2 * time.Second):
		t.Fatal("DownloadBlock did not return")
		return nil
	}
}

func TestDownloadBlockReleasesBusyPeerOnFailure(t *testing.T) {
	job, peers := newDownloadBlockTestJob("peer1")
	job.MaxJob = 1
	bchan := make(chan *types.BlockPid, 1)

	retryInvs := job.DownloadBlock([]*types.Inventory{newDownloadBlockTestInv(1)}, bchan)

	require.Len(t, retryInvs, 1)
	require.Equal(t, int32(0), job.getJobNum(peers[0].GetPeerName()))
	require.False(t, job.isBusyPeer(peers[0].GetPeerName()))
}

func TestDownloadBlockResetsDownloadPeersAfterFailure(t *testing.T) {
	job, peers := newDownloadBlockTestJob("peer1")
	job.MaxJob = 1
	bchan := make(chan *types.BlockPid, 1)

	retryInvs := job.DownloadBlock([]*types.Inventory{newDownloadBlockTestInv(1)}, bchan)
	require.Len(t, retryInvs, 1)
	require.Equal(t, 0, job.avalidPeersNum())

	job.ResetDownloadPeers(peers)

	require.Equal(t, 1, job.avalidPeersNum())
}

func TestDownloadBlockCancelDuringPeerWait(t *testing.T) {
	job, peers := newDownloadBlockTestJob("peer1")
	job.MaxJob = 1
	job.setBusyPeer(peers[0].GetPeerName())
	bchan := make(chan *types.BlockPid, 1)
	done := make(chan []*types.Inventory, 1)
	go func() {
		done <- job.DownloadBlock([]*types.Inventory{newDownloadBlockTestInv(1)}, bchan)
	}()

	time.Sleep(50 * time.Millisecond)
	job.CancelJob()

	retryInvs := waitDownloadBlockResult(t, done)
	require.Nil(t, retryInvs)
	require.True(t, job.isCancel())
}

func TestDownloadBlockReturnsWhenNoPeersRemain(t *testing.T) {
	job, _ := newDownloadBlockTestJob("peer1")
	job.MaxJob = 1
	bchan := make(chan *types.BlockPid, 2)
	done := make(chan []*types.Inventory, 1)
	invs := []*types.Inventory{newDownloadBlockTestInv(1), newDownloadBlockTestInv(2)}
	go func() {
		done <- job.DownloadBlock(invs, bchan)
	}()

	retryInvs := waitDownloadBlockResult(t, done)
	require.Len(t, retryInvs, 2)
	require.Equal(t, 0, job.avalidPeersNum())
	require.Equal(t, int32(0), job.getJobNum("peer1"))
}
