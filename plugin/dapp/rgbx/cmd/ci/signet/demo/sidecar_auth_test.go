package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
