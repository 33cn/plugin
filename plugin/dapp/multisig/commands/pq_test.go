package commands

import (
	"math"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	mty "github.com/33cn/plugin/plugin/dapp/multisig/types"
	"github.com/stretchr/testify/require"
)

func TestPQWeight(t *testing.T) {
	pq, err := address.LoadDriver(types.PQAddressID, -1)
	require.NoError(t, err)
	a, b := pq.PubKeyToAddr([]byte("a")), pq.PubKeyToAddr([]byte("b"))
	acc := &mty.MultiSig{MultiSigAddr: "container", RequiredWeight: 5, Owners: []*mty.Owner{{OwnerAddr: a, Weight: 3}, {OwnerAddr: b, Weight: 2}, {OwnerAddr: "old", Weight: 5}}}
	r, err := pqWeight(acc, []string{a})
	require.NoError(t, err)
	require.False(t, r.MeetsThreshold)
	r, err = pqWeight(acc, []string{b, a})
	require.NoError(t, err)
	require.True(t, r.MeetsThreshold)
	require.Equal(t, uint64(5), r.Available)
	for _, invalid := range [][]string{{a, a}, {"old"}, {pq.PubKeyToAddr([]byte("unknown"))}} {
		_, err := pqWeight(acc, invalid)
		require.Error(t, err)
	}
	acc.Owners[0].Weight = math.MaxUint64
	_, err = pqWeight(acc, []string{a, b})
	require.Error(t, err)
}
