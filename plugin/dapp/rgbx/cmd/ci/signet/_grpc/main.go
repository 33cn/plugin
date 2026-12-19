// Minimal gRPC probe for the RGB sidecar (ListAssets). Runs on the host against the published
// sidecar port, so it does not need the compose docker network.
//
//	go run ./plugin/dapp/rgbx/cmd/ci/signet/_grpc -addr 127.0.0.1:28061
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:28061", "sidecar gRPC address")
	timeout := flag.Duration("timeout", 10*time.Second, "request timeout")
	doSync := flag.Bool("sync", false, "run Sync first (promotes PendingMint seals to Minted)")
	symbol := flag.String("symbol", "", "asset symbol for Sync (empty = all)")
	flag.Parse()

	token, err := rgb20.ResolveSidecarAuthToken("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "auth:", err)
		os.Exit(1)
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if token != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(rgb20.SidecarAuthUnaryInterceptor(token)))
	}
	conn, err := grpc.Dial(*addr, opts...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	client := pb.NewRgbSidecarClient(conn)

	if *doSync {
		sresp, err := client.Sync(ctx, &pb.SyncRequest{AssetSymbol: *symbol})
		if err != nil {
			fmt.Fprintln(os.Stderr, "Sync:", err)
			os.Exit(1)
		}
		fmt.Printf("Sync OK: changed=%v new_seals=%v\n", sresp.Changed, sresp.NewSeals)
	}

	resp, err := client.ListAssets(ctx, &pb.ListAssetsRequest{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ListAssets:", err)
		os.Exit(1)
	}
	fmt.Printf("ListAssets OK: %d asset(s)\n", len(resp.Assets))
	for _, a := range resp.Assets {
		fmt.Printf("  symbol=%s asset_id=%s schema=%s precision=%d\n",
			a.AssetSymbol, a.AssetId, a.Schema, a.Precision)
	}
}
