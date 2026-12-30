package types

import (
	"strings"
	"testing"

	ctypes "github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/stretchr/testify/require"
)

func TestFindCrossChainInfoByAccountSymbolRejectsOversizedInput(t *testing.T) {
	dir, kv, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, kv) })

	info := &CrossChainInfo{
		AssetSymbol:   "BTC",
		WrappedSymbol: "XBTC",
		AssetKind:     uint32(CrossChainAssetBtc),
		Precision:     BTCChainPrecision,
	}
	require.NoError(t, kv.Set(FormatCrossChainInfoKey("BTC"), ctypes.Encode(info)))

	got, err := FindCrossChainInfoByAccountSymbol(kv, "XBTC")
	require.NoError(t, err)
	require.Equal(t, "XBTC", got.GetWrappedSymbol())

	// Oversized input must be rejected before TrimSpace/ToUpper or the O(len^2)
	// suffix enumeration.
	_, err = FindCrossChainInfoByAccountSymbol(kv, strings.Repeat("A", 64*1024))
	require.ErrorIs(t, err, ErrMappedAssetUnavailable)
	_, err = FindCrossChainInfoByAccountSymbol(kv, " "+strings.Repeat("X", MaxMappedSymbolLength))
	require.ErrorIs(t, err, ErrMappedAssetUnavailable)
	_, err = FindCrossChainInfoByAccountSymbol(kv, strings.Repeat("X", MaxMappedSymbolLength+1))
	require.ErrorIs(t, err, ErrMappedAssetUnavailable)

	// A mapped symbol at the bound still resolves (long original symbol + X).
	longSymbol := strings.Repeat("S", MaxAssetSymbolLength)
	mapped := "X" + longSymbol
	require.LessOrEqual(t, len(mapped), MaxMappedSymbolLength)
	longInfo := &CrossChainInfo{
		AssetSymbol:   longSymbol,
		WrappedSymbol: mapped,
		AssetKind:     uint32(CrossChainAssetRgb20),
		Precision:     6,
	}
	require.NoError(t, kv.Set(FormatCrossChainInfoKey(longSymbol), ctypes.Encode(longInfo)))
	got, err = FindCrossChainInfoByAccountSymbol(kv, mapped)
	require.NoError(t, err)
	require.Equal(t, mapped, got.GetWrappedSymbol())
}
