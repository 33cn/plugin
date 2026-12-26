package types

import (
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

/*
 * P2WSH 充值地址派生规格 v1 的**冻结测试向量**（E16：把 C 波的前提做成可复现工件）。
 *
 * 向量文件 testdata/p2wsh_deposit_vectors.json 是三方（Go 桥 / Go 合约 / Rust 侧车）
 * 共用的同一组数据：谁改了派生实现，这里的重算比对就会变红；Rust 侧应当读同一个文件
 * 跑一遍同样的断言。向量值本身已用**独立实现**复核过（Python hashlib 的 sha256 +
 * 手写 BIP173 bech32 编码，见下 TestP2WSHDepositVectors_primaryLiterals 的注释）。
 *
 * 覆盖：
 *   - (userID, tssPub) → witnessScript → program → pkScript → 各网络地址 全链路重算；
 *   - 主向量另有 Go 字面量硬编码（防止"改坏实现后顺手重生成 JSON"）；
 *   - 地址形态复核：能解回同一个 program、是 witness v0、hrp 与网络一致；
 *   - 边界/拒绝：userID 空或超长、tssPub 非压缩/非 33 字节。
 */

//go:embed testdata/p2wsh_deposit_vectors.json
var p2wshDepositVectorsJSON []byte

type p2wshVector struct {
	Name          string            `json:"name"`
	Note          string            `json:"note"`
	UserID        string            `json:"userID"`
	TssPubKey     string            `json:"tssPubKey"`
	TssPrivKey    string            `json:"tssPrivKey"`
	WitnessScript string            `json:"witnessScript"`
	Program       string            `json:"programSHA256"`
	PkScript      string            `json:"pkScript"`
	Addresses     map[string]string `json:"addresses"`
	WitnessLen    int               `json:"witnessScriptLen"`
}

type p2wshVectorDoc struct {
	Spec    string        `json:"spec"`
	Vectors []p2wshVector `json:"vectors"`
}

// depositVectorParams 各网络的 BTC 参数（与 lighttypes.GetBtcChainParams 同源）。
func depositVectorParams() map[string]*chaincfg.Params {
	return map[string]*chaincfg.Params{
		"mainnet":  &chaincfg.MainNetParams,
		"testnet3": &chaincfg.TestNet3Params,
		"regtest":  &chaincfg.RegressionNetParams,
		"signet":   &chaincfg.SigNetParams,
		"simnet":   &chaincfg.SimNetParams,
	}
}

func loadDepositVectors(t *testing.T) p2wshVectorDoc {
	t.Helper()
	var doc p2wshVectorDoc
	require.NoError(t, json.Unmarshal(p2wshDepositVectorsJSON, &doc))
	require.Equal(t, P2WSHDepositSpecV1, doc.Spec)
	return doc
}

// TestP2WSHDepositVectors 逐向量重算派生结果，与冻结值逐字节比对。
func TestP2WSHDepositVectors(t *testing.T) {
	doc := loadDepositVectors(t)
	require.Equal(t, []string{
		"v1-chain33-address",
		"v2-second-chain33-address",
		"v3-userID-max-len-75",
		"v4-userID-len-1-value-5",
	}, vectorNames(doc), "向量集变化必须是有意为之（三方共用，删/加向量要同步 Rust 侧）")

	params := depositVectorParams()
	for _, v := range doc.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			pub, err := hex.DecodeString(v.TssPubKey)
			require.NoError(t, err)

			witnessScript, err := DeriveDepositWitnessScript(v.UserID, pub)
			require.NoError(t, err)
			require.Equal(t, v.WitnessScript, hex.EncodeToString(witnessScript), "witnessScript 必须逐字节一致")
			require.Equal(t, v.WitnessLen, len(witnessScript))
			// 规格 §1.2 的结构断言：push(userID) || OP_DROP || push(tssPub) || OP_CHECKSIG
			require.Equal(t, byte(len(v.UserID)), witnessScript[0], "userID 必须是最小 push 前缀")
			require.Equal(t, byte(0x75), witnessScript[len(v.UserID)+1], "OP_DROP")
			require.Equal(t, byte(len(pub)), witnessScript[len(v.UserID)+2], "tssPub 必须是最小 push 前缀")
			require.Equal(t, byte(0xac), witnessScript[len(witnessScript)-1], "OP_CHECKSIG")

			pkScript, err := DeriveDepositPkScript(v.UserID, pub)
			require.NoError(t, err)
			require.Equal(t, v.PkScript, hex.EncodeToString(pkScript))
			require.Equal(t, "0020"+v.Program, v.PkScript, "pkScript = OP_0 || push32(sha256(witnessScript))")
			require.Len(t, pkScript, 34)

			for net, expectAddr := range v.Addresses {
				p, ok := params[net]
				require.True(t, ok, "未知网络 %s", net)
				addr, err := DeriveDepositAddress(v.UserID, pub, p)
				require.NoError(t, err)
				require.Equal(t, expectAddr, addr, "网络 %s 的地址必须一致", net)
				require.True(t, strings.HasPrefix(addr, p.Bech32HRPSegwit+"1"), "hrp 必须与网络一致")

				// 地址形态复核：解回来必须是同一个 program、witness v0。
				decoded, err := btcutil.DecodeAddress(addr, p)
				require.NoError(t, err)
				back, err := txscript.PayToAddrScript(decoded)
				require.NoError(t, err)
				require.Equal(t, pkScript, back, "地址必须解回同一个 P2WSH program")
			}

			require.True(t, IsDepositPkScript(pkScript, v.UserID, pub))
			require.False(t, IsDepositPkScript(pkScript, v.UserID+"x", pub), "userID 变一字节即不匹配")
		})
	}
}

