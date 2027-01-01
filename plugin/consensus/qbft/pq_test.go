package qbft

import (
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/types"
	qtypes "github.com/33cn/plugin/plugin/consensus/qbft/types"
	_ "github.com/33cn/plugin/plugin/crypto/bls"
	vty "github.com/33cn/plugin/plugin/dapp/qbftNode/types"
	"github.com/stretchr/testify/require"
)

func TestBlockInfoSunset(t *testing.T) {
	other := types.NewChain33Config(types.GetDefaultCfgstring())
	other.SetFork(types.ForkTxChainIDStrict, 0)
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "ChainID=33", "ChainID=0", 1))
	cfg.SetFork(types.ForkQuantumSunset, 20)
	cfg.SetFork(types.ForkTxChainIDStrict, 0)
	orig, _ := signName.Load().(string)
	if orig == "" {
		orig = "ed25519"
	}
	defer signName.Store(orig)
	for _, name := range []string{"ed25519", "bls"} {
		signName.Store(name)
		d, err := crypto.Load(name, -1)
		require.NoError(t, err)
		key, err := d.GenKey()
		require.NoError(t, err)
		tx := CreateBlockInfoTx(key, &vty.QbftState{}, &vty.QbftBlock{})
		require.Equal(t, int32(qtypes.SignMap[name]), tx.Signature.Ty)
		require.Equal(t, address.ExecAddress("qbftNode"), tx.To)
		require.Equal(t, address.PubKeyToAddr(address.DefaultID, key.PubKey().Bytes()), tx.From())
		require.EqualValues(t, fee, tx.Fee)
		require.Equal(t, cfg.GetChainID(), tx.ChainID)
		require.True(t, tx.CheckSign(19))
		require.NoError(t, tx.Check(cfg, 19, 100000, 1e7))
		require.ErrorIs(t, tx.Check(cfg, 19, 2e6, 0), types.ErrTxFeeTooLow)
		require.ErrorIs(t, tx.Check(cfg, 20, 0, 0), types.ErrQuantumSunset)
		require.ErrorIs(t, tx.Check(cfg, 21, 100000, 0), types.ErrQuantumSunset)
		require.ErrorIs(t, tx.Check(other, 19, 0, 0), types.ErrTxChainID)
	}
}
