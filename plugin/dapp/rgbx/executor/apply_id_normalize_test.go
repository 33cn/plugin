package executor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeApplyIDsAccept0XAndCase(t *testing.T) {
	lower := testAutonomyApplyHex
	upper := strings.ToUpper(testAutonomyApplyHex)

	bridgeCases := map[string]string{
		lower:                lower,
		upper:                lower,
		"0x" + lower:         lower,
		"0x" + upper:         lower,
		"0X" + upper:         lower,
		" 0X" + upper + "  ": lower,
	}
	for in, want := range bridgeCases {
		got, err := normalizeBridgeConfigApplyID(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)

		got, err = normalizeThresholdRotationApplyID(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}

	for _, bad := range []string{"", "   ", "0x", "0X", "0xzz", "not-hex"} {
		_, err := normalizeBridgeConfigApplyID(bad)
		require.ErrorIs(t, err, ErrInvalidBridgeConfig, bad)
		_, err = normalizeThresholdRotationApplyID(bad)
		require.ErrorIs(t, err, ErrInvalidThresholdRotation, bad)
	}
}
