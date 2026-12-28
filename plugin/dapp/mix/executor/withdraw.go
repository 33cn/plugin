// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

import (
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	mixTy "github.com/33cn/plugin/plugin/dapp/mix/types"
	"github.com/pkg/errors"
)

func spendVerify(db dbm.KV, exec, symbol string, treeRootHash, nulliferHash, authorizeSpendHash string) error {
	//zk-proof校验
	//check tree rootHash exist
	exist, err := checkTreeRootHashExist(db, exec, symbol, mixTy.Str2Byte(treeRootHash))
	if err != nil {
		return errors.Wrapf(err, "roothash=%s not found", treeRootHash)
	}
	if !exist {
		return errors.Wrapf(mixTy.ErrTreeRootHashNotFound, "roothash=%s", treeRootHash)
	}

	//nullifier should not exist
	nullifierKey := calcNullifierHashKey(nulliferHash)
	_, err = db.Get(nullifierKey)
	if err == nil {
		return errors.Wrapf(mixTy.ErrNulliferHashExist, "nullifier=%s", nulliferHash)
	}
	if !isNotFound(err) {
		return errors.Wrapf(err, "nullifier=%s", nulliferHash)
	}

	// authorize should exist if needed
	if len(authorizeSpendHash) > 1 {
		authKey := calcAuthorizeSpendHashKey(authorizeSpendHash)
		_, err = db.Get(authKey)
		if err != nil {
			return errors.Wrapf(err, "authorize=%s", authorizeSpendHash)
		}
	}

	return nil

}

func (a *action) withdrawVerify(exec, symbol string, proof *mixTy.ZkProofInfo) (*mixTy.WithdrawCircuit, error) {
	var input mixTy.WithdrawCircuit
	err := mixTy.ConstructCircuitPubInput(proof.PublicInput, &input)
	if err != nil {
		return nil, errors.Wrapf(err, "setCircuitPubInput")
	}

	treeRootHash, err := mixTy.VariableToElement(input.TreeRootHash)
	if err != nil {
		return nil, err
	}
	nullifierHash, err := mixTy.VariableToElement(input.NullifierHash)
	if err != nil {
		return nil, err
	}
	authSpendHash, err := mixTy.VariableToElement(input.AuthorizeSpendHash)
	if err != nil {
		return nil, err
	}

	err = spendVerify(a.db, exec, symbol, treeRootHash.String(), nullifierHash.String(), authSpendHash.String())
	if err != nil {
		return nil, err
	}

	err = zkProofVerify(a.db, proof, mixTy.VerifyType_WITHDRAW)
	if err != nil {
		return nil, err
	}

	return &input, nil

}

func recordNullifier(seen map[string]struct{}, nullifier string, checkDup bool) error {
	if !checkDup {
		return nil
	}
	if _, ok := seen[nullifier]; ok {
		return errors.Wrapf(mixTy.ErrNulliferHashExist, "duplicate nullifier in tx,nullifier=%s", nullifier)
	}
	seen[nullifier] = struct{}{}
	return nil
}

/*
1. verify(zk-proof, sum commit value)
2. withdraw from mix contract
3. set nullifier exist
*/
func (a *action) Withdraw(withdraw *mixTy.MixWithdrawAction) (*types.Receipt, error) {
	cfg := a.api.GetConfig()
	exec, symbol := mixTy.GetAssetExecSymbol(cfg, withdraw.AssetExec, withdraw.AssetSymbol)
	checkDupNullifier := cfg.IsDappFork(a.height, mixTy.MixX, mixTy.ForkMixDupNullifier)

	var nulliferSet []string
	var sumValue uint64
	nullifierDup := make(map[string]struct{})
	for _, k := range withdraw.Proofs {
		input, err := a.withdrawVerify(exec, symbol, k)
		if err != nil {
			return nil, err
		}
		v, err := mixTy.VariableToElement(input.Amount)
		if err != nil {
			return nil, err
		}
		sumValue += v.Uint64()
		nullHash, err := mixTy.VariableToElement(input.NullifierHash)
		if err != nil {
			return nil, err
		}
		//分叉后校验交易内nullifier唯一：nullifier在交易结束才落库，同一交易内重复proof会双花
		if err := recordNullifier(nullifierDup, nullHash.String(), checkDupNullifier); err != nil {
			return nil, err
		}
		nulliferSet = append(nulliferSet, nullHash.String())
	}

	if sumValue != withdraw.Amount {
		return nil, errors.Wrapf(mixTy.ErrInputParaNotMatch, "amount:input=%d,proof sum=%d", withdraw.Amount, sumValue)
	}

	//withdraw value
	accoutDb, err := createAccount(cfg, exec, symbol, a.db)
	if err != nil {
		return nil, err
	}
	//主链上存入toAddr为mix 执行器地址，平行链上为user.p.{}.mix执行器地址,execAddr和toAddr一致
	execAddr := address.ExecAddress(string(a.tx.Execer))
	receipt, err := accoutDb.ExecTransfer(execAddr, a.fromaddr, execAddr, int64(withdraw.Amount))
	if err != nil {
		return nil, err
	}

	//set nullifier
	for _, k := range nulliferSet {
		r := makeNullifierSetReceipt(k, &mixTy.ExistValue{Nullifier: k, Exist: true})
		mergeReceipt(receipt, r)
	}
	return receipt, nil
}
