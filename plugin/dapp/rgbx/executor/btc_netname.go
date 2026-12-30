package executor

import (
	"errors"
	"strings"

	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
)

// Canonical BTC network names. testnet3 is the fixed canonical name for the "tb" HRP, which
// is shared by testnet3/testnet4/signet and produces identical witness program scripts.
const (
	btcNetNameMainnet = "mainnet"
	btcNetNameTestnet = "testnet3"
	btcNetNameRegtest = "regtest"
)

func formatBtcNetNameKey() []byte {
	return []byte(btcNetNameKeyPrefix)
}

// btcNetNameForAddress deterministically derives the canonical BTC network name from a
// bech32 segwit address HRP and validates the address under that network's parameters.
// Unknown or unsupported HRPs fail closed.
func btcNetNameForAddress(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	lower := strings.ToLower(trimmed)
	one := strings.LastIndexByte(lower, '1')
	if one <= 0 {
		return "", ErrInvalidDkgAddress
	}
	var netName string
	switch lower[:one] {
	case "bc":
		netName = btcNetNameMainnet
	case "tb":
		netName = btcNetNameTestnet
	case "bcrt":
		netName = btcNetNameRegtest
	default:
		return "", ErrInvalidDkgAddress
	}
	if _, err := btcutil.DecodeAddress(trimmed, ltypes.GetBtcChainParams(netName)); err != nil {
		return "", ErrInvalidDkgAddress
	}
	return netName, nil
}

// readPinnedBtcNetName reads the BTC network name pinned in rgbx consensus state.
// A missing key reports ok=false; a corrupt or empty record fails closed.
func readPinnedBtcNetName(kdb db.KV) (string, bool, error) {
	netName := &types.ReplyString{}
	err := readDB(kdb, formatBtcNetNameKey(), netName)
	if errors.Is(err, types.ErrNotFound) {
		return "", false, nil
	}
	if err != nil || netName.GetData() == "" {
		return "", false, ErrBtcNetNameNotPinned
	}
	return netName.GetData(), true, nil
}

// pinBtcNetName returns the KV that pins derivedNet on first use, or an error when state
// already pins a different (or corrupt) value.
func pinBtcNetName(kdb db.KV, derivedNet string) ([]*types.KeyValue, error) {
	pinned, ok, err := readPinnedBtcNetName(kdb)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []*types.KeyValue{{
			Key:   formatBtcNetNameKey(),
			Value: types.Encode(&types.ReplyString{Data: derivedNet}),
		}}, nil
	}
	if pinned != derivedNet {
		return nil, ErrBtcNetNameMismatch
	}
	return nil, nil
}

// getBtcNetName returns the BTC network name pinned in rgbx consensus state. Missing or
// corrupt state fails closed.
func (r *rgbx) getBtcNetName() (string, error) {
	netName, ok, err := readPinnedBtcNetName(r.GetStateDB())
	if err != nil {
		elog.Error("getBtcNetName read pinned state", "err", err)
		return "", err
	}
	if !ok {
		elog.Error("getBtcNetName not pinned in consensus state")
		return "", ErrBtcNetNameNotPinned
	}
	return netName, nil
}

func decodeBtcAddressScriptForNet(addr, netName string) ([]byte, error) {
	if addr == "" {
		return nil, types.ErrInvalidAddress
	}
	params := ltypes.GetBtcChainParams(netName)
	decoded, err := btcutil.DecodeAddress(addr, params)
	if err != nil {
		return nil, err
	}
	return txscript.PayToAddrScript(decoded)
}
