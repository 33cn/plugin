// Command demo runs a small click-through web UI for the RGB/BTC bridge on the signet
// end-to-end environment.
//
// It is a TEST-ONLY tool: the backend holds signet test private keys and the faucet WIF in a
// local config file; the browser never receives them. See README.md.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

//go:embed index.html styles.css app.js assets
var webFS embed.FS

func main() {
	configPath := flag.String("config", "config.json", "path to the backend config file")
	listen := flag.String("listen", "", "override the listen address from config")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("demo: %v", err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	chain := newChain33(cfg.Chain33.RPC)
	gateway := newGateway(cfg.Gateway.BaseURL)
	sidecar, err := newSidecar(cfg.Sidecar.GRPC, cfg.Sidecar.TestHTTP, cfg.Sidecar.AuthToken)
	if err != nil {
		log.Fatalf("demo: %v", err)
	}
	defer sidecar.close()
	btc, err := newBTCNode(cfg.BTC)
	if err != nil {
		// BTC is optional for the RGB-only parts of the demo; the BTC endpoints return the
		// configuration error instead of preventing the server from starting.
		log.Printf("demo: BTC node disabled: %v", err)
		btc = &btcNode{}
	}
	defer btc.close()

	a := &app{
		cfg:        cfg,
		chain:      chain,
		gateway:    gateway,
		sidecar:    sidecar,
		btc:        btc,
		monitoring: newMonitoringClient(cfg),
		evm:        newEVMClient(cfg),
	}

	mux := http.NewServeMux()
	a.routes(mux)
	static, err := fs.Sub(webFS, ".")
	if err != nil {
		log.Fatalf("demo: %v", err)
	}
	mux.Handle("GET /", http.FileServer(http.FS(static)))

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           logRequests(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("RGB/BTC bridge demo (TEST-ONLY, %s) listening on http://%s", cfg.ChainTitle, cfg.Listen)
	log.Printf("chain33=%s gateway=%s sidecar=%s", cfg.Chain33.RPC, cfg.Gateway.BaseURL, cfg.Sidecar.GRPC)

	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-shutdown
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("demo: %v", err)
	}
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never log query strings: they can carry invoices (large opaque strings).
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func commandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("%s %s: %s", name, args[0], string(ee.Stderr))
		}
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out, nil
}
