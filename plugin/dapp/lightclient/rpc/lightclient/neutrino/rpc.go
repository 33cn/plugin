package neutrino

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"google.golang.org/grpc/status"
)

func (n *neutrinoClient) getCrossChainInfo(symbol string) *rtypes.CrossChainInfo {
	if symbol == "" {
		symbol = rtypes.BTCSymbol
	}
	req := &types.ReqString{Data: symbol}
	reply, err := n.mainChainGrpc.QueryChain(n.ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "GetCrossChainInfo",
		Param:    types.Encode(req),
	})

	if err != nil || !reply.GetIsOk() {
		log.Error("getCrossChainInfo", "msg", string(reply.GetMsg()), "query err", err)
		return nil
	}

	msg := &rtypes.CrossChainInfo{}

	err = types.Decode(reply.GetMsg(), msg)
	if err != nil {
		log.Error("getValidatorPubKeys", "decode err", err)
		return nil
	}

	return msg
}

// getCrossChainInfoForDKG waits for the main-chain rgbx fork before querying, so the DKG
// startup loop does not log query errors while the rgbx executor is not loaded yet.
func (n *neutrinoClient) getCrossChainInfoForDKG() *rtypes.CrossChainInfo {
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return nil
	}
	return n.getCrossChainInfo(rtypes.BTCSymbol)
}

func (n *neutrinoClient) createTx(exec, action string, payload []byte) (*types.Transaction, error) {

	req := &types.CreateTxIn{
		Execer:     []byte(exec),
		Payload:    payload,
		ActionName: action,
	}
	reply, err := n.mainChainGrpc.CreateTransaction(n.ctx, req)
	if err != nil {
		log.Error("createTx", "exec", exec, "action", action, "err", err)
		return nil, err
	}
	tx := &types.Transaction{}
	err = types.Decode(reply.GetData(), tx)
	return tx, err
}

func (n *neutrinoClient) getProperFeeRate() int64 {

	reply, err := n.mainChainGrpc.GetProperFee(n.ctx, &types.ReqProperFee{})
	if err != nil {
		log.Error("getProperFeeRate", "err", err)
	} else {
		n.chain33FeeRate = reply.GetProperFee()
	}

	return n.chain33FeeRate
}

func (n *neutrinoClient) sendTx2MainChain(tx *types.Transaction) error {
	// Defense in depth: every production caller goes through submitMainChainTx, which gates
	// before building/signing. Guard again at broadcast for any future direct caller.
	if err := n.requireMainChainForkActiveForExec(string(tx.GetExecer())); err != nil {
		return err
	}

	reply, err := n.mainChainGrpc.SendTransaction(n.ctx, tx)
	if err == nil && !reply.GetIsOk() {
		msg := string(reply.GetMsg())
		if isDuplicateDepositProofMessage(msg) {
			return rtypes.ErrDuplicateDepositProof
		}
		err = errors.New(msg)
	} else if err != nil {
		// Keep an already-wrapped sentinel intact so callers using errors.Is still see it and
		// the original context is preserved.
		if errors.Is(err, rtypes.ErrDuplicateDepositProof) {
			return err
		}
		// chain33 SendTransaction over gRPC surfaces the executor error as a gRPC status
		// ("rpc error: code = Unknown desc = duplicate deposit proof"), so the bare string
		// comparison below never matched and minted deposits retried forever.
		if isDuplicateDepositProofMessage(status.Convert(err).Message()) ||
			isDuplicateDepositProofMessage(err.Error()) {
			return rtypes.ErrDuplicateDepositProof
		}
	}
	return err
}

func isDuplicateDepositProofMessage(msg string) bool {
	target := rtypes.ErrDuplicateDepositProof.Error()
	msg = strings.TrimSpace(msg)
	if msg == target {
		return true
	}
	// Fallback for status framing or executor wrappers around the exact message.
	return strings.HasSuffix(msg, "desc = "+target) || strings.HasSuffix(msg, ": "+target)
}

func (n *neutrinoClient) getRgbxConfirmedHeight() *types.Int64 {
	reply, err := n.mainChainGrpc.QueryChain(n.ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "GetConfirmedHeight",
	})
	if err != nil {
		log.Error("getRgbxConfirmedHeight", "query err", err)
		return nil
	}

	data := &types.Int64{}
	err = types.Decode(reply.GetMsg(), data)
	if err != nil {
		log.Error("getRgbxConfirmedHeight", "decode err", err)
		return nil
	}
	return data
}

