package ethereum

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	c33 "github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	ct "github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/ethinterface"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/ethtxs"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/events"
	x2 "github.com/33cn/plugin/plugin/dapp/x2ethereum/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

type claimSource struct {
	ethinterface.EthClientSpec
	receipt *types.Receipt
	err     error
}

func (s *claimSource) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return s.receipt, s.err
}
func (s *claimSource) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return &types.Header{Number: big.NewInt(50)}, nil
}

func TestPQPendingClaim(t *testing.T) {
	t.Run("lock", func(t *testing.T) { testPQPendingClaim(t, false) })
	t.Run("burn", func(t *testing.T) { testPQPendingClaim(t, true) })
}

func testPQPendingClaim(t *testing.T, burn bool) {
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	a, err := chain33tx.NewAccount(leansphincs.Name, address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes()))
	require.NoError(t, err)
	db := dbm.NewDB("pqClaim", "memdb", "", 0)
	defer db.Close()
	bank := common.HexToAddress("0x1234")
	contract := ethtxs.LoadABI(ethtxs.BridgeBankABI)
	lock := contract.Events[events.LogLock.String()]
	receiver := address.ExecAddress("coins")
	data, err := lock.Inputs.NonIndexed().Pack(common.HexToAddress("0x5678"), []byte(receiver), common.Address{}, "ETH", big.NewInt(1e18), big.NewInt(4))
	require.NoError(t, err)
	sig := lock.ID
	action := x2.NameEth2Chain33Action
	burnEvent := contract.Events[events.LogChain33TokenBurn.String()]
	if burn {
		sig = burnEvent.ID
		action = x2.NameWithdrawEthAction
		data, err = burnEvent.Inputs.NonIndexed().Pack(common.Address{}, "BTY", big.NewInt(1e8), common.HexToAddress("0x5678"), []byte(receiver), big.NewInt(4))
		require.NoError(t, err)
	}
	l := types.Log{Address: bank, BlockNumber: 10, BlockHash: common.HexToHash("0x11"), TxHash: common.HexToHash("0x12"), TxIndex: 2, Index: 3, Topics: []common.Hash{sig}, Data: data}
	src := &claimSource{receipt: &types.Receipt{Status: 1, BlockNumber: big.NewInt(10), BlockHash: l.BlockHash, TxHash: l.TxHash, TransactionIndex: l.TxIndex, Logs: []*types.Log{&l}}}
	var mu sync.Mutex
	var sends []string
	var creates, queries int
	var tx ct.Transaction
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		out := map[string]interface{}{}
		switch in.Method {
		case "Chain33.CreateTransaction":
			creates++
			var p rpctypes.CreateTxIn
			var claim x2.Eth2Chain33
			if json.Unmarshal(in.Params[0], &p) != nil || ct.JSONToPB(p.Payload, &claim) != nil || claim.Amount != "100000000" || claim.Chain33Receiver != receiver || p.ActionName != action {
				t.Error("unexpected claim")
				return
			}
			payload := ct.Encode(&x2.X2EthereumAction{Ty: x2.TyEth2Chain33Action, Value: &x2.X2EthereumAction_Eth2Chain33Lock{Eth2Chain33Lock: &claim}})
			if burn {
				payload = ct.Encode(&x2.X2EthereumAction{Ty: x2.TyWithdrawEthAction, Value: &x2.X2EthereumAction_Eth2Chain33Burn{Eth2Chain33Burn: &claim}})
			}
			out["result"] = c33.ToHex(ct.Encode(&ct.Transaction{Execer: []byte(p.Execer), Payload: payload, ChainID: 42, Nonce: 1, To: address.ExecAddress(p.Execer)}))
		case "Chain33.GetChainConfig":
			out["result"] = rpctypes.ChainConfigInfo{ChainID: 42, MinTxFeeRate: 11000, MaxTxFee: 1000000}
		case "Chain33.GetProperFee":
			out["result"] = rpctypes.ReplyProperFee{ProperFee: 13000}
		case "Chain33.SendTransaction":
			var p rpctypes.RawParm
			if json.Unmarshal(in.Params[0], &p) != nil {
				t.Error("invalid send")
				return
			}
			sends = append(sends, p.Data)
			b, _ := c33.FromHex(p.Data)
			if ct.Decode(b, &tx) != nil || !tx.CheckSign(-1) || tx.From() != a.Address || tx.Fee < 8*13000 {
				t.Error("invalid signed transaction")
				return
			}
			if _, err := db.Get(pendingKey); err != nil {
				t.Error("send before durable write")
			}
			if len(sends) == 1 {
				out["error"] = "timeout"
			} else {
				out["result"] = c33.ToHex(tx.Hash())
			}
		case "Chain33.QueryTransaction":
			queries++
			switch queries {
			case 1:
				out["error"] = "timeout"
			case 2:
				out["error"] = ct.ErrNotFound.Error()
			default:
				receipt := &rpctypes.ReceiptDataResult{Ty: ct.ExecOk}
				if queries == 3 {
					receipt.Ty = ct.ExecErr
				}
				out["result"] = rpctypes.TransactionDetail{Tx: &rpctypes.Transaction{Hash: c33.ToHex(tx.Hash()), From: tx.From()}, Receipt: receipt}
			}
		default:
			t.Errorf("unexpected RPC %s", in.Method)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	start := func() *Relayer4Ethereum {
		return &Relayer4Ethereum{signer: a, db: db, clientSpec: src, clientChainID: big.NewInt(1), rpcURL2Chain33: srv.URL, bridgeBankAddr: bank, bridgeBankAbi: contract, bridgeBankEventLockSig: lock.ID.Hex(), bridgeBankEventBurnSig: burnEvent.ID.Hex()}
	}
	r := start()
	require.NoError(t, db.SetSync(chain33AccountKey, []byte("legacy")))
	require.NoError(t, r.ImportChain33PrivateKey("test", c33.ToHex(key.Bytes())))
	stored, err := db.Get(chain33AccountKey)
	require.NoError(t, err)
	require.Equal(t, "legacy", string(stored))
	other, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	require.Error(t, r.ImportChain33PrivateKey("test", c33.ToHex(other.Bytes())))
	r.initBridgeBankTx()
	require.NoError(t, r.setEthTxEvent(l))
	var failures int32
	src.err = errors.New("source unavailable")
	r.procNewHeight(context.Background(), &failures)
	require.Zero(t, r.eventLogIndex.Height)
	src.err = nil
	src.receipt.Logs = append(src.receipt.Logs, &l)
	require.ErrorContains(t, r.procBridgeBankLogs(l), "multiple")
	src.receipt.Logs = src.receipt.Logs[:1]
	require.ErrorContains(t, r.procBridgeBankLogs(l), "timeout")
	r = start()
	require.NoError(t, r.RestorePrivateKeys("test"))
	require.ErrorContains(t, r.procBridgeBankLogs(l), "timeout")
	require.ErrorContains(t, r.procBridgeBankLogs(l), "awaiting")
	require.ErrorContains(t, r.procBridgeBankLogs(l), "reconcile")
	_, err = db.Get(l.TxHash.Bytes())
	require.ErrorIs(t, err, dbm.ErrNotFoundInDb)
	r.procNewHeight(context.Background(), &failures)
	require.Equal(t, l.BlockNumber, r.getLastBridgeBankProcessedHeight().Height)
	require.NoError(t, r.procBridgeBankLogs(l))
	_, err = db.Get(pendingKey)
	require.ErrorIs(t, err, dbm.ErrNotFoundInDb)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, creates)
	require.Equal(t, 4, queries)
	require.Len(t, sends, 2)
	require.Equal(t, sends[0], sends[1])
	actual, err := db.Get(calcRelay2Chain33Txhash(1))
	require.NoError(t, err)
	require.Equal(t, c33.ToHex(tx.Hash()), string(actual))
	_, err = db.Get(calcRelay2Chain33Txhash(2))
	require.ErrorIs(t, err, dbm.ErrNotFoundInDb)
}
