package neutrino

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

const (
	testAnchorHashA = "0000000011111111111111111111111111111111111111111111111111111111"
	testAnchorHashB = "0000000022222222222222222222222222222222222222222222222222222222"
)

func testLocalCheckpoint(t *testing.T, netName string, height int64, hash string) *chaincfg.Checkpoint {
	t.Helper()
	sub := []byte(fmt.Sprintf(`{"btcCheckpointHeight":%d,"btcCheckpointHash":"%s"}`, height, hash))
	cp, err := ltypes.ParseBtcCheckpointConfig(sub, netName)
	require.NoError(t, err)
	require.NotNil(t, cp)
	return cp
}

// TestResolveBtcAnchorParaFollowsMainChainConfiguredAnchor is the production shape: only the
// main chain configures btcCheckpointHeight/Hash; the para relay follows it automatically,
// giving effective params with the anchor and start height = configuredHeight+1.
func TestResolveBtcAnchorParaFollowsMainChainConfiguredAnchor(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")
	anchor := &ltypes.BtcHeader{Height: 860000, Hash: testAnchorHashA}

	params, err := resolveBtcAnchorParams(base, nil, anchor)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, len(base.Checkpoints)+1)
	last := params.Checkpoints[len(params.Checkpoints)-1]
	require.EqualValues(t, 860000, last.Height)
	require.Equal(t, testAnchorHashA, last.Hash.String())
	require.Equal(t, uint64(860001), btcHeaderStartHeight(params))
	// Global chaincfg params must not be mutated.
	require.Len(t, ltypes.GetBtcChainParams("mainnet").Checkpoints, len(base.Checkpoints))

	// The bootstrap anchor guard accepts the matching on-chain anchor with this start height.
	chain := &fakeChainHeaderView{anchor: anchor}
	g := &btcBootstrapAnchorGuard{}
	require.True(t, g.check(chain, btcHeaderStartHeight(params)))
}

// TestResolveBtcAnchorDefaultBuiltin stays unchanged when the main chain reports its built-in anchor.
func TestResolveBtcAnchorDefaultBuiltin(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")
	last := base.Checkpoints[len(base.Checkpoints)-1]
	anchor := &ltypes.BtcHeader{Height: uint64(last.Height), Hash: last.Hash.String()}

	params, err := resolveBtcAnchorParams(base, nil, anchor)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, len(base.Checkpoints))
	require.Equal(t, uint64(810001), btcHeaderStartHeight(params))
}

// TestResolveBtcAnchorNoAnchor covers an explicit main-chain "no anchor" (height 0): accepted on
// networks without built-in checkpoints, rejected when the local network has built-ins.
func TestResolveBtcAnchorNoAnchor(t *testing.T) {
	noAnchor := &ltypes.BtcHeader{}

	signetParams, err := resolveBtcAnchorParams(ltypes.GetBtcChainParams("signet"), nil, noAnchor)
	require.NoError(t, err)
	require.Empty(t, signetParams.Checkpoints)
	require.Equal(t, uint64(1), btcHeaderStartHeight(signetParams))

	for _, netName := range []string{"testnet4", "regtest", "simnet"} {
		params, err := resolveBtcAnchorParams(ltypes.GetBtcChainParams(netName), nil, noAnchor)
		require.NoError(t, err, netName)
		require.Empty(t, params.Checkpoints, netName)
		require.Equal(t, uint64(1), btcHeaderStartHeight(params), netName)
	}

	_, err = resolveBtcAnchorParams(ltypes.GetBtcChainParams("mainnet"), nil, noAnchor)
	require.ErrorContains(t, err, "reports no btc checkpoint")
}

// TestResolveBtcAnchorLocalConfigMustMatchMain enforces fail-closed when a para node carries a
// local [exec.sub.lightclient] checkpoint that differs from the main-chain anchor.
func TestResolveBtcAnchorLocalConfigMustMatchMain(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")
	local := testLocalCheckpoint(t, "mainnet", 860000, testAnchorHashA)

	// Local == main anchor: accepted.
	params, err := resolveBtcAnchorParams(base, local, &ltypes.BtcHeader{Height: 860000, Hash: testAnchorHashA})
	require.NoError(t, err)
	require.Equal(t, uint64(860001), btcHeaderStartHeight(params))

	// Local height differs from main anchor.
	_, err = resolveBtcAnchorParams(base, local, &ltypes.BtcHeader{Height: 870000, Hash: testAnchorHashA})
	require.ErrorContains(t, err, "btc checkpoint mismatch")

	// Same height, different hash.
	_, err = resolveBtcAnchorParams(base, local, &ltypes.BtcHeader{Height: 860000, Hash: testAnchorHashB})
	require.ErrorContains(t, err, "btc checkpoint mismatch")

	// Local configured but main reports no anchor.
	_, err = resolveBtcAnchorParams(base, local, &ltypes.BtcHeader{})
	require.ErrorContains(t, err, "btc checkpoint mismatch")
}

