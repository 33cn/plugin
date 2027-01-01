//go:build integration

package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Each node has its own LevelDB, gRPC endpoint and process-global fork table.
// Only the main-chain gRPC link is used; do not join any public P2P network.
type processNode struct {
	dir, endpoint string
	client        types.Chain33Client
	stop          func()
}

func newNode(t *testing.T, bin, raw string) *processNode {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	n := &processNode{dir: t.TempDir(), endpoint: l.Addr().String()}
	require.NoError(t, l.Close())
	require.NoError(t, os.Link(bin, filepath.Join(n.dir, "plugin")))
	raw = strings.NewReplacer(`jrpcBindAddr="localhost:8801"`, `jrpcBindAddr="127.0.0.1:0"`,
		`jrpcBindAddr="localhost:8901"`, `jrpcBindAddr="127.0.0.1:0"`,
		`grpcBindAddr="localhost:8802"`, `grpcBindAddr="`+n.endpoint+`"`,
		`grpcBindAddr="localhost:8902"`, `grpcBindAddr="`+n.endpoint+`"`,
		`listenAddr = "localhost:6061"`, `listenAddr = "127.0.0.1:0"`).Replace(raw)
	require.Contains(t, raw, `grpcBindAddr="`+n.endpoint+`"`)
	require.Contains(t, raw, `jrpcBindAddr="127.0.0.1:0"`)
	mod := types.NewChain33Config(raw).GetModuleConfig()
	require.False(t, mod.P2P.Enable)
	require.False(t, mod.DisableForkCheck)
	require.NoError(t, os.WriteFile(filepath.Join(n.dir, "test.toml"), []byte(raw), 0600))
	n.start(t)
	return n
}

func (n *processNode) start(t *testing.T) {
	t.Helper()
	path := filepath.Join(n.dir, "out.log")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	require.NoError(t, err)
	defer out.Close()
	cmd := exec.Command(filepath.Join(n.dir, "plugin"), "-f", "test.toml")
	cmd.Dir, cmd.Stdout, cmd.Stderr = n.dir, out, out
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	var conn *grpc.ClientConn
	stopped := false
	n.stop = func() {
		if stopped {
			return
		}
		stopped = true
		if conn != nil {
			_ = conn.Close()
		}
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("node did not shut down")
		}
		if !cmd.ProcessState.Success() {
			t.Errorf("node %s stopped: %s", n.endpoint, cmd.ProcessState)
		}
		if t.Failed() {
			b, _ := os.ReadFile(path)
			t.Logf("node %s: %s", n.endpoint, b[max(0, len(b)-1800):])
		}
	}
	t.Cleanup(n.stop)
	conn, err = grpc.NewClient(n.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	n.client = types.NewChain33Client(conn)
	n.waitHeight(t, 0)
}

