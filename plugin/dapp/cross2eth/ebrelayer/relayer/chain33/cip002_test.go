package chain33

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/33cn/chain33/common"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

func TestLegacyBridgeBeforeSigning(t *testing.T) {
	const receiver = "0x123456789012345678901234567890123456789012"
	_, err := burnAsync("", "", receiver, 1, "", "", "")
	require.ErrorContains(t, err, "20-byte")
	_, err = lockAsync("", receiver, 1, "", "", "")
	require.ErrorContains(t, err, "20-byte")
	_, err = withdrawAsync("", "", receiver, 1, "", "", "")
	require.ErrorContains(t, err, "20-byte")
	_, err = burnWithIncreaseAsync("", "", receiver, 1, "", "", "")
	require.ErrorContains(t, err, "20-byte")
}

func TestLegacyBridgeGas(t *testing.T) {
	k, err := (secp256k1.Driver{}).GenKey()
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch in.Method {
		case "Chain33.GetChainConfig":
			result = rpctypes.ChainConfigInfo{ChainID: chainID, MinTxFeeRate: 11000, MaxTxFee: 1000000}
		case "Chain33.GetProperFee":
			result = rpctypes.ReplyProperFee{ProperFee: 12500}
		default:
			t.Error(in.Method)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	defer srv.Close()
	for _, budget := range []int64{0, 500000, 1000001} {
		encoded, err := createEvmTx(k, &types.ReqNil{}, "evm", "", budget, srv.URL)
		if budget > 1000000 {
			require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
			continue
		}
		require.NoError(t, err)
		raw, err := common.FromHex(encoded)
		require.NoError(t, err)
		var tx types.Transaction
		require.NoError(t, types.Decode(raw, &tx))
		require.True(t, tx.CheckSign(-1))
		require.Equal(t, max(budget, 12500), tx.Fee)
	}
}