// TestP2WSHDepositVectors_primaryLiterals 主向量的**字面量**硬编码。
//
// 这些值不是从实现里生成的，而是用独立实现逐项复核过：
//   - witnessScript 的字节按规格手工展开（0x22 + "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u" 的
//     ASCII + 0x75 + 0x21 + 生成元压缩公钥 + 0xac）；
//   - programSHA256 由 python3 hashlib.sha256(witnessScript) 独立算出；
//   - 地址由一份从零手写的 BIP173 bech32（polymod/convertbits）独立编码算出，与 btcd 的输出一致。
//
// 有这组字面量，任何"改了实现再重生成 JSON"的改动都会在这里被拦住。
func TestP2WSHDepositVectors_primaryLiterals(t *testing.T) {
	const (
		userID        = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u"
		tssPubHex     = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" // privkey = 1
		witnessScript = "2231416d525963555266444778426869614a4176454764526b766b6f4d377a746e317575" +
			"210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac"
		program  = "78d9392c30b67443d288c548adde74e0eff45454048cf3e7cc2f82f43da70465"
		pkScript = "0020" + program
		// 各网络地址（bech32 v0；signet 与 testnet3 同为 tb 前缀）
		addrMainnet  = "bc1q0rvnjtpske6y855gc4y2mhn5urhlg4z5qjx08e7v97p0g0d8q3jsepkfqp"
		addrTestnet3 = "tb1q0rvnjtpske6y855gc4y2mhn5urhlg4z5qjx08e7v97p0g0d8q3jswfqx6w"
		addrRegtest  = "bcrt1q0rvnjtpske6y855gc4y2mhn5urhlg4z5qjx08e7v97p0g0d8q3jsrs2q05"
		addrSimnet   = "sb1q0rvnjtpske6y855gc4y2mhn5urhlg4z5qjx08e7v97p0g0d8q3jsfc2prt"
	)
	pub, err := hex.DecodeString(tssPubHex)
	require.NoError(t, err)

	ws, err := DeriveDepositWitnessScript(userID, pub)
	require.NoError(t, err)
	require.Equal(t, witnessScript, hex.EncodeToString(ws))
	require.Len(t, ws, 71, "34 字节地址 → 35 + 1 + 34 + 1 = 71 字节")

	pks, err := DeriveDepositPkScript(userID, pub)
	require.NoError(t, err)
	require.Equal(t, pkScript, hex.EncodeToString(pks))

	cases := []struct {
		net  string
		want string
	}{
		{"mainnet", addrMainnet},
		{"testnet3", addrTestnet3},
		{"regtest", addrRegtest},
		{"simnet", addrSimnet},
	}
	params := depositVectorParams()
	for _, c := range cases {
		addr, err := DeriveDepositAddress(userID, pub, params[c.net])
		require.NoError(t, err)
		require.Equal(t, c.want, addr, c.net)
	}
}

