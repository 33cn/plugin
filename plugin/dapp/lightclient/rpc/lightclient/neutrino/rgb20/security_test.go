package rgb20

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidateGatewayEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		allow   bool
		wantErr bool
	}{
		{"https ok", "https://gw.example.com/0.2/json-rpc", false, false},
		{"rpcs ok", "rpcs://gw.example.com/0.2/json-rpc", false, false},
		{"http rejected by default", "http://gw:8080/0.2/json-rpc", false, true},
		{"rpc rejected by default", "rpc://gw:8080/0.2/json-rpc", false, true},
		{"http allowed explicitly", "http://gw:8080/0.2/json-rpc", true, false},
		{"rpc allowed explicitly", "rpc://gw:8080/0.2/json-rpc", true, false},
		{"empty ok", "", false, false},
		{"bad url", "ftp://gw/x", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGatewayEndpoint(tc.raw, tc.allow)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewAdapterGatewayHTTPFailClosed(t *testing.T) {
	base := Config{SidecarAddr: "/tmp/rgb-sidecar.sock", TransportGateway: "http://gw:8080/0.2/json-rpc"}
	_, err := NewAdapter(base, NewMemStore())
	require.Error(t, err)
	require.Contains(t, err.Error(), "allowInsecureGatewayHTTP")

	base.AllowInsecureGatewayHTTP = true
	_, err = NewAdapter(base, NewMemStore())
	require.NoError(t, err)

	base.TransportGateway = "https://gw.example.com/0.2/json-rpc"
	base.AllowInsecureGatewayHTTP = false
	_, err = NewAdapter(base, NewMemStore())
	require.NoError(t, err)
}

func TestValidateSidecarAddr(t *testing.T) {
	for _, tc := range []struct {
		name    string
		addr    string
		allow   bool
		wantErr bool
	}{
		{"unix path", "/var/run/rgb-sidecar.sock", false, false},
		{"unix scheme", "unix:///var/run/rgb-sidecar.sock", false, false},
		{"loopback v4", "127.0.0.1:50061", false, false},
		{"loopback v6", "[::1]:50061", false, false},
		{"localhost", "localhost:50061", false, false},
		{"compose hostname rejected", "rgb-sidecar:50061", false, true},
		{"external host rejected", "10.0.0.5:50061", false, true},
		{"compose hostname allowed explicitly", "rgb-sidecar:50061", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSidecarAddr(tc.addr, tc.allow)
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "allowInsecureSidecarTCP")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewSidecarRejectsNonLoopbackTCPByDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := NewSidecar(ctx, SidecarConfig{
		Addr: "rgb-sidecar:50061", AuthToken: "token", Timeout: 100 * time.Millisecond,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "allowInsecureSidecarTCP")
}

func TestValidateTransportEndpoint(t *testing.T) {
	ctx := context.Background()
	publicHTTPS := "https://93.184.216.34/0.2/json-rpc"
	gw := "https://10.0.0.5/0.2/json-rpc"
	for _, tc := range []struct {
		name    string
		ep      string
		opts    withdrawDeliveryOptions
		wantErr bool
	}{
		{"public https", publicHTTPS, withdrawDeliveryOptions{}, false},
		{"private ipv4 rejected", "https://10.0.0.1/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"loopback rejected", "https://127.0.0.1/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"link-local metadata rejected", "https://169.254.169.254/latest", withdrawDeliveryOptions{}, true},
		{"unspecified rejected", "https://0.0.0.0/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"ipv6 loopback rejected", "https://[::1]/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"localhost rejected", "https://localhost:8443/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"http rejected by default", "http://93.184.216.34/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"http private rejected with allowInsecure false", "http://10.0.0.1/0.2/json-rpc", withdrawDeliveryOptions{}, true},
		{"allowInsecure admits http and private", "http://10.0.0.1/0.2/json-rpc",
			withdrawDeliveryOptions{allowInsecureTransports: true}, false},
		{"configured gateway endpoint admitted", gw,
			withdrawDeliveryOptions{allowedGatewayEndpoint: gw}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTransportEndpoint(ctx, tc.ep, tc.opts)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrTransportEndpointRejected)
				require.False(t, IsRetryableTransportError(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestGatewayHTTPClientRejectsRedirect(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	c := newTestTransportClient(t, srv.URL)
	_, err := c.ServerInfo(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrGatewayRedirect)
	require.False(t, IsRetryableTransportError(err))
	require.Equal(t, int32(1), hits.Load(), "redirect target must not be followed")
}

func TestGatewayHTTPClientResponseHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()

	client := newGatewayHTTPClientWithHeaderTimeout(0, 50*time.Millisecond)
	start := time.Now()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	_, err = client.Do(req)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second, "header timeout must fail fast")
}

func TestGatewayHTTPClientDefaults(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	c := newGatewayHTTPClient(0)
	require.Zero(t, c.Timeout, "SSE client must not set an overall body timeout")
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, tr.Proxy, "operator gateway clients must not use environment proxies")
	require.Equal(t, gatewayResponseHeaderTimeout, tr.ResponseHeaderTimeout)
	require.NotNil(t, c.CheckRedirect)
	require.ErrorIs(t, c.CheckRedirect(nil, nil), ErrGatewayRedirect)
}

func TestWithdrawDeliveryAttemptCap(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	opts := withdrawDeliveryOptions{allowInsecureTransports: true, maxAttempts: 2}
	deliverWithdrawWithRetryWithToken(ctx, []string{srv.URL}, "recipient", testTxID, nil,
		[]byte("bytes"), nil, time.Millisecond, time.Millisecond,
		time.Millisecond, time.Millisecond, opts)
	require.Equal(t, int32(2), hits.Load())
	require.NoError(t, ctx.Err(), "delivery must stop by attempt cap, not context timeout")
}

func TestPostConsignmentRejectsRejectedEndpoint(t *testing.T) {
	_, err := postConsignmentToAnyEndpoint(context.Background(),
		[]string{"https://10.0.0.1/0.2/json-rpc"}, "recipient", testTxID, nil, []byte("bytes"),
		withdrawDeliveryOptions{})
	require.ErrorIs(t, err, ErrTransportEndpointRejected)
}

func TestGatewayBaseURLNormalizesTransportSchemes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{"https", "https://gw.example.com/0.2/json-rpc", "https://gw.example.com", false},
		{"rpcs", "rpcs://gw.example.com/0.2/json-rpc", "https://gw.example.com", false},
		{"http", "http://gw:8080/0.2/json-rpc", "http://gw:8080", false},
		{"rpc", "rpc://127.0.0.1:8080/0.2/json-rpc", "http://127.0.0.1:8080", false},
		{"unsupported scheme", "ftp://gw/x", "", true},
		{"empty", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := gatewayBaseURL(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNewAdapterAcceptsRPCSGateway(t *testing.T) {
	a, err := NewAdapter(Config{
		SidecarAddr:      "/tmp/rgb-sidecar.sock",
		TransportGateway: "rpcs://gw.example.com/0.2/json-rpc",
		GatewayToken:     "token-0123456789",
	}, NewMemStore())
	require.NoError(t, err)
	defer a.Stop()
	require.NotNil(t, a.events, "an rpcs:// gateway must enable the event recorder")
	require.Equal(t, "https://gw.example.com/bridge/events", a.events.endpoint)
}

func TestNewAdapterConsignmentPublishFailClosed(t *testing.T) {
	base := Config{
		SidecarAddr:        "/tmp/rgb-sidecar.sock",
		ConsignmentPublish: ConsignmentPublishConfig{URL: "http://127.0.0.1:8080/ingest"},
	}
	_, err := NewAdapter(base, NewMemStore())
	require.Error(t, err)
	require.Contains(t, err.Error(), "consignmentPublish.url")
	require.Contains(t, err.Error(), "allowInsecureGatewayHTTP")

	base.AllowInsecureGatewayHTTP = true
	a, err := NewAdapter(base, NewMemStore())
	require.NoError(t, err)
	defer a.Stop()
	// The publish client must use the hardened gateway policy: no redirect following.
	require.NotNil(t, a.publishClient.CheckRedirect)
	require.ErrorIs(t, a.publishClient.CheckRedirect(nil, nil), ErrGatewayRedirect)
	tr, ok := a.publishClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotZero(t, tr.ResponseHeaderTimeout)

	base.AllowInsecureGatewayHTTP = false
	base.ConsignmentPublish.URL = "https://consignment.example.com/ingest"
	secure, err := NewAdapter(base, NewMemStore())
	require.NoError(t, err)
	secure.Stop()

	base.ConsignmentPublish.URL = "ftp://consignment.example.com/ingest"
	_, err = NewAdapter(base, NewMemStore())
	require.Error(t, err)
	require.Contains(t, err.Error(), "consignmentPublish.url")
}

func TestDisallowPrivateIPDialControl(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1:443",
		"10.0.0.1:443",
		"172.16.0.1:443",
		"192.168.1.1:443",
		"169.254.169.254:80",
		"100.64.0.1:443",
		"0.0.0.0:443",
		"[::1]:443",
		"[fe80::1]:443",
	} {
		err := disallowPrivateIPDialControl("tcp", addr, nil)
		require.ErrorIs(t, err, ErrTransportEndpointRejected, "addr=%s", addr)
	}
	for _, addr := range []string{
		"93.184.216.34:443",
		"[2606:2800:220:1:248:1893:25c8:1946]:443",
	} {
		require.NoError(t, disallowPrivateIPDialControl("tcp", addr, nil), "addr=%s", addr)
	}
}

func TestUserEndpointClientPolicy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	strict := newUserEndpointHTTPClient(time.Second, false)
	tr, ok := strict.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, tr.Proxy, "user-supplied endpoints must not use environment proxies")
	_, err := strict.Get(srv.URL)
	require.ErrorIs(t, err, ErrTransportEndpointRejected,
		"connect-time dial policy must reject the private/loopback address")

	relaxed := newUserEndpointHTTPClient(time.Second, true)
	rtr, ok := relaxed.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, rtr.Proxy)
	resp, err := relaxed.Get(srv.URL)
	require.NoError(t, err)
	resp.Body.Close()
}
