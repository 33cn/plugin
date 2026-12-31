// Command pqbench measures transaction serialization and Chain33 block signature
// verification only. It neither broadcasts transactions nor reads wallet keys.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	commonlog "github.com/33cn/chain33/common/log"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	token "github.com/33cn/plugin/plugin/dapp/token/types"
)

type measurement struct {
	Mode                                            string
	Transactions, Transfers, BlockBytes, LightBytes int
	Rate, TotalFee                                  int64
	VerifyUS                                        []int64
	P50US, P95US                                    int64
	AllocatedBytesPerRound                          uint64
	Go, Platform                                    string
	Parallelism                                     int
}

func main() {
	n := flag.Int("n", 1500, "number of synthetic transactions")
	rate := flag.Int64("rate", 100000, "fee per billing unit")
	rounds := flag.Int("rounds", 20, "measured verification rounds per block")
	batch := flag.Int("batch", 10, "outputs per batch transfer")
	flag.Parse()
	if *n < 1 || *n > 10000 || *rounds < 1 || *rounds > 10000 || *batch < 1 || *batch > token.MaxBatchOutputs || *rate < 1 || *rate > 1e10 {
		log.Fatal("invalid load, fee rate or output count")
	}
	commonlog.SetLogLevel("error")
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}}, nil)
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 0}})
	var recipients []string
	for i := 0; i < *batch; i++ {
		to, _ := util.Genaddress()
		recipients = append(recipients, to)
	}
	for _, mode := range []string{"legacy", "mixed", "pq", "pq-batch"} {
		b := &types.Block{Height: 1, Txs: make([]*types.Transaction, *n)}
		m := measurement{Mode: mode, Transactions: *n, Transfers: *n, Rate: *rate, Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Parallelism: runtime.GOMAXPROCS(0)}
		if mode == "pq-batch" {
			m.Transfers *= *batch
		}
		// Use one throwaway key per worker and per algorithm. Do not reuse a
		// signature or a transaction between slots or across scenarios.
		var wg sync.WaitGroup
		workers := min(*n, m.Parallelism)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(start int) {
				defer wg.Done()
				_, legacy := util.Genaddress()
				pq, err := leansphincs.Driver{}.GenKey()
				if err != nil {
					log.Fatal(err)
				}
				for i := start; i < *n; i += workers {
					tx := util.CreateCoinsTx(cfg, nil, recipients[0], 1)
					if mode == "pq-batch" {
						tx = batchTx(recipients, cfg.GetChainID())
					}
					tx.Nonce = int64(i + 1)
					key, ty := pq, types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
					if mode == "legacy" || mode == "mixed" && i%2 == 0 {
						key, ty = legacy, types.SECP256K1
					}
					tx.Signature = &types.Signature{Ty: ty}
					tx.Fee, err = tx.GetRealFee(*rate)
					if err != nil {
						log.Fatal(err)
					}
					if err = tx.SignTx(ty, key); err != nil {
						log.Fatal(err)
					}
					if err = tx.Check(cfg, 1, *rate, 0); err != nil {
						log.Fatal(err)
					}
					b.Txs[i] = tx
				}
			}(w)
		}
		wg.Wait()
		// Model the DHT envelope, not actual network traffic. The first user
		// transaction stands in for the miner; there is no consensus proof.
		light := &types.LightBlock{Header: b.GetHeader(cfg), MinerTx: b.Txs[0]}
		for _, tx := range b.Txs {
			m.TotalFee += tx.Fee
			light.STxHashes = append(light.STxHashes, types.CalcTxShortHash(tx.Hash()))
		}
		m.BlockBytes = len(types.Encode(b))
		m.LightBytes = len(types.Encode(light))
		if !b.CheckSign(cfg) {
			log.Fatal("invalid synthetic block")
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < *rounds; i++ {
			start := time.Now()
			if !b.CheckSign(cfg) {
				log.Fatal("signature verification failed")
			}
			m.VerifyUS = append(m.VerifyUS, time.Since(start).Microseconds())
		}
		runtime.ReadMemStats(&after)
		m.AllocatedBytesPerRound = (after.TotalAlloc - before.TotalAlloc) / uint64(*rounds)
		samples := append([]int64(nil), m.VerifyUS...)
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		m.P50US = samples[(*rounds*50-1)/100]
		m.P95US = samples[(*rounds*95-1)/100]
		if err := json.NewEncoder(os.Stdout).Encode(m); err != nil {
			log.Fatalf("write result: %v", err)
		}
	}
}

func batchTx(recipients []string, chainID int32) *types.Transaction {
	b := &token.TokenBatchTransfer{Symbol: "TEST"}
	for _, to := range recipients {
		b.Outputs = append(b.Outputs, &token.TokenBatchOutput{To: to, Amount: 1})
	}
	a := &token.TokenAction{Ty: token.TokenActionBatchTransfer, Value: &token.TokenAction_BatchTransfer{BatchTransfer: b}}
	return &types.Transaction{Execer: []byte(token.TokenX), To: address.ExecAddress(token.TokenX), ChainID: chainID, Payload: types.Encode(a)}
}
