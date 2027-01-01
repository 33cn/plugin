// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package para

import (
	"bytes"
	"encoding/hex"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/types"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
)

// This is a PUBLIC system seed, never a validator identity or a wallet key.
// All nodes must reproduce the same signature, including on reorg and replay.
func pqMinerKey(height int64) (crypto.PrivKey, error) {
	if _, err := address.LoadDriver(types.PQAddressID, height); err != nil {
		return nil, err
	}
	driver, err := crypto.Load(types.GetSignName("", int(types.PQCryptoID)), height)
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(minerPrivateKey)
	if err != nil {
		return nil, err
	}
	return driver.PrivKeyFromBytes(seed)
}

func (c *client) signMinerTx(cfg *types.Chain33Config, height int64, tx *types.Transaction) error {
	if !cfg.IsFork(height, types.ForkQuantumSunset) {
		return tx.SignTx(types.SECP256K1, c.minerPrivateKey)
	}
	key, err := pqMinerKey(height)
	if err != nil {
		return err
	}
	if err = tx.SignTx(types.EncodeSignID(types.PQCryptoID, types.PQAddressID), key); err != nil {
		return err
	}
	return checkPQMiner(cfg, height, tx)
}

func checkPQMiner(cfg *types.Chain33Config, height int64, tx *types.Transaction) error {
	if tx.ChainID != cfg.GetChainID() {
		return types.ErrTxChainID
	}
	if tx.Nonce != 0 || tx.Expire != 0 || tx.GroupCount != 0 || string(tx.Execer) != cfg.ExecName(pt.ParaX) {
		return types.ErrInvalidParam
	}
	key, err := pqMinerKey(height)
	if err != nil {
		return err
	}
	sig := tx.GetSignature()
	if sig.GetTy() != types.EncodeSignID(types.PQCryptoID, types.PQAddressID) ||
		!bytes.Equal(sig.Pubkey, key.PubKey().Bytes()) || !tx.CheckSign(height) {
		return types.ErrSign
	}
	return tx.Check(cfg, height, cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(height))
}

// Build the same unsigned bytes on creation and validation. A valid signature
// with the public seed alone is not proof of a canonical miner transaction.
func (c *client) rawMinerTx(preStateHash []byte, block *types.Block, mainHash []byte, mainHeight int64) (*types.Transaction, error) {
	cfg := c.GetAPI().GetConfig()
	status := &pt.ParacrossNodeStatus{
		Title:           cfg.GetTitle(),
		Height:          block.Height,
		MainBlockHash:   mainHash,
		MainBlockHeight: mainHeight,
	}

	maxHeight := pt.GetDappForkHeight(cfg, pt.ForkLoopCheckCommitTxDone)
	if maxHeight < c.subCfg.RmCommitParamMainHeight {
		maxHeight = c.subCfg.RmCommitParamMainHeight
	}
	if status.MainBlockHeight < maxHeight {
		status.PreBlockHash = block.ParentHash
		status.PreStateHash = preStateHash
	}

	//selfConsensEnablePreContract 是ForkParaSelfConsStages之前对是否开启共识的设置，fork之后采用合约控制，两个高度不能重叠
	return pt.CreateRawMinerTx(cfg, &pt.ParacrossMinerAction{
		Status:          status,
		IsSelfConsensus: c.commitMsgClient.isSelfConsEnable(status.Height),
	})
}

func (c *client) checkMinerEnvelope(parent, block *types.Block) error {
	cfg := c.GetAPI().GetConfig()
	tx := block.Txs[0]
	if err := checkPQMiner(cfg, block.Height, tx); err != nil {
		return err
	}
	want, err := c.rawMinerTx(parent.GetStateHash(), block, block.MainHash, block.MainHeight)
	if err != nil {
		return err
	}
	want.Signature = tx.Signature
	if !bytes.Equal(types.Encode(want), types.Encode(tx)) {
		return types.ErrInvalidParam
	}
	return nil
}
