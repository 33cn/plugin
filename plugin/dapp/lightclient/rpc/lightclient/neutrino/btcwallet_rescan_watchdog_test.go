package neutrino

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRescanWatchdogRestartsStalledWallet pins the recovery policy for a dead wallet rescan: the
// wallet's synced height freezing while the chain tip stays ahead must trigger a restart, and the
// cooldown must keep a slow rescan from being restarted over and over.
func TestRescanWatchdogRestartsStalledWallet(t *testing.T) {
	var w rescanWatchdog
	t0 := time.Now()

	// First observation only starts the stall window.
	require.False(t, w.observe(100, 200, t0), "must not restart before the stall window elapses")
	require.False(t, w.observe(100, 200, t0.Add(walletRescanStallTimeout).Add(-time.Second)))

	trigger := t0.Add(walletRescanStallTimeout).Add(time.Second)
	require.True(t, w.observe(100, 200, trigger), "frozen wallet behind the tip must trigger a restart")

	// The restart itself gets the cooldown before another one is allowed.
	require.False(t, w.observe(100, 200, trigger.Add(time.Second)),
		"cooldown must suppress an immediate second restart")
	// Past the stall window but still inside the cooldown: only the cooldown keeps this from
	// restarting again, so this assertion fails if the cooldown check is removed.
	require.False(t, w.observe(100, 200, trigger.Add(walletRescanStallTimeout).Add(time.Second)),
		"the restart cooldown must suppress a restart even after the stall window has elapsed")
	require.True(t, w.observe(100, 200, trigger.Add(walletRescanRestartCooldown).Add(time.Second)),
		"a rescan that is still stalled after the cooldown must be restarted again")
}

// TestRescanWatchdogIgnoresProgress ensures a rescan that keeps advancing is never restarted, even
// while it is still far behind the chain tip.
func TestRescanWatchdogIgnoresProgress(t *testing.T) {
	var w rescanWatchdog
	now := time.Now()
	for height := int32(100); height <= 200; height += 10 {
		require.False(t, w.observe(height, 300, now),
			"a rescan that keeps advancing must not be restarted")
		now = now.Add(walletRescanStallTimeout + time.Second)
	}
}

// TestRescanWatchdogIgnoresCaughtUpWallet ensures a wallet sitting at the tip is not restarted just
// because time passed.
func TestRescanWatchdogIgnoresCaughtUpWallet(t *testing.T) {
	var w rescanWatchdog
	now := time.Now()
	require.False(t, w.observe(200, 200, now))
	require.False(t, w.observe(200, 200, now.Add(10*walletRescanStallTimeout)))
}

// TestMaybeRestartWalletRescanWiresPolicyToAction checks that the monitor loop's hook actually asks
// for a restart when the wallet falls behind, and only once per stall.
func TestMaybeRestartWalletRescanWiresPolicyToAction(t *testing.T) {
	restarts := make(chan struct{}, 4)
	b := &btcWallet{
		walletSyncedHeightFn: func() int32 { return 100 },
		chainTipHeightFn:     func() int32 { return 200 },
		restartRescanFn:      func() { restarts <- struct{}{} },
	}

	t0 := time.Now()
	b.maybeRestartWalletRescan(t0)
	select {
	case <-restarts:
		t.Fatal("wallet was restarted before the stall window elapsed")
	default:
	}

	b.maybeRestartWalletRescan(t0.Add(walletRescanStallTimeout).Add(time.Second))
	select {
	case <-restarts:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled wallet rescan was not restarted")
	}

	b.maybeRestartWalletRescan(t0.Add(walletRescanStallTimeout).Add(2 * time.Second))
	select {
	case <-restarts:
		t.Fatal("restart cooldown did not suppress a second restart")
	default:
	}

	// Past the stall window but still inside the cooldown: the policy must still decline.
	// The restart is dispatched on its own goroutine, so give it a moment to run before
	// asserting that nothing arrived.
	b.maybeRestartWalletRescan(t0.Add(2*walletRescanStallTimeout + 2*time.Second))
	select {
	case <-restarts:
		t.Fatal("restart cooldown did not suppress a restart after the stall window elapsed")
	case <-time.After(250 * time.Millisecond):
	}
}