// TestAppendCanonicalPush_noSmallIntOpcode 单字节数据必须编码成 0x01 <val>，
// **不得**走 OP_1..OP_16 特例：Rust bitcoin::script::Builder::push_slice 是原样 push，
// 若 Go 侧用 txscript.ScriptBuilder.AddData，1 字节 userID 会得到不同脚本（进而不同地址）。
func TestAppendCanonicalPush_noSmallIntOpcode(t *testing.T) {
	for v := byte(1); v <= 16; v++ {
		got, err := appendCanonicalPush(nil, []byte{v})
		require.NoError(t, err)
		require.Equal(t, []byte{0x01, v}, got, "0x%02x 必须编码为 0x01 0x%02x", v, v)
	}
	empty, err := appendCanonicalPush(nil, nil)
	require.NoError(t, err)
	require.Equal(t, []byte{0x00}, empty)
	// 边界：75 字节用 OP_PUSHBYTES_75；76 字节规格未定义 → 拒绝
	max, err := appendCanonicalPush(nil, make([]byte, MaxDepositUserIDLen))
	require.NoError(t, err)
	require.Equal(t, byte(75), max[0])
	_, err = appendCanonicalPush(nil, make([]byte, MaxDepositUserIDLen+1))
	require.Equal(t, ErrInvalidDepositUserID, err)

	// v4 向量就是这个特例的固化（0x05 → 0x0105，而不是 0x55 = OP_5）
	doc := loadDepositVectors(t)
	for _, vt := range doc.Vectors {
		if vt.Name != "v4-userID-len-1-value-5" {
			continue
		}
		require.True(t, strings.HasPrefix(vt.WitnessScript, "010575"), "v4 必须固化 0x01 0x05 前缀")
		require.False(t, strings.HasPrefix(vt.WitnessScript, "5575"), "不得是 OP_5")
	}
}

// TestDeriveDeposit_rejectsInvalidInputs 输入边界的 fail-closed 断言。
func TestDeriveDeposit_rejectsInvalidInputs(t *testing.T) {
	pub, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	require.NoError(t, err)

	_, err = DeriveDepositWitnessScript("", pub)
	require.Equal(t, ErrInvalidDepositUserID, err)
	_, err = DeriveDepositWitnessScript(strings.Repeat("a", MaxDepositUserIDLen+1), pub)
	require.Equal(t, ErrInvalidDepositUserID, err)
	_, err = DeriveDepositPkScript("", pub)
	require.Equal(t, ErrInvalidDepositUserID, err)
	_, err = DeriveDepositAddress("addr", pub, nil)
	require.ErrorIs(t, err, ErrInvalidTssPubKey)

	// tssPub：非 33 字节 / 非法前缀一律拒绝
	_, err = DeriveDepositWitnessScript("addr", pub[:32])
	require.Equal(t, ErrInvalidTssPubKey, err)
	_, err = DeriveDepositWitnessScript("addr", append([]byte{0x04}, make([]byte, 32)...))
	require.Equal(t, ErrInvalidTssPubKey, err)

	// 关键反例：非压缩编码的**同一把钥**必须被拒（否则脚本/地址会随提交格式漂移）
	priv, _ := btcec.PrivKeyFromBytes([]byte{0x01})
	uncompressed := priv.PubKey().SerializeUncompressed()
	require.Len(t, uncompressed, 65)
	require.Equal(t, pub, priv.PubKey().SerializeCompressed())
	_, err = DeriveDepositWitnessScript("addr", uncompressed)
	require.Equal(t, ErrInvalidTssPubKey, err)

	_, err = ParseDepositTssPubKey(nil)
	require.Equal(t, ErrInvalidTssPubKey, err)
	_, err = ParseDepositTssPubKey(append([]byte{0x03}, make([]byte, 32)...))
	require.Equal(t, ErrInvalidTssPubKey, err)
	got, err := ParseDepositTssPubKey(pub)
	require.NoError(t, err)
	require.Equal(t, pub, got)
}

