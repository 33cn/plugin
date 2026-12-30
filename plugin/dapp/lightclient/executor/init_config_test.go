package executor

import (
	"testing"

	drivers "github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// TestInitFromConfigSetsGuardianParachainTitle pins the Init wiring: guardianParachainTitle
// comes from [exec.sub.rgbx], is trimmed, and falls back to the rgbx default when absent.
func TestInitFromConfigSetsGuardianParachainTitle(t *testing.T) {
	oldCfg := lightCfg
	oldTitle := lightGuardianParachainTitle
	t.Cleanup(func() {
		lightCfg = oldCfg
		lightGuardianParachainTitle = oldTitle
	})

	custom := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(),
		"\n[exec.sub.rgbx]\nguardianParachainTitle=\"  user.p.custom.  \"\n"))
	initFromConfig(custom, nil)
	require.Equal(t, "user.p.custom.", lightGuardianParachainTitle,
		"Init wiring must propagate rgbx guardianParachainTitle (trimmed) into the lightclient")

	fallback := types.NewChain33Config(types.GetDefaultCfgstring())
	initFromConfig(fallback, nil)
	require.Equal(t, rgbxtypes.DefaultGuardianParachainTitle, lightGuardianParachainTitle,
		"absent guardianParachainTitle must fall back to rgbx default")
}

// TestInitWiresGuardianParachainTitle exercises Init itself: it must call initFromConfig so
// [exec.sub.rgbx].guardianParachainTitle reaches lightGuardianParachainTitle. No other test in
// this package calls Init, so drivers.Register is invoked once in the test process.
func TestInitWiresGuardianParachainTitle(t *testing.T) {
	oldCfg := lightCfg
	oldTitle := lightGuardianParachainTitle
	t.Cleanup(func() {
		lightCfg = oldCfg
		lightGuardianParachainTitle = oldTitle
	})

	if _, err := drivers.LoadDriver(GetName(), -1); err == nil {
		t.Skip("driver already registered in this test process (e.g. -count>1)")
	}

	lightGuardianParachainTitle = rgbxtypes.DefaultGuardianParachainTitle
	cfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(),
		"\n[exec.sub.rgbx]\nguardianParachainTitle=\"  user.p.init.  \"\n"))
	Init("", cfg, nil)
	require.Equal(t, "user.p.init.", lightGuardianParachainTitle,
		"Init must wire [exec.sub.rgbx].guardianParachainTitle into the lightclient")

	// Guard against accidental duplicate registration in this package's test process.
	_, err := drivers.LoadDriver(GetName(), -1)
	require.NoError(t, err)
}
