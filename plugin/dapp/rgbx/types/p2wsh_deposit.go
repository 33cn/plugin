package types

import (
	"bytes"
	"crypto/sha256"
	"errors"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
)

/*
 * P2WSH 每用户 BTC 充值地址 —— 派生规格 v1（冻结，字节级）
 *
 * 规格来源：C0 冻结草案 /Users/jiangpeng/.claude/plans/p2wsh-derivation-spec.md §1。
 * 本文件是该规格在 Go 侧的**唯一实现**：桥（lightclient/neutrino）与合约（rgbx/executor）
 * 都必须调用这里的函数，不允许各自再写一份 —— 三份实现（Go 桥 / Go 合约 / Rust 侧车）
 * 对同一组 (userID, tssPub) 必须得到逐字节相同的 witnessScript / program / 地址。
 * 冻结的测试向量见 testdata/p2wsh_deposit_vectors.json（由 p2wsh_deposit_test.go 校验）。
 *
 *	witnessScript := push(userID) || OP_DROP || push(tssPub) || OP_CHECKSIG
 *	                 ^^^^^^^^^^^   ^^^^^^^   ^^^^^^^^^^^^^   ^^^^^^^^^^^
 *	                 最小 push      0x75      最小 push        0xac
 *	program       := SHA256(witnessScript)      // 单次 sha256，32 字节（不是 hash160）
 *	pkScript      := OP_0 || push(program)      // witness v0，34 字节
 *	address       := bech32(BIP173, witver=0, hrp(网络) || program)
 *
 * 语义要点：
 *   - userID 是 chain33 充值地址串的**原始字节**（禁止 ToUpper/Trim/hex 解码/前缀剥离），
 *     它在脚本里只被 push 后立刻 OP_DROP，是**纯标签**：花费时 witness 栈只需
 *     [sig, witnessScript]，userID 不需要由花费方提供。它只影响 program，
 *     不影响花费条件（OP_CHECKSIG 只消费栈顶两项，DROP 后的残留不参与判定）。
 *   - 因此地址是 (chain33 地址, TSS 群公钥) 的确定性函数，**执行器侧无需 bech32、
 *     无需网络参数**即可重建（只比 program/pkScript，不比地址串）。
 *   - tssPub 一变（re-keygen），所有用户地址全废 —— 这是"上线后禁止 re-DKG、
 *     只许 refresh"硬约束的由来（见 docs/rgbx-bridge/01-系统设计.md）。
 */

const (
	// P2WSHDepositSpecV1 派生规格的版本标签（**只存在于链下**：脚本里不写版本字节，
	// 见 C0 §6⑥-A；版本信息由 registry / 查询返回值携带）。
	P2WSHDepositSpecV1 = "p2wsh-deposit-v1"

	// RgbSealScriptVersionV1 CrossChainInfo.rgbSealScriptVersion 的"本版派生"取值。
	// 0 = 未设置；1 = 本文件 DeriveRgbSealPkScript 的实现。链上只接受 0 与 1。
	RgbSealScriptVersionV1 uint32 = 1

	// BtcDepositScriptVersionV1 CrossChainInfo.btcDepositScriptVersion 的"本版派生"取值。
	// 0 = 未设置；1 = 本文件 DeriveDepositPkScript 的实现（p2wsh-deposit-v1）。BTC 类资产
	// 由 CommitDKG 写入；登记与充值路径对其它取值一律 fail-closed。
	BtcDepositScriptVersionV1 uint32 = 1

	// MaxDepositUserIDLen userID（chain33 地址串原始字节）的最大长度。
	// 上限 75 = 最小 push 编码（OP_PUSHBYTES_n，n ∈ [1,75]）的分界：
	// 超过 75 字节就必须用 OP_PUSHDATA1，规格未定义、拒绝。
	MaxDepositUserIDLen = 75

	// MaxRgbSealUserIDLen RGB seal 脚本里 push 的是 "rgb-seal:" + userID，整个数据
	// 必须仍落在最小 push 的上限内，因此 userID 的有效上限比 BTC 充值脚本少一个前缀长度。
	MaxRgbSealUserIDLen = MaxDepositUserIDLen - len(rgbSealDomainPrefix)

	// rgbSealDomainPrefix 把 RGB seal 脚本与 BTC 充值脚本做域分隔：同一 (userID, tssPub)
	// 两个脚本（进而两个地址）必然不同，避免 RGB invoice 的收款脚本被当成 BTC 充值脚本
	// 认领，反之亦然。
	rgbSealDomainPrefix = "rgb-seal:"

	// RgbSharedSealLabel 是**共享 seal 脚本**在冻结模板里 push 的固定标签。合并（consolidation）
	// 后的 seal 只落在这个脚本上：它不属于任何用户，因此扫集（只取 BTC 充值脚本 kind=0）与
	// 用户脚本的花费路径都不会碰它；它仍由 TSS 群钥控制，桥可以继续合并。
	//
	// 标签含 '-'，而 chain33 地址串（base58）不含 '-'，因此它不可能与任何 userID 派生的脚本重合。
	// 必须与 Rust 侧 `rgb_sidecar::wallet::SHARED_SEAL_LABEL` 逐字节一致。
	RgbSharedSealLabel = "rgb-seal-pool"

	// depositTssPubKeyLen 压缩 secp256k1 公钥长度。只接受压缩格式：
	// 非压缩（65 字节）会让脚本与地址随提交格式漂移，规格明确禁止。
	depositTssPubKeyLen = 33
)