// TestIsDepositWitnessScriptShape 模板判定：<任意 push> OP_DROP push(tssPub) OP_CHECKSIG，
// 且必须恰好是这个形状（userID 未知也能认出来）。
func TestIsDepositWitnessScriptShape(t *testing.T) {
	pub, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	require.NoError(t, err)
	otherPub, err := hex.DecodeString("03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2")
	require.NoError(t, err)

	// 我们的派生结果必然符合模板（userID 换成任意串也符合 —— 这正是"认得出自己的脚本"）
	for _, userID := range []string{"addr", "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", strings.Repeat("m", 75), "\x05"} {
		ws, err := DeriveDepositWitnessScript(userID, pub)
		require.NoError(t, err)
		require.Truef(t, IsDepositWitnessScriptShape(ws, pub), "userID=%q 的脚本应符合模板", userID)
		// 换一把群公钥就不算（判断"是不是**本 symbol** 的充值脚本"）
		require.False(t, IsDepositWitnessScriptShape(ws, otherPub))
	}

	// 反例：多签脚本（交易所/多签钱包常见形态）不是我们的充值脚本
	multisig, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_2).AddData(pub).AddData(otherPub).
		AddOp(txscript.OP_2).AddOp(txscript.OP_CHECKMULTISIG).Script()
	require.NoError(t, err)
	require.False(t, IsDepositWitnessScriptShape(multisig, pub))

	// 反例：只在结尾像（前面没有 OP_DROP 的 CHECKSIG 脚本）
	noDrop, err := txscript.NewScriptBuilder().AddData(pub).AddOp(txscript.OP_CHECKSIG).Script()
	require.NoError(t, err)
	require.False(t, IsDepositWitnessScriptShape(noDrop, pub))

	// 反例：尾部多一个字节（不是同一模板 —— 程序侧同样会因为哈希不同而认不出）
	ws, err := DeriveDepositWitnessScript("addr", pub)
	require.NoError(t, err)
	require.False(t, IsDepositWitnessScriptShape(append(append([]byte{}, ws...), 0x00), pub))

	// 反例：tssPub 长度不对 / 空脚本
	require.False(t, IsDepositWitnessScriptShape(ws, pub[:32]))
	require.False(t, IsDepositWitnessScriptShape(nil, pub))
}

