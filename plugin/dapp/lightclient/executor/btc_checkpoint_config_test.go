package executor

import (
	"strings"
	"testing"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

const testConfiguredHashType1 = "0000000011111111111111111111111111111111111111111111111111111111"

// TestConfiguredBtcCheckpointMainnet verifies the deploy-time checkpoint is validated against
// chaincfg, appended above the built-in anchors, and returned by Query_GetBtcCheckpoint.
func TestConfiguredBtcCheckpointMainnet(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	sub := []byte(`{"btcNetName":"mainnet","btcCheckpointHeight":860000,` +
		`"btcCheckpointHash":"` + "0000000011111111111111111111111111111111111111111111111111111111" + `"}`)
	require.NoError(t, applyBtcCheckpointConfig(sub, "mainnet"))

	params := ltypes.GetBtcChainParams("mainnet")
	table := btcCheckpointTable[params.Net]
	require.Len(t, table, len(params.Checkpoints)+1)
	height, hash, ok := highestCheckpoint(table)
	require.True(t, ok)
	require.Equal(t, uint64(860000), height)
	require.Equal(t, testConfiguredHashType1, hash)

	lightCfg.BtcNetName = "mainnet"
	cli := newLightclient().(*lightclient)
	msg, err := cli.Query_GetBtcCheckpoint(nil)
	require.NoError(t, err)
	anchor, ok := msg.(*ltypes.BtcHeader)
	require.True(t, ok)
	require.Equal(t, uint64(860000), anchor.GetHeight())
	require.Equal(t, testConfiguredHashType1, anchor.GetHash())

	// The configured checkpoint is also enforced during header verification at that height.
	ctx := newBtcChainContext(params)
	h, err := chainhash.NewHashFromStr(testConfiguredHashType1)
	require.NoError(t, err)
	require.True(t, ctx.VerifyCheckpoint(860000, h))
	require.False(t, ctx.VerifyCheckpoint(860000, &chainhash.Hash{}))
}

// TestConfiguredBtcCheckpointUppercaseHashIsNormalized accepts upper/lowercase hex input and
// stores lowercase output.
func TestConfiguredBtcCheckpointUppercaseHashIsNormalized(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()

	sub := []byte(`{"btcCheckpointHeight":870000,"btcCheckpointHash":"00000000AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`)
	require.NoError(t, applyBtcCheckpointConfig(sub, "mainnet"))
	height, hash, ok := highestCheckpoint(btcCheckpointTable[wire.MainNet])
	require.True(t, ok)
	require.Equal(t, uint64(870000), height)
	require.Equal(t, "00000000aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", hash)
}

// TestConfiguredBtcCheckpointRejectsInvalid covers half config, bad hash, non-positive height and
// heights not strictly above the highest built-in chaincfg checkpoint.
func TestConfiguredBtcCheckpointRejectsInvalid(t *testing.T) {
	const validHash = testConfiguredHashType1
	cases := []struct {
		name string
		sub  string
	}{
		{"height only", `{"btcCheckpointHeight":860000}`},
		{"hash only", `{"btcCheckpointHash":"` + validHash + `"}`},
		{"zero height with hash", `{"btcCheckpointHeight":0,"btcCheckpointHash":"` + validHash + `"}`},
		{"negative height", `{"btcCheckpointHeight":-5,"btcCheckpointHash":"` + validHash + `"}`},
		{"non-numeric height", `{"btcCheckpointHeight":"860000","btcCheckpointHash":"` + validHash + `"}`},
		{"short hash", `{"btcCheckpointHeight":860000,"btcCheckpointHash":"abcd"}`},
		{"non-hex hash", `{"btcCheckpointHeight":860000,"btcCheckpointHash":"` + "zz" + validHash[2:] + `"}`},
		{"hash with 0x prefix", `{"btcCheckpointHeight":860000,"btcCheckpointHash":"0x` + validHash + `"}`},
		{"height equal to builtin max", `{"btcCheckpointHeight":810000,"btcCheckpointHash":"` + validHash + `"}`},
		{"height below builtin max", `{"btcCheckpointHeight":800000,"btcCheckpointHash":"` + validHash + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, applyBtcCheckpointConfig([]byte(tc.sub), "mainnet"))
		})
	}
	// Table must be unchanged after failed validation.
	params := ltypes.GetBtcChainParams("mainnet")
	require.Len(t, btcCheckpointTable[params.Net], len(params.Checkpoints))
}

