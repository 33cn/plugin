package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	"github.com/stretchr/testify/require"
)

func TestSidecarTestPostSendsBearerAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"invoice":"rgb:test"}`))
	}))
	defer srv.Close()

	s := &Sidecar{testHTTP: srv.URL, authToken: "test-token", hc: srv.Client()}
	out, err := s.testPost(context.Background(), "/sim/user_invoice", map[string]any{"amount": 1})
	require.NoError(t, err)
	require.Equal(t, "rgb:test", out["invoice"])
	require.Equal(t, "Bearer test-token", gotAuth, "test-sim HTTP requests must carry the sidecar bearer token")
}

// TestResolveSidecarAuthToken_FallbackAndInsecure verifies token precedence:
// explicit config > RGB_SIDECAR_AUTH_TOKEN > SIGNET_SIDECAR_AUTH_TOKEN, with the test-only
// RGB_SIDECAR_ALLOW_INSECURE escape hatch accepting both "true" and "1".
func TestResolveSidecarAuthToken_FallbackAndInsecure(t *testing.T) {
	t.Setenv(rgb20.SidecarAuthTokenEnv, "")
	t.Setenv(SignetSidecarAuthTokenEnv, "")
	t.Setenv(rgb20.SidecarAllowInsecureEnv, "")

	_, err := ResolveSidecarAuthToken("")
	require.Error(t, err)
	require.Contains(t, err.Error(), "auth token not configured")

	t.Setenv(SignetSidecarAuthTokenEnv, "signet-token")
	got, err := ResolveSidecarAuthToken("")
	require.NoError(t, err)
	require.Equal(t, "signet-token", got)

	t.Setenv(rgb20.SidecarAuthTokenEnv, "rgb-token")
	got, err = ResolveSidecarAuthToken("")
	require.NoError(t, err)
	require.Equal(t, "rgb-token", got, "RGB_* token takes precedence over SIGNET_*")

	got, err = ResolveSidecarAuthToken("explicit-token")
	require.NoError(t, err)
	require.Equal(t, "explicit-token", got, "explicit config wins over env")

	t.Setenv(rgb20.SidecarAuthTokenEnv, "")
	t.Setenv(SignetSidecarAuthTokenEnv, "")
	for _, v := range []string{"true", "1"} {
		t.Setenv(rgb20.SidecarAllowInsecureEnv, v)
		got, err = ResolveSidecarAuthToken("")
		require.NoError(t, err, "allow-insecure=%s", v)
		require.Empty(t, got)
	}
}
