package types

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/common/db"
	ctypes "github.com/33cn/chain33/types"
)

const (
	// RgbxStateKeyPrefix is the state key prefix owned by the rgbx executor.
	RgbxStateKeyPrefix = "mavl-rgbx-"
	// CrossChainInfoKeyPrefix is the state key prefix of a CrossChainInfo record
	// (key = prefix + normalized original asset symbol).
	CrossChainInfoKeyPrefix = RgbxStateKeyPrefix + "crosschain-info-"
	// OperationSupplyKeyPrefix is the state key prefix of the supply accumulator
	// (key = prefix + normalized cross-chain account symbol).
	OperationSupplyKeyPrefix = RgbxStateKeyPrefix + "opsupply-"
	// MaxMappedSymbolLength bounds a mapped cross-chain account symbol
	// (mapping prefix + original asset symbol). The original asset symbol is
	// capped at MaxAssetSymbolLength; allowing the same length for the mapped
	// prefix keeps every valid mapped symbol while strictly bounding suffix
	// enumeration in FindCrossChainInfoByAccountSymbol.
	MaxMappedSymbolLength = 2 * MaxAssetSymbolLength
)

var (
	// ErrMappedAssetUnavailable is returned when a symbol is not a registered
	// cross-chain asset or its precision cannot be used for EVM mapping.
	ErrMappedAssetUnavailable = errors.New("mapped rgbx asset unavailable")
	// ErrAssetPrecisionUnusable is returned when CrossChainInfo carries the
	// PrecisionUnknown sentinel or a precision above MaxPrecision.
	ErrAssetPrecisionUnusable = errors.New("rgbx asset precision unusable")
)

// FormatSymbol normalizes an rgbx symbol (asset identity) the same way the rgbx
// executor does: case-insensitive, stored uppercase.
func FormatSymbol(symbol string) string {
	return strings.ToUpper(symbol)
}

// IsValidSymbolCharset reports whether symbol only contains the ASCII characters
// accepted by the rgbx executor. On this charset ToUpper is injective.
func IsValidSymbolCharset(symbol string) bool {
	if symbol == "" {
		return false
	}
	for i := 0; i < len(symbol); i++ {
		c := symbol[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// FormatCrossChainInfoKey builds the CrossChainInfo record key for an original
// (or mapped) asset symbol.
func FormatCrossChainInfoKey(symbol string) []byte {
	return []byte(CrossChainInfoKeyPrefix + FormatSymbol(symbol))
}

// FormatOperationSupplyKey builds the supply accumulator key for an
// already-normalized cross-chain account symbol.
func FormatOperationSupplyKey(symbol string) []byte {
	return []byte(OperationSupplyKeyPrefix + FormatSymbol(symbol))
}

// RgbxAccountSymbolFromKey extracts the cross-chain account symbol from an rgbx
// account state key (mavl-rgbx-<SYMBOL>-<address>). It rejects non-account
// prefixes and exec-account keys so callers can restrict cross-executor writes
// to ordinary asset accounts.
func RgbxAccountSymbolFromKey(key []byte) (string, bool) {
	prefix := []byte(RgbxStateKeyPrefix)
	if !bytes.HasPrefix(key, prefix) {
		return "", false
	}
	rest := key[len(prefix):]
	idx := bytes.IndexByte(rest, '-')
	if idx <= 0 || idx == len(rest)-1 {
		return "", false
	}
	symbol := string(rest[:idx])
	// Account symbols are uppercase-normalized and may not contain '-' (the
	// charset check alone would accept the lowercase prefixes of other keys).
	if !IsValidSymbolCharset(symbol) || symbol != FormatSymbol(symbol) {
		return "", false
	}
	suffix := rest[idx+1:]
	if len(suffix) == 0 || bytes.HasPrefix(suffix, []byte("exec-")) {
		return "", false
	}
	return symbol, true
}

// FindCrossChainInfoByAccountSymbol resolves a mapped cross-chain account
// symbol (e.g. XBTC / XRGB20_USDT) to the CrossChainInfo record whose
// WrappedSymbol matches it. CrossChainInfo records are keyed by the original
// asset symbol (BTC / RGB20_USDT); the mapping prefix is deployment config, so
// every proper suffix of the mapped symbol is tried as the original symbol.
// Only the record whose WrappedSymbol equals the requested mapped symbol is
// accepted, which also keeps the original symbol from being passed off as an
// account symbol.
func FindCrossChainInfoByAccountSymbol(kv db.KV, accountSymbol string) (*CrossChainInfo, error) {
	if kv == nil {
		return nil, ErrMappedAssetUnavailable
	}
	// Reject oversized input before TrimSpace/ToUpper or the suffix scan below,
	// which is O(len^2) in key lookups and would otherwise be cheap to trigger
	// from a fixed-gas precompile call.
	if len(accountSymbol) > MaxMappedSymbolLength {
		return nil, ErrMappedAssetUnavailable
	}
	mapped := FormatSymbol(strings.TrimSpace(accountSymbol))
	if len(mapped) == 0 || len(mapped) > MaxMappedSymbolLength || !IsValidSymbolCharset(mapped) {
		return nil, ErrMappedAssetUnavailable
	}
	candidates := make([]string, 0, len(mapped))
	candidates = append(candidates, mapped)
	for i := 1; i < len(mapped); i++ {
		candidate := mapped[i:]
		if IsValidSymbolCharset(candidate) {
			candidates = append(candidates, candidate)
		}
	}
	for _, candidate := range candidates {
		value, err := kv.Get(FormatCrossChainInfoKey(candidate))
		if err != nil {
			if errors.Is(err, ctypes.ErrNotFound) {
				continue
			}
			return nil, err
		}
		info := &CrossChainInfo{}
		if err := ctypes.Decode(value, info); err != nil {
			return nil, err
		}
		if FormatSymbol(info.GetWrappedSymbol()) != mapped {
			continue
		}
		if strings.TrimSpace(info.GetAssetSymbol()) == "" {
			continue
		}
		if FormatSymbol(info.GetAssetSymbol()) != FormatSymbol(candidate) {
			continue
		}
		return info, nil
	}
	return nil, ErrMappedAssetUnavailable
}

// ResolveMappedAsset resolves and validates a mapped cross-chain account symbol
// for EVM exposure: the asset must be registered in CrossChainInfo and carry a
// usable precision (not PrecisionUnknown, not above MaxPrecision).
func ResolveMappedAsset(kv db.KV, accountSymbol string) (*CrossChainInfo, error) {
	info, err := FindCrossChainInfoByAccountSymbol(kv, accountSymbol)
	if err != nil {
		return nil, err
	}
	if !CrossChainAssetKind(info.GetAssetKind()).Valid() {
		return nil, fmt.Errorf("%w: symbol %s asset kind %d", ErrMappedAssetUnavailable, accountSymbol, info.GetAssetKind())
	}
	precision := info.GetPrecision()
	if !IsKnownPrecision(precision) || precision > MaxPrecision {
		return nil, fmt.Errorf("%w: symbol %s precision %d", ErrAssetPrecisionUnusable, accountSymbol, precision)
	}
	return info, nil
}
