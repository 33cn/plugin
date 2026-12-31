package ticket

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util/testnode"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/require"
)

// Driver enablement, wallet policies and testnode singletons are process-wide.
// Do not change the driver set of a running node or another test.
func isolatedPQTest(t *testing.T) bool {
	t.Helper()
	if os.Getenv("CHAIN33_TICKET_PQ_TEST") == t.Name() {
		return true
	}
	// The migration matrix performs dozens of real PQ signatures under -race.
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=5m")
	cmd.Env = append(os.Environ(), "CHAIN33_TICKET_PQ_TEST="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return false
}

func pqNodeConfig(t *testing.T) *types.Chain33Config {
	cfg := types.NewChain33Config(types.ReadFile("testdata/chain33.cfg.toml"))
	cfg.GetModuleConfig().Crypto.EnableTypes = []string{"secp256k1", leansphincs.Name}
	cfg.GetModuleConfig().Address = &address.Config{DefaultDriver: "btc", EnableHeight: map[string]int64{pq.Name: 0}}
	forks, err := cfg.GetForks()
	require.NoError(t, err)
	forks["ticket.ForkTicketVrf"] = types.MaxHeight // isolated chain without ECVRF, never a production migration
	forks[types.ForkQuantumV1], forks[types.ForkQuantumSunset] = 1, 2
	return cfg
}

func TestPQTicketNode(t *testing.T) {
	if !isolatedPQTest(t) {
		return
	}
	cfg := pqNodeConfig(t)
	addr := os.Getenv("CHAIN33_TICKET_REPLAY_ADDR")
	var seed []byte
	if addr == "" {
		key, err := (leansphincs.Driver{}).GenKey()
		require.NoError(t, err)
		addr = address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes())
		seed = key.Bytes()
	} else {
		cfg.GetModuleConfig().Consensus.Minerstart = false
	}
	// Exactly one legacy ticket forces a legacy first block. The PQ key
	// is imported only after that block has been accepted.
	sub := &subConfig{GenesisBlockTime: 1514533394, FlushTicketInterval: 2, Genesis: []*genesisTicket{
		{MinerAddr: "12qyocayNF7Lv6C9qW4avxs2E7U41fKSfv", ReturnAddr: "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt", Count: 1},
		{MinerAddr: addr, ReturnAddr: addr, Count: 12},
	}}
	data, err := json.Marshal(sub)
	cfg.GetSubConfig().Consensus[ty.TicketX] = data
	require.NoError(t, err)
	cfg.GetSubConfig().Wallet[ty.TicketX] = []byte(`{"minerdisable":true}`)
	node := testnode.NewWithConfig(cfg, nil)
	defer node.Close()
	if seed == nil {
		// Non-producing process: no producer wallet, no receipts, no shared DB.
		replay, err := io.ReadAll(os.Stdin)
		require.NoError(t, err)
		var blocks types.Blocks
		require.NoError(t, types.Decode(replay, &blocks))
		require.GreaterOrEqual(t, len(blocks.Items), 3)
		for _, b := range blocks.Items {
			hash := b.Hash(cfg)
			root := append([]byte(nil), b.StateHash...)
			_, main, orphan, err := node.GetBlockChain().ProcessBlock(false, &types.BlockDetail{Block: b}, "ticket-test-peer", true, -1)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			loaded := node.GetBlock(b.Height)
			require.Equal(t, hash, loaded.Hash(cfg))
			require.Equal(t, root, loaded.StateHash)
		}
		return
	}
	api := node.GetAPI()
	require.NoError(t, node.WaitHeightTimeout(1, 12))
	_, err = api.ExecWalletFunc("wallet", "WalletImportPrivkey", &types.ReqWalletImportPrivkey{Privkey: hex.EncodeToString(seed), Label: "pq-miner", AddressID: pq.AddressID})
	require.NoError(t, err)
	require.NoError(t, node.WaitHeightTimeout(3, 18))
	// Ordinary PQ bind must pass the real mempool, unlike tx[0].
	raw, err := types.CallCreateTx(cfg, ty.TicketX, "Tbind", &ty.TicketBind{MinerAddress: addr, ReturnAddress: addr})
	require.NoError(t, err)
	var tx types.Transaction
	require.NoError(t, types.Decode(raw, &tx))
	require.NoError(t, ty.QuoteTicketFee(&tx, addr, cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(4)))
	result, err := api.ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{Addr: addr, TxHex: common.ToHex(types.Encode(&tx)), Expire: "0"})
	require.NoError(t, err)
	raw, err = common.FromHex(result.(*types.ReplySignRawTx).TxHex)
	require.NoError(t, err)
	require.NoError(t, types.Decode(raw, &tx))
	require.True(t, tx.CheckSign(4))
	reply, err := api.SendTx(&tx)
	require.NoError(t, err)
	require.True(t, reply.IsOk, string(reply.Msg))
	var detail *types.TransactionDetail
	require.Eventually(t, func() bool {
		detail, err = api.QueryTx(&types.ReqHash{Hash: tx.Hash()})
		return err == nil && detail != nil && detail.Receipt != nil
	}, 18*time.Second, 100*time.Millisecond)
	require.Equal(t, int32(types.ExecOk), detail.Receipt.Ty)
	var replay types.Blocks
	verifier := newTestClient(t, cfg)
	parent := node.GetBlock(0)
	for height := int64(1); height <= detail.Height; height++ {
		b := node.GetBlock(height)
		replay.Items = append(replay.Items, b)
		require.True(t, b.CheckSign(cfg))
		miner := b.Txs[0]
		require.NoError(t, miner.CheckAtBlockTime(cfg, height, 0, 0, b.BlockTime))
		if height == 1 {
			require.Equal(t, sub.Genesis[0].MinerAddr, miner.From())
			require.ErrorIs(t, miner.CheckAtBlockTime(cfg, 2, 0, 0, b.BlockTime), types.ErrQuantumSunset)
		} else {
			require.Equal(t, types.EncodeSignID(leansphincs.ID, pq.AddressID), miner.Signature.Ty)
			require.Equal(t, addr, miner.From())
			require.NoError(t, miner.Check(cfg, height, cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(height)))
			var a ty.TicketAction
			require.NoError(t, types.Decode(miner.Payload, &a))
			require.True(t, strings.HasPrefix(a.GetMiner().TicketId, addr+":"))
			require.Equal(t, ty.GetTicketMinerParam(cfg, height).CoinReward, a.GetMiner().Reward)
		}
		blocks, err := api.GetBlocks(&types.ReqBlocks{Start: height, End: height, IsDetail: true})
		require.NoError(t, err)
		require.NoError(t, verifier.CheckBlock(parent, blocks.Items[0]))
		parent = b
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=40s")
	cmd.Env = append(os.Environ(), "CHAIN33_TICKET_REPLAY_ADDR="+addr)
	cmd.Stdin = bytes.NewReader(types.Encode(&replay))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("replay: %v\n%s", err, out)
	}
}