// TestResolveBtcAnchorRejectsInvalidAndConflictingMain covers malformed anchor responses and
// anchors conflicting with built-in checkpoints (e.g. different btcd builds).
func TestResolveBtcAnchorRejectsInvalidAndConflictingMain(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")

	_, err := resolveBtcAnchorParams(base, nil, &ltypes.BtcHeader{Height: 860000, Hash: "abcd"})
	require.Error(t, err)

	_, err = resolveBtcAnchorParams(base, nil, &ltypes.BtcHeader{Height: 0, Hash: testAnchorHashA})
	require.Error(t, err)

	_, err = resolveBtcAnchorParams(base, nil, &ltypes.BtcHeader{Height: 810000, Hash: testAnchorHashA})
	require.ErrorContains(t, err, "conflicts with the built-in checkpoint")

	_, err = resolveBtcAnchorParams(base, nil, &ltypes.BtcHeader{Height: 809999, Hash: testAnchorHashA})
	require.ErrorContains(t, err, "strictly higher")
}

// TestResolveBtcAnchorWithRetryRetriesTransientErrors verifies query failures never fall back to
// "no checkpoint": the resolver retries until the main chain answers, and cancels safely.
func TestResolveBtcAnchorWithRetryRetriesTransientErrors(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")
	anchor := &ltypes.BtcHeader{Height: 860000, Hash: testAnchorHashA}

	attempts := 0
	retries := 0
	fetch := func(ctx context.Context) (*ltypes.BtcHeader, bool, error) {
		attempts++
		if attempts < 3 {
			return nil, false, errors.New("main chain not ready")
		}
		return anchor, false, nil
	}
	params, err := resolveBtcAnchorWithRetry(context.Background(), fetch, base, nil,
		time.Millisecond, func(error) { retries++ })
	require.NoError(t, err)
	require.Equal(t, 3, attempts)
	require.Equal(t, 2, retries)
	require.Equal(t, uint64(860001), btcHeaderStartHeight(params))

	// Permanent query failure: waits until the context is cancelled, never treats it as no anchor.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	attempts = 0
	fetch = func(ctx context.Context) (*ltypes.BtcHeader, bool, error) {
		attempts++
		return nil, false, errors.New("connection refused")
	}
	params, err = resolveBtcAnchorWithRetry(ctx, fetch, base, nil, time.Millisecond, nil)
	require.Nil(t, params)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, attempts, 2)

	// A config mismatch fails immediately without retrying.
	attempts = 0
	fetch = func(ctx context.Context) (*ltypes.BtcHeader, bool, error) {
		attempts++
		return &ltypes.BtcHeader{Height: 860000, Hash: testAnchorHashA}, false, nil
	}
	local := testLocalCheckpoint(t, "mainnet", 860000, testAnchorHashB)
	_, err = resolveBtcAnchorWithRetry(context.Background(), fetch, base, local, time.Millisecond, nil)
	require.ErrorContains(t, err, "btc checkpoint mismatch")
	require.Equal(t, 1, attempts)
}

// TestResolveBtcAnchorWithRetryUnsupportedDegrades keeps the old-executor behavior: a missing
// checkpoint query falls back to the local effective params (built-ins + local config).
func TestResolveBtcAnchorWithRetryUnsupportedDegrades(t *testing.T) {
	base := ltypes.GetBtcChainParams("mainnet")
	fetch := func(ctx context.Context) (*ltypes.BtcHeader, bool, error) {
		return nil, true, nil
	}
	params, err := resolveBtcAnchorWithRetry(context.Background(), fetch, base, nil, time.Millisecond, nil)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, len(base.Checkpoints))
	require.Equal(t, uint64(810001), btcHeaderStartHeight(params))
}
