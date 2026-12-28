package executor

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * 用户合约存取kv数据时，key值前缀需要满足一定规范
 * 即key = keyPrefix + userKey
 * 需要字段前缀查询时，使用’-‘作为分割符号
 */

const (
	//KeyPrefixStateDB state db key必须前缀
	KeyPrefixStateDB = "mavl-rgbx-"
	//KeyPrefixLocalDB local db的key必须前缀
	KeyPrefixLocalDB = "LODB-rgbx-"

	dkgConfirmationsKeyPrefix = KeyPrefixStateDB + "dkg-confirmations-"
	// btcNetNameKeyPrefix pins the BTC network name (derived from the first CommitDKG
	// address HRP) in rgbx consensus state.
	btcNetNameKeyPrefix = KeyPrefixStateDB + "btc-netname"
	// depositUsedTxIDKeyPrefix 充值已消费集合前缀（E1 修复）：key = 前缀 + sha256(coin identity)。
	// 值为定长 32 字节摘要，原始身份字段（txid / depositAddress / amount）经长度前缀编码后入哈希。
	depositUsedTxIDKeyPrefix = KeyPrefixStateDB + "deposited-txid-"
	// withdrawFinalKeyPrefix indexes the terminal state of a withdrawal burn (S3).
	// key = prefix + sha256(burnTxHash), value = withdrawFinalSettled or withdrawFinalReleased.
	//
	// One key for both outcomes is deliberate: settlement (Confirm) and refund (Unlock) are
	// mutually exclusive terminal states for the same burn. Whichever writes first wins, and
	// the other path is rejected on read, so a burn can never be both paid out and refunded.
	withdrawFinalKeyPrefix = KeyPrefixStateDB + "withdraw-final-"
	// confirmUsedKeyPrefix Confirm 结算（mint / transfer 两类 utxo 花费确认）已消费集合前缀（E14）。
	confirmUsedKeyPrefix = KeyPrefixStateDB + "confirm-used-"
	// txStateKeyPrefix 待确认交易的共识状态记录前缀（按被确认交易的 chain33 哈希索引）。
	// key = 前缀 + txHash，value = types.Encode(rgbxTxState)。payload 与确认所需的 pending
	// 绑定字段合并为单条记录：StateDB 没有删除语义（写 nil 在 kvmvccmavl 下不生效），所以
	// 终态不再靠删除记录表达，而是由 formatConfirmUsedKey / formatWithdrawFinalKey 表达。
	// LocalDB 的 pendtx 记录保留作查询/诊断用。
	txStateKeyPrefix = KeyPrefixStateDB + "txstate-"
	// withdrawConsignmentKeyPrefix indexes the RGB20 consignment hash registered by a withdrawal
	// Confirm (RGB20 payouts only). key = prefix + sha256(burnTxHash), value = the 32-byte sha256
	// of the consignment bytes the bridge delivered. Same fixed-length shape as
	// formatWithdrawFinalKey so the burn identity is stable across reorgs.
	withdrawConsignmentKeyPrefix = KeyPrefixStateDB + "withdraw-consignment-"
	// operationRecordKeyPrefix 全局操作台账的单条**不可变**记录前缀（S2）：
	// key = 前缀 + 32 字节 operationId，value = types.Encode(operationRecord)。
	operationRecordKeyPrefix = KeyPrefixStateDB + "oprec-"
	// operationIndexKeyPrefix 每 symbol 每类操作的下标前缀（S2）：
	// key = 前缀 + symbol + "-" + kindTag + "-" + 20 位十进制下标，value = operationId。
	// 为什么需要它：执行期 stateDB 只有 Get/Set（没有 List），枚举某个 symbol 的操作必须靠
	// "按已知下标逐个 Get"，所以下标要显式落盘（数量记在供应量记录里）。
	operationIndexKeyPrefix = KeyPrefixStateDB + "opidx-"
)

// 操作台账下标里的类别标记（'m' = 铸造 / 'b' = 销毁）。用字符而不是二进制是为了
// 运维直接用键前缀肉眼分辨（键本身不参与哈希，无编码歧义问题）。
const (
	operationIndexTagMint = 'm'
	operationIndexTagBurn = 'b'
)