var (
	// ErrInvalidDepositUserID userID 为空或超过最小 push 的长度上限。
	ErrInvalidDepositUserID = errors.New("invalid deposit user id")
	// ErrInvalidTssPubKey tssPub 不是 33 字节压缩 secp256k1 公钥。
	ErrInvalidTssPubKey = errors.New("invalid tss pubkey")
)

// ParseDepositTssPubKey 校验并规范化 TSS 群公钥：**只接受 33 字节压缩格式**。
//
// 契约（C0 §1.1）：进入脚本的必须是 btcec.ParsePubKey 后 SerializeCompressed() 的结果。
// 这里不接受 65 字节非压缩输入（不做"帮你压缩"的兼容）—— 同一条公钥的两种编码会产生
// 两个不同地址，谁负责规范化必须唯一，否则桥发的地址与执行器重建的地址会静默错开，
// 用户的 BTC 会打进无人认领的脚本。非压缩在 CommitDKG 阶段就被拒（ErrInvalidDkgAddress）。
func ParseDepositTssPubKey(pub []byte) ([]byte, error) {
	if len(pub) != depositTssPubKeyLen {
		return nil, ErrInvalidTssPubKey
	}
	parsed, err := btcec.ParsePubKey(pub)
	if err != nil {
		return nil, ErrInvalidTssPubKey
	}
	compressed := parsed.SerializeCompressed()
	if !bytes.Equal(compressed, pub) {
		return nil, ErrInvalidTssPubKey
	}
	return compressed, nil
}

// appendCanonicalPush 追加一个**最小 push 编码**的数据（规格 §1.2）。
//
// 为什么不用 txscript.NewScriptBuilder().AddData()：AddData 会把"长度为 1 且值 ≤ 16"的数据
// 编码成 OP_1..OP_16（见 btcd txscript/scriptbuilder.go 的 addData），而 Rust 侧
// bitcoin::script::Builder::push_slice 是原样 push。两者对 1 字节 userID 会给出**不同的
// witnessScript**（进而不同地址），而规格 §1.2 要求的就是"≤75 字节一律 OP_PUSHBYTES_n"。
// 所以这里按规格直接写长度前缀：0x00 即 OP_0（空 push），0x01..0x4b 即 OP_PUSHBYTES_1..75。
// 超过 75 字节需要 OP_PUSHDATA1 的形态规格未定义，直接拒绝，不做 PUSHDATA 分支。
func appendCanonicalPush(script, data []byte) ([]byte, error) {
	if len(data) > MaxDepositUserIDLen {
		return nil, ErrInvalidDepositUserID
	}
	script = append(script, byte(len(data)))
	return append(script, data...), nil
}

// DeriveDepositWitnessScript 按冻结规格构造 witnessScript（逐字节）。
//
// userID 必须是 chain33 充值地址串的原始字节（可审计：链上脚本可读可对账），
// 长度 ∈ [1, MaxDepositUserIDLen]；tssPub 必须是 33 字节压缩公钥。
//
// 该脚本同时是 P2WSH 的 scriptCode：BIP143 计算 sighash 必须传 witnessScript 本身，
// **不是** output program（见 p2wsh_deposit_spend_test.go 的可复现证明）。
func DeriveDepositWitnessScript(userID string, tssPub []byte) ([]byte, error) {
	if len(userID) == 0 || len(userID) > MaxDepositUserIDLen {
		return nil, ErrInvalidDepositUserID
	}
	pub, err := ParseDepositTssPubKey(tssPub)
	if err != nil {
		return nil, err
	}
	script, err := appendCanonicalPush(nil, []byte(userID))
	if err != nil {
		return nil, err
	}
	script = append(script, txscript.OP_DROP)
	if script, err = appendCanonicalPush(script, pub); err != nil {
		return nil, err
	}
	return append(script, txscript.OP_CHECKSIG), nil
}

