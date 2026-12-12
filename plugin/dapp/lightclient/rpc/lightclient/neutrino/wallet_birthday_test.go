package neutrino

import (
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/stretchr/testify/require"
)

func TestCheckWalletBirthday(t *testing.T) {
	birthday := time.Unix(1_700_000_000, 0)

	// A fresh wallet created on a non-empty chain misses everything before it existed.
	got := checkWalletBirthday(true, birthday, 100)
	if got == "" {
		t.Fatal("expected a warning for a fresh wallet on a non-empty chain")
	}
	if !strings.Contains(got, "100") || !strings.Contains(got, birthday.UTC().Format(time.RFC3339)) {
		t.Fatalf("warning omits the height or birthday: %s", got)
	}

	// A restored wallet (opened, not created) is the normal recovery path: no warning.
	if got := checkWalletBirthday(false, birthday, 100); got != "" {
		t.Fatalf("unexpected warning for a restored wallet: %s", got)
	}
	// A fresh wallet on an empty/fresh chain has nothing to miss.
	if got := checkWalletBirthday(true, birthday, 0); got != "" {
		t.Fatalf("unexpected warning at genesis: %s", got)
	}
}

func TestConfiguredWalletBirthday(t *testing.T) {
	// Unset: no baseline, no error.
	_, configured, err := (config{}).configuredWalletBirthday()
	require.NoError(t, err)
	require.False(t, configured)

	// RFC3339 is parsed and normalized to UTC.
	tm, configured, err := (config{BtcWalletBirthday: "2026-01-02T03:04:05+02:00"}).configuredWalletBirthday()
	require.NoError(t, err)
	require.True(t, configured)
	require.Equal(t, time.Date(2026, 1, 2, 1, 4, 5, 0, time.UTC), tm)

	// A malformed value fails startup instead of silently falling back to "now".
	_, _, err = (config{BtcWalletBirthday: "2026-01-02"}).configuredWalletBirthday()
	require.Error(t, err)
	require.Contains(t, err.Error(), "btcWalletBirthday")
}

func TestWalletBirthdayForCreate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	configured := now.Add(-30 * 24 * time.Hour)

	// A configured baseline earlier than now is used verbatim.
	got, warning := walletBirthdayForCreate(configured, true, now)
	require.Equal(t, configured, got)
	require.Empty(t, warning)

	// Unset keeps "now" but must warn: the silent default is the bug being fixed.
	got, warning = walletBirthdayForCreate(time.Time{}, false, now)
	require.Equal(t, now, got)
	require.Contains(t, warning, "ALERT")
	require.Contains(t, warning, "btcWalletBirthday")
}

// TestCreateWatchingOnlyUsesConfiguredBirthday proves the configured baseline reaches the wallet
// store: btcwallet persists the passed birthday minus its 48h safety margin.
func TestCreateWatchingOnlyUsesConfiguredBirthday(t *testing.T) {
	params := chaincfg.RegressionNetParams
	configured := time.Unix(1_700_000_000, 0).UTC()
	now := configured.Add(30 * 24 * time.Hour)

	_, db, err := openWalletDB(t.TempDir(), "btcwallet.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	birthday, warning := walletBirthdayForCreate(configured, true, now)
	require.Empty(t, warning)
	require.NoError(t, wallet.CreateWatchingOnly(db, []byte("hello"), &params, birthday))

	w, err := wallet.Open(db, []byte("hello"), nil, &params, 0)
	require.NoError(t, err)
	require.Equal(t, configured.Add(-walletBirthdaySafetyMargin), w.Manager.Birthday().UTC())
}

func TestCheckWalletBirthdayBaseline(t *testing.T) {
	configured := time.Unix(1_700_000_000, 0).UTC()
	expected := configured.Add(-walletBirthdaySafetyMargin)

	// A wallet created from the configured baseline matches (after the 48h margin).
	warning, later := checkWalletBirthdayBaseline(expected, configured, true)
	require.Empty(t, warning)
	require.False(t, later)

	// Sub-tolerance drift is still aligned.
	warning, later = checkWalletBirthdayBaseline(expected.Add(30*time.Second), configured, true)
	require.Empty(t, warning)
	require.False(t, later)

	// A wallet created with "now" after the baseline starts too late: the dangerous direction.
	warning, later = checkWalletBirthdayBaseline(configured.Add(24*time.Hour), configured, true)
	require.NotEmpty(t, warning)
	require.True(t, later)
	require.Contains(t, warning, "cannot be replayed")

	// A wallet created earlier scans more history than required: safe, but still a mismatch.
	warning, later = checkWalletBirthdayBaseline(configured.Add(-72*time.Hour), configured, true)
	require.NotEmpty(t, warning)
	require.False(t, later)
	require.Contains(t, warning, "earlier")

	// No configured baseline: nothing to compare.
	warning, later = checkWalletBirthdayBaseline(configured.Add(24*time.Hour), configured, false)
	require.Empty(t, warning)
	require.False(t, later)
}