// formatDkgConfirmationsKey 按 (symbol, dkgAddress) 索引确认集合（BL-2）。
// 旧实现仅按地址索引：BTC 与 RGB20 复用同一 TSS 地址时互相污染，导致 RGB20 CrossChainInfo 建不出或取错 pubkey。
func formatDkgConfirmationsKey(symbol, dkgAddress string) []byte {
	return []byte(dkgConfirmationsKeyPrefix + formatSymbol(symbol) + "-" + dkgAddress)
}

// dkgConfirmations is the persisted confirmation record for one (symbol, dkgAddress).
// The first guardian's commit snaps (pubkey, pkScript, assetKind, precision, anchor
// generation); every later commit must match that snapshot and the CrossChainInfo is built
// from it, so the last submitter cannot decide the asset class or base generation (which gate
// deposit/withdraw validation and generation selection).
type dkgConfirmations struct {
	Addrs []string `json:"addrs"`
	// Guardians snapshots the guardian node group at the first CommitDKG. Completion requires
	// every snapshotted guardian to commit, so guardian join/quit during a DKG cannot move the
	// threshold or prematurely complete the record with a different member set.
	Guardians []string `json:"guardians,omitempty"`
	Pubkey    []byte   `json:"pubkey,omitempty"`
	PkScript  []byte   `json:"pkScript,omitempty"`
	AssetKind uint32   `json:"assetKind"`
	Precision uint32   `json:"precision"`
	// Generation is the anchor generation derived from the BTC record at the first commit.
	// New symbols start at the latest recorded BTC generation instead of replaying rotations.
	Generation uint64 `json:"generation,omitempty"`
	// AnchorActivationHeight is the anchor generation's activation height at the first commit
	// (zero for BTC/no anchor). The symbol's activation height is max(anchor, completion height).
	AnchorActivationHeight int64 `json:"anchorActivationHeight,omitempty"`
}

func formatCrossChainInfoKey(symbol string) []byte {
	return rtypes.FormatCrossChainInfoKey(symbol)
}

// formatDepositUsedTxIDKey 以解析后 btc 交易的 (txid, depositAddress, amount) 作为充值唯一标识。
//
// 同一笔 BTC 交易可以同时付给多个用户的 P2WSH 充值脚本（validateDepositTxContentWithGeneration
// 按 destination 汇总金额），同一用户也可能同时持有旧代与新代两个脚本（换代过渡窗口内），
// 因此去重键必须带上收款地址与本次认领金额：只用整笔 txid 会让第二个用户的合法认领被无谓拒绝，
// 只带地址会让同一交易付给该用户两代脚本的两笔充值互相冲突。金额是认领身份的一部分——每个
// (脚本, 交易) 只有一个合法认领金额（该脚本输出之和），两代脚本若金额相同则选代阶段按
// ErrDepositGenerationAmbiguous 拒绝，金额不同则由本键区分。txid 仍是交易的规范身份（不随
// TxData 编码变化）。
func formatDepositUsedTxIDKey(txID []byte, depositAddr string, amount int64) []byte {
	// Length-prefixed field encoding keeps the three identity fields unambiguous
	// (no concatenation collisions between a txid/address/amount split). The result is
	// a fixed-length key (32-byte sha256), so key length cannot leak or grow with input.
	h := sha256.New()
	h.Write([]byte("rgbx:deposit-used:v1:"))
	writeLenPrefixedField := func(data []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
	}
	writeLenPrefixedField(txID)
	writeLenPrefixedField([]byte(depositAddr))
	var amountBuf [8]byte
	binary.BigEndian.PutUint64(amountBuf[:], uint64(amount))
	writeLenPrefixedField(amountBuf[:])
	return append([]byte(depositUsedTxIDKeyPrefix), h.Sum(nil)...)
}

// readDkgConfirmations reads the JSON-encoded DKG confirmation record for one (symbol, dkgAddress).
func readDkgConfirmations(kdb db.KV, key []byte, out *dkgConfirmations) error {
	val, err := kdb.Get(key)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(val, out); err != nil {
		return err
	}
	return nil
}

// Terminal state values stored under formatWithdrawFinalKey.
var (
	// withdrawFinalSettled the burn was paid out through Confirm (tokens burned).
	withdrawFinalSettled = []byte("settled")
	// withdrawFinalReleased the burn was cancelled through Unlock (locked amount refunded).
	withdrawFinalReleased = []byte("released")
)

