package rgb20

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func startAuthCapturingSidecar(t *testing.T) (string, <-chan []string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rgbauth")
	require.NoError(t, err)
	sock := filepath.Join(dir, "s.sock")
	lis, err := net.Listen("unix", sock)
	require.NoError(t, err)
	captured := make(chan []string, 16)
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req interface{},
		info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		captured <- append([]string(nil), md.Get("authorization")...)
		return handler(ctx, req)
	}))
	pb.RegisterRgbSidecarServer(srv, NewMockSidecar())
	go func() { _ = srv.Serve(lis) }()
	return sock, captured, func() {
		srv.Stop()
		_ = lis.Close()
		_ = os.RemoveAll(dir)
	}
}

func TestSidecarClient_SendsBearerAuthMetadata(t *testing.T) {
	sock, captured, cleanup := startAuthCapturingSidecar(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sc, err := NewSidecar(ctx, SidecarConfig{Addr: sock, Timeout: 2 * time.Second, AuthToken: "cfg-token"})
	require.NoError(t, err)
	defer sc.Close()
	_, err = sc.ListAssets(ctx, &pb.ListAssetsRequest{})
	require.NoError(t, err)
	select {
	case auth := <-captured:
		require.Equal(t, []string{"Bearer cfg-token"}, auth)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not capture metadata")
	}
}

func TestSidecarClient_ReadsTokenFromEnvAndRejectsMissingToken(t *testing.T) {
	sock, captured, cleanup := startAuthCapturingSidecar(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Missing token (no config, no env) must fail closed before dialing.
	t.Setenv(SidecarAuthTokenEnv, "")
	t.Setenv(SidecarAllowInsecureEnv, "")
	_, err := NewSidecar(ctx, SidecarConfig{Addr: sock, Timeout: 2 * time.Second})
	require.Error(t, err)
	require.Contains(t, err.Error(), "auth token not configured")

	// Env token is picked up and sent as bearer metadata.
	t.Setenv(SidecarAuthTokenEnv, "env-token")
	sc, err := NewSidecar(ctx, SidecarConfig{Addr: sock, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer sc.Close()
	_, err = sc.ListAssets(ctx, &pb.ListAssetsRequest{})
	require.NoError(t, err)
	select {
	case auth := <-captured:
		require.Equal(t, []string{"Bearer env-token"}, auth)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not capture metadata")
	}

	// Test-only allow-insecure escape hatch: no metadata when token is empty.
	t.Setenv(SidecarAuthTokenEnv, "")
	t.Setenv(SidecarAllowInsecureEnv, "true")
	sc2, err := NewSidecar(ctx, SidecarConfig{Addr: sock, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer sc2.Close()
	_, err = sc2.ListAssets(ctx, &pb.ListAssetsRequest{})
	require.NoError(t, err)
	select {
	case auth := <-captured:
		require.Empty(t, auth)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not capture metadata")
	}
}

func TestResolveSidecarAuthToken(t *testing.T) {
	t.Setenv(SidecarAuthTokenEnv, "")
	t.Setenv(SidecarAllowInsecureEnv, "")
	_, err := ResolveSidecarAuthToken("")
	require.Error(t, err)

	t.Setenv(SidecarAuthTokenEnv, "env-token")
	got, err := ResolveSidecarAuthToken("")
	require.NoError(t, err)
	require.Equal(t, "env-token", got)

	got, err = ResolveSidecarAuthToken("explicit")
	require.NoError(t, err)
	require.Equal(t, "explicit", got)

	t.Setenv(SidecarAuthTokenEnv, "")
	t.Setenv(SidecarAllowInsecureEnv, "1")
	got, err = ResolveSidecarAuthToken("")
	require.NoError(t, err)
	require.Empty(t, got)
}