func (n *neutrinoClient) getRgbxPendingTxs(req *rtypes.ReqListPendingTx) (*rtypes.PendingTxs, error) {
	reply, err := n.mainChainGrpc.QueryChain(n.ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "ListPendingTx",
		Param:    types.Encode(req),
	})
	if err != nil {
		log.Error("getRgbxPendingTxs", "query err", err, "req", req.String())
		return nil, err
	}

	data := &rtypes.PendingTxs{}
	err = types.Decode(reply.GetMsg(), data)
	if err != nil {
		log.Error("getRgbxPendingTxs", "decode err", err)
		return nil, err
	}
	return data, nil
}

func (n *neutrinoClient) getTxDetail(txHash []byte) (*types.TransactionDetail, error) {
	return n.mainChainGrpc.QueryTransaction(n.ctx, &types.ReqHash{Hash: txHash})
}

func (n *neutrinoClient) getRgbxWithdrawAsset(txHash []byte) (*rtypes.WithdrawAsset, error) {
	if len(txHash) == 0 {
		return nil, types.ErrInvalidParam
	}
	reply, err := n.getTxDetail(txHash)
	if err != nil {
		log.Error("getRgbxWithdrawAsset", "txHash", fmt.Sprintf("%x", txHash), "get txDetail err", err)
		return nil, err
	}

	action := &rtypes.RgbxAction{}
	if err := types.Decode(reply.GetTx().Payload, action); err != nil {
		log.Error("getRgbxWithdrawAsset decode action", "txHash", fmt.Sprintf("%x", txHash), "err", err)
		return nil, err
	}
	if action.Ty != rtypes.TyWithdrawAsset {
		log.Error("getRgbxWithdrawAsset invalid action", "txHash", fmt.Sprintf("%x", txHash), "action", action.String())
		return nil, fmt.Errorf("withdraw action not found")
	}

	return action.GetWithdraw(), nil
}

func (n *neutrinoClient) getRgbxPendingTx(height, index int64) (*rtypes.PendingTx, error) {
	req := &rtypes.ReqGetPendingTx{
		Height: height,
		Index:  index,
	}
	reply, err := n.mainChainGrpc.QueryChain(n.ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "GetPendingTx",
		Param:    types.Encode(req),
	})
	if err != nil {
		log.Error("getRgbxPendingTx", "height", height, "index", index, "query err", err)
		return nil, err
	}
	data := &rtypes.PendingTx{}
	if err = types.Decode(reply.GetMsg(), data); err != nil {
		log.Error("getRgbxPendingTx", "height", height, "index", index, "decode err", err)
		return nil, err
	}
	return data, nil
}

func (n *neutrinoClient) getRgbxPendingTxByHash(txHash []byte) (*rtypes.PendingTx, error) {
	if len(txHash) == 0 {
		return nil, types.ErrInvalidParam
	}
	detail, err := n.getTxDetail(txHash)
	if err != nil {
		log.Error("getRgbxPendingTxByHash", "txHash", fmt.Sprintf("%x", txHash), "get txDetail err", err)
		return nil, err
	}
	return n.getRgbxPendingTx(detail.GetHeight(), detail.GetIndex())
}

func (n *neutrinoClient) submitMainChainTx(exec string, action string, payload types.Message) (string, error) {
	// Central fork-activation gate: check before creating, signing, or broadcasting anything
	// so a waiting bridge never builds or signs a transaction that chain33 would reject.
	if err := n.requireMainChainForkActiveForExec(exec); err != nil {
		return "", err
	}
	tx, err := n.createTx(exec, action, types.Encode(payload))
	if err != nil {
		log.Error("submitMainChainTx", "createTx err", err)
		return "", err
	}
	txHash := hex.EncodeToString(tx.Hash())
	tx.Fee, err = n.commitSigner.EstimateFee(tx, n.getProperFeeRate())
	if err != nil {
		log.Error("submitMainChainTx", "txHash", txHash, "EstimateFee err", err)
		return "", err
	}
	if err = n.commitSigner.Sign(tx); err != nil {
		log.Error("submitMainChainTx", "txHash", txHash, "sign err", err)
		return "", err
	}
	err = n.sendTx2MainChain(tx)
	if err != nil {
		log.Error("submitMainChainTx", "txHash", txHash, "sendTx2MainChain err", err)
		return "", err
	}
	return txHash, nil
}

func (n *neutrinoClient) getMainChainHeight() int64 {
	reply, err := n.mainChainGrpc.GetLastHeader(n.ctx, &types.ReqNil{})
	if err != nil {
		log.Error("getMainChainHeight", "query err", err)
		return 0
	}
	return reply.GetHeight()
}
