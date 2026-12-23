package commands

import (
	"errors"
	"testing"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// Test_transferAsset_UsesCrossChainPrecision 桥接资产的精度只在 CrossChainInfo 上（没有
// RgbxAsset 记录）：6 位精度的 1 个 USDT 必须编码成 1_000_000 个最小单位，而不是 1e8。
// 转账走的是映射符号（执行器按符号前缀路由到跨链分支）。
func Test_transferAsset_UsesCrossChainPrecision(t *testing.T) {
	oldQuery := queryChainSilent
	t.Cleanup(func() { queryChainSilent = oldQuery })

	record := &rtypes.CrossChainInfo{
		AssetSymbol:   "RGB20_USDT",
		WrappedSymbol: "XRGB20_USDT",
		TssAddress:    "bcrt1qexample",
		AssetKind:     uint32(rtypes.CrossChainAssetRgb20),
		Precision:     6,
	}
	var assetQueries int
	queryChainSilent = func(_ *cobra.Command, funcName string, req, reply types.Message) error {
		switch funcName {
		case "GetCrossChainInfo":
			spelling := req.(*types.ReqString).GetData()
			if spelling == "XRGB20_USDT" || spelling == "RGB20_USDT" {
				*reply.(*rtypes.CrossChainInfo) = *record
			}
			return nil
		case "GetAsset":
			assetQueries++
			return errors.New(types.ErrNotFound.Error())
		default:
			return errors.New("unexpected query: " + funcName)
		}
	}

	capture := captureCreateTx(t)
	cmd := transferAssetCMD()
	setFlags(t, cmd, map[string]string{
		"symbol": "XRGB20_USDT",
		"amount": "1",
		"to":     "bcrt1qdest",
	})

	transferAsset(cmd, nil)

	action, payload := capture()
	require.Equal(t, rtypes.NameTransferAction, action)
	transfer, ok := payload.(*rtypes.TransferAsset)
	require.True(t, ok, "payload must be a TransferAsset")
	require.Equal(t, int64(1_000_000), transfer.GetAmount())
	require.Equal(t, "XRGB20_USDT", transfer.GetSymbol())
	require.Zero(t, assetQueries, "a cross-chain record hit for the mapped spelling must not query GetAsset")
}

// Test_transferAsset_RawCrossChainSymbolWithoutLocalAssetRequiresMapped 只有原始拼写
// （BTC）时执行器会走本地资产分支，而本地没有该资产：必须报错并提示使用映射符号，不能构造交易。
func Test_transferAsset_RawCrossChainSymbolWithoutLocalAssetRequiresMapped(t *testing.T) {
	oldQuery := queryChainSilent
	t.Cleanup(func() { queryChainSilent = oldQuery })

	queryChainSilent = func(_ *cobra.Command, funcName string, req, reply types.Message) error {
		switch funcName {
		case "GetCrossChainInfo":
			spelling := req.(*types.ReqString).GetData()
			if spelling == "BTC" || spelling == "XBTC" {
				*reply.(*rtypes.CrossChainInfo) = rtypes.CrossChainInfo{
					AssetSymbol:   "BTC",
					WrappedSymbol: "XBTC",
					TssAddress:    "bcrt1qexample",
					AssetKind:     uint32(rtypes.CrossChainAssetBtc),
					Precision:     rtypes.BTCChainPrecision,
				}
			}
			return nil
		case "GetAsset":
			return nil
		default:
			return errors.New("unexpected query: " + funcName)
		}
	}

	capture := captureCreateTx(t)
	cmd := transferAssetCMD()
	setFlags(t, cmd, map[string]string{
		"symbol": "BTC",
		"amount": "1",
		"to":     "bcrt1qdest",
	})
	transferAsset(cmd, nil)
	action, payload := capture()
	require.Empty(t, action, "must not construct a transaction for a raw cross-chain spelling")
	require.Nil(t, payload)

	_, err := resolveTransferAssetDecimals(cmd, "BTC")
	require.Error(t, err)
	require.Contains(t, err.Error(), "use mapped symbol XBTC")
}

// Test_transferAsset_LocalAssetWinsOverSameNamedCrossChainRecord 本地资产与跨链原始符号
// 同名时，转账走本地分支，精度必须取本地资产记录（而不是跨链记录的精度）。
func Test_transferAsset_LocalAssetWinsOverSameNamedCrossChainRecord(t *testing.T) {
	oldQuery := queryChainSilent
	t.Cleanup(func() { queryChainSilent = oldQuery })

	var assetQueries int
	queryChainSilent = func(_ *cobra.Command, funcName string, req, reply types.Message) error {
		switch funcName {
		case "GetCrossChainInfo":
			spelling := req.(*types.ReqString).GetData()
			if spelling == "BTC" || spelling == "XBTC" {
				*reply.(*rtypes.CrossChainInfo) = rtypes.CrossChainInfo{
					AssetSymbol:   "BTC",
					WrappedSymbol: "XBTC",
					TssAddress:    "bcrt1qexample",
					AssetKind:     uint32(rtypes.CrossChainAssetBtc),
					Precision:     rtypes.BTCChainPrecision,
				}
			}
			return nil
		case "GetAsset":
			assetQueries++
			*reply.(*rtypes.RgbxAsset) = rtypes.RgbxAsset{Symbol: "BTC", Precision: 6}
			return nil
		default:
			return errors.New("unexpected query: " + funcName)
		}
	}

	capture := captureCreateTx(t)
	cmd := transferAssetCMD()
	setFlags(t, cmd, map[string]string{
		"symbol": "BTC",
		"amount": "1",
		"to":     "bcrt1qdest",
	})
	transferAsset(cmd, nil)

	action, payload := capture()
	require.Equal(t, rtypes.NameTransferAction, action)
	transfer, ok := payload.(*rtypes.TransferAsset)
	require.True(t, ok, "payload must be a TransferAsset")
	require.Equal(t, int64(1_000_000), transfer.GetAmount(), "local BTC precision 6 must win over the cross-chain record")
	require.Equal(t, "BTC", transfer.GetSymbol())
	require.Equal(t, 1, assetQueries, "a raw spelling must read the local asset record")
}

// Test_transferAsset_RejectsUnknownPrecision 精度未知或查询失败时必须报错退出，不构造交易。
func Test_transferAsset_RejectsUnknownPrecision(t *testing.T) {
	oldQuery := queryChainSilent
	t.Cleanup(func() { queryChainSilent = oldQuery })

	cases := []struct {
		name   string
		symbol string
		query  func(funcName string, req, reply types.Message) error
	}{
		{
			name:   "RGB20 precision not backfilled",
			symbol: "XRGB20_USDT",
			query: func(funcName string, _ types.Message, reply types.Message) error {
				if funcName == "GetCrossChainInfo" {
					*reply.(*rtypes.CrossChainInfo) = rtypes.CrossChainInfo{
						AssetSymbol:   "RGB20_USDT",
						WrappedSymbol: "XRGB20_USDT",
						TssAddress:    "bcrt1qexample",
						AssetKind:     uint32(rtypes.CrossChainAssetRgb20),
						Precision:     rtypes.PrecisionUnknown,
					}
				}
				return nil
			},
		},
		{
			name:   "cross-chain query failure",
			symbol: "XRGB20_USDT",
			query: func(funcName string, _ types.Message, _ types.Message) error {
				if funcName == "GetCrossChainInfo" {
					return errors.New("connection refused")
				}
				return nil
			},
		},
		{
			name:   "local asset query failure",
			symbol: "MYTOKEN",
			query: func(funcName string, _ types.Message, _ types.Message) error {
				if funcName == "GetAsset" {
					return errors.New("connection refused")
				}
				return nil
			},
		},
		{
			name:   "no record on chain",
			symbol: "UNKNOWN",
			query: func(string, types.Message, types.Message) error {
				return nil
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			queryChainSilent = func(_ *cobra.Command, funcName string, req, reply types.Message) error {
				return c.query(funcName, req, reply)
			}
			capture := captureCreateTx(t)
			cmd := transferAssetCMD()
			setFlags(t, cmd, map[string]string{
				"symbol": c.symbol,
				"amount": "1",
				"to":     "bcrt1qdest",
			})

			transferAsset(cmd, nil)

			action, payload := capture()
			require.Empty(t, action, "must not construct a transaction when precision is unknown")
			require.Nil(t, payload)
		})
	}
}
