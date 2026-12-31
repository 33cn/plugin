package ethtxs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	ct "github.com/33cn/chain33/types"
	eb "github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/types"
	x2 "github.com/33cn/plugin/plugin/dapp/x2ethereum/types"
	"github.com/stretchr/testify/require"
)

// Use the core JSON transaction builder, a random key and an ephemeral port.
func Test_RelayToChain33(t *testing.T) {
	cfg := ct.NewChain33Config(ct.GetDefaultCfgstring())
	key, err := (secp256k1.Driver{}).GenKey()
	require.NoError(t, err)
	receiver := address.ExecAddress("coins")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch in.Method {
		case "Chain33.CreateTransaction":
			var p rpctypes.CreateTxIn
			if err := json.Unmarshal(in.Params[0], &p); err != nil {
				t.Error(err)
				return
			}
			raw, err := ct.CallCreateTxJSON(cfg, p.Execer, p.ActionName, p.Payload)
			if err != nil {
				t.Error(err)
				return
			}
			result = common.ToHex(raw)
		case "Chain33.GetChainConfig":
			result = rpctypes.ChainConfigInfo{ChainID: cfg.GetChainID(), MinTxFeeRate: 11000, MaxTxFee: 1000000}
		case "Chain33.GetProperFee":
			result = rpctypes.ReplyProperFee{ProperFee: 12500}
		case "Chain33.SendTransaction":
			var p rpctypes.RawParm
			if err := json.Unmarshal(in.Params[0], &p); err != nil {
				t.Error(err)
				return
			}
			b, err := common.FromHex(p.Data)
			var tx ct.Transaction
			if err != nil || ct.Decode(b, &tx) != nil || !tx.CheckSign(-1) || tx.Signature.Ty != ct.SECP256K1 || tx.Fee != 12500 {
				t.Error("invalid legacy claim")
				return
			}
			result = common.ToHex(tx.Hash())
		default:
			t.Error(in.Method)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	defer srv.Close()
	claim := &eb.EthBridgeClaim{Chain33Receiver: receiver, Amount: "100", Symbol: "ETH", ClaimType: x2.LockClaimType}
	_, err = RelayLockToChain33(key, claim, srv.URL)
	require.NoError(t, err)
	claim.ClaimType = x2.BurnClaimType
	_, err = RelayBurnToChain33(key, claim, srv.URL)
	require.NoError(t, err)
}

func TestLegacyBridgeRejectPQ(t *testing.T) {
	k, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(pq.AddressID, k.PubKey().Bytes())
	_, err = LockEthErc20AssetAsync("", "", addr, nil, nil, nil)
	require.ErrorContains(t, err, "pq-v2")
	_, err = BurnAsync("", "", addr, nil, nil, nil)
	require.ErrorContains(t, err, "pq-v2")
	_, err = RelayLockToChain33(k, &eb.EthBridgeClaim{Chain33Receiver: address.ExecAddress("coins")}, "")
	require.ErrorContains(t, err, "explicit leansphincs")
}
