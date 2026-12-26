package executor

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * Per-user BTC deposit address registration.
 *
 * The address is deterministic: it is derived from (tx.From(), BTC CrossChainInfo.pubkey)
 * by the frozen p2wsh-deposit-v1 spec (types/p2wsh_deposit.go). Registration makes the
 * address visible to the bridge and to the user: the executor stores the item on chain
 * and returns it in the receipt log.
 *
 * Querying only reads the registry; it never derives on the fly. An address returned by
 * derivation but not registered has never been announced to the bridge, so showing it to
 * a user could make them deposit into a script the bridge does not watch.
 *
 * Registration is idempotent: a second RegisterDepositScript from the same tx.From()
 * returns the stored item without writing anything. The registered item is immutable. A
 * threshold-key rotation appends a new generation (see generation.go); the old-generation
 * record stays readable by generation for claims inside its transition window, and users
 * register again to derive the current generation's address.
 */

const (
	// depositScriptKeyPrefix indexes the registration by user id (the chain33 address that
	// is also the P2WSH derivation label): mavl-rgbx-deposit-script-<userID>.
	depositScriptKeyPrefix = KeyPrefixStateDB + "deposit-script-"
	// depositScriptIndexKeyPrefix indexes registrations by (height, per-height sequence) so
	// the height-range query can enumerate them. StateDB has no List (same as abandon-req-).
	depositScriptIndexKeyPrefix = KeyPrefixStateDB + "deposit-script-idx-"
	// depositScriptHeightCountKeyPrefix stores how many registrations exist at a height.
	depositScriptHeightCountKeyPrefix = KeyPrefixStateDB + "deposit-script-count-"
	// maxDepositScriptHeightScan bounds how many heights one listing call walks; callers page
	// by advancing StartHeight (same bound as the abandon listing).
	maxDepositScriptHeightScan = int64(maxListCount)
)

// formatDepositScriptKey is the registry key of one user's deposit address.
func formatDepositScriptKey(userID string) []byte {
	return []byte(depositScriptKeyPrefix + userID)
}

// formatDepositScriptIndexKey indexes a registration by (height, per-height sequence).
func formatDepositScriptIndexKey(height, sequence int64) []byte {
	return []byte(depositScriptIndexKeyPrefix + dapp.HeightIndexStr(height, sequence))
}

// formatDepositScriptHeightCountKey stores how many registrations exist at a height.
func formatDepositScriptHeightCountKey(height int64) []byte {
	return []byte(fmt.Sprintf("%s%020d", depositScriptHeightCountKeyPrefix, height))
}

