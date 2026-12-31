//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	commonlog "github.com/33cn/chain33/common/log"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/chain33/util/testnode"
	_ "github.com/33cn/plugin/plugin/mempool/price"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

type soloSample struct {
	Mode                                  string
	Transactions, Parallelism, BlockBytes int
	FeeRate, TotalFee, DBGrowth           int64
	Hits                                  []int
	AdmitUS, MineUS                       int64
	ExecUS                                []int64
	P50US, P95US                          int64
}

// This measures a local node, not a network. Solo is paused while filling the
// pool so a slow signer cannot cause partial blocks. No external RPC or peers.
func TestSoloCapacity(t *testing.T) {
	n := 30
	if os.Getenv("CIP002_BENCH_FULL") == "1" {
		n = 1500
	}
	commonlog.SetLogLevel("error")
	raw := strings.NewReplacer(
		"enableTypes=[]", `enableTypes=["secp256k1","ed25519","secp256k1eth","leansphincs"]`,
		"# pq=0", "pq=0", `name="timeline"`, `name="price"`,
		"poolCacheSize=102400", "poolCacheSize=10240",
		"maxTxNumPerAccount=100000", "maxTxNumPerAccount=100\nisLevelFee=true\nmaxTxFeeRate=10000000\nmaxTxFee=1000000000",
		"maxTxNumber = 10000", fmt.Sprintf("maxTxNumber = %d", n),
	).Replace(types.GetDefaultCfgstring()) + "\n[mempool.sub.price]\npoolCacheSize=10240\n[mver.mempool]\nmaxTxFee=1000000000\n"
	cfg := types.NewChain33Config(raw)
	cfg.SetFork(types.ForkQuantumV1, 0)
	cfg.SetDappFork("pq", "Enable", 0)
	mod := cfg.GetModuleConfig()
	require.False(t, mod.P2P.Enable)
	require.Equal(t, "price", mod.Mempool.Name)
	require.True(t, mod.Mempool.IsLevelFee)
	require.EqualValues(t, 100, mod.Mempool.MaxTxNumPerAccount)
	require.EqualValues(t, 10240, mod.Mempool.PoolCacheSize)
	require.EqualValues(t, 10000000, mod.Mempool.MaxTxFeeRate)
	require.EqualValues(t, n, cfg.GetP(2).MaxTxNumber)
	node := testnode.NewWithConfig(cfg, nil)
	require.NotNil(t, node)
	defer node.Close()
	api, client := node.GetAPI(), node.GetClient()
	request := func(topic string, event int64, data any) any {
		t.Helper()
		msg := client.NewMessage(topic, event, data)
		require.NoError(t, client.SendTimeout(msg, true, 5*time.Second))
		r, err := client.WaitTimeout(msg, 10*time.Second)
		require.NoError(t, err)
		return r.GetData()
	}
	miner := func(event int64) {
		t.Helper()
		reply := request("consensus", event, nil).(*types.Reply)
		require.True(t, reply.IsOk, "%s", reply.Msg)
	}
	send := func(tx *types.Transaction) {
		t.Helper()
		r, err := api.SendTx(tx)
		require.NoError(t, err)
		require.True(t, r.IsOk, "%s", r.Msg)
	}
	mine := func(height int64) int64 {
		t.Helper()
		start := time.Now()
		miner(types.EventMinerStart)
		require.Eventually(t, func() bool {
			h, err := api.GetLastHeader()
			return err == nil && h.Height == height
		}, 30*time.Second, time.Millisecond)
		elapsed := time.Since(start).Microseconds()
		miner(types.EventMinerStop)
		return elapsed
	}
	dbBytes := func() int64 {
		t.Helper()
		var size int64
		err := filepath.WalkDir(mod.BlockChain.DbPath, func(_ string, f fs.DirEntry, err error) error {
			// LevelDB may retire a table during a compaction.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !f.Type().IsRegular() {
				return err
			}
			info, err := f.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err == nil {
				size += info.Size()
			}
			return err
		})
		require.NoError(t, err)
		return size
	}
	// Fund both kinds of sender before measuring. A full block has exactly
	// 100 transactions per active sender, the production per-account limit.
	const senders = 15
	var old, pq [senders]crypto.PrivKey
	for i := range old {
		_, old[i] = util.Genaddress()
		key, err := leansphincs.Driver{}.GenKey()
		require.NoError(t, err)
		pq[i] = key
	}
	miner(types.EventMinerStop)
	// Let the Solo loop finish any 1 ms idle poll already in progress.
	time.Sleep(10 * time.Millisecond)
	rate := mod.Mempool.MaxTxFeeRate
	for i := range old {
		for _, dest := range []string{address.PubKeyToAddr(address.DefaultID, old[i].PubKey().Bytes()), address.PubKeyToAddr(types.PQAddressID, pq[i].PubKey().Bytes())} {
			tx := util.CreateCoinsTx(cfg, nil, dest, 500*cfg.GetCoinPrecision())
			tx.Fee = rate
			require.NoError(t, tx.SignTx(types.SECP256K1, node.GetGenesisKey()))
			send(tx)
		}
	}
	mine(1)
	require.Len(t, node.GetBlock(1).Txs, 2*senders)
	for index, mode := range []string{"legacy", "mixed", "pq"} {
		height := int64(index + 2)
		s := soloSample{Mode: mode, Transactions: n, Parallelism: runtime.GOMAXPROCS(0), FeeRate: rate}
		to, _ := util.Genaddress()
		txs := make([]*types.Transaction, n)
		var group errgroup.Group
		for worker := range senders {
			group.Go(func() error {
				for i := worker; i < n; i += senders {
					key, ty := old[worker], int32(types.SECP256K1)
					if mode == "pq" || mode == "mixed" && i%2 == 1 {
						key, ty = pq[worker], types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
					}
					tx := util.CreateCoinsTx(cfg, nil, to, 1)
					tx.Nonce = height*10000 + int64(i)
					tx.Signature = &types.Signature{Ty: ty}
					fee, err := tx.GetRealFee(rate)
					if err != nil {
						return err
					}
					tx.Fee = fee
					if err := tx.SignTx(ty, key); err != nil {
						return err
					}
					txs[i] = tx
				}
				return nil
			})
		}
		require.NoError(t, group.Wait())
		hashes := make([]string, n)
		pending := make(map[string]bool, n)
		for i, tx := range txs {
			hashes[i] = types.CalcTxShortHash(tx.Hash())
			pending[string(tx.FullHash())] = true
			s.TotalFee += tx.Fee
		}
		// Use the same short-hash lookup as DHT LightBlock. This is local
		// lookup only, not the DHT timeout, retrieval or propagation path.
		loaded := 0
		for _, count := range []int{0, 9 * n / 10, n} {
			start := time.Now()
			for _, tx := range txs[loaded:count] {
				send(tx)
			}
			s.AdmitUS += time.Since(start).Microseconds()
			loaded = count
			got := request("mempool", types.EventTxListByHash, &types.ReqTxHashList{Hashes: hashes, IsShortHash: true}).(*types.ReplyTxList)
			require.Len(t, got.Txs, n)
			hits := 0
			for i, tx := range got.Txs {
				if tx != nil {
					hits++
					require.Equal(t, txs[i].FullHash(), tx.FullHash())
				}
			}
			require.Equal(t, count, hits)
			s.Hits = append(s.Hits, hits)
		}
		require.Len(t, pending, n)
		prev, err := api.GetLastHeader()
		require.NoError(t, err)
		require.Equal(t, height-1, prev.Height)
		before := dbBytes()
		s.MineUS = mine(height)
		s.DBGrowth = dbBytes() - before
		blocks, err := api.GetBlocks(&types.ReqBlocks{Start: height, End: height, IsDetail: true})
		require.NoError(t, err)
		require.Len(t, blocks.Items, 1)
		d := blocks.Items[0]
		require.Len(t, d.Block.Txs, n)
		require.Len(t, d.Receipts, n)
		s.BlockBytes = len(types.Encode(d.Block))
		for i, tx := range d.Block.Txs {
			require.EqualValues(t, types.ExecOk, d.Receipts[i].Ty)
			delete(pending, string(tx.FullHash()))
		}
		require.Zero(t, len(pending), "missing signed transactions")
		require.EqualValues(t, n, node.GetAccount(d.Block.StateHash, to).Balance)
		// Re-run only the executor over the same pre-state. Do not commit
		// this replay or include it in the measured time to mine one block.
		for j := 0; j <= 20; j++ {
			start := time.Now()
			res, err := util.ExecTx(client, prev.StateHash, d.Block)
			elapsed := time.Since(start).Microseconds()
			require.NoError(t, err)
			require.Len(t, res.Receipts, n)
			for _, r := range res.Receipts {
				if r.Ty != types.ExecOk {
					t.Fatalf("replay failed: %v", r)
				}
			}
			if j > 0 {
				s.ExecUS = append(s.ExecUS, elapsed)
			}
		}
		samples := append([]int64(nil), s.ExecUS...)
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		s.P50US, s.P95US = samples[9], samples[18]
		out, err := json.Marshal(s)
		require.NoError(t, err)
		t.Logf("sample: %s", out)
	}
}