// formatWithdrawFinalKey indexes the terminal state of a withdrawal burn (S3).
// The identity is the burn's chain33 transaction hash (the same id used by the payload key),
// which is stable on chain, survives reorgs, and is what ConfirmTx is bound to.
// It is a fixed-length key: hash first, then concatenate (same shape as the old used-key).
func formatWithdrawFinalKey(burnTxHash []byte) []byte {
	hash := sha256.Sum256(burnTxHash)
	return append([]byte(withdrawFinalKeyPrefix), hash[:]...)
}

// formatConfirmUsedKey 按**被确认交易**（mint / transfer 的那笔 chain33 交易）哈希索引已结算的
// Confirm（E14）。与提现侧 formatWithdrawFinalKey、充值侧 formatDepositUsedTxIDKey 对称：
// 三条资金流各自的"已消费"集合都落在共识状态（stateDB），而不是节点私有的 LocalDB。
//
// 为什么键取 confirm.GetTxHash()（被确认交易）而不是 SpendingTx 的 btc txid：
//   - 去重单位就是"待确认的那笔 chain33 交易"：它既是 localdb pendingTx 记录的主体、也是
//     checkConfirm 用 (TxBlockHeight, TxIndex) 定位并与 TxHash 逐字比对的对象，加载 payload
//     用的还是同一个 key（formatTxStateKey(confirm.GetTxHash())）。stateDB 键取同一身份 ⇒
//     与它替换掉的那条非共识守卫（ExecLocal_Confirm 写的 localdb pendingTx.Confirmed）粒度完全一致，
//     只是从"各节点私有"换成"全网共识"。
//   - 反过来，**一笔 BTC 花费可以合法地同时结算多笔 chain33 交易**：一个 BTC 交易允许多个输入
//     各花费一个 rgbx utxo，并带多个 OP_RETURN 承诺（每个指向不同的 chain33 交易），checkConfirm
//     是按 (TxBlockHeight, TxIndex) + 输入下标逐笔校验的，Exec_Confirm 的 mint 与 transfer 分支
//     也共用同一份 UtxoProof/SpendingTx（见 exec.go）。若按 btc txid 建键，这类合法的批量结算
//     （一笔 BTC 交易里同时确认一笔 mint 与一笔 transfer，或多笔 transfer）会被第二笔起的守卫误拒，
//     且守卫粒度比它要替代的那条更粗 —— 故不取 btc txid（A2 用 btc txid 是另一回事：那是归属
//     utxo id 的口径，不是去重键的口径）。
//   - 口径安全性：confirm.GetTxHash() 是链上直接给出的 chain33 交易哈希字节，不经过"从可解析字节
//     重新推导身份"这一步，故不存在 E1/A2 那类"同一身份的另一份编码"问题（chain33 交易哈希没有
//     第二种编码）。定长化与 formatWithdrawFinalKey 一致：先 sha256 再拼接。
func formatConfirmUsedKey(confirmTxHash []byte) []byte {
	hash := sha256.Sum256(confirmTxHash)
	return append([]byte(confirmUsedKeyPrefix), hash[:]...)
}

// formatWithdrawConsignmentKey 按提现 burn 交易哈希索引该笔 RGB20 提现交付的 consignment 哈希。
// 与 formatWithdrawFinalKey 同一身份（burn 的 chain33 交易哈希）与同一形状（先 sha256 再拼接）：
// 两个键回答的是同一笔 burn 的两个问题——"结算了吗"与"交付的是哪份 consignment"。
func formatWithdrawConsignmentKey(burnTxHash []byte) []byte {
	hash := sha256.Sum256(burnTxHash)
	return append([]byte(withdrawConsignmentKeyPrefix), hash[:]...)
}

// formatSymbol 归一化 symbol：symbol 是资产的唯一身份（asset key / account key / CrossChainInfo key），
// 大小写不敏感（"btc" 与 "BTC" 必须落到同一个 key），故统一取大写。
//
// 注意 strings.ToUpper 并非单射：非 ASCII 字符会与 ASCII 字母归一化到同一结果
// （如 "xſ"（U+017F）与 "xs" 都得到 "XS"），使两个不同的 symbol 撞同一个 key —— 可被用来
// 抢注/别名化另一个 symbol（A6）。因此所有进入共识状态的 symbol 必须先通过
// isValidSymbolCharset 校验，ToUpper 在该字符集上是单射。
func formatSymbol(symbol string) string {
	return strings.ToUpper(symbol)
}