// depositScriptHeightCount reads the number of registrations at a height (missing = 0).
func (r *rgbx) depositScriptHeightCount(height int64) (int64, error) {
	if r.GetStateDB() == nil {
		return 0, nil
	}
	value, err := r.GetStateDB().Get(formatDepositScriptHeightCountKey(height))
	if errors.Is(err, types.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := &types.Int64{}
	if err = types.Decode(value, count); err != nil {
		elog.Error("depositScriptHeightCount decode", "height", height, "err", err)
		return 0, err
	}
	return count.GetData(), nil
}

// checkRegisterDepositScript is the cheap CheckTx gate. The expensive part (deriving the
// pkScript and the bech32 address, which needs the BTC network name pinned in consensus state)
// is left to Exec. The group pubkey must exist and be a valid compressed key: without it no
// user address can be derived, so accepting the transaction would only fail later.
func (r *rgbx) checkRegisterDepositScript(txHash, userID string) error {
	if userID == "" {
		elog.Error("checkRegisterDepositScript empty user id", "txHash", txHash)
		return ErrInvalidDepositScriptRequest
	}
	// Registration derives both the BTC deposit script and the RGB seal script from the same
	// userID. The RGB seal prepends "rgb-seal:", so a userID that is valid for the BTC script
	// may still be too long for the RGB one; reject it here instead of failing at Exec time.
	if len(userID) > rtypes.MaxRgbSealUserIDLen {
		elog.Error("checkRegisterDepositScript user id too long for rgb seal", "txHash", txHash,
			"userIDLen", len(userID), "maxRgbSealUserIDLen", rtypes.MaxRgbSealUserIDLen)
		return ErrInvalidDepositScriptRequest
	}
	info, err := r.getCrossChainInfo(rtypes.BTCSymbol)
	if err != nil {
		elog.Error("checkRegisterDepositScript getCrossChainInfo", "txHash", txHash,
			"symbol", rtypes.BTCSymbol, "err", err)
		return ErrGetCrossChainInfo
	}
	if _, err = rtypes.ParseDepositTssPubKey(info.GetPubkey()); err != nil {
		elog.Error("checkRegisterDepositScript invalid tss pubkey", "txHash", txHash,
			"symbol", rtypes.BTCSymbol, "pubkeyLen", len(info.GetPubkey()), "err", err)
		return ErrInvalidCrossChainInfo
	}
	// The derivation scheme must be one this build implements: registering an address for an
	// unknown BTC script version would hand users a script the deposit path cannot rebuild.
	if err = checkBtcDepositScriptVersion(txHash, info); err != nil {
		return err
	}
	return nil
}

// checkBtcDepositScriptVersion fails closed unless the BTC record selects the only
// derivation this build implements. Missing (0) counts as unsupported: registration and
// deposits must never assume V1 for a record that does not say so.
func checkBtcDepositScriptVersion(txHash string, info *rtypes.CrossChainInfo) error {
	return checkBtcDepositScriptVersionValue(txHash, info.GetAssetSymbol(), info.GetBtcDepositScriptVersion())
}

// checkBtcDepositScriptVersionValue checks one generation's BTC deposit script version.
func checkBtcDepositScriptVersionValue(txHash, symbol string, version uint32) error {
	if version != rtypes.BtcDepositScriptVersionV1 {
		elog.Error("btc deposit script version unsupported", "txHash", txHash,
			"symbol", symbol,
			"btcDepositScriptVersion", version,
			"supportedVersion", rtypes.BtcDepositScriptVersionV1)
		return ErrUnsupportedBtcDepositScriptVersion
	}
	return nil
}

// deriveDepositScriptItem derives the address and pkScript for a user. It reads the BTC
// group pubkey from consensus state and the BTC network name from the lightclient query,
// matching the helpers used by the deposit/withdraw paths.
//
// Both scripts are derived here, from the same (userID, tssPub):
//   - the BTC deposit script (P2WSHDepositSpecV1, gated by btcDepositScriptVersion), and
//   - the dedicated RGB seal script (RgbSealScriptVersionV1), which is domain-separated with
//     the "rgb-seal:" prefix so it never collides with the BTC deposit script.
//
// The RGB seal has no per-symbol version check here because registration is driven by the BTC
// record and does not name an RGB20 symbol. The RGB20 deposit path is the authoritative gate:
// checkRgbAssetIdentity rejects any record whose rgbSealScriptVersion is not V1, and the chain
// never records an unknown version (mergeCrossChainMetaIdentity rejects it).
func (r *rgbx) deriveDepositScriptItem(userID string) (*rtypes.DepositScriptItem, error) {
	info, err := r.getCrossChainInfo(rtypes.BTCSymbol)
	if err != nil {
		elog.Error("deriveDepositScriptItem getCrossChainInfo", "symbol", rtypes.BTCSymbol, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	tssPub, err := rtypes.ParseDepositTssPubKey(info.GetPubkey())
	if err != nil {
		elog.Error("deriveDepositScriptItem invalid tss pubkey", "symbol", rtypes.BTCSymbol,
			"pubkeyLen", len(info.GetPubkey()), "err", err)
		return nil, ErrInvalidCrossChainInfo
	}
	// Exec can be reached without CheckTx (e.g. a block built by another node), so re-check
	// the scheme version here too: never derive a script this record did not select.
	if err = checkBtcDepositScriptVersion("", info); err != nil {
		return nil, err
	}
	pkScript, err := rtypes.DeriveDepositPkScript(userID, tssPub)
	if err != nil {
		elog.Error("deriveDepositScriptItem derive pkScript", "userID", userID, "err", err)
		return nil, ErrInvalidDepositScriptRequest
	}
	rgbPkScript, err := rtypes.DeriveRgbSealPkScript(userID, tssPub)
	if err != nil {
		elog.Error("deriveDepositScriptItem derive rgb seal pkScript", "userID", userID, "err", err)
		return nil, ErrInvalidDepositScriptRequest
	}
	netName, err := r.getBtcNetName()
	if err != nil {
		elog.Error("deriveDepositScriptItem getBtcNetName", "userID", userID, "err", err)
		return nil, err
	}
	params := ltypes.GetBtcChainParams(netName)
	address, err := rtypes.DeriveDepositAddress(userID, tssPub, params)
	if err != nil {
		elog.Error("deriveDepositScriptItem derive address", "userID", userID,
			"netName", netName, "err", err)
		return nil, ErrInvalidDepositScriptRequest
	}
	rgbAddress, err := rtypes.DeriveRgbSealAddress(userID, tssPub, params)
	if err != nil {
		elog.Error("deriveDepositScriptItem derive rgb seal address", "userID", userID,
			"netName", netName, "err", err)
		return nil, ErrInvalidDepositScriptRequest
	}
	return &rtypes.DepositScriptItem{
		UserID:      userID,
		Address:     address,
		PkScript:    hex.EncodeToString(pkScript),
		Spec:        rtypes.P2WSHDepositSpecV1,
		RgbPkScript: hex.EncodeToString(rgbPkScript),
		RgbAddress:  rgbAddress,
		Generation:  info.GetGeneration(),
	}, nil
}

// Exec_RegisterDepositScript binds the sender's deposit address on chain.
//
// The user id is tx.From(); it is the same raw byte string used as the P2WSH derivation
// label, so the receipt and every later deposit check agree on the owner. The address is
// derived from the BTC generation effective at the current height and records that
// generation. Registration is idempotent per generation: re-registering the same generation
// returns the stored item without writing anything; after a rotation the user registers
// once more for the new generation and the previous registration is archived (still
// claimable inside its transition window).
func (r *rgbx) Exec_RegisterDepositScript(_ *rtypes.RegisterDepositScript, tx *types.Transaction, index int) (*types.Receipt, error) {
	txHash := hex.EncodeToString(tx.Hash())
	userID := tx.From()
	if userID == "" {
		elog.Error("Exec_RegisterDepositScript empty user id", "txHash", txHash)
		return nil, ErrInvalidDepositScriptRequest
	}
	info, err := r.getCrossChainInfo(rtypes.BTCSymbol)
	if err != nil {
		elog.Error("Exec_RegisterDepositScript getCrossChainInfo", "txHash", txHash, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	currentGeneration := info.GetGeneration()
	key := formatDepositScriptKey(userID)
	genKey := formatDepositScriptGenerationKey(currentGeneration, userID)

	// Already registered for this generation (archived key, or the head item itself for the
	// base generation): return it unchanged.
	existing := &rtypes.DepositScriptItem{}
	if err = readDB(r.GetStateDB(), genKey, existing); err == nil {
		return depositScriptReceipt(existing, nil), nil
	} else if !errors.Is(err, types.ErrNotFound) {
		elog.Error("Exec_RegisterDepositScript read generation registration", "txHash", txHash,
			"userID", userID, "generation", currentGeneration, "err", err)
		return nil, err
	}
	head := &rtypes.DepositScriptItem{}
	headFound := false
	if err = readDB(r.GetStateDB(), key, head); err == nil {
		headFound = true
		if head.GetGeneration() == currentGeneration {
			elog.Info("Exec_RegisterDepositScript already registered", "txHash", txHash,
				"userID", userID, "address", head.GetAddress(), "height", head.GetHeight(),
				"generation", head.GetGeneration())
			return depositScriptReceipt(head, nil), nil
		}
	} else if !errors.Is(err, types.ErrNotFound) {
		elog.Error("Exec_RegisterDepositScript read registration", "txHash", txHash,
			"userID", userID, "err", err)
		return nil, err
	}

	item, err := r.deriveDepositScriptItem(userID)
	if err != nil {
		return nil, err
	}
	height := r.GetHeight()
	item.Height = height
	item.Index = int32(index)
	item.Generation = currentGeneration

	sequence, err := r.depositScriptHeightCount(height)
	if err != nil {
		return nil, err
	}
	kvs := []*types.KeyValue{{Key: key, Value: types.Encode(item)}}
	if headFound && head.GetGeneration() != currentGeneration {
		// Keep the previous head queryable by generation for old-address claims.
		archiveKey := formatDepositScriptGenerationKey(head.GetGeneration(), userID)
		archived := &rtypes.DepositScriptItem{}
		if aerr := readDB(r.GetStateDB(), archiveKey, archived); errors.Is(aerr, types.ErrNotFound) {
			kvs = append(kvs, &types.KeyValue{Key: archiveKey, Value: types.Encode(head)})
		} else if aerr != nil {
			return nil, aerr
		}
	}
	if currentGeneration != 0 {
		kvs = append(kvs, &types.KeyValue{Key: genKey, Value: types.Encode(item)})
	}
	kvs = append(kvs,
		&types.KeyValue{Key: formatDepositScriptIndexKey(height, sequence), Value: types.Encode(item)},
		&types.KeyValue{Key: formatDepositScriptHeightCountKey(height), Value: types.Encode(&types.Int64{Data: sequence + 1})},
	)
	elog.Info("Exec_RegisterDepositScript registered", "txHash", txHash, "userID", userID,
		"address", item.GetAddress(), "pkScript", item.GetPkScript(), "spec", item.GetSpec(),
		"generation", item.GetGeneration(), "height", height, "index", index)
	return depositScriptReceipt(item, kvs), nil
}

// depositScriptReceipt builds the registration receipt/log; kvs nil means idempotent return.
func depositScriptReceipt(item *rtypes.DepositScriptItem, kvs []*types.KeyValue) *types.Receipt {
	return &types.Receipt{
		Ty:   types.ExecOk,
		KV:   kvs,
		Logs: []*types.ReceiptLog{{Ty: rtypes.TyDepositScriptLog, Log: types.Encode(item)}},
	}
}

// Query_GetDepositAddress returns the registered deposit address of a user id.
//
// Read-only: it never derives. An unregistered user yields types.ErrNotFound so callers
// can tell "not bound yet" apart from an error, and never show an address the bridge has
// not been told about.
func (r *rgbx) Query_GetDepositAddress(req *types.ReqString) (*rtypes.DepositScriptItem, error) {
	userID := req.GetData()
	if userID == "" {
		return nil, types.ErrInvalidParam
	}
	item := &rtypes.DepositScriptItem{}
	if err := readDB(r.GetStateDB(), formatDepositScriptKey(userID), item); err != nil {
		if !errors.Is(err, types.ErrNotFound) {
			elog.Error("Query_GetDepositAddress get registration", "userID", userID, "err", err)
		}
		return nil, err
	}
	return item, nil
}

// Query_GetDepositAddressByGeneration returns the registration of a user for a specific
// generation. It reads the archived per-generation record when the head item has already
// moved to a newer generation; missing registrations return types.ErrNotFound.
func (r *rgbx) Query_GetDepositAddressByGeneration(req *rtypes.ReqDepositAddressGeneration) (*rtypes.DepositScriptItem, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, types.ErrInvalidParam
	}
	item := &rtypes.DepositScriptItem{}
	if err := readDB(r.GetStateDB(), formatDepositScriptKey(userID), item); err == nil {
		if item.GetGeneration() == req.GetGeneration() {
			return item, nil
		}
	} else if !errors.Is(err, types.ErrNotFound) {
		elog.Error("Query_GetDepositAddressByGeneration read head", "userID", userID, "err", err)
		return nil, err
	}
	archived := &rtypes.DepositScriptItem{}
	if err := readDB(r.GetStateDB(), formatDepositScriptGenerationKey(req.GetGeneration(), userID), archived); err != nil {
		if !errors.Is(err, types.ErrNotFound) {
			elog.Error("Query_GetDepositAddressByGeneration read generation", "userID", userID,
				"generation", req.GetGeneration(), "err", err)
		}
		return nil, err
	}
	return archived, nil
}

// Query_ListDepositRegistrations lists registrations in a height range. StartIndex skips
// registrations whose block transaction index is lower at StartHeight. EndHeight = 0
// means "up to the current height". StateDB has no List, so at most
// maxDepositScriptHeightScan heights are walked per call; callers page by advancing
// StartHeight. The storage layout and paging rules mirror Query_ListAbandonRequests.
func (r *rgbx) Query_ListDepositRegistrations(req *rtypes.ReqListPendingTx) (*rtypes.DepositScriptList, error) {
	if req.GetCount() <= 0 || req.GetCount() > maxListCount {
		return nil, types.ErrInvalidParam
	}
	start := req.GetStartHeight()
	if start < 0 {
		return nil, types.ErrInvalidParam
	}
	end := req.GetEndHeight()
	if end > 0 && end < start {
		return nil, types.ErrInvalidParam
	}
	if end <= 0 {
		end = r.GetHeight()
		if end < start {
			end = start + maxDepositScriptHeightScan - 1
		}
	}
	if end-start+1 > maxDepositScriptHeightScan {
		end = start + maxDepositScriptHeightScan - 1
	}
	reply := &rtypes.DepositScriptList{}
	for height := start; height <= end; height++ {
		count, err := r.depositScriptHeightCount(height)
		if err != nil {
			return nil, err
		}
		for sequence := int64(0); sequence < count; sequence++ {
			item := &rtypes.DepositScriptItem{}
			if err = readDB(r.GetStateDB(), formatDepositScriptIndexKey(height, sequence), item); err != nil {
				elog.Error("Query_ListDepositRegistrations read item", "height", height,
					"sequence", sequence, "err", err)
				return nil, err
			}
			if height == start && int64(item.GetIndex()) < req.GetStartIndex() {
				continue
			}
			reply.Items = append(reply.Items, item)
			if int32(len(reply.Items)) >= req.GetCount() {
				return reply, nil
			}
		}
	}
	return reply, nil
}