// TestDeriveRgbSeal_vectors 每用户 RGB seal 派生规格 v1 的**固定字面量**。
//
// 期望值由独立实现算出（Python hashlib.sha256 + 手工展开 push/OP_DROP/OP_CHECKSIG），
// 不是从本实现生成的：改坏实现后"顺手重生成期望值"会在这里被拦住。
func TestDeriveRgbSeal_vectors(t *testing.T) {
	const (
		userID    = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u"
		tssPubHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" // privkey = 1
		// push("rgb-seal:" + userID)：前缀 9 + 地址 34 = 43 字节（0x2b）。
		witnessScript = "2b7267622d7365616c3a31416d525963555266444778426869614a4176454764526b766b6f4d377a746e317575" +
			"210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac"
		program  = "48bdcf3399b18a71415998672e7d0034729b1dddd65c389f7f3f7483ac127a42"
		pkScript = "0020" + program
		// 同一 (userID, tssPub) 的 BTC 充值 program（冻结向量 v1）：域分隔后必须不同。
		btcPkScript = "002078d9392c30b67443d288c548adde74e0eff45454048cf3e7cc2f82f43da70465"
	)
	pub, err := hex.DecodeString(tssPubHex)
	require.NoError(t, err)

	ws, err := DeriveRgbSealWitnessScript(userID, pub)
	require.NoError(t, err)
	require.Equal(t, witnessScript, hex.EncodeToString(ws))
	require.Equal(t, byte(len(rgbSealDomainPrefix)+len(userID)), ws[0])

	pks, err := DeriveRgbSealPkScript(userID, pub)
	require.NoError(t, err)
	require.Equal(t, pkScript, hex.EncodeToString(pks))
	require.Len(t, pks, 34)

	btcPks, err := DeriveDepositPkScript(userID, pub)
	require.NoError(t, err)
	require.Equal(t, btcPkScript, hex.EncodeToString(btcPks))
	require.NotEqual(t, hex.EncodeToString(btcPks), hex.EncodeToString(pks),
		"RGB seal script must be domain-separated from the BTC deposit script")

	// Address is just the bech32 encoding of this program: decode it back and compare.
	addr, err := DeriveRgbSealAddress(userID, pub, &chaincfg.TestNet3Params)
	require.NoError(t, err)
	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.TestNet3Params)
	require.NoError(t, err)
	back, err := txscript.PayToAddrScript(decoded)
	require.NoError(t, err)
	require.Equal(t, pks, back)

	// 1-byte userID keeps the canonical push encoding (0x01 0x05, never OP_5).
	short := "\x05"
	ws, err = DeriveRgbSealWitnessScript(short, pub)
	require.NoError(t, err)
	require.Equal(t, "0a7267622d7365616c3a0575210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac",
		hex.EncodeToString(ws))
	pks, err = DeriveRgbSealPkScript(short, pub)
	require.NoError(t, err)
	require.Equal(t, "0020f14c15ff09957599e49cdde740e8f6300b84ef164af707dd098a06cc4cbb6dcd", hex.EncodeToString(pks))
}