// crossChainAssetPrefix returns the mapping prefix used to derive a cross-chain asset's
// transfer symbol ("BTC" -> "XBTC"). The authoritative value is the node config; the "X"
// fallback only applies before initCfg has run (unit tests build the executor directly).
func crossChainAssetPrefix() string {
	if prefix := strings.TrimSpace(rgbxCfg.CrossChainAssetPrefix); prefix != "" {
		return formatSymbol(prefix)
	}
	return "X"
}

// symbolSpellings returns the record keys to try for an asset symbol, exact spelling first.
//
// A cross-chain asset has two spellings: the ORIGINAL symbol used for queries, actions and
// governance records (BTC, RGB20_USDT), and the mapped symbol used for balances and transfers
// (XBTC, XRGB20_USDT). Reads accept either. The exact spelling is tried first so that, if both
// spellings exist as distinct records, an explicit query never gets silently redirected to the
// other record. The empty symbol is returned as-is: it addresses the bridge's global config.
func symbolSpellings(symbol string) []string {
	normalized := formatSymbol(strings.TrimSpace(symbol))
	if normalized == "" {
		return []string{""}
	}
	prefix := crossChainAssetPrefix()
	if strings.HasPrefix(normalized, prefix) {
		if original := strings.TrimPrefix(normalized, prefix); original != "" {
			return []string{normalized, original}
		}
		return []string{normalized}
	}
	return []string{normalized, prefix + normalized}
}

// readSymbolRecord reads the first record found for any spelling of symbol (exact first) and
// returns the spelling that matched. A missing record is types.ErrNotFound.
func readSymbolRecord(kdb db.KV, keyFor func(string) []byte, symbol string) (string, []byte, error) {
	if kdb == nil {
		return "", nil, types.ErrNotFound
	}
	for _, spelling := range symbolSpellings(symbol) {
		value, err := kdb.Get(keyFor(spelling))
		if err == nil {
			return spelling, value, nil
		}
		if !errors.Is(err, types.ErrNotFound) {
			return "", nil, err
		}
	}
	return "", nil, types.ErrNotFound
}

// formatOperationRecordKey 按 32 字节全局 operationId 索引单条台账记录（S2）。
// 记录不可变：键由 operationId 派生、值是操作本身的事实，**没有任何更新路径**
// （唯一的写入口 newOperationRecordKV 会拒绝已存在的键，见 executor/operation.go）。
func formatOperationRecordKey(operationID []byte) []byte {
	return append([]byte(operationRecordKeyPrefix), operationID...)
}

// formatOperationSupplyKey 按 symbol 索引铸造/销毁累计计数（S2）。
//
// 调用方必须传**归一化后的跨链账户符号**（executor 里的 ensureCrossChainSymbol 结果，如 "XBTC"）：
// 写入侧用账户符号（台账与账户口径一致），查询侧也必须先做同一归一化，否则会读到空计数。
// 本函数只做机械大小写归一（不做前缀补全），避免键的形态依赖节点配置。
func formatOperationSupplyKey(symbol string) []byte {
	return rtypes.FormatOperationSupplyKey(symbol)
}

// formatOperationIndexKey 按 (symbol, kind, index) 索引 operationId（S2），
// 供"枚举某 symbol 的某类操作"用（执行期 stateDB 无 List，只能按下标逐个 Get）。
// 下标补零到定宽十进制：即使将来换成前缀扫描，字典序也等于数值序。
func formatOperationIndexKey(symbol string, kind int32, index int64) []byte {
	return []byte(fmt.Sprintf("%s%s-%c-%020d", operationIndexKeyPrefix, formatSymbol(symbol),
		operationIndexTag(kind), index))
}

// operationIndexTag 操作类别 → 下标键里的标记字符。
func operationIndexTag(kind int32) byte {
	if kind == rtypes.OperationKindBurn {
		return operationIndexTagBurn
	}
	return operationIndexTagMint
}

// operationNetwork 由 symbol 确定性导出"网络/资产域"标识（不读节点本地配置：
// 网络名在 E5 里正是"本地配置影响共识判定"的反例，台账记录必须是各节点一致的结果）。
// 口径 = 去掉跨链前缀后的基础资产符号（"XBTC"→"BTC"、"XRGB20_USDT"→"RGB20_USDT"）。
func operationNetwork(symbol string) string {
	normalized := formatSymbol(symbol)
	network := strings.TrimPrefix(normalized, rgbxCfg.CrossChainAssetPrefix)
	if network == "" {
		return normalized
	}
	return network
}

