// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
)

const commitRPCTimeout = 10 * time.Second

// authAccount selects an already enrolled identity, not an algorithm fallback.
func commitSignID(account string) (int32, error) {
	id, err := address.GetAddressType(account)
	if err != nil || !address.CanPubKeyToAddr(id) {
		return 0, types.ErrInvalidAddress
	}
	bound := address.GetCryptoID(id)
	if id == types.PQAddressID && bound == types.PQCryptoID {
		return types.EncodeSignID(types.PQCryptoID, id), nil
	}
	if bound != 0 || id == types.PQAddressID {
		return 0, types.ErrNotSupport
	}
	return types.EncodeSignID(types.SECP256K1, id), nil
}

func hasNode(nodes, account string) bool {
	return account != "" && slices.Contains(strings.Split(nodes, ","), account)
}

// A local node list can lag the main chain during a change of membership.
func (c *commitMsgClient) checkMainAccount(ctx context.Context) ([]string, error) {
	title := c.paraClient.GetAPI().GetConfig().GetTitle()
	param := types.Encode(&pt.ReqParacrossNodeInfo{Title: title})
	var queryErr error
	var queried bool
	for _, method := range []string{"GetNodeGroupAddrs", "GetSupervisionNodeGroupAddrs"} {
		reply, err := c.paraClient.grpcClient.QueryChain(ctx, &types.ChainExecutor{Driver: pt.ParaX, FuncName: method, Param: param})
		if err != nil {
			queryErr = err
			continue
		}
		if !reply.GetIsOk() {
			continue
		}
		var list types.ReplyConfig
		if err := types.Decode(reply.Msg, &list); err != nil {
			return nil, err
		}
		queried = true
		if hasNode(list.Value, c.authAccount) {
			return strings.Split(list.Value, ","), nil
		}
	}
	if !queried && queryErr != nil {
		return nil, queryErr
	}
	return nil, pt.ErrParaNodeAddrNotExisted
}

type commitPolicy struct {
	nodes                   []string
	mainHeight, localHeight int64
	chainID, signID         int32
	rate, maxFee            int64
}

// status.Height and consensHeight are PARA heights. Neither they nor the
// referenced historical MainBlockHeight determine main-chain admission.
func (c *commitMsgClient) mainCommitPolicy() (*commitPolicy, error) {
	signID, err := commitSignID(c.authAccount)
	if err != nil {
		return nil, err
	}
	pq := types.ExtractCryptoID(signID) == types.PQCryptoID
	if pq && c.paraClient.blsSignCli != nil && c.paraClient.blsSignCli.blsSignOn {
		return nil, types.ErrNotSupport
	}
	ctx, cancel := context.WithTimeout(context.Background(), commitRPCTimeout)
	defer cancel()
	rpc := c.paraClient.grpcClient
	if rpc == nil {
		return nil, types.ErrInvalidParam
	}
	info, err := rpc.GetChainConfig(ctx, &types.ReqNil{})
	if err != nil {
		return nil, err
	}
	if info == nil || info.IsPara || info.MinTxFeeRate < 0 || info.MaxTxFee < 0 {
		return nil, types.ErrInvalidParam
	}
	rate := max(info.MinTxFeeRate, atomic.LoadInt64(&c.txFeeRate))
	if rate > math.MaxInt64/(int64(types.MaxTxGroupSize)*(types.MaxTxSize/1000+1)) || (info.MaxTxFeeRate > 0 && rate > info.MaxTxFeeRate) {
		return nil, types.ErrTxFeeTooHigh
	}
	forkName := types.ForkQuantumSunset
	if pq {
		forkName = types.ForkQuantumV1
	}
	fork, err := rpc.GetFork(ctx, &types.ReqKey{Key: []byte(forkName)})
	if err != nil {
		return nil, err
	}
	tip, err := rpc.GetLastHeader(ctx, &types.ReqNil{})
	if err != nil {
		return nil, err
	}
	if tip == nil || tip.Height < 0 || tip.Height >= types.MaxHeight || fork == nil || fork.Data < 0 {
		return nil, types.ErrInvalidParam
	}
	next := tip.Height + 1
	if !pq && next >= fork.Data {
		return nil, types.ErrQuantumSunset
	}
	if pq && next < fork.Data {
		return nil, fmt.Errorf("main %s not active at %d: %w", forkName, next, types.ErrNotSupport)
	}
	local := atomic.LoadInt64(&c.chainHeight)
	if local < 0 {
		return nil, types.ErrNotSync
	}
	if _, err := address.LoadDriver(types.ExtractAddressID(signID), local); err != nil {
		return nil, err
	}
	nodes, err := c.checkMainAccount(ctx)
	if err != nil {
		return nil, err
	}
	return &commitPolicy{nodes: nodes, mainHeight: next, localHeight: local, chainID: info.ChainID, signID: signID, rate: rate, maxFee: info.MaxTxFee}, nil
}

