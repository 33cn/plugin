// Copyright Fuzamei Corp. 2026 All Rights Reserved.
// Use of this source code is governed by a BSD-style license.

package executor

import (
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/stretchr/testify/require"
)

// The legacy verifier uses the ordered group and the public keys visible at
// execution, not an initiator-supplied registry or a cached set of keys.
func TestLegacyProofExecutionState(t *testing.T) {
	driver, err := crypto.Load("bls", -1)
	require.NoError(t, err)
	agg, err := crypto.ToAggregate(driver)
	require.NoError(t, err)
	db, err := dbm.NewGoMemDB("", "", 0)
	require.NoError(t, err)
	defer db.Close()
	a := &action{db: db, exec: &Paracross{cryptoCli: driver}}
	nodes := []string{"nodeA", "nodeB", "nodeC", "nodeD"}
	st := &pt.ParacrossNodeStatus{Title: "user.p.test.", Height: 4}
	register := func(addr string, k crypto.PrivKey) {
		t.Helper()
		value := &pt.ParaNodeAddrIdStatus{BlsPubKey: common.ToHex(k.PubKey().Bytes())}
		require.NoError(t, db.Set(calcParaNodeAddrKey(st.Title, addr), types.Encode(value)))
	}
	var keys []crypto.PrivKey
	for _, addr := range nodes {
		k, err := driver.GenKey()
		require.NoError(t, err)
		register(addr, k)
		keys = append(keys, k)
	}
	bits, _ := util.SetAddrsBitMap(nodes, nodes[:3])
	sign := func(first crypto.PrivKey) *pt.ParacrossCommitAction {
		t.Helper()
		msg := types.Encode(st)
		s, err := agg.Aggregate([]crypto.Signature{first.Sign(msg), keys[1].Sign(msg), keys[2].Sign(msg)})
		require.NoError(t, err)
		return &pt.ParacrossCommitAction{Status: st, Bls: &pt.ParacrossCommitBlsInfo{Sign: s.Bytes(), AddrsMap: bits}}
	}
	old := sign(keys[0])
	voters, err := a.procBlsSign(nodes, old)
	require.NoError(t, err)
	require.Equal(t, nodes[:3], voters)
	_, err = a.procBlsSign([]string{nodes[0], nodes[1], nodes[3], nodes[2]}, old)
	require.ErrorIs(t, err, pt.ErrBlsSignVerify)
	replacement, err := driver.GenKey()
	require.NoError(t, err)
	register(nodes[0], replacement)
	_, err = a.procBlsSign(nodes, old)
	require.ErrorIs(t, err, pt.ErrBlsSignVerify)
	fresh := sign(replacement)
	_, err = a.procBlsSign(nodes, fresh)
	require.NoError(t, err)
	register(nodes[0], keys[0])
	_, err = a.procBlsSign(nodes, old)
	require.NoError(t, err)
	_, err = a.procBlsSign(nodes, fresh)
	require.ErrorIs(t, err, pt.ErrBlsSignVerify)
}