// DeriveRgbSealWitnessScript 派生**每用户 RGB seal** 的 witnessScript（冻结规格 v1）。
//
//	witnessScript := push("rgb-seal:" || userID) || OP_DROP || push(tssPub) || OP_CHECKSIG
//
// 结构与 BTC 充值脚本完全相同，只有被 push 的标签多了 "rgb-seal:" 域前缀 —— 因此同一
// (userID, tssPub) 得到的 RGB program / 地址必然不同于 BTC 充值脚本。这是本仓对该派生的
// **唯一实现**：侧车 / 桥 / 执行器必须调用这里，不允许各写一份。
//
// userID 是 chain33 地址串的原始字节（禁止 ToUpper/Trim/hex 解码）。前缀计入 push 长度，
// 所以 userID 的有效上限是 MaxRgbSealUserIDLen（66），超过即 ErrInvalidDepositUserID。
func DeriveRgbSealWitnessScript(userID string, tssPub []byte) ([]byte, error) {
	if len(userID) == 0 || len(userID) > MaxDepositUserIDLen {
		return nil, ErrInvalidDepositUserID
	}
	pub, err := ParseDepositTssPubKey(tssPub)
	if err != nil {
		return nil, err
	}
	// The combined label is what gets pushed; appendCanonicalPush enforces the 75-byte push
	// limit, which is why userIDs longer than MaxRgbSealUserIDLen fail here.
	script, err := appendCanonicalPush(nil, []byte(rgbSealDomainPrefix+userID))
	if err != nil {
		return nil, err
	}
	script = append(script, txscript.OP_DROP)
	if script, err = appendCanonicalPush(script, pub); err != nil {
		return nil, err
	}
	return append(script, txscript.OP_CHECKSIG), nil
}

// DeriveRgbSealPkScript 派生 RGB seal 的 pkScript（= witness v0 program，34 字节）。
//
//	pkScript := OP_0 || push(SHA256(witnessScript))
//
// 与 BTC 充值脚本一样，执行器只比这个值（不需要 bech32 / 网络参数）。
func DeriveRgbSealPkScript(userID string, tssPub []byte) ([]byte, error) {
	witnessScript, err := DeriveRgbSealWitnessScript(userID, tssPub)
	if err != nil {
		return nil, err
	}
	return witnessScriptPkScript(witnessScript), nil
}

// DeriveRgbSealAddress 派生 RGB seal 在指定网络上的 bech32 地址。
//
// 只有发放地址 / 展示 / 测试向量需要它；执行器一律只比 pkScript。
func DeriveRgbSealAddress(userID string, tssPub []byte, params *chaincfg.Params) (string, error) {
	if params == nil {
		return "", ErrInvalidTssPubKey
	}
	witnessScript, err := DeriveRgbSealWitnessScript(userID, tssPub)
	if err != nil {
		return "", err
	}
	program := sha256.Sum256(witnessScript)
	addr, err := btcutil.NewAddressWitnessScriptHash(program[:], params)
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}

// DeriveSharedSealWitnessScript 派生**共享 seal 脚本**的 witnessScript（合并后的 seal 只落在这里）。
//
//	witnessScript := push("rgb-seal-pool") || OP_DROP || push(tssPub) || OP_CHECKSIG
//
// 与每用户脚本同一套冻结模板，只把 label 换成固定值。Rust 侧
// `rgb_sidecar::wallet::shared_seal_witness_script` 必须逐字节一致。
func DeriveSharedSealWitnessScript(tssPub []byte) ([]byte, error) {
	pub, err := ParseDepositTssPubKey(tssPub)
	if err != nil {
		return nil, err
	}
	script, err := appendCanonicalPush(nil, []byte(RgbSharedSealLabel))
	if err != nil {
		return nil, err
	}
	script = append(script, txscript.OP_DROP)
	if script, err = appendCanonicalPush(script, pub); err != nil {
		return nil, err
	}
	return append(script, txscript.OP_CHECKSIG), nil
}

// DeriveSharedSealPkScript 派生共享 seal 脚本的 pkScript（34 字节 v0 P2WSH program）。
func DeriveSharedSealPkScript(tssPub []byte) ([]byte, error) {
	witnessScript, err := DeriveSharedSealWitnessScript(tssPub)
	if err != nil {
		return nil, err
	}
	return witnessScriptPkScript(witnessScript), nil
}