// TestConfiguredBtcCheckpointAllowedWithoutBuiltinAnchors allows a configured checkpoint on
// testnets without built-in chaincfg checkpoints (signet/testnet4/regtest/simnet).
func TestConfiguredBtcCheckpointAllowedWithoutBuiltinAnchors(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	for _, netName := range []string{"signet", "testnet4", "regtest", "simnet"} {
		t.Run(netName, func(t *testing.T) {
			sub := []byte(`{"btcNetName":"` + netName + `","btcCheckpointHeight":150000,` +
				`"btcCheckpointHash":"` + testConfiguredHashType1 + `"}`)
			require.NoError(t, applyBtcCheckpointConfig(sub, netName))
			params := ltypes.GetBtcChainParams(netName)
			table := btcCheckpointTable[params.Net]
			require.Len(t, table, 1)
			height, hash, ok := highestCheckpoint(table)
			require.True(t, ok)
			require.Equal(t, uint64(150000), height)
			require.Equal(t, testConfiguredHashType1, hash)

			lightCfg.BtcNetName = netName
			cli := newLightclient().(*lightclient)
			msg, err := cli.Query_GetBtcCheckpoint(nil)
			require.NoError(t, err)
			anchor := msg.(*ltypes.BtcHeader)
			require.Equal(t, uint64(150000), anchor.GetHeight())
			require.Equal(t, testConfiguredHashType1, anchor.GetHash())

			// Restore for the next network.
			require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints))
		})
	}
}

// TestDefaultBtcCheckpointUnchanged verifies absent/zero checkpoint config leaves the built-in
// table untouched: mainnet highest 810000, relay start 810001.
func TestDefaultBtcCheckpointUnchanged(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	require.NoError(t, applyBtcCheckpointConfig([]byte(`{"btcNetName":"mainnet","commitAddress":"x"}`), "mainnet"))
	table := btcCheckpointTable[wire.MainNet]
	height, hash, ok := highestCheckpoint(table)
	require.True(t, ok)
	require.Equal(t, uint64(810000), height)
	require.Equal(t, chaincfg.MainNetParams.Checkpoints[len(chaincfg.MainNetParams.Checkpoints)-1].Hash.String(), hash)
	require.Len(t, table, len(chaincfg.MainNetParams.Checkpoints))

	lightCfg.BtcNetName = "mainnet"
	cli := newLightclient().(*lightclient)
	msg, err := cli.Query_GetBtcCheckpoint(nil)
	require.NoError(t, err)
	require.EqualValues(t, 810000, msg.(*ltypes.BtcHeader).GetHeight())
}

// TestBuildBtcCheckpointTableWithConfig checks merged validation against extra anchors.
func TestBuildBtcCheckpointTableWithConfig(t *testing.T) {
	h100 := cpHash(t, "1111111111111111111111111111111111111111111111111111111111111111")
	h300 := cpHash(t, "3333333333333333333333333333333333333333333333333333333333333333")
	h200 := cpHash(t, "2222222222222222222222222222222222222222222222222222222222222222")
	params := &chaincfg.Params{
		Name:        "fakenet",
		Checkpoints: []chaincfg.Checkpoint{{Height: 100, Hash: h100}},
	}

	t.Run("configured above built-ins is merged", func(t *testing.T) {
		table, err := buildBtcCheckpointTableWithConfig(params, nil,
			&chaincfg.Checkpoint{Height: 300, Hash: h300})
		require.NoError(t, err)
		require.Equal(t, map[uint64]string{
			100: h100.String(),
			300: h300.String(),
		}, table)
	})

	extra := map[uint64]string{100: h100.String(), 300: h300.String()}

	t.Run("configured conflicting with extra anchor is rejected", func(t *testing.T) {
		_, err := buildBtcCheckpointTableWithConfig(params, extra,
			&chaincfg.Checkpoint{Height: 300, Hash: h200})
		require.ErrorContains(t, err, "conflicts with existing anchor")
	})

	t.Run("configured below an extra anchor is rejected", func(t *testing.T) {
		_, err := buildBtcCheckpointTableWithConfig(params, extra,
			&chaincfg.Checkpoint{Height: 200, Hash: h200})
		require.ErrorContains(t, err, "must be strictly higher than the highest known anchor 300")
	})
}

