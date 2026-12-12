package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Sidecar talks to the RGB sidecar twice:
//   - gRPC (published sidecar port) for read-only ParseInvoice / ListAssets / Sync;
//   - the test-only HTTP simulation endpoints for the signet E2E (user_pay, provide_consignment,
//     user_invoice). Those endpoints exist only when RGB_SIDECAR_TEST_LISTEN is set.
type Sidecar struct {
	conn     *grpc.ClientConn
	client   pb.RgbSidecarClient
	testHTTP string
	hc       *http.Client
}

func newSidecar(grpcAddr, testHTTP string) (*Sidecar, error) {
	conn, err := grpc.Dial(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial sidecar %s: %w", grpcAddr, err)
	}
	return &Sidecar{
		conn:     conn,
		client:   pb.NewRgbSidecarClient(conn),
		testHTTP: strings.TrimRight(testHTTP, "/"),
		hc:       &http.Client{Timeout: 120 * time.Second},
	}, nil
}

func (s *Sidecar) close() { _ = s.conn.Close() }

func (s *Sidecar) parseInvoice(ctx context.Context, invoice string) (*pb.ParsedInvoiceResponse, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.client.ParseInvoice(cctx, &pb.ParseInvoiceRequest{Invoice: invoice})
}

func (s *Sidecar) listAssets(ctx context.Context) (*pb.ListAssetsResponse, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.client.ListAssets(cctx, &pb.ListAssetsRequest{})
}

func (s *Sidecar) sync(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err := s.client.Sync(cctx, &pb.SyncRequest{})
	return err
}

type sidecarTestReply map[string]any

func (s *Sidecar) testPost(ctx context.Context, path string, in any) (sidecarTestReply, error) {
	if s.testHTTP == "" {
		return nil, fmt.Errorf("sidecar test HTTP endpoint is not configured")
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.testHTTP+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sidecar %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out sidecarTestReply
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("sidecar %s: HTTP %d: %s", path, resp.StatusCode, truncate(raw, 400))
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = string(raw)
		}
		return nil, fmt.Errorf("sidecar %s: HTTP %d: %s", path, resp.StatusCode, truncate([]byte(msg), 400))
	}
	return out, nil
}

func (s *Sidecar) userPay(ctx context.Context, invoice string) (psbt, consignment string, err error) {
	out, err := s.testPost(ctx, "/sim/user_pay", map[string]any{"invoice": invoice})
	if err != nil {
		return "", "", err
	}
	psbt, _ = out["psbt"].(string)
	consignment, _ = out["consignment"].(string)
	if psbt == "" || consignment == "" {
		return "", "", fmt.Errorf("sidecar user_pay returned no psbt/consignment")
	}
	return psbt, consignment, nil
}

func (s *Sidecar) provideConsignment(ctx context.Context, consignmentHex, receiveID string) (string, error) {
	out, err := s.testPost(ctx, "/sim/provide_consignment", map[string]any{
		"consignment": consignmentHex,
		"receive_id":  receiveID,
	})
	if err != nil {
		return "", err
	}
	status, _ := out["status"].(string)
	return status, nil
}

func (s *Sidecar) userInvoice(ctx context.Context, symbol string, amount int64) (string, error) {
	out, err := s.testPost(ctx, "/sim/user_invoice", map[string]any{
		"asset_symbol": symbol,
		"amount":       amount,
	})
	if err != nil {
		return "", err
	}
	invoice, _ := out["invoice"].(string)
	if invoice == "" {
		return "", fmt.Errorf("sidecar user_invoice returned an empty invoice")
	}
	return invoice, nil
}

func (s *Sidecar) assetIDFor(ctx context.Context, sidecarSymbol string) (string, uint32, error) {
	resp, err := s.listAssets(ctx)
	if err != nil {
		return "", 0, err
	}
	for _, a := range resp.GetAssets() {
		if a.GetAssetSymbol() == sidecarSymbol {
			return a.GetAssetId(), a.GetPrecision(), nil
		}
	}
	return "", 0, fmt.Errorf("sidecar has no asset with symbol %q", sidecarSymbol)
}

func (s *Sidecar) listSeals(ctx context.Context, symbol string) (*pb.ListSealsResponse, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.client.ListSeals(cctx, &pb.ListSealsRequest{AssetSymbol: symbol})
}

func (s *Sidecar) getBalance(ctx context.Context, symbol string) (*pb.Balance, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.client.GetBalance(cctx, &pb.GetBalanceRequest{AssetSymbol: symbol})
}
