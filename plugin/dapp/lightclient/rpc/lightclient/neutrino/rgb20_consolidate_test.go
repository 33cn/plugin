package neutrino

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func TestConsolidationSettings_defaultsAndClamps(t *testing.T) {
	n := &neutrinoClient{}
	s := n.consolidationSettings()
	require.Equal(t, time.Hour, s.interval)
	require.Equal(t, uint32(defaultConsolidationMinSeals), s.minSeals)
	require.Equal(t, uint32(defaultConsolidationMaxInputs), s.maxInputs)
	require.Equal(t, uint32(defaultConsolidationMinConfirmations), s.minConfirmations)

	n.cfg.Rgb20Consolidation = rgb20ConsolidationConfig{
		IntervalSeconds:  60,
		MinSeals:         4,
		MaxInputs:        3, // below MinSeals: raised to it
		MinConfirmations: 2,
	}
	s = n.consolidationSettings()
	require.Equal(t, time.Minute, s.interval)
	require.Equal(t, uint32(4), s.minSeals)
	require.Equal(t, uint32(4), s.maxInputs, "maxInputs is never below minSeals")
	require.Equal(t, uint32(2), s.minConfirmations)

	// A configured 1 would ask for a one-input "consolidation", which only pays a fee; clamp.
	n.cfg.Rgb20Consolidation = rgb20ConsolidationConfig{MinSeals: 1, MaxInputs: 1}
	s = n.consolidationSettings()
	require.Equal(t, uint32(2), s.minSeals)
	require.Equal(t, uint32(2), s.maxInputs)
}

func TestConsolidationFeeReserveTarget_scalesWithInputs(t *testing.T) {
	small := rgb20ConsolidationFeeReserveTarget(10, 2)
	large := rgb20ConsolidationFeeReserveTarget(10, 32)
	require.Greater(t, int64(large), int64(small), "more seal inputs need more fee headroom")
	require.Greater(t, int64(rgb20ConsolidationFeeReserveTarget(50, 2)), int64(small),
		"a higher capped rate needs more headroom")
	// Always covers the consolidated dust output it has to create.
	require.Greater(t, int64(small), int64(btcutil.Amount(rgb20WithdrawRecipientDust)))
}

// consolidateOnce must be a no-op (not a panic) when the sidecar is not there; the worker is only
// started on the official node, but the guard makes the function safe on its own too.
func TestConsolidateOnce_skipsWithoutSidecar(t *testing.T) {
	n := &neutrinoClient{}
	n.consolidateOnce(n.consolidationSettings())
}