// TestInitCfgParaNodeWithDisabledExecutor permits the shared [exec.sub.lightclient] section on
// para nodes where [fork.sub.lightclient] Enable=-1: commitAddress is not required there, while
// the checkpoint is still validated and applied. An enabled executor still requires commitAddress.
func TestInitCfgParaNodeWithDisabledExecutor(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	sub := []byte(`{"btcNetName":"mainnet","btcCheckpointHeight":860000,` +
		`"btcCheckpointHash":"` + testConfiguredHashType1 + `"}`)

	// Para node: executor disabled by fork, section carries no commitAddress.
	require.NotPanics(t, func() { initCfgOnce(sub, false) })
	require.Equal(t, "mainnet", lightCfg.BtcNetName)
	height, hash, ok := highestCheckpoint(btcCheckpointTable[wire.MainNet])
	require.True(t, ok)
	require.Equal(t, uint64(860000), height)
	require.Equal(t, testConfiguredHashType1, hash)

	// Enabled executor without commitAddress still fails closed.
	require.Panics(t, func() { initCfgOnce(sub, true) })

	// Enabled executor with commitAddress + valid checkpoint starts normally.
	require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints))
	full := []byte(`{"btcNetName":"mainnet","commitAddress":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt",` +
		`"btcCheckpointHeight":860000,"btcCheckpointHash":"` + testConfiguredHashType1 + `"}`)
	require.NotPanics(t, func() { initCfgOnce(full, true) })
	_, _, ok = highestCheckpoint(btcCheckpointTable[wire.MainNet])
	require.True(t, ok)

	// Invalid checkpoint panics even when the executor is disabled (fail-closed startup).
	require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints))
	bad := []byte(`{"btcNetName":"mainnet","btcCheckpointHeight":810000,` +
		`"btcCheckpointHash":"` + testConfiguredHashType1 + `"}`)
	require.Panics(t, func() { initCfgOnce(bad, false) })
}

// TestMainChainExecutorEnabled pins the fork-height -> enabled conversion: chain33 turns toml
// Enable=-1 (and a missing key) into types.MaxHeight, which must be treated as disabled.
func TestMainChainExecutorEnabled(t *testing.T) {
	require.False(t, mainChainExecutorEnabled(types.MaxHeight))
	require.False(t, mainChainExecutorEnabled(-1))
	for _, h := range []int64{0, 1, 100, types.MaxHeight - 1} {
		require.True(t, mainChainExecutorEnabled(h), "height=%d", h)
	}
}

// TestInitFromRealChain33ConfigDisabledFork pins the real Init path: a para node with
// [fork.sub.lightclient] Enable=-1 carries [exec.sub.lightclient] (for the neutrino relay)
// without commitAddress and must not panic. This fails if the conversion regresses to fork >= 0.
func TestInitFromRealChain33ConfigDisabledFork(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	cfgString := "disableForkCheck=true\n" + strings.Replace(types.GetDefaultCfgstring(),
		`Title="local"`, `Title="chain33"`, 1) + `
[fork.sub.lightclient]
Enable=-1

[exec.sub.lightclient]
btcNetName="mainnet"
`
	cfg := types.NewChain33Config(cfgString)
	fork := cfg.GetDappFork(driverName, "Enable")
	require.Equal(t, int64(types.MaxHeight), fork, "chain33 converts Enable=-1 to MaxHeight")
	sub := cfg.GetSubConfig().Exec[driverName]
	require.NotEmpty(t, sub)
	require.False(t, mainChainExecutorEnabled(fork), "disabled fork must not require commitAddress")
	require.NotPanics(t, func() { initCfgOnce(sub, mainChainExecutorEnabled(fork)) })

	// And an enabled fork without commitAddress still fails closed.
	require.Panics(t, func() { initCfgOnce(sub, mainChainExecutorEnabled(0)) })
}
