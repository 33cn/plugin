// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
)

// The legacy wire format is either a named P2P vote or a bitmap aggregate.
// This is only a shape check; both paths still require cryptographic verification.
func validLegacyProof(proof *pt.ParacrossCommitBlsInfo, sender string) bool {
	if proof == nil || len(proof.Sign) != bls.BLSSignatureLength {
		return false
	}
	if len(proof.AddrsMap) != 0 {
		return len(proof.Addrs) == 0
	}
	return sender != "" && len(proof.Addrs) == 1 && proof.Addrs[0] == sender
}

// This is a local configuration guard, not a new consensus or protobuf version.
const legacyProofVersion = "bls-v0"

func checkProofConfig(cfg *subConfig, driver crypto.Crypto) error {
	if cfg.Bls == nil {
		return nil
	}
	switch cfg.Bls.ProofVersion {
	case "", legacyProofVersion:
	default:
		return fmt.Errorf("unknown para proofVersion %q: %w", cfg.Bls.ProofVersion, types.ErrNotSupport)
	}
	if !cfg.Bls.BlsSign {
		return nil
	}
	if _, err := crypto.ToAggregate(driver); err != nil {
		return types.ErrNotSupport
	}
	if cfg.AuthAccount != "" {
		id, err := commitSignID(cfg.AuthAccount)
		if err != nil {
			return err
		}
		if types.ExtractCryptoID(id) != types.SECP256K1 {
			return fmt.Errorf("bls-v0 requires a registered legacy validator; PQ proofs are deferred: %w", types.ErrNotSupport)
		}
	}
	return nil
}

func distinctNodes(nodes []string) bool {
	seen := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n == "" || seen[n] {
			return false
		}
		seen[n] = true
	}
	return len(nodes) > 0
}

// partNodeGroup affects local batching only. The executor always decides
// whether the votes collected on-chain reach consensus.
func (b *blsClient) batchSize(total int) int {
	if n := int(b.partNodeGroup); n > 0 && n < total {
		return n
	}
	return total
}

// Never retain registry data across batches: membership and keys can change
// while we collect votes, submit to the main chain, or retry after a rollback.
func (b *blsClient) verifyAggregates(nodes []string, acts []*pt.ParacrossCommitAction, lookup func(string) (crypto.PubKey, error)) error {
	if !distinctNodes(nodes) || len(acts) == 0 {
		return types.ErrInvalidParam
	}
	agg, err := crypto.ToAggregate(b.cryptoCli)
	if err != nil {
		return types.ErrNotSupport
	}
	keys := make(map[string]crypto.PubKey)
	for _, a := range acts {
		if a.GetStatus() == nil || a.Status.Title != b.paraClient.GetAPI().GetConfig().GetTitle() || !validLegacyProof(a.Bls, "") {
			return types.ErrInvalidParam
		}
		voters := util.GetAddrsByBitMap(nodes, a.Bls.AddrsMap)
		bits, _ := util.SetAddrsBitMap(nodes, voters)
		if !bytes.Equal(bits, a.Bls.AddrsMap) || !util.IsCommitDone(b.batchSize(len(nodes)), len(voters)) {
			return types.ErrInvalidParam
		}
		pubs := make([]crypto.PubKey, 0, len(voters))
		for _, addr := range voters {
			if keys[addr] == nil {
				key, err := lookup(addr)
				if err != nil {
					return err
				}
				keys[addr] = key
			}
			pubs = append(pubs, keys[addr])
		}
		sig, err := b.cryptoCli.SignatureFromBytes(a.Bls.Sign)
		if err != nil {
			return err
		}
		if err := agg.VerifyAggregatedOne(pubs, types.Encode(a.Status), sig); err != nil {
			return pt.ErrBlsSignVerify
		}
	}
	return nil
}

// Preflight the exact outbound aggregates, never a P2P vote, against the
// receiver's ordered registry. Execution state may still change after this RPC.
func (b *blsClient) checkMainProof(nodes []string, tx *types.Transaction) error {
	local, _ := b.getSuperNodes()
	if !slices.Equal(nodes, local) {
		return types.ErrNotSync
	}
	members := []*types.Transaction{tx}
	group, err := tx.GetTxGroup()
	if err != nil {
		return err
	}
	if group != nil {
		members = group.Txs
	}
	var acts []*pt.ParacrossCommitAction
	for _, m := range members {
		var action pt.ParacrossAction
		if err := types.Decode(m.GetPayload(), &action); err != nil {
			return err
		}
		if action.Ty != pt.ParacrossActionCommit {
			return types.ErrInvalidParam
		}
		acts = append(acts, action.GetCommit())
	}
	ctx, cancel := context.WithTimeout(context.Background(), commitRPCTimeout)
	defer cancel()
	title := b.paraClient.GetAPI().GetConfig().GetTitle()
	return b.verifyAggregates(nodes, acts, func(addr string) (crypto.PubKey, error) {
		resp, err := b.paraClient.grpcClient.QueryChain(ctx, &types.ChainExecutor{Driver: pt.ParaX, FuncName: "GetNodeAddrInfo", Param: types.Encode(&pt.ReqParacrossNodeInfo{Title: title, Addr: addr})})
		if err != nil {
			return nil, err
		}
		if !resp.GetIsOk() {
			return nil, pt.ErrParaNodeAddrNotExisted
		}
		var info pt.ParaNodeAddrIdStatus
		if err := types.Decode(resp.Msg, &info); err != nil {
			return nil, err
		}
		return b.parseBlsKey(info.BlsPubKey)
	})
}

func (b *blsClient) parseBlsKey(value string) (crypto.PubKey, error) {
	raw, err := common.FromHex(value)
	if err != nil {
		return nil, err
	}
	return b.cryptoCli.PubKeyFromBytes(raw)
}
