package executor

import (
	"encoding/hex"
	"testing"

	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// setDepositScriptRegisteredForTest registers a user via the production derivation path and
// writes the resulting item into stateDB (the same KV Exec_RegisterDepositScript emits).
func setDepositScriptRegisteredForTest(t *testing.T, r *rgbx, state db.DB, userID string) *rtypes.DepositScriptItem {
	t.Helper()
	item, err := r.deriveDepositScriptItem(userID)
	require.NoError(t, err)
	require.NoError(t, state.Set(formatDepositScriptKey(userID), types.Encode(item)))
	return item
}

// TestCheckDepositRequiresRegisteredScript covers A4: a deposit for an unregistered address
// is rejected; a registered address with a matching derivation passes; a registered item
// whose stored script or tssPub no longer matches the current derivation is rejected.
func TestCheckDepositRequiresRegisteredScript(t *testing.T) {
	t.Run("unregistered address rejected", func(t *testing.T) {
		f := newE1DepositFixture(t)
		require.NoError(t, f.state.Delete(formatDepositScriptKey(f.depositAddr)))
		err := f.r.checkDeposit("tx-unregistered", f.deposit(f.raw))
		require.ErrorIs(t, err, ErrDepositScriptNotRegistered)
	})

	t.Run("registered address passes", func(t *testing.T) {
		f := newE1DepositFixture(t)
		require.NoError(t, f.r.checkDeposit("tx-registered", f.deposit(f.raw)))
	})

	t.Run("stored script mismatch rejected", func(t *testing.T) {
		f := newE1DepositFixture(t)
		item := &rtypes.DepositScriptItem{}
		require.NoError(t, readDB(f.state, formatDepositScriptKey(f.depositAddr), item))
		item.PkScript = hex.EncodeToString([]byte{0x00, 0x20, 0xff})
		require.NoError(t, f.state.Set(formatDepositScriptKey(f.depositAddr), types.Encode(item)))
		err := f.r.checkDeposit("tx-script-mismatch", f.deposit(f.raw))
		require.ErrorIs(t, err, ErrDepositScriptMismatch)
	})

	t.Run("stored tssPub mismatch rejected", func(t *testing.T) {
		f := newE1DepositFixture(t)
		other := newP2WSHDepositFixture(t, frozenVectorB)
		pkScript, err := rtypes.DeriveDepositPkScript(f.depositAddr, other.tssPub)
		require.NoError(t, err)
		rgbPkScript, err := rtypes.DeriveRgbSealPkScript(f.depositAddr, other.tssPub)
		require.NoError(t, err)
		item := &rtypes.DepositScriptItem{
			UserID:      f.depositAddr,
			PkScript:    hex.EncodeToString(pkScript),
			Spec:        rtypes.P2WSHDepositSpecV1,
			RgbPkScript: hex.EncodeToString(rgbPkScript),
		}
		require.NoError(t, f.state.Set(formatDepositScriptKey(f.depositAddr), types.Encode(item)))
		err = f.r.checkDeposit("tx-tss-mismatch", f.deposit(f.raw))
		require.ErrorIs(t, err, ErrDepositScriptMismatch)
	})

	t.Run("stored spec mismatch rejected", func(t *testing.T) {
		f := newE1DepositFixture(t)
		item := &rtypes.DepositScriptItem{}
		require.NoError(t, readDB(f.state, formatDepositScriptKey(f.depositAddr), item))
		item.Spec = "unknown-spec"
		require.NoError(t, f.state.Set(formatDepositScriptKey(f.depositAddr), types.Encode(item)))
		err := f.r.checkDeposit("tx-spec-mismatch", f.deposit(f.raw))
		require.ErrorIs(t, err, ErrDepositScriptMismatch)
	})

	t.Run("stored userID mismatch rejected", func(t *testing.T) {
		f := newE1DepositFixture(t)
		item := &rtypes.DepositScriptItem{}
		require.NoError(t, readDB(f.state, formatDepositScriptKey(f.depositAddr), item))
		item.UserID = "someone-else"
		require.NoError(t, f.state.Set(formatDepositScriptKey(f.depositAddr), types.Encode(item)))
		err := f.r.checkDeposit("tx-user-mismatch", f.deposit(f.raw))
		require.ErrorIs(t, err, ErrDepositScriptMismatch)
	})
}
