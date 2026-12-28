package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

const testConfiguredHashType1 = "0000000011111111111111111111111111111111111111111111111111111111"

func mainnetCheckpointHeader(t *testing.T, seed byte, height uint64) *ltypes.BtcHeader {
	t.Helper()
	return makeCheckpointHeader(t, seed, height, chaincfg.MainNetParams.PowLimitBits,
		time.Unix(1700000000, 0))
}

// TestConfiguredBtcCheckpointMainnet verifies the deploy-time checkpoint is validated against
// chaincfg, appended above the built-in anchors, and returned by Query_GetBtcCheckpoint.
func TestConfiguredBtcCheckpointMainnet(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	// 810432 = 402 * 2016: above mainnet's highest built-in anchor (810000) and a boundary.
	const height = 810432
	header := mainnetCheckpointHeader(t, 1, height)
	sub := checkpointConfigJSON("mainnet", height, header.GetHash(), rawHeaderHex(t, header))
	require.NoError(t, applyBtcCheckpointConfig(sub, "mainnet"))

	params := ltypes.GetBtcChainParams("mainnet")
	table := btcCheckpointTable[params.Net]
	require.Len(t, table, len(params.Checkpoints)+1)
	top, hash, ok := highestCheckpoint(table)
	require.True(t, ok)
	require.Equal(t, uint64(height), top)
	require.Equal(t, header.GetHash(), hash)

	// The trusted anchor header is registered for the configured checkpoint.
	stored, ok := lookupBtcAnchorHeader(params.Net, height, hash)
	require.True(t, ok)
	require.Equal(t, header.GetHash(), stored.GetHash())

	lightCfg.BtcNetName = "mainnet"
	cli := newLightclient().(*lightclient)
	msg, err := cli.Query_GetBtcCheckpoint(nil)
	require.NoError(t, err)
	anchor, ok := msg.(*ltypes.BtcHeader)
	require.True(t, ok)
	require.Equal(t, uint64(height), anchor.GetHeight())
	require.Equal(t, header.GetHash(), anchor.GetHash())

	// The configured checkpoint is also enforced during header verification at that height.
	ctx := newBtcChainContext(params)
	h, err := chainhash.NewHashFromStr(header.GetHash())
	require.NoError(t, err)
	require.True(t, ctx.VerifyCheckpoint(int32(height), h))
	require.False(t, ctx.VerifyCheckpoint(int32(height), &chainhash.Hash{}))
}

// TestConfiguredBtcCheckpointUppercaseHashIsNormalized accepts upper/lowercase hex input and
// stores lowercase output.
func TestConfiguredBtcCheckpointUppercaseHashIsNormalized(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()

	const height = 812448 // 403 * 2016
	header := mainnetCheckpointHeader(t, 2, height)
	sub := checkpointConfigJSON("mainnet", height, strings.ToUpper(header.GetHash()),
		strings.ToUpper(rawHeaderHex(t, header)))
	require.NoError(t, applyBtcCheckpointConfig(sub, "mainnet"))
	top, hash, ok := highestCheckpoint(btcCheckpointTable[wire.MainNet])
	require.True(t, ok)
	require.Equal(t, uint64(height), top)
	require.Equal(t, header.GetHash(), hash)
}

// TestConfiguredBtcCheckpointRejectsInvalid covers half config, bad hash/header, non-boundary
// height, hash mismatch and heights not strictly above the highest built-in checkpoint.
func TestConfiguredBtcCheckpointRejectsInvalid(t *testing.T) {
	const (
		validHeight = 862848 // 428 * 2016
		validHash   = testConfiguredHashType1
	)
	validHeader := makeCheckpointHeader(t, 3, validHeight, chaincfg.MainNetParams.PowLimitBits,
		time.Unix(1700000000, 0))
	validHeaderHex := rawHeaderHex(t, validHeader)
	otherHeader := makeCheckpointHeader(t, 4, validHeight, chaincfg.MainNetParams.PowLimitBits,
		time.Unix(1700000100, 0))
	nonBoundaryHeader := makeCheckpointHeader(t, 5, 862849, chaincfg.MainNetParams.PowLimitBits,
		time.Unix(1700000000, 0))
	nonBoundaryHex := rawHeaderHex(t, nonBoundaryHeader)

	validFields := func(height int64, hash, headerHex string) string {
		return string(checkpointConfigJSON("mainnet", height, hash, headerHex))
	}
	cases := []struct {
		name string
		sub  string
	}{
		{"height only", `{"btcCheckpointHeight":862848}`},
		{"hash only", `{"btcCheckpointHash":"` + validHash + `"}`},
		{"zero height with hash", `{"btcCheckpointHeight":0,"btcCheckpointHash":"` + validHash + `"}`},
		{"negative height", `{"btcCheckpointHeight":-5,"btcCheckpointHash":"` + validHash + `"}`},
		{"non-numeric height", `{"btcCheckpointHeight":"862848","btcCheckpointHash":"` + validHash + `"}`},
		{"short hash", `{"btcCheckpointHeight":862848,"btcCheckpointHash":"abcd","btcCheckpointHeader":"` + validHeaderHex + `"}`},
		{"non-hex hash", `{"btcCheckpointHeight":862848,"btcCheckpointHash":"` + "zz" + validHash[2:] + `","btcCheckpointHeader":"` + validHeaderHex + `"}`},
		{"hash with 0x prefix", `{"btcCheckpointHeight":862848,"btcCheckpointHash":"0x` + validHash + `","btcCheckpointHeader":"` + validHeaderHex + `"}`},
		{"height equal to builtin max", validFields(810000, validHeader.GetHash(), validHeaderHex)},
		{"height below builtin max", `{"btcCheckpointHeight":800000,"btcCheckpointHash":"` + validHeader.GetHash() + `","btcCheckpointHeader":"` + validHeaderHex + `"}`},
		{"missing header", `{"btcCheckpointHeight":862848,"btcCheckpointHash":"` + validHeader.GetHash() + `"}`},
		{"header without checkpoint", `{"btcCheckpointHeader":"` + validHeaderHex + `"}`},
		{"short header hex", validFields(validHeight, validHeader.GetHash(), "abcd")},
		{"non-hex header", validFields(validHeight, validHeader.GetHash(), strings.Repeat("z", 160))},
		{"header hash mismatch", validFields(validHeight, validHash, validHeaderHex)},
		{"non-boundary height", validFields(862849, nonBoundaryHeader.GetHash(), nonBoundaryHex)},
		{"header from another header at same height", validFields(validHeight, otherHeader.GetHash(), validHeaderHex)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, applyBtcCheckpointConfig([]byte(tc.sub), "mainnet"))
		})
	}
	// Table must be unchanged after failed validation.
	params := ltypes.GetBtcChainParams("mainnet")
	require.Len(t, btcCheckpointTable[params.Net], len(params.Checkpoints))
	require.Nil(t, btcCheckpointHeaderTable[params.Net])
}