// isValidSymbolCharset 校验 symbol 只含 ASCII 字母、数字与下划线（A6）。
// 该字符集是 ToUpper 单射的充分条件（每个字符只映射到自身或对应的大写 ASCII 字母，
// 且不同字符不会映射到同一结果），可排除 "ſ"→"S"、"ı"→"I"、全角/带音调字符等别名化输入。
// 下划线是既有合法 symbol 的一部分（rtypes.RGB20USDTSymbol = "RGB20_USDT"），故保留。
func isValidSymbolCharset(symbol string) bool {
	return rtypes.IsValidSymbolCharset(symbol)
}

func isCrossChainSymbol(symbol string) bool {
	return strings.HasPrefix(formatSymbol(symbol), rgbxCfg.CrossChainAssetPrefix)
}

func ensureCrossChainSymbol(symbol string) string {
	if isCrossChainSymbol(symbol) {
		return symbol
	}
	return formatCrossChainSymbol(symbol)
}

func formatCrossChainSymbol(symbol string) string {
	return rgbxCfg.CrossChainAssetPrefix + formatSymbol(symbol)
}

func formatAssetKey(symbol string) []byte {
	return append([]byte(KeyPrefixStateDB+"asset-"), formatSymbol(symbol)...)
}

const pendingTxKeyPrefix = KeyPrefixLocalDB + "pendtx-"
const pendingTxByFromPrefix = KeyPrefixLocalDB + "pendbyfrom-"

// pendingTxByHashPrefix indexes a pending record by its chain33 transaction hash, so a query
// that only has the hash (get-withdraw-status) does not have to scan every pending record.
// The value is a txBlockIndex pointing at the record stored under pendingTxKeyPrefix.
// Records written before this index existed have no entry; callers treat that as "unknown".
const pendingTxByHashPrefix = KeyPrefixLocalDB + "pendhash-"

func formatPendingTxKey(height, txIndex int64) []byte {

	return []byte(pendingTxKeyPrefix + dapp.HeightIndexStr(height, txIndex))
}

func formatPendingTxHashKey(txHash []byte) []byte {
	return append([]byte(pendingTxByHashPrefix), txHash...)
}

func formatPendingTxFromKey(fromAddr string) []byte {
	return append([]byte(pendingTxByFromPrefix), address.FormatAddrKey(fromAddr)...)
}

// ErrTxStatePayloadEmpty the consensus tx-state record exists but carries no action payload.
var ErrTxStatePayloadEmpty = errors.New("tx state payload empty")

// formatTxStateKey 按被确认交易的 chain33 交易哈希索引共识状态里的单条交易记录。
func formatTxStateKey(txHash []byte) []byte {
	return append([]byte(txStateKeyPrefix), txHash...)
}

// makeTxStateKV 构造一笔待确认交易在共识状态里的单条记录（pending 绑定字段 + payload）。
func makeTxStateKV(txHash []byte, pending *rtypes.PendingTx, payload types.Message) *types.KeyValue {
	return &types.KeyValue{
		Key: formatTxStateKey(txHash),
		Value: types.Encode(&rtypes.RgbxTxState{
			Pending: pending,
			Payload: types.Encode(payload),
		}),
	}
}

// readTxState 读出一笔待确认交易在共识状态里的单条记录。
func readTxState(kdb db.KV, txHash []byte, out *rtypes.RgbxTxState) error {
	return readDB(kdb, formatTxStateKey(txHash), out)
}

// readTxPayload 解码单条交易记录里保存的 action payload。
func readTxPayload(kdb db.KV, txHash []byte, out types.Message) error {
	state := &rtypes.RgbxTxState{}
	if err := readTxState(kdb, txHash, state); err != nil {
		return err
	}
	if len(state.GetPayload()) == 0 {
		return ErrTxStatePayloadEmpty
	}
	return types.Decode(state.GetPayload(), out)
}

const confirmedHeightKey = KeyPrefixLocalDB + "confirmed-height"

func readDB(kdb db.KV, key []byte, result types.Message) error {

	val, err := kdb.Get(key)
	if err != nil {
		return err
	}
	return types.Decode(val, result)
}
