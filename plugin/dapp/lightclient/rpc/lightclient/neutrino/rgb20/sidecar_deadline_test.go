package rgb20

import (
	"context"
	"sync"
	"testing"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// deadlineClient records the context deadline left when each RPC reaches the client. It embeds
// the generated client interface so only the methods under test need implementations.
type deadlineClient struct {
	pb.RgbSidecarClient
	mu        sync.Mutex
	remaining map[string]time.Duration
}

func (c *deadlineClient) record(name string, ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		c.remaining[name] = time.Until(deadline)
		return
	}
	c.remaining[name] = -1
}

func (c *deadlineClient) BuildWithdrawal(ctx context.Context, _ *pb.BuildWithdrawalRequest,
	_ ...grpc.CallOption) (*pb.BuildWithdrawalResponse, error) {
	c.record("BuildWithdrawal", ctx)
	return &pb.BuildWithdrawalResponse{}, nil
}

func (c *deadlineClient) FinalizeWithdrawal(ctx context.Context, _ *pb.FinalizeWithdrawalRequest,
	_ ...grpc.CallOption) (*pb.FinalizeWithdrawalResponse, error) {
	c.record("FinalizeWithdrawal", ctx)
	return &pb.FinalizeWithdrawalResponse{}, nil
}

func (c *deadlineClient) BuildConsolidation(ctx context.Context, _ *pb.BuildConsolidationRequest,
	_ ...grpc.CallOption) (*pb.BuildConsolidationResponse, error) {
	c.record("BuildConsolidation", ctx)
	return &pb.BuildConsolidationResponse{}, nil
}

func (c *deadlineClient) FinalizeConsolidation(ctx context.Context, _ *pb.FinalizeConsolidationRequest,
	_ ...grpc.CallOption) (*pb.FinalizeConsolidationResponse, error) {
	c.record("FinalizeConsolidation", ctx)
	return &pb.FinalizeConsolidationResponse{}, nil
}

func (c *deadlineClient) BuildSweep(ctx context.Context, _ *pb.BuildSweepRequest,
	_ ...grpc.CallOption) (*pb.BuildSweepResponse, error) {
	c.record("BuildSweep", ctx)
	return &pb.BuildSweepResponse{}, nil
}

func (c *deadlineClient) FinalizeSweep(ctx context.Context, _ *pb.FinalizeSweepRequest,
	_ ...grpc.CallOption) (*pb.FinalizeSweepResponse, error) {
	c.record("FinalizeSweep", ctx)
	return &pb.FinalizeSweepResponse{}, nil
}

func (c *deadlineClient) ValidateConsignment(ctx context.Context, _ *pb.ValidateConsignmentRequest,
	_ ...grpc.CallOption) (*pb.ConsignmentValidation, error) {
	c.record("ValidateConsignment", ctx)
	return &pb.ConsignmentValidation{}, nil
}

func (c *deadlineClient) RegisterDepositScripts(ctx context.Context, _ *pb.RegisterDepositScriptsRequest,
	_ ...grpc.CallOption) (*pb.RegisterDepositScriptsResponse, error) {
	c.record("RegisterDepositScripts", ctx)
	return &pb.RegisterDepositScriptsResponse{}, nil
}

func (c *deadlineClient) ListSeals(ctx context.Context, _ *pb.ListSealsRequest,
	_ ...grpc.CallOption) (*pb.ListSealsResponse, error) {
	c.record("ListSeals", ctx)
	return &pb.ListSealsResponse{}, nil
}

func (c *deadlineClient) ListAssets(ctx context.Context, _ *pb.ListAssetsRequest,
	_ ...grpc.CallOption) (*pb.ListAssetsResponse, error) {
	c.record("ListAssets", ctx)
	return &pb.ListAssetsResponse{}, nil
}