func (n *processNode) waitHeight(t *testing.T, height int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var last int64 = -1
	for {
		h, err := n.client.GetLastHeader(ctx, &types.ReqNil{}, grpc.WaitForReady(true))
		if err == nil {
			last = h.Height
			if last >= height {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s height %d, want %d: %v", n.endpoint, last, height, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (n *processNode) blocks(t *testing.T, end int64) []*types.BlockDetail {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reply, err := n.client.GetBlocks(ctx, &types.ReqBlocks{Start: 1, End: end, IsDetail: true})
	require.NoError(t, err)
	var blocks types.BlockDetails
	require.NoError(t, types.Decode(reply.Msg, &blocks))
	require.Len(t, blocks.Items, int(end))
	// The execution cache can include KV and PrevStatusHash, which the block
	// store does not return after restart. Compare all block and receipt bytes.
	for _, item := range blocks.Items {
		require.NotNil(t, item.GetBlock())
		item.KV, item.PrevStatusHash = nil, nil
	}
	return blocks.Items
}

func TestQuantumProcesses(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "plugin")
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", bin, "../..")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	main := types.ReadFile("../../chain33.toml") + "\n" + types.ReadFile("../../chain33.fork.toml")
	main = strings.Replace(main, "\nenable=true\n", "\nenable=false\n", 1) + "\n[pprof]\nlistenAddr=\"127.0.0.1:0\"\n"
	ticket := newNode(t, bin, main)
	ticket.stop()
	// Drive a fresh isolated main chain one transaction per block using a
	// throwaway genesis account. Do not need the template ticket miner's keys.
	from, priv := util.Genaddress()
	to, _ := util.Genaddress()
	main = strings.NewReplacer(`name="ticket"`, `name="solo"`, `singleMode=false`, `singleMode=true`,
		`genesis="14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"`, `genesis="`+from+`"`).Replace(main) + "\n[consensus.sub.solo]\nwaitTxMs=100\n"
	cfg := types.NewChain33Config(main)
	solo := newNode(t, bin, main)
	para := strings.NewReplacer(`localhost:8802`, solo.endpoint, `startHeight=345850`, "startHeight=1\nmainBlockHashForkHeight=209186",
		`mainForkParacrossCommitTx=2270000`, `mainForkParacrossCommitTx=1850000`,
		`mainLoopCheckCommitTxDoneForkHeight=4320000`, `mainLoopCheckCommitTxDoneForkHeight=3230000`,
		`ForkRootHash=7200000`, `ForkRootHash=4500000`, `writeBlockMsec=2000`, `writeBlockMsec=100`,
		`emptyBlockInterval=["0:50"]`, `emptyBlockInterval=["0:1"]`,
		`ForkQuantumV1=-1`, `ForkQuantumV1=1`, `ForkQuantumEnrollClose=-1`, `ForkQuantumEnrollClose=2`, `ForkQuantumSunset=-1`, `ForkQuantumSunset=3`).Replace(types.ReadFile("../../chain33.para.toml"))
	a, b := newNode(t, bin, para), newNode(t, bin, para)
	advance := func(height int64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tx := util.CreateCoinsTx(cfg, priv, to, height)
		r, err := solo.client.SendTransaction(ctx, tx)
		require.NoError(t, err)
		require.True(t, r.IsOk, "%s", r.Msg)
		solo.waitHeight(t, height)
	}
	for h := int64(1); h <= 4; h++ {
		advance(h)
	}
	a.waitHeight(t, 4)
	b.waitHeight(t, 4)
	before := b.blocks(t, 4)
	b.stop()
	advance(5)
	advance(6)
	a.waitHeight(t, 6)
	b.start(t)
	b.waitHeight(t, 6)
	left, right := a.blocks(t, 6), b.blocks(t, 6)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for i, d := range left {
		h := int64(i + 1)
		require.Equal(t, h, d.Block.Height)
		require.Equal(t, h, d.Block.MainHeight)
		mainHash, err := solo.client.GetBlockHash(ctx, &types.ReqInt{Height: h})
		require.NoError(t, err)
		require.NotEmpty(t, mainHash.Hash)
		require.Equal(t, mainHash.Hash, d.Block.MainHash)
		require.NotEmpty(t, d.Block.StateHash)
		require.NotEmpty(t, d.Block.TxHash)
		require.NotEmpty(t, d.Block.Txs)
		require.NotNil(t, d.Block.Txs[0].GetSignature())
		require.NotEmpty(t, d.Receipts)
		require.Equal(t, int32(types.ExecOk), d.Receipts[0].Ty)
		want := int32(types.SECP256K1)
		if h >= 3 {
			want = types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
		}
		require.Equal(t, want, d.Block.Txs[0].Signature.Ty)
		require.Equal(t, types.Encode(d), types.Encode(right[i]), "block and receipts at %d", h)
		if i < len(before) {
			require.Equal(t, types.Encode(d), types.Encode(before[i]))
		}
		for _, n := range []*processNode{a, b} {
			hash, err := n.client.GetBlockHash(ctx, &types.ReqInt{Height: h})
			require.NoError(t, err)
			require.Equal(t, d.Block.HashByForkHeight(1), hash.Hash)
		}
		t.Logf("height=%d miner=%d state=%x txRoot=%x", h, want, d.Block.StateHash, d.Block.TxHash)
	}
}