func (c *commitMsgClient) createCommitMsgTxs(acts []*pt.ParacrossCommitAction) (*types.Transaction, int64, error) {
	if len(acts) == 0 {
		return nil, 0, types.ErrInvalidParam
	}
	p, err := c.mainCommitPolicy()
	if err != nil {
		return nil, 0, err
	}
	bls := c.paraClient.blsSignCli
	withProof := bls != nil && bls.blsSignOn
	var members []*types.Transaction
	for _, a := range acts[:min(len(acts), int(types.MaxTxGroupSize))] {
		if a.GetStatus() == nil || a.Status.Title != c.paraClient.GetAPI().GetConfig().GetTitle() {
			return nil, 0, types.ErrInvalidParam
		}
		if withProof != (a.Bls != nil) || (withProof && !validLegacyProof(a.Bls, c.authAccount)) {
			return nil, 0, types.ErrInvalidParam
		}
		name := c.getExecName(a.Status.Height)
		if len(members) > 0 && name != string(members[0].Execer) {
			break // Never mix main and para exec names across an executor fork.
		}
		raw, err := pt.CreateRawCommitTxForSign(p.chainID, a, name, p.rate, p.signID)
		if err != nil {
			return nil, 0, err
		}
		members = append(members, raw)
	}
	raw := members[0]
	if len(members) > 1 {
		// CreateTxGroup mutates its inputs. Keep a clean first transaction in
		// case the group exceeds the main-chain cap, before consuming any keys.
		first := raw.Clone()
		group, err := types.CreateTxGroup(members, p.rate)
		if err != nil {
			return nil, 0, err
		}
		if p.maxFee > 0 && group.Txs[0].Fee > p.maxFee {
			members = []*types.Transaction{first}
			raw = first
		} else {
			raw = group.Tx()
		}
	}
	if p.maxFee > 0 && raw.Fee > p.maxFee {
		return nil, 0, types.ErrTxFeeTooHigh
	}
	var signed *types.Transaction
	if types.ExtractCryptoID(p.signID) == types.PQCryptoID {
		signed, err = c.walletSignCommit(raw)
	} else {
		if c.privateKey == nil || address.PubKeyToAddr(types.ExtractAddressID(p.signID), c.privateKey.PubKey().Bytes()) != c.authAccount {
			return nil, 0, types.ErrFromAddr
		}
		for _, member := range members {
			if err := member.SignTx(p.signID, c.privateKey); err != nil {
				return nil, 0, err
			}
		}
		signed = members[0]
		if len(members) > 1 {
			signed = (&types.Transactions{Txs: members}).Tx()
		}
	}
	if err != nil {
		return nil, 0, err
	}
	if err := p.checkSigned(signed, members, c.authAccount); err != nil {
		return nil, 0, err
	}
	return signed, int64(len(members)), nil
}

// Signing by address (never DumpPrivkey) lets the core wallet enforce its
// lock, key binding and persistent PQ usage accounting, once per member.
func (c *commitMsgClient) walletSignCommit(raw *types.Transaction) (*types.Transaction, error) {
	reply, err := c.paraClient.GetAPI().ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{
		Addr: c.authAccount, AddressID: types.PQAddressID, TxHex: hex.EncodeToString(types.Encode(raw)), Expire: "120s", Index: 0,
	})
	if err != nil {
		return nil, err
	}
	res, ok := reply.(*types.ReplySignRawTx)
	if !ok || res.GetTxHex() == "" {
		return nil, types.ErrSign
	}
	data, err := common.FromHex(res.TxHex)
	if err != nil {
		return nil, err
	}
	var tx types.Transaction
	if err := types.Decode(data, &tx); err != nil {
		return nil, err
	}
	return &tx, nil
}

func (p *commitPolicy) checkSigned(tx *types.Transaction, expected []*types.Transaction, account string) error {
	group, err := tx.GetTxGroup()
	if err != nil {
		return err
	}
	members := []*types.Transaction{tx}
	if group != nil {
		// No para cfg here: it would apply the wrong forks and ChainID. Check
		// main policy explicitly, and use core for fees and Header/Next links.
		if err := group.CheckWithFork(nil, true, true, p.mainHeight, p.rate, p.maxFee); err != nil {
			return err
		}
		if !bytes.Equal(types.Encode(group.Tx()), types.Encode(tx)) {
			return types.ErrTxGroupHeader
		}
		members = group.Txs
	} else {
		fee, err := tx.GetRealFee(p.rate)
		if err != nil {
			return err
		}
		if tx.Fee < fee {
			return types.ErrTxFeeTooLow
		}
		if p.maxFee > 0 && tx.Fee > p.maxFee {
			return types.ErrTxFeeTooHigh
		}
	}
	if expected != nil && len(members) != len(expected) {
		return types.ErrTxGroupCount
	}
	for i, m := range members {
		if m.ChainID != p.chainID {
			return types.ErrTxChainID
		}
		// Whole-group signing may reprice and renew the first expiry only;
		// the resulting group links have already been checked above.
		if expected != nil {
			want := expected[i].Clone()
			want.Signature, want.Header, want.Next = m.Signature, m.Header, m.Next
			if i == 0 {
				want.Fee, want.Expire = m.Fee, m.Expire
			}
			if !bytes.Equal(types.Encode(want), types.Encode(m)) {
				return types.ErrInvalidParam
			}
		}
		if m.Expire <= types.Now().Unix() {
			return types.ErrTxExpire
		}
		if m.GetSignature().GetTy() != p.signID || !m.CheckSign(p.localHeight) {
			return types.ErrSign
		}
		if m.From() != account {
			return types.ErrFromAddr
		}
	}
	return nil
}