// TestSidecar_HeavyCallsUseTheHeavyDeadline pins the two-deadline split without waiting on any
// RPC: a transition-building call must get at least heavyCallTimeout, while an ordinary query
// keeps the configured fast-fail timeout.
//
// Without ctxHeavy on these methods the heavy deadline is the configured short timeout, so a
// withdrawal build against a remote btcd is cancelled at 10s.
func TestSidecar_HeavyCallsUseTheHeavyDeadline(t *testing.T) {
	const fastTimeout = 10 * time.Second
	rec := &deadlineClient{remaining: make(map[string]time.Duration)}
	sc := &Sidecar{client: rec, timeout: fastTimeout}
	ctx := context.Background()

	heavyCalls := []struct {
		name string
		call func()
	}{
		{"BuildWithdrawal", func() { _, _ = sc.BuildWithdrawal(ctx, &pb.BuildWithdrawalRequest{}) }},
		{"FinalizeWithdrawal", func() {
			_, _ = sc.FinalizeWithdrawal(ctx, &pb.FinalizeWithdrawalRequest{})
		}},
		{"BuildConsolidation", func() {
			_, _ = sc.BuildConsolidation(ctx, &pb.BuildConsolidationRequest{})
		}},
		{"FinalizeConsolidation", func() {
			_, _ = sc.FinalizeConsolidation(ctx, &pb.FinalizeConsolidationRequest{})
		}},
		{"BuildSweep", func() { _, _ = sc.BuildSweep(ctx, &pb.BuildSweepRequest{}) }},
		{"FinalizeSweep", func() { _, _ = sc.FinalizeSweep(ctx, &pb.FinalizeSweepRequest{}) }},
		{"ValidateConsignment", func() {
			_, _ = sc.ValidateConsignment(ctx, &pb.ValidateConsignmentRequest{})
		}},
		{"RegisterDepositScripts", func() {
			_, _ = sc.RegisterDepositScripts(ctx, &pb.RegisterDepositScriptsRequest{})
		}},
	}
	for _, call := range heavyCalls {
		call.call()
		got, ok := rec.remaining[call.name]
		require.True(t, ok, "%s did not reach the sidecar client", call.name)
		require.GreaterOrEqual(t, got, heavyCallTimeout-2*time.Second,
			"%s must use the heavy deadline (%s), got %s", call.name, heavyCallTimeout, got)
		require.LessOrEqual(t, got, heavyCallTimeout,
			"%s must not extend past the heavy deadline, got %s", call.name, got)
	}

	_, _ = sc.ListSeals(ctx, &pb.ListSealsRequest{})
	_, _ = sc.ListAssets(ctx, &pb.ListAssetsRequest{})
	for _, name := range []string{"ListSeals", "ListAssets"} {
		got := rec.remaining[name]
		require.GreaterOrEqual(t, got, fastTimeout-2*time.Second,
			"%s must keep the configured fast timeout (%s), got %s", name, fastTimeout, got)
		require.LessOrEqual(t, got, fastTimeout,
			"%s must fail fast, got %s", name, got)
	}
}

// TestSidecar_HeavyCallsHonorLongerConfiguredTimeout covers the other arm of ctxHeavy: a
// config-supplied timeout longer than heavyCallTimeout must win over the built-in default.
func TestSidecar_HeavyCallsHonorLongerConfiguredTimeout(t *testing.T) {
	const longTimeout = 5 * time.Minute
	rec := &deadlineClient{remaining: make(map[string]time.Duration)}
	sc := &Sidecar{client: rec, timeout: longTimeout}

	_, _ = sc.BuildWithdrawal(context.Background(), &pb.BuildWithdrawalRequest{})

	got, ok := rec.remaining["BuildWithdrawal"]
	require.True(t, ok, "BuildWithdrawal did not reach the sidecar client")
	require.Greater(t, got, heavyCallTimeout,
		"a configured timeout past %s must win over the heavy default, got %s", heavyCallTimeout, got)
	require.GreaterOrEqual(t, got, longTimeout-2*time.Second,
		"the heavy call must get the configured timeout, got %s", got)
	require.LessOrEqual(t, got, longTimeout,
		"the heavy call must not extend past the configured timeout, got %s", got)
}
