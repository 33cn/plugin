package ethtxs

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/plugin/plugin/dapp/cross2eth/ebrelayer/relayer/events"
	"github.com/stretchr/testify/require"
)

func TestLegacyBridgeRecipients(t *testing.T) {
	k, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(pq.AddressID, k.PubKey().Bytes())
	_, err = LockEthErc20AssetAsync("", "", addr, nil, nil, nil, nil)
	require.ErrorContains(t, err, "pq-v2")
	_, err = BurnAsync("", "", addr, nil, nil, nil, nil)
	require.ErrorContains(t, err, "pq-v2")
	for _, n := range []int{19, 20, 38} {
		raw := bytes.Repeat([]byte{1}, n)
		lock, err1 := LogLockToEthBridgeClaim(&events.LockEvent{To: raw, Nonce: big.NewInt(1), Value: big.NewInt(100)}, 1, "", "", 8)
		burn, err2 := LogBurnToEthBridgeClaim(&events.BurnEvent{Chain33Receiver: raw, Nonce: big.NewInt(2), Amount: big.NewInt(100)}, 1, "", "", 8)
		if n != 20 {
			require.ErrorContains(t, err1, "20 recipient bytes")
			require.ErrorContains(t, err2, "20 recipient bytes")
			continue
		}
		require.NoError(t, err1)
		require.NoError(t, err2)
		require.Equal(t, lock.Chain33Receiver, burn.Chain33Receiver)
		parsed, err := address.NewBtcAddress(lock.Chain33Receiver)
		require.NoError(t, err)
		require.Equal(t, raw, parsed.Hash160[:])
	}
}