// TestConfiguredBtcCheckpointAllowedWithoutBuiltinAnchors allows a configured checkpoint on
// testnets without built-in chaincfg checkpoints (signet/testnet4/regtest/simnet).
func TestConfiguredBtcCheckpointAllowedWithoutBuiltinAnchors(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	const height = 149184 // 74 * 2016
	header := makeCheckpointHeader(t, 6, height, chaincfg.RegressionNetParams.PowLimitBits,
		time.Unix(1700000000, 0))
	for _, netName := range []string{"signet", "testnet4", "regtest", "simnet"} {
		t.Run(netName, func(t *testing.T) {
			sub := checkpointConfigJSON(netName, height, header.GetHash(), rawHeaderHex(t, header))
			require.NoError(t, applyBtcCheckpointConfig(sub, netName))
			params := ltypes.GetBtcChainParams(netName)
			table := btcCheckpointTable[params.Net]
			require.Len(t, table, 1)
			top, hash, ok := highestCheckpoint(table)
			require.True(t, ok)
			require.Equal(t, uint64(height), top)
			require.Equal(t, header.GetHash(), hash)
			stored, ok := lookupBtcAnchorHeader(params.Net, height, hash)
			require.True(t, ok)
			require.Equal(t, header.GetHash(), stored.GetHash())

			lightCfg.BtcNetName = netName
			cli := newLightclient().(*lightclient)
			msg, err := cli.Query_GetBtcCheckpoint(nil)
			require.NoError(t, err)
			anchor := msg.(*ltypes.BtcHeader)
			require.Equal(t, uint64(height), anchor.GetHeight())
			require.Equal(t, header.GetHash(), anchor.GetHash())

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

	require.NoError(t, applyBtcCheckpointConfig([]byte(`{"btcNetName":"mainnet"}`), "mainnet"))
	table := btcCheckpointTable[wire.MainNet]
	height, hash, ok := highestCheckpoint(table)
	require.True(t, ok)
	require.Equal(t, uint64(810000), height)
	require.Equal(t, chaincfg.MainNetParams.Checkpoints[len(chaincfg.MainNetParams.Checkpoints)-1].Hash.String(), hash)
	require.Len(t, table, len(chaincfg.MainNetParams.Checkpoints))
	require.Nil(t, btcCheckpointHeaderTable[wire.MainNet])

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

// TestInitCfgWithoutCommitAddress verifies startup no longer requires a static commitAddress:
// the section decodes without it and a valid checkpoint is still validated and applied, while
// an invalid checkpoint still panics (fail-closed startup).
func TestInitCfgWithoutCommitAddress(t *testing.T) {
	defer func() { require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints)) }()
	oldCfg := lightCfg
	defer func() { lightCfg = oldCfg }()

	const height = 862848 // 428 * 2016
	header := mainnetCheckpointHeader(t, 7, height)
	sub := checkpointConfigJSON("mainnet", height, header.GetHash(), rawHeaderHex(t, header))
	require.NotPanics(t, func() { initCfgOnce(sub) })
	require.Equal(t, "mainnet", lightCfg.BtcNetName)
	top, hash, ok := highestCheckpoint(btcCheckpointTable[wire.MainNet])
	require.True(t, ok)
	require.Equal(t, uint64(height), top)
	require.Equal(t, header.GetHash(), hash)

	// Invalid checkpoint still panics (fail-closed startup), independent of fork enabled state.
	require.NoError(t, reloadBtcCheckpointTable(extraBtcCheckpoints))
	bad := checkpointConfigJSON("mainnet", 810000, header.GetHash(), rawHeaderHex(t, header))
	require.Panics(t, func() { initCfgOnce(bad) })
	// Missing header also panics.
	missingHeader := []byte(`{"btcNetName":"mainnet","btcCheckpointHeight":862848,"btcCheckpointHash":"` +
		header.GetHash() + `"}`)
	require.Panics(t, func() { initCfgOnce(missingHeader) })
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

// TestInitFromRealChain33ConfigDisabledFork pins the fork-height conversion used by Init:
// a para node with [fork.sub.lightclient] Enable=-1 is still detected as disabled, and its
// shared [exec.sub.lightclient] section (for the neutrino relay) initializes without panic.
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
	require.False(t, mainChainExecutorEnabled(fork))
	require.NotPanics(t, func() { initCfgOnce(sub) })
}
