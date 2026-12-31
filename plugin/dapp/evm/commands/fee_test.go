package commands

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/33cn/chain33/common/address"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/stretchr/testify/require"
)

func TestTransferWalletFeeCheck(t *testing.T) {
	priv, err := (secp256k1.Driver{}).PrivKeyFromBytes(bytes.Repeat([]byte{9}, 32))
	require.NoError(t, err)
	from := address.PubKeyToAddr(0, priv.PubKey().Bytes())
	to := address.ExecAddress("evm")
	cfg := &rpctypes.ChainConfigInfo{MinTxFeeRate: 12345, MaxTxFee: 90_000}
	action := &evmtypes.EVMContractAction{ContractAddr: to, Para: make([]byte, 20), Amount: 5}
	pq := address.PubKeyToAddr(types.PQAddressID, make([]byte, 32))
	_, err = createEvmTx(cfg, action, "evm", pq, to, "120s", "", 0, 0)
	require.ErrorIs(t, err, evmtypes.ErrUnsupportedPQCaller)
	for _, tc := range []struct {
		fee  int64
		want error
	}{
		{cfg.MinTxFeeRate - 1, types.ErrTxFeeTooLow}, {cfg.MaxTxFee + 1, types.ErrTxFeeTooHigh}, {50_000, nil},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string
				Params []types.ReqSignRawTx
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "Chain33.SignRawTx" || len(req.Params) != 1 {
				t.Errorf("unexpected RPC: %v, %s", err, req.Method)
				http.Error(w, "unexpected RPC", 400)
				return
			}
			raw, err := hex.DecodeString(req.Params[0].TxHex)
			var tx types.Transaction
			if err != nil || types.Decode(raw, &tx) != nil || tx.Fee != cfg.MinTxFeeRate || tx.Signature != nil {
				t.Error("bad unsigned transaction")
			}
			tx.Fee = tc.fee
			tx.Sign(types.SECP256K1, priv)
			_ = json.NewEncoder(w).Encode(map[string]string{"result": hex.EncodeToString(types.Encode(&tx))})
		}))
		raw, err := createEvmTx(cfg, action, "evm", from, to, "120s", s.URL, 0, 0)
		s.Close()
		require.ErrorIs(t, err, tc.want)
		require.Equal(t, tc.want == nil, raw != "")
	}
	require.ErrorIs(t, checkSignedTx(hex.EncodeToString(types.Encode(&types.Transaction{To: to})), cfg), types.ErrSign)
}

func TestEVMFeeChainID(t *testing.T) {
	cmd := EvmCmd()
	cfg := &rpctypes.ChainConfigInfo{ChainID: 23}
	require.NoError(t, cmd.ParseFlags(nil))
	require.Equal(t, cfg.ChainID, evmChainID(cmd, cfg))
	require.NoError(t, cmd.ParseFlags([]string{"--chainID=0"}))
	require.Zero(t, evmChainID(cmd, cfg))
}
