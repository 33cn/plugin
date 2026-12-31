package rollup

import (
	"fmt"
	"math"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
)

// Use the destination chain's rules, not the (often free) para mempool's.
func (r *RollUp) mainRules(batch *rtypes.BlockBatch, cross bool) (*types.ChainConfigInfo, int64, error) {
	if r.val.getValidatorCount()*2/3+1 > maxProofKeys {
		return nil, 0, fmt.Errorf("rollup: required quorum exceeds %d reserved proof keys", maxProofKeys)
	}
	cfg, err := r.mainChainGrpc.GetChainConfig(r.ctx, &types.ReqNil{})
	if err != nil {
		return nil, 0, err
	}
	if cfg == nil || cfg.IsPara {
		return nil, 0, types.ErrInvalidParam
	}
	header, err := r.mainChainGrpc.GetLastHeader(r.ctx, &types.ReqNil{})
	if err != nil {
		return nil, 0, err
	}
	if header == nil || header.Height < 0 {
		return nil, 0, types.ErrInvalidParam
	}
	height := header.Height
	fork := func(key string) (int64, error) {
		resp, err := r.mainChainGrpc.GetFork(r.ctx, &types.ReqKey{Key: []byte(key)})
		if err != nil {
			return 0, err
		}
		if resp == nil || resp.Data < 0 {
			return 0, types.ErrInvalidParam
		}
		return resp.Data, nil
	}
	sunset, err := fork(types.ForkQuantumSunset)
	if err != nil {
		return nil, 0, err
	}
	// PQ outer signatures do NOT replace the BLS proof. Stop before P3.
	if height+1 >= sunset {
		return nil, 0, fmt.Errorf("rollup: BLS checkpoint migration pending: %w", types.ErrQuantumSunset)
	}
	if batch.TxVersion == rtypes.NativeTxVersion {
		if cfg.ChainID != r.chainCfg.GetChainID() {
			return nil, 0, types.ErrTxChainID
		}
		activation, err := fork(rtypes.RollupX + "-" + rtypes.ForkRollupNativeTx)
		if err != nil {
			return nil, 0, err
		}
		if height < activation {
			return nil, 0, rtypes.ErrBatchVersion
		}
	} else if batch.TxVersion != 0 {
		return nil, 0, rtypes.ErrBatchVersion
	}
	if batch.TxVersion != 0 || batch.BlockFragIndex != 0 || cross {
		hardening, err := fork(rtypes.RollupX + "-" + rtypes.ForkSecurityHardening)
		if err != nil {
			return nil, 0, err
		}
		if height < hardening {
			return nil, 0, fmt.Errorf("rollup: activate %s for fragments/cross settlement", rtypes.ForkSecurityHardening)
		}
	}
	return cfg, height, nil
}

func checkFee(paid, required, max int64) error {
	if paid < required {
		return types.ErrTxFeeTooLow
	}
	if max > 0 && paid > max {
		return types.ErrTxFeeTooHigh
	}
	return nil
}

// Build only these two local actions; never sign an opaque RPC-supplied payload.
// Both group members use the same payer. Never sign a standalone head first.
func (s *submitter) signCommit(info *commitInfo, cfg *types.ChainConfigInfo, height, rate int64) (*types.Transaction, error) {
	if info == nil || info.cp.GetBatch() == nil || len(info.cp.ValidatorPubs) > maxProofKeys {
		return nil, types.ErrInvalidParam
	}
	if cfg == nil || cfg.IsPara || cfg.MaxTxFeeRate < 0 || cfg.MinTxFeeRate < 0 || cfg.MaxTxFee < 0 || rate < 0 || height < 0 {
		return nil, types.ErrInvalidParam
	}
	if rate < cfg.MinTxFeeRate {
		rate = cfg.MinTxFeeRate
	}
	if (cfg.MaxTxFeeRate > 0 && rate > cfg.MaxTxFeeRate) || rate > math.MaxInt64/(2*(types.MaxTxSize/1000+1)) {
		return nil, types.ErrTxFeeTooHigh
	}
	verifyHeight := height
	if _, err := crypto.Load(types.GetSignName("", int(s.signID)), height); err != nil {
		if err != crypto.ErrDriverNotEnable || types.ExtractCryptoID(s.signID) != secp256k1.ID {
			return nil, err
		}
		// A legacy BLS-only para chain may still pay main-chain fees with secp.
		// Use the registered driver for local signature verification only. The
		// address check below and main-chain admission still use real heights.
		verifyHeight = -1
	}
	if err := types.CheckSignAddressAtHeight(&types.Signature{Ty: s.signID, Pubkey: s.key.PubKey().Bytes()}, height); err != nil {
		return nil, err
	}
	build := func(exec string, action types.Message) (*types.Transaction, error) {
		if _, _, ok := types.SignSizeHint(exec, s.signID); !ok {
			return nil, types.ErrNotSupport
		}
		to, err := address.GetExecAddress(exec, cfg.DefaultAddressID)
		if err != nil {
			return nil, err
		}
		return types.FormatTxExt(cfg.ChainID, false, 0, exec, &types.Transaction{To: to,
			Payload: types.Encode(action), Signature: &types.Signature{Ty: s.signID},
		})
	}
	head, err := build(rtypes.RollupX, commitAction(info.cp))
	if err != nil {
		return nil, err
	}
	members := []*types.Transaction{head}
	var group *types.Transactions
	if len(info.crossTx.GetTxIndices()) > 0 {
		tail, err := build(pt.ParaX, crossAction(info.crossTx))
		if err != nil {
			return nil, err
		}
		members = append(members, tail)
		// CreateTxGroup includes hints, Header/Next and an upper bound for Fee
		// before computing the final head hash, so no post-sign rebuild is needed.
		group, err = types.CreateTxGroup(members, rate)
		if err != nil {
			return nil, err
		}
	} else {
		head.Fee, err = head.GetRealFee(rate)
		if err != nil {
			return nil, err
		}
	}
	if err := checkFee(head.Fee, 0, cfg.MaxTxFee); err != nil {
		return nil, err
	}
	if types.ExtractCryptoID(s.signID) == types.PQCryptoID {
		if s.pqUsed >= leansphincs.MaxSignatures || uint64(len(members)) > leansphincs.MaxSignatures-s.pqUsed {
			return nil, fmt.Errorf("rollup: rotate exhausted PQ submitter")
		}
		// Reserve the whole group before signing, including failed attempts.
		s.pqUsed += uint64(len(members))
		rlog.Info("rollup PQ signature reservation", "addr", s.commitAddr, "upperBound", s.pqUsed)
	}
	for _, tx := range members {
		if err := tx.SignTx(s.signID, s.key); err != nil {
			return nil, err
		}
	}
	var required int64
	if group != nil {
		if !group.CheckSign(verifyHeight) {
			return nil, types.ErrSign
		}
		required, err = group.GetRealFee(rate)
	} else {
		if !head.CheckSign(verifyHeight) {
			return nil, types.ErrSign
		}
		required, err = head.GetRealFee(rate)
	}
	if err != nil {
		return nil, err
	}
	if err := checkFee(head.Fee, required, cfg.MaxTxFee); err != nil {
		return nil, err
	}
	if group != nil {
		head = group.Tx()
	}
	if types.Size(head) > types.MaxTxSize {
		return nil, types.ErrTxMsgSizeTooBig
	}
	return head, nil
}
