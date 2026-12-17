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

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Sidecar talks to the RGB sidecar twice:
//   - gRPC (published sidecar port) for read-only ParseInvoice / ListAssets / Sync;
//   - the test-only HTTP simulation endpoints for the signet E2E (user_pay, provide_consignment,
//     user_invoice). Those endpoints exist only when RGB_SIDECAR_TEST_LISTEN is set.
type Sidecar struct {
	conn      *grpc.ClientConn
	client    pb.RgbSidecarClient
	testHTTP  string
	authToken string
	hc        *http.Client
}

func newSidecar(grpcAddr, testHTTP string) (*Sidecar, error) {
	token, err := rgb20.ResolveSidecarAuthToken("")
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if token != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(rgb20.SidecarAuthUnaryInterceptor(token)))
	}
	conn, err := grpc.Dial(grpcAddr, opts...)
	if err != nil {
		return nil, fmt.Errorf("连接侧车（sidecar）%s 失败：%w", grpcAddr, err)
	}
	return &Sidecar{
		conn:      conn,
		client:    pb.NewRgbSidecarClient(conn),
		testHTTP:  strings.TrimRight(testHTTP, "/"),
		authToken: token,
		hc:        &http.Client{Timeout: 120 * time.Second},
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
		return nil, fmt.Errorf("未配置侧车测试 HTTP 端点")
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
	if s.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.authToken)
	}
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
		return "", "", fmt.Errorf("侧车 user_pay 未返回 psbt / 交割凭证（consignment）")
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
		return "", fmt.Errorf("侧车 user_invoice 返回了空发票")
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
	return "", 0, fmt.Errorf("侧车中不存在符号为 %q 的资产", sidecarSymbol)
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
