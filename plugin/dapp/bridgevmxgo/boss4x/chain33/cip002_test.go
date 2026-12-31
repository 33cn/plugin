package chain33

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyOracleOnly(t *testing.T) {
	cmd := NewOracleClaimCmd()
	require.NoError(t, cmd.Flags().Set("sign-type", "leansphincs"))
	require.ErrorContains(t, NewOracleClaim(cmd, nil), "requires secp256k1")
	require.NoError(t, cmd.Flags().Set("sign-type", "secp256k1"))
	require.ErrorContains(t, NewOracleClaim(cmd, nil), "legacy Chain33 BTC")
}