// TestDeriveSharedSeal_vectors 共享 seal 脚本的冻结字面量（Rust 侧 wallet 测试用同一串）。
func TestDeriveSharedSeal_vectors(t *testing.T) {
	const (
		tssPubHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
		// push("rgb-seal-pool")（13 字节，0x0d）+ OP_DROP + push(tssPub) + OP_CHECKSIG。
		witnessScript = "0d7267622d7365616c2d706f6f6c75210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac"
	)
	pub, err := hex.DecodeString(tssPubHex)
	require.NoError(t, err)

	ws, err := DeriveSharedSealWitnessScript(pub)
	require.NoError(t, err)
	require.Equal(t, witnessScript, hex.EncodeToString(ws))

	pks, err := DeriveSharedSealPkScript(pub)
	require.NoError(t, err)
	require.Len(t, pks, 34)
	require.Equal(t, []byte{0x00, 0x20}, pks[:2])
	// A user's RGB seal script is a different program (the label differs), so a consolidation
	// output can never be mistaken for a user seal.
	userPks, err := DeriveRgbSealPkScript("1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", pub)
	require.NoError(t, err)
	require.NotEqual(t, hex.EncodeToString(userPks), hex.EncodeToString(pks))

	addr, err := DeriveSharedSealAddress(pub, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	decoded, err := btcutil.DecodeAddress(addr, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	back, err := txscript.PayToAddrScript(decoded)
	require.NoError(t, err)
	require.Equal(t, pks, back)

	_, err = DeriveSharedSealPkScript(pub[:32])
	require.Equal(t, ErrInvalidTssPubKey, err)
}

// TestDeriveRgbSeal_userIDLimit "rgb-seal:" 前缀计入最小 push 上限：userID 最多 66 字节。
func TestDeriveRgbSeal_userIDLimit(t *testing.T) {
	pub, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	require.NoError(t, err)

	require.Equal(t, 66, MaxRgbSealUserIDLen)
	ws, err := DeriveRgbSealWitnessScript(strings.Repeat("m", MaxRgbSealUserIDLen), pub)
	require.NoError(t, err)
	require.Equal(t, byte(MaxDepositUserIDLen), ws[0], "66 字节 userID 加前缀后正好 75 字节，仍是 OP_PUSHBYTES_75")

	_, err = DeriveRgbSealWitnessScript(strings.Repeat("m", MaxRgbSealUserIDLen+1), pub)
	require.Equal(t, ErrInvalidDepositUserID, err)
}

// TestDeriveUserIDLengthForPQAddresses pins the address-length seam for CIP-002:
//   - the v9 base58 PQ address is 38 bytes, at most 52 base58 characters, and fits both scripts;
//   - the optional bech32m form (HRP c33) is about 71 characters: still fits the BTC deposit
//     script (<=75) but exceeds the RGB seal's 66-byte userID cap.
//
// This is a derivation-bound test only; it does not construct or verify a real PQ address.
func TestDeriveUserIDLengthForPQAddresses(t *testing.T) {
	pub, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	require.NoError(t, err)

	// 38-byte address -> at most 52 base58 characters.
	pqBase58Addr := "5" + strings.Repeat("a", 51)
	require.Len(t, pqBase58Addr, 52)
	ws, err := DeriveDepositWitnessScript(pqBase58Addr, pub)
	require.NoError(t, err, "52-char PQ userID must fit the BTC deposit script")
	require.Equal(t, byte(len(pqBase58Addr)), ws[0])
	seal, err := DeriveRgbSealWitnessScript(pqBase58Addr, pub)
	require.NoError(t, err, "52-char PQ userID must fit the RGB seal script")
	require.Equal(t, byte(len(rgbSealDomainPrefix)+len(pqBase58Addr)), seal[0])

	// 38-byte data + HRP "c33" + separator + 6-char checksum = 71 characters.
	bech32mAddr := "c33" + strings.Repeat("q", 68)
	require.Len(t, bech32mAddr, 71)
	_, err = DeriveDepositWitnessScript(bech32mAddr, pub)
	require.NoError(t, err, "71 chars still fit the BTC deposit script's 75-byte push")
	_, err = DeriveRgbSealWitnessScript(bech32mAddr, pub)
	require.Equal(t, ErrInvalidDepositUserID, err, "71 chars exceed the RGB seal's 66-byte userID cap")
}

// TestDeriveRgbSeal_rejectsInvalidInputs RGB seal 派生的 fail-closed 输入边界。
func TestDeriveRgbSeal_rejectsInvalidInputs(t *testing.T) {
	pub, err := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	require.NoError(t, err)

	_, err = DeriveRgbSealWitnessScript("", pub)
	require.Equal(t, ErrInvalidDepositUserID, err)
	_, err = DeriveRgbSealPkScript("addr", pub[:32])
	require.Equal(t, ErrInvalidTssPubKey, err)
	_, err = DeriveRgbSealWitnessScript("addr", append([]byte{0x04}, make([]byte, 32)...))
	require.Equal(t, ErrInvalidTssPubKey, err)
	_, err = DeriveRgbSealAddress("addr", pub, nil)
	require.ErrorIs(t, err, ErrInvalidTssPubKey)

	priv, _ := btcec.PrivKeyFromBytes([]byte{0x01})
	_, err = DeriveRgbSealWitnessScript("addr", priv.PubKey().SerializeUncompressed())
	require.Equal(t, ErrInvalidTssPubKey, err)
}

func vectorNames(doc p2wshVectorDoc) []string {
	names := make([]string, 0, len(doc.Vectors))
	for _, v := range doc.Vectors {
		names = append(names, v.Name)
	}
	return names
}
