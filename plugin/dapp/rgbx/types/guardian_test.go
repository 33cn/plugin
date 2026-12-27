package types

import (
	"testing"

	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/stretchr/testify/require"
)

// TestGuardianNodeGroupKeyLiteral pins the consensus-state key literal to paracross's
// calcParaNodeGroupAddrsKey prefix ("mavl-paracross-nodes-title-"); changing the prefix
// constant would silently break reading the dynamic node group.
func TestGuardianNodeGroupKeyLiteral(t *testing.T) {
	require.Equal(t, "mavl-paracross-nodes-title-user.p.rgbx.",
		string(GuardianNodeGroupKey("user.p.rgbx.")))
}

func TestGetGuardianNodeAddrs(t *testing.T) {
	const title = "user.p.rgbxguardians."
	key := GuardianNodeGroupKey(title)

	t.Run("nil state fails closed", func(t *testing.T) {
		_, err := GetGuardianNodeAddrs(nil, title)
		require.ErrorIs(t, err, ErrGuardianNodeGroupNotFound)
	})

	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })

	t.Run("missing key", func(t *testing.T) {
		_, err := GetGuardianNodeAddrs(state, title)
		require.ErrorIs(t, err, ErrGuardianNodeGroupNotFound)
		require.False(t, err == ErrGuardianNodeGroupEmpty)
	})

	t.Run("decode failure", func(t *testing.T) {
		require.NoError(t, state.Set(key, []byte("not-a-config-item")))
		_, err := GetGuardianNodeAddrs(state, title)
		require.ErrorIs(t, err, ErrGuardianNodeGroupDecode)
	})

	t.Run("missing arr is empty", func(t *testing.T) {
		require.NoError(t, state.Set(key, types.Encode(&types.ConfigItem{Key: string(key)})))
		_, err := GetGuardianNodeAddrs(state, title)
		require.ErrorIs(t, err, ErrGuardianNodeGroupEmpty)
	})

	t.Run("blank array is empty", func(t *testing.T) {
		require.NoError(t, state.Set(key, types.Encode(&types.ConfigItem{
			Key:   string(key),
			Value: &types.ConfigItem_Arr{Arr: &types.ArrayConfig{Value: []string{"", "  "}}},
		})))
		_, err := GetGuardianNodeAddrs(state, title)
		require.ErrorIs(t, err, ErrGuardianNodeGroupEmpty)
	})

	t.Run("trims and deduplicates", func(t *testing.T) {
		require.NoError(t, state.Set(key, types.Encode(&types.ConfigItem{
			Key: string(key),
			Value: &types.ConfigItem_Arr{Arr: &types.ArrayConfig{Value: []string{
				" addr-a ", "", "addr-b", "addr-a", "addr-b",
			}}},
		})))
		addrs, err := GetGuardianNodeAddrs(state, title)
		require.NoError(t, err)
		require.Equal(t, []string{"addr-a", "addr-b"}, addrs)
		joined, err := GetGuardianNodeAddrsString(state, title)
		require.NoError(t, err)
		require.Equal(t, "addr-a,addr-b", joined)
		require.True(t, IsGuardianAddress(joined, "addr-b"))
		require.False(t, IsGuardianAddress(joined, "addr"))
		require.False(t, IsGuardianAddress(joined, ""))
	})
}