// DeriveSharedSealAddress 派生共享 seal 脚本在指定网络上的 bech32 地址（展示/排障用）。
func DeriveSharedSealAddress(tssPub []byte, params *chaincfg.Params) (string, error) {
	if params == nil {
		return "", ErrInvalidTssPubKey
	}
	witnessScript, err := DeriveSharedSealWitnessScript(tssPub)
	if err != nil {
		return "", err
	}
	program := sha256.Sum256(witnessScript)
	addr, err := btcutil.NewAddressWitnessScriptHash(program[:], params)
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}

// witnessScriptPkScript 把 witnessScript 包装为 witness v0 program。
func witnessScriptPkScript(witnessScript []byte) []byte {
	program := sha256.Sum256(witnessScript)
	return append([]byte{txscript.OP_0, byte(len(program))}, program[:]...)
}

// DeriveDepositPkScript 派生用户充值地址的 pkScript（= witness v0 program）。
//
// pkScript := OP_0 || push(SHA256(witnessScript))，34 字节。
// 执行器只比这个值（不解析地址串、不需要网络参数），比"比地址串"少一层编解码歧义。
func DeriveDepositPkScript(userID string, tssPub []byte) ([]byte, error) {
	witnessScript, err := DeriveDepositWitnessScript(userID, tssPub)
	if err != nil {
		return nil, err
	}
	return witnessScriptPkScript(witnessScript), nil
}

// DeriveDepositAddress 派生用户在指定网络上的 bech32 充值地址。
//
// 只有**发放地址 / 展示**需要它（桥侧、测试向量）；执行器一律只比 pkScript。
// params 决定 hrp（bc / tb / bcrt / sb），与 lighttypes.GetBtcChainParams 同源。
func DeriveDepositAddress(userID string, tssPub []byte, params *chaincfg.Params) (string, error) {
	if params == nil {
		return "", ErrInvalidTssPubKey
	}
	witnessScript, err := DeriveDepositWitnessScript(userID, tssPub)
	if err != nil {
		return "", err
	}
	program := sha256.Sum256(witnessScript)
	addr, err := btcutil.NewAddressWitnessScriptHash(program[:], params)
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}

// IsDepositPkScript 判断某个输出脚本是否就是 (userID, tssPub) 对应的充值 program。
func IsDepositPkScript(pkScript []byte, userID string, tssPub []byte) bool {
	expect, err := DeriveDepositPkScript(userID, tssPub)
	if err != nil {
		return false
	}
	return bytes.Equal(pkScript, expect)
}

// IsDepositWitnessScriptShape 判断一段 **witnessScript** 是否符合本项目的充值脚本模板：
//
//	<任意数据 push> OP_DROP push(tssPub) OP_CHECKSIG     （tssPub = 传入的 33 字节压缩公钥）
//
// 用途（E15-a 的规范化描述）：答"这段脚本是不是我们自己的充值脚本（只是 userID 未知）"。
//
// **链上不可用**：链上只能拿到目标地址的输出脚本，对 native P2WSH 只有 34 字节的
// `OP_0 <sha256(witnessScript)>`，witnessScript 是它的原像、在花费之前不可见 ——
// 所以合约侧无法用本函数判"提现目标是不是充值脚本"（那边用的是可判定的等价形式：
// program 是否等于按 (发起人, tssPub) 重建出来的充值 program，见 executor 的 checkWithdraw）。
// 本函数的消费者在链下（桥 / 侧车）：它们在**手里有 witnessScript** 时判定归属，
// 例如扫集时判断某个待花费的 P2WSH 输入是不是用户充值脚本、或自检"自有付款没有落到
// 充值脚本上"（C2/C4）。
//
// **不要**用它做"禁用 native P2WSH 目标"的一刀切判定：交易所、多签钱包、闪电通道
// 大量使用 P2WSH/P2TR 地址，那样会把合法提现拒掉。只拒"我们自己的充值脚本"。
func IsDepositWitnessScriptShape(script, tssPub []byte) bool {
	if len(tssPub) != depositTssPubKeyLen {
		return false
	}
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	// 1) push(userID)：任意数据 push（含 OP_0 空 push），长度上限同规格
	if !tokenizer.Next() || tokenizer.Opcode() > txscript.OP_DATA_75 {
		return false
	}
	// 2) OP_DROP
	if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_DROP {
		return false
	}
	// 3) push(tssPub)：push 的数据必须逐字节等于该 symbol 的群公钥
	if !tokenizer.Next() || !bytes.Equal(tokenizer.Data(), tssPub) {
		return false
	}
	// 4) OP_CHECKSIG，且脚本到此为止（多一个字节都不算同一模板）
	if !tokenizer.Next() || tokenizer.Opcode() != txscript.OP_CHECKSIG {
		return false
	}
	return !tokenizer.Next() && tokenizer.Err() == nil
}
