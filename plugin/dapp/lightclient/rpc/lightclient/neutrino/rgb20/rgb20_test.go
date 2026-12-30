package rgb20

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// testDepositTxData 构造一笔最小但**规范编码**的 BTC 付款交易（无 witness、reader 恰好消费完）。
// nonce 用来区分不同的付款交易（不同 txid）。签名节点侧对 TxData 的规范性校验（A3）要求这种编码。
func testDepositTxData(t *testing.T, nonce uint32) []byte {
	t.Helper()
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{byte(nonce)}, Index: nonce}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(int64(1000+int(nonce)), []byte{0x51}))
	var buf bytes.Buffer
	require.NoError(t, tx.SerializeNoWitness(&buf))
	return buf.Bytes()
}

const testDepositBlockHash = "00000000000000000000000000000000000000000000000000000000000000aa"

// testDepositProof 构造与 testDepositTxData 一致的完整 SPV 证明字段（高度/区块哈希/索引）。
func testDepositProof(t *testing.T, nonce uint32) *rtypes.BtcTxProof {
	t.Helper()
	return &rtypes.BtcTxProof{
		TxData:      testDepositTxData(t, nonce),
		BlockHash:   testDepositBlockHash,
		BlockHeight: 100,
		TxIndex:     0,
	}
}

// depositTxidForTest 返回 testDepositTxData 的规范 txid（标准显示顺序 hex）。
func depositTxidForTest(t *testing.T, nonce uint32) string {
	t.Helper()
	var tx wire.MsgTx
	require.NoError(t, tx.DeserializeNoWitness(bytes.NewReader(testDepositTxData(t, nonce))))
	return tx.TxHash().String()
}

// testRecipientSeal 返回锚定在该付款交易上的 sidecar 收款 seal outpoint（"txid:vout"）。
func testRecipientSeal(t *testing.T, nonce uint32) string {
	t.Helper()
	return depositTxidForTest(t, nonce) + ":1"
}

func validValidation(synced uint64) *pb.ConsignmentValidation {
	return &pb.ConsignmentValidation{
		Valid:        true,
		Amount:       1000,
		AssetId:      mockSidecarAssetID, // 侧车校验的 consignment 属于哪个合约（充值路径强校验它，见 mockSidecarAssetID）
		SyncedHeight: synced,
	}
}

// mockSidecarAssetID 假侧车为 symbol RGB20_USDT 结算出来的 asset_id
// （mock.go 的 CreateReceive：fmt.Sprintf("rgb:asset-%s", req.AssetSymbol)，而本仓 fixture 都没配
// sidecarSymbol ⇒ 取的就是 chain33 侧 symbol）。
//
// 充值路径现在**强校验** consignment 的 asset_id == contracts.assetId（任务 #58，fail-closed）：凡是
// 会走到结算/铸造的 fixture 都必须把 assetId 配成这个值，否则一笔充值都进不来 —— 这也正是"配置漏了"
// 在真实部署里的形态。
const mockSidecarAssetID = "rgb:asset-RGB20_USDT"

// buildTestPSBT 构造一个含 1 输入 2 输出的未签 PSBT。
func buildTestPSBT(t *testing.T) []byte {
	t.Helper()
	tx := wire.NewMsgTx(wire.TxVersion)
	op := wire.OutPoint{Index: 0}
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	tx.AddTxOut(wire.NewTxOut(2000, []byte{0x51}))
	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo = &wire.TxOut{Value: 5000, PkScript: []byte{0x51}}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return buf.Bytes()
}

// fakeBridge 实现 Chain33Bridge，供单测记录调用。
type fakeBridge struct {
	mu         sync.Mutex
	submitted  []*rtypes.DepositAsset
	spvTxids   []string // BuildSpvProof 收到的 txid（回归：首次归因必须传结算后的 txid）
	spvProof   *SpvProof
	sig        []byte
	signedPSBT []byte
	// signErr 非空则提现签名失败（驱动"签名节点拒签"的协调者侧归类）。
	signErr error
	// signPSBTReq 最近一次提现签名请求（协调者下发的提现上下文）。
	signPSBTReq *WithdrawSignRequest
	// bestHeight/err 本地 BTC best height（深度门控用）；minConfs 链上 rgbx 最小确认数 N。
	bestHeight  uint64
	bestErr     error
	minConfs    uint64
	minConfsErr error
	// spvConfirmations/set 签名节点 SPV 校验返回的链上 canonical header 确认数。
	spvConfirmations    uint64
	spvConfirmationsSet bool
	signCalls           int // 签名轮次被驱动的次数（断言"重试只重发、不重签"）
	submitCalls         int // 提交尝试次数（含失败）
	// submitAttempts 全部提交尝试（含失败）；submitted 仅成功的那些。
	submitAttempts []*rtypes.DepositAsset
	submitErr      error
	// depthSet 是否用 setDepth 显式设置过深度门控输入（未设置时给"总是够深"的测试默认值）。
	depthSet bool
	// signFn 可按次改写签名结果（默认返回 sig 或固定值）。
	signFn func(*DepositSignPayload) ([]byte, error)
	// broadcastErr 非空则提现广播失败（驱动"广播失败 → 重试"的事故路径）。
	broadcastErr error
	// broadcastCalls 广播尝试次数。
	broadcastCalls int
	// sweepSignCalls/sweepSignErr 扫集签名次数与失败注入（C4）。
	sweepSignCalls int
	sweepSignErr   error
	// rawBroadcasts 已定稿交易的广播（txid 列表，C4 扫集用）。
	rawBroadcasts []string
	// withdrawState 该笔提现落盘的本地状态（E9-A 的状态门；空 = 从未处理到广播）。
	withdrawState []byte
	// withdrawPaymentKnown 为 true 时 WithdrawPaymentKnown 返回 true（模拟已签名付款已广播/上链）。
	withdrawPaymentKnown bool
	// depositScripts 已登记的用户 P2WSH 脚本（pkScript hex → userID，C3 输入归属核对用）。
	depositScripts map[string]string
	// rgbSealScripts 已登记的 RGB seal 脚本（pkScript hex → userID，充值路径反查用）。
	rgbSealScripts map[string]string
	// suppressRgbSealRegistration 为 true 时 RgbSealPkScript 只派生不登记：模拟"可派生但桥的
	// 登记表里没有该脚本"（RGB20 充值不要求用户绑定 BTC 充值地址）。
	suppressRgbSealRegistration bool
	// rgbSealTssPubKeys 是链上当前窗口内有效的代群公钥（升序；最后一个为当前代）。
	// 为空时只有 testRgbSealTssPub 一代。
	rgbSealTssPubKeys [][]byte
	// ensureRgbSealCalls EnsureRgbSealScript 收到的 userID（断言开票时把脚本登记进 watch 集）。
	ensureRgbSealCalls []string
	// reserveFeeFn 可选：生成预留的 RGB20 费输入候选（默认返回空 = 侧车无需费输入）。
	reserveFeeFn func(feeRate int64) ([]*FeeInputCandidate, error)
	// leaseFeeFn 可选：sticky 重放旧费输入按 outpoint 精确重租（B5）；默认返回错误。
	leaseFeeFn func(outpoints []string) ([]*FeeInputCandidate, error)
	// leaseCalls 记录 LeaseWithdrawFeeInputs 收到的 outpoint 列表。
	leaseCalls [][]string
	// reserveConsolidationFn 可选：合并预留候选（默认复用 reserveFeeFn）。
	reserveConsolidationFn func(feeRate int64, maxInputs uint32) ([]*FeeInputCandidate, error)
	// consolidationSignReq 最近一次合并签名请求；signConsolidateErr 注入拒签。
	consolidationSignReq *ConsolidateSignRequest
	signConsolidateErr   error
	signConsolidateCalls int
	// sealPoolScript 共享 seal 脚本（未设置时按测试群公钥派生）。
	sealPoolScript []byte
	// reserveCalls 预留调用次数（断言"构建前先预留、失败即释放"）。
	reserveCalls int
	// releaseCalls 每次释放的候选集合（含空集合调用）。
	releaseCalls [][]*FeeInputCandidate
	// withdrawFeeRate/withdrawMaxFeeRate 桥选提现费率与治理上限（sat/vB）。
	// 未设置时费率默认 1，上限 0 表示跳过上限检查。
	withdrawFeeRate    int64
	withdrawMaxFeeRate int64
	// 调用点传入的资产符号记录（断言协调者/合并按资产符号取费率上限）。
	withdrawFeeSymbols          []string
	withdrawMaxFeeSymbols       []string
	reserveFeeSymbols           []string
	reserveConsolidationSymbols []string
}

// registerDepositScript 登记一个用户充值脚本（模拟桥发放地址时写 watch 集）。
func (f *fakeBridge) registerDepositScript(pkScript []byte, userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.depositScripts == nil {
		f.depositScripts = make(map[string]string)
	}
	f.depositScripts[hex.EncodeToString(pkScript)] = userID
}

// IsUserDepositScript 已登记的用户 P2WSH 脚本（见 Chain33Bridge 注释）。
func (f *fakeBridge) IsUserDepositScript(pkScript []byte) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := hex.EncodeToString(pkScript)
	if userID, ok := f.depositScripts[key]; ok {
		return userID, true
	}
	userID, ok := f.rgbSealScripts[key]
	return userID, ok
}

// testRgbSealTssPub 单测用的 33 字节压缩群公钥（secp256k1 generator）。
var testRgbSealTssPub = mustHex("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// IsBtcDepositScript 只认 BTC 充值脚本（扫集输入核对）。
func (f *fakeBridge) IsBtcDepositScript(pkScript []byte) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	userID, ok := f.depositScripts[hex.EncodeToString(pkScript)]
	return userID, ok
}

// rgbSealPublicKeys returns the configured active-window generation pubkeys (ascending), or
// the single default test key.
func (f *fakeBridge) rgbSealPublicKeys() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rgbSealTssPubKeys) == 0 {
		return [][]byte{testRgbSealTssPub}
	}
	out := make([][]byte, len(f.rgbSealTssPubKeys))
	copy(out, f.rgbSealTssPubKeys)
	return out
}

// RgbSealPkScript 用当前代（配置列表最后一个，默认为 testRgbSealTssPub）派生每用户 RGB seal
// 脚本（测试不关心具体密钥）。默认派生即登记；suppressRgbSealRegistration 为 true 时只派生不
// 登记，用于模拟未登记脚本。
func (f *fakeBridge) RgbSealPkScript(userID string) ([]byte, error) {
	pubs := f.rgbSealPublicKeys()
	pkScript, err := rtypes.DeriveRgbSealPkScript(userID, pubs[len(pubs)-1])
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	if !f.suppressRgbSealRegistration {
		if f.rgbSealScripts == nil {
			f.rgbSealScripts = make(map[string]string)
		}
		f.rgbSealScripts[hex.EncodeToString(pkScript)] = userID
	}
	f.mu.Unlock()
	return pkScript, nil
}

// RgbSealPkScripts returns every active-window generation's derived RGB seal script, current
// generation first (same shape as the production implementation).
func (f *fakeBridge) RgbSealPkScripts(userID string) ([][]byte, error) {
	pubs := f.rgbSealPublicKeys()
	out := make([][]byte, 0, len(pubs))
	for i := len(pubs) - 1; i >= 0; i-- {
		script, err := rtypes.DeriveRgbSealPkScript(userID, pubs[i])
		if err != nil {
			return nil, err
		}
		out = append(out, script)
	}
	return out, nil
}

// RgbSealScriptUser 只认已登记的 RGB seal 脚本；未登记返回 ok=false（生产侧同样如此，
// 但充值路径把登记表当可选交叉核对，权威判据是与本地派生逐字节相等）。
func (f *fakeBridge) RgbSealScriptUser(pkScript []byte) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	userID, ok := f.rgbSealScripts[hex.EncodeToString(pkScript)]
	return userID, ok
}

// EnsureRgbSealScript 派生脚本并记录调用；单测里"登记"就是写 f.rgbSealScripts（由
// RgbSealPkScript 完成，suppressRgbSealRegistration 可关闭）。
func (f *fakeBridge) EnsureRgbSealScript(userID string) ([]byte, error) {
	f.mu.Lock()
	f.ensureRgbSealCalls = append(f.ensureRgbSealCalls, userID)
	f.mu.Unlock()
	return f.RgbSealPkScript(userID)
}

// ensureRgbSealRequests 返回 EnsureRgbSealScript 收到的 userID（副本）。
func (f *fakeBridge) ensureRgbSealRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.ensureRgbSealCalls))
	copy(out, f.ensureRgbSealCalls)
	return out
}

// registerRgbSealScript 派生并登记一个用户的 RGB seal 脚本，返回脚本。
func (f *fakeBridge) registerRgbSealScript(userID string) []byte {
	pkScript, err := f.RgbSealPkScript(userID)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rgbSealScripts == nil {
		f.rgbSealScripts = make(map[string]string)
	}
	f.rgbSealScripts[hex.EncodeToString(pkScript)] = userID
	return pkScript
}

// 深度门控的测试默认值：未显式配置时"永远够深"，不让门控干扰与它无关的用例。
const (
	defaultTestBtcBestHeight = uint64(1_000_000)
	defaultTestRgbxMinConfs  = uint64(6)
)

func (f *fakeBridge) GetMainChainHeight() int64 { return 100 }

func (f *fakeBridge) BuildSpvProof(txid string) (*SpvProof, error) {
	// 与真实实现一致（neutrino/rgb20deposit.go:31）：空 txid 直接失败。首次归因若拿着
	// Settle() 之前的陈旧记录调用，就会命中这里（"build spv proof: empty txid"）。
	if txid == "" {
		return nil, fmt.Errorf("empty txid")
	}
	f.mu.Lock()
	f.spvTxids = append(f.spvTxids, txid)
	f.mu.Unlock()
	if f.spvProof == nil {
		return &SpvProof{
			TxData:              []byte("tx"),
			BlockHash:           "deadbeef",
			BlockHeight:         100,
			TxIndex:             1,
			MerkleProof:         [][]byte{bytes.Repeat([]byte{0x33}, 32)},
			CoinbaseTxData:      []byte("coinbase-tx"),
			CoinbaseMerkleProof: [][]byte{bytes.Repeat([]byte{0x44}, 32)},
		}, nil
	}
	return f.spvProof, nil
}

func (f *fakeBridge) SubmitDeposit(dep *rtypes.DepositAsset) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitCalls++
	f.submitAttempts = append(f.submitAttempts, dep)
	if f.submitErr != nil {
		return f.submitErr
	}
	f.submitted = append(f.submitted, dep)
	return nil
}

// submitCallCount 提交尝试次数（含失败的提交：用来断言"深度不够时根本不提交"）。
func (f *fakeBridge) submitCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submitCalls
}

// submitAttemptList 全部提交尝试（含失败），用于比对"重发的是同一份已签对象"。
func (f *fakeBridge) submitAttemptList() []*rtypes.DepositAsset {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*rtypes.DepositAsset, len(f.submitAttempts))
	copy(out, f.submitAttempts)
	return out
}

func (f *fakeBridge) VerifyDepositSpv(proof *rtypes.BtcTxProof) error {
	_, _, err := f.VerifyDepositSpvWithConfirmations(proof)
	return err
}

// VerifyDepositSpvWithConfirmations 解析规范编码的 TxData 并返回其 txid 与 header 确认数
// （测试里视为 SPV 有效；确认数可显式配置，默认取链上 N 的最小值以满足深度门控）。
func (f *fakeBridge) VerifyDepositSpvWithConfirmations(proof *rtypes.BtcTxProof) (string, uint64, error) {
	if proof == nil || len(proof.GetTxData()) == 0 {
		return "", 0, fmt.Errorf("empty spv proof")
	}
	var tx wire.MsgTx
	if err := tx.DeserializeNoWitness(bytes.NewReader(proof.GetTxData())); err != nil {
		return "", 0, fmt.Errorf("decode spv tx: %w", err)
	}
	f.mu.Lock()
	conf := f.spvConfirmations
	set := f.spvConfirmationsSet
	f.mu.Unlock()
	if !set {
		conf = defaultTestRgbxMinConfs
	}
	return tx.TxHash().String(), conf, nil
}

// setSpvConfirmations 设置 VerifyDepositSpvWithConfirmations 返回的链上 header 确认数。
func (f *fakeBridge) setSpvConfirmations(conf uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spvConfirmations = conf
	f.spvConfirmationsSet = true
}

func (f *fakeBridge) SubmitConfirm(*rtypes.ConfirmTx) error { return nil }

func (f *fakeBridge) SignDepositMessage(p *DepositSignPayload) ([]byte, error) {
	f.mu.Lock()
	f.signCalls++
	fn := f.signFn
	sig := f.sig
	f.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	if sig != nil {
		return sig, nil
	}
	return []byte("threshold-sig"), nil
}

// signCallCount 签名轮次被驱动的次数。
func (f *fakeBridge) signCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signCalls
}

func (f *fakeBridge) SignPsbt(req *WithdrawSignRequest) ([]byte, error) {
	f.mu.Lock()
	f.signPSBTReq = req
	signErr := f.signErr
	f.mu.Unlock()
	if signErr != nil {
		return nil, signErr
	}
	if f.signedPSBT != nil {
		return f.signedPSBT, nil
	}
	return req.Psbt, nil
}

func (f *fakeBridge) SignPsbtTestOnly(psbtBytes []byte) ([]byte, error) {
	if f.signedPSBT != nil {
		return f.signedPSBT, nil
	}
	return psbtBytes, nil
}

// signRequest 取最近一次提现签名请求（断言协调者下发的上下文是否正确）。
func (f *fakeBridge) signRequest() *WithdrawSignRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signPSBTReq
}

// BtcBestHeight 本地 best height（深度门控用）。
// 未用 setDepth 显式配置时给一个"深度永远够"的默认值：既有用例关心的是别的路径，不该被门控挡住；
// 深度门控自己的用例一律显式 setDepth。
func (f *fakeBridge) BtcBestHeight() (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bestErr != nil {
		return 0, f.bestErr
	}
	if !f.depthSet {
		return defaultTestBtcBestHeight, nil
	}
	return f.bestHeight, nil
}

// RgbxMinBtcConfirmations 链上 rgbx 最小确认数 N（B8）。
func (f *fakeBridge) RgbxMinBtcConfirmations() (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.minConfsErr != nil {
		return 0, f.minConfsErr
	}
	if !f.depthSet {
		// 未显式配置时用生产默认值（[exec.sub.rgbx].minBtcConfirmations 默认 6）。
		return defaultTestRgbxMinConfs, nil
	}
	return f.minConfs, nil
}

// setDepth 一次设置深度门控的两个输入（best 与链上 N）。
func (f *fakeBridge) setDepth(best, minConfs uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bestHeight = best
	f.minConfs = minConfs
	f.depthSet = true
}

// setDepthErrs 让深度门控的两个输入各自失败（fail-closed 用例）。
func (f *fakeBridge) setDepthErrs(bestErr, minConfsErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bestErr = bestErr
	f.minConfsErr = minConfsErr
	f.depthSet = true
}

// setSubmitErr 让后续提交失败（驱动"提交失败 → 只重发"的重试用例）。
func (f *fakeBridge) setSubmitErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitErr = err
}

func (f *fakeBridge) BroadcastTx(_ []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcastCalls++
	return f.broadcastErr
}

// SignSweepPsbt 扫集签名（C4）：假实现原样返回，签名内容由扫描用例自己核对。
func (f *fakeBridge) SignSweepPsbt(psbtBytes []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweepSignCalls++
	if f.sweepSignErr != nil {
		return nil, f.sweepSignErr
	}
	return psbtBytes, nil
}

// BroadcastRawTx 广播已定稿的扫集交易（C4）。
func (f *fakeBridge) BroadcastRawTx(rawTx []byte, txid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rawBroadcasts = append(f.rawBroadcasts, txid)
	return f.broadcastErr
}

// broadcastCallCount 广播尝试次数（驱动"重试也走广播"的用例）。
func (f *fakeBridge) broadcastCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.broadcastCalls
}

// setBroadcastErr 让后续广播失败（驱动"广播失败 → 重试"的事故路径）。
func (f *fakeBridge) setBroadcastErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcastErr = err
}

// WithdrawState 该笔提现落盘的本地状态（空 = 从未处理到广播）。见 Chain33Bridge 注释。
func (f *fakeBridge) WithdrawState(_ []byte) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.withdrawState
}

// WithdrawPaymentKnown 见 Chain33Bridge 注释：测试可显式设置已广播/上链标志。
func (f *fakeBridge) WithdrawPaymentKnown(_ []byte, _ string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.withdrawPaymentKnown
}

func (f *fakeBridge) setWithdrawPaymentKnown(known bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdrawPaymentKnown = known
}

// Rgb20WithdrawFeeRate 桥选提现费率（默认 1；测试可显式设置）。
func (f *fakeBridge) Rgb20WithdrawFeeRate(symbol string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdrawFeeSymbols = append(f.withdrawFeeSymbols, symbol)
	if f.withdrawFeeRate > 0 {
		return f.withdrawFeeRate
	}
	return 1
}

// Rgb20WithdrawMaxFeeRate 治理上限（默认 0 = 跳过上限检查；测试可显式设置）。
func (f *fakeBridge) Rgb20WithdrawMaxFeeRate(symbol string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdrawMaxFeeSymbols = append(f.withdrawMaxFeeSymbols, symbol)
	return f.withdrawMaxFeeRate
}

// ReserveWithdrawFeeInputs 记录预留调用；reserveFeeFn 可注入候选或错误。
func (f *fakeBridge) ReserveWithdrawFeeInputs(symbol string, feeRate int64) ([]*FeeInputCandidate, error) {
	f.mu.Lock()
	f.reserveCalls++
	f.reserveFeeSymbols = append(f.reserveFeeSymbols, symbol)
	fn := f.reserveFeeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(feeRate)
	}
	return nil, nil
}

// LeaseWithdrawFeeInputs 记录精确重租调用；leaseFeeFn 可注入结果或错误（B5）。
func (f *fakeBridge) LeaseWithdrawFeeInputs(outpoints []string) ([]*FeeInputCandidate, error) {
	f.mu.Lock()
	cp := append([]string(nil), outpoints...)
	f.leaseCalls = append(f.leaseCalls, cp)
	fn := f.leaseFeeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(outpoints)
	}
	return nil, errors.New("leaseFeeFn not configured")
}

// leaseRequests 返回全部 LeaseWithdrawFeeInputs 调用参数（副本）。
func (f *fakeBridge) leaseRequests() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.leaseCalls))
	for i := range f.leaseCalls {
		out[i] = append([]string(nil), f.leaseCalls[i]...)
	}
	return out
}

func (f *fakeBridge) setLeaseFeeFn(fn func(outpoints []string) ([]*FeeInputCandidate, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaseFeeFn = fn
}

// ReleaseWithdrawFeeInputs 记录释放调用（副本）。
func (f *fakeBridge) ReleaseWithdrawFeeInputs(candidates []*FeeInputCandidate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]*FeeInputCandidate, len(candidates))
	copy(cp, candidates)
	f.releaseCalls = append(f.releaseCalls, cp)
}

// ReserveConsolidationFeeInputs 记录合并预留调用；reserveConsolidationFn / reserveFeeFn 可注入。
func (f *fakeBridge) ReserveConsolidationFeeInputs(symbol string, feeRate int64, maxInputs uint32) ([]*FeeInputCandidate, error) {
	f.mu.Lock()
	f.reserveCalls++
	f.reserveConsolidationSymbols = append(f.reserveConsolidationSymbols, symbol)
	fn := f.reserveConsolidationFn
	fallback := f.reserveFeeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(feeRate, maxInputs)
	}
	if fallback != nil {
		return fallback(feeRate)
	}
	return nil, nil
}

// SignConsolidatePsbt 记录合并签名请求（默认原样返回 PSBT）。
func (f *fakeBridge) SignConsolidatePsbt(req *ConsolidateSignRequest) ([]byte, error) {
	f.mu.Lock()
	f.signConsolidateCalls++
	f.consolidationSignReq = req
	err := f.signConsolidateErr
	signed := f.signedPSBT
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if signed != nil {
		return signed, nil
	}
	return req.Psbt, nil
}

// RgbSealPoolPkScript 返回共享 seal 脚本（测试可显式设置，否则按固定测试群公钥派生）。
func (f *fakeBridge) RgbSealPoolPkScript() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sealPoolScript) > 0 {
		return append([]byte(nil), f.sealPoolScript...)
	}
	pk, err := rtypes.DeriveSharedSealPkScript(testRgbSealTssPub)
	if err != nil {
		return nil
	}
	return pk
}

// reserveCallCount 预留调用次数。
func (f *fakeBridge) reserveCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reserveCalls
}

// releasedOutpoints 展平全部释放调用里的 outpoint（断言"未用即释放"）。
func (f *fakeBridge) releasedOutpoints() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.releaseCalls {
		for _, c := range call {
			out = append(out, c.Outpoint)
		}
	}
	return out
}

// setReserveFeeFn 注入预留行为（驱动候选/失败路径）。
func (f *fakeBridge) setReserveFeeFn(fn func(feeRate int64) ([]*FeeInputCandidate, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserveFeeFn = fn
}

func (f *fakeBridge) TSSAddress() string {
	return "bcrt1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"
}

func (f *fakeBridge) TSSPkScript() []byte {
	// P2WPKH scriptPubKey = OP_0 <20-byte hash160>（与 TSSAddress 对应的脚本）。
	return []byte{0x00, 0x14, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09,
		0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13}
}

func newTestAdapter(t *testing.T, mock *MockSidecar, bridge Chain33Bridge) (*Adapter, func()) {
	t.Helper()
	// 假侧车要**报告**这个合约（精度与配置一致）：Connect 会核对配置与合约的精度，
	// 不报就等于"侧车不认识这份配置注册的合约"，连接被拒（见 ContractPrecisions）。
	seedMockAsset(mock, mockSidecarAssetID, 6)
	sock, cleanup := StartTestSidecar(t, mock)
	cfg := Config{
		SidecarAddr: sock,
		Contracts: []Contract{
			// assetId 与假侧车结算出来的 asset_id 一致（见 mockSidecarAssetID）：充值路径强校验
			// 合约身份，fixture 也必须像一份配好的部署那样声明它。
			{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 100},
		},
		ChangeAddress: "bcrt1qxxxx",
		// 与生产一致：头链保留深度 B 取 blockConfirmations（生产配置默认为 6）。
		HeaderRelayConfirmations: 6,
	}
	adapter, err := NewAdapter(cfg, newMemStore())
	require.NoError(t, err)
	if bridge != nil {
		adapter.SetBridge(bridge)
	}
	require.NoError(t, adapter.Connect(context.Background()))
	require.NoError(t, adapter.Start(context.Background()))
	select {
	case <-adapter.startupRecoveryDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for adapter startup recovery")
	}
	return adapter, func() {
		adapter.Stop()
		cleanup()
	}
}

func Test_SealIndex_StateMachine(t *testing.T) {
	idx := newSealIndex(newMemStore())
	op := "0000...:0"

	require.False(t, idx.IsSealOutpoint(op))
	err := idx.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 100})
	require.NoError(t, err)
	require.True(t, idx.IsSealOutpoint(op))
	require.True(t, idx.IsPendingMint(op))
	require.Empty(t, idx.ListMinted("RGB20_USDT"))

	// pending-mint → minted
	require.NoError(t, idx.MarkMinted(op))
	require.False(t, idx.IsPendingMint(op))
	minted := idx.ListMinted("RGB20_USDT")
	require.Len(t, minted, 1)
	require.Equal(t, SealStatusMinted, minted[0].Status)

	// minted → consumed
	require.NoError(t, idx.MarkConsumed(op))
	require.Empty(t, idx.ListMinted("RGB20_USDT"))
}

func Test_Deposit_Attribution(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID:   "req-1",
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)
	require.Equal(t, "created", rec.Status)
	require.NotEmpty(t, rec.Invoice)

	// 开票路径必须把收款脚本登记进 watch 集（EnsureRgbSealScript），且返回的 invoice 脚本
	// 等于该地址的派生 pkScript。
	require.Equal(t, []string{"1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk"}, bridge.ensureRgbSealRequests())
	expectedSeal, err := bridge.RgbSealPkScript("1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk")
	require.NoError(t, err)
	require.Equal(t, expectedSeal, rec.RgbSealScript)

	// 交付 consignment → 结算
	st, err := adapter.ProvideConsignment(context.Background(), []byte("consignment-bytes"), rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "settled", st.Status)

	// 侧车只读校验返回该 receive 的收款 seal 脚本（与 invoice 同源）。
	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: rec.RgbSealScript,
	}}
	// 轮询归因（首次归因即应完成铸造：submitDeposit 用的是 Settle 之后的最新记录）
	adapter.pollTransfersOnce()

	updated, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, ReceiveStatusMinted, updated.Status)
	require.NotEmpty(t, updated.Txid)

	// seal 索引：收款 seal 已在首次归因中提升为 minted
	require.True(t, adapter.IsSealOutpoint(updated.Seal))
	require.False(t, adapter.seals.IsPendingMint(updated.Seal))
	require.Len(t, adapter.seals.ListMinted("RGB20_USDT"), 1)

	// 已知 RGB txid 已记录
	require.True(t, adapter.IsKnownRgbTxid(updated.Txid))
}

// Test_Deposit_FirstAttribution_SubmitsFreshTxid 首次归因必须一次成功，且提交的是「含付款
// txid 的最新记录」，不是 Settle() 之前取到的陈旧副本。
//
// 回归：onSettledTransfer 在首次归因分支里先 Get 出 rec，再调 Settle()（只更新存储，不回写
// 本地副本），随后拿陈旧的 rec 去 submitDeposit → BuildSpvProof("") →
// "build spv proof: empty txid"，首次必失败、延迟 30s、下一轮 30s 轮询才自愈（三轮 harness
// 均复现的"充值首次归因必失败"）。
func Test_Deposit_FirstAttribution_SubmitsFreshTxid(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID:   "req-1",
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)

	// 用户付款并交付 consignment → 侧车 settle，返回含付款 txid 的状态
	settled, err := adapter.ProvideConsignment(context.Background(), []byte("consignment-bytes"), rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, "settled", settled.Status)
	require.NotEmpty(t, settled.Txid)

	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: rec.RgbSealScript,
	}}
	// 只驱动一轮归因（不等 30s ticker）：首次就必须成功
	adapter.pollTransfersOnce()

	// 1. SPV 证明请求拿到的是结算后的付款 txid（陈旧副本会传空串，被桥以 empty txid 拒绝）
	require.Equal(t, []string{settled.Txid}, bridge.spvTxids)
	// 2. 充值已提交给链上（首次即成功，无需重试），且 DepositAsset 带上了 invoice 的 RGB seal 脚本。
	require.Len(t, bridge.submitted, 1)
	require.Equal(t, int64(1000), bridge.submitted[0].GetAmount())
	require.NotEmpty(t, bridge.submitted[0].GetSealScript(), "RGB20 充值必须带上 sealScript")
	require.Equal(t, rec.RgbSealScript, bridge.submitted[0].GetSealScript())
	require.NotNil(t, bridge.submitted[0].GetTxProof())
	require.NotEmpty(t, bridge.submitted[0].GetTxProof().GetTxData())

	// 3. 本地状态一次性推进到 minted
	updated, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, ReceiveStatusMinted, updated.Status)
	require.Equal(t, settled.Txid, updated.Txid)

	// 4. 再轮询一轮不应重复提交（幂等）
	adapter.pollTransfersOnce()
	require.Len(t, bridge.submitted, 1)
	require.Len(t, bridge.spvTxids, 1)

	// 5. 侧车校验请求的 expected_recipient_seal 是该 receive 派生的每用户 pkScript，而不是
	//    "txid:vout" outpoint 字节：只有这样侧车才把收款输出钉到本用户的脚本。
	validateReqs := mock.validateRequests()
	require.Len(t, validateReqs, 1)
	require.Equal(t, rec.RgbSealScript, validateReqs[0].ExpectedRecipientSeal)
	require.NotEqual(t, []byte(updated.Seal), validateReqs[0].ExpectedRecipientSeal)
}

// Test_Deposit_UnregisteredRgbSealScriptStillMints 用户从未绑定 BTC 充值地址（RGB seal 脚本可派生
// 但不在桥的登记表里）时，RGB20 充值仍必须能铸造：invoice 已命名该脚本，链上按
// (Chain33Addr, TSS pubkey) 重新派生比对，不依赖用户绑定过充值地址。
func Test_Deposit_UnregisteredRgbSealScriptStillMints(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{suppressRgbSealRegistration: true}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID:   "req-1",
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)
	require.NotEmpty(t, rec.RgbSealScript)
	// 可派生但未登记。
	_, registered := bridge.RgbSealScriptUser(rec.RgbSealScript)
	require.False(t, registered)

	_, err = adapter.ProvideConsignment(context.Background(), []byte("consignment-bytes"), rec.ReceiveID)
	require.NoError(t, err)

	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: rec.RgbSealScript,
	}}
	adapter.pollTransfersOnce()

	updated, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.Equal(t, ReceiveStatusMinted, updated.Status)
	require.Len(t, bridge.submitted, 1)
	require.Equal(t, rec.RgbSealScript, bridge.submitted[0].GetSealScript())
}

// Test_Deposit_RejectsRecipientScriptMismatch 侧车报的收款脚本与本地派生不一致（例如 TSS 找零输出
// 的 22 字节 P2WPKH，而不是每用户 34 字节 P2WSH）时不得提交铸造，并且下一轮仍会重试。
func Test_Deposit_RejectsRecipientScriptMismatch(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	rec, err := adapter.DepositFlow(context.Background(), signedDepositRequest(t, &DepositRequest{
		RequestID:   "req-1",
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		Chain33Addr: "1JnYYeefMhWsXvZyvjCKPZK7eYQdFpzDsk",
	}))
	require.NoError(t, err)

	_, err = adapter.ProvideConsignment(context.Background(), []byte("consignment-bytes"), rec.ReceiveID)
	require.NoError(t, err)

	// TSS 风格的 22 字节 P2WPKH：0x00 0x14 + 20 字节。
	tssScript := append([]byte{0x00, 0x14}, make([]byte, 20)...)
	resp := []*pb.ConsignmentValidation{{
		Valid: true, Amount: rec.Amount, AssetId: mockSidecarAssetID, SyncedHeight: 1_000_000,
		RecipientSealScript: tssScript,
	}}
	mock.ValidateResp = resp
	adapter.pollTransfersOnce()
	require.Empty(t, bridge.submitted)

	// 状态仍是 settled（未 minted），下一轮会重新校验、仍不提交。
	updated, err := adapter.receives.Get(rec.ReceiveID)
	require.NoError(t, err)
	require.NotEqual(t, ReceiveStatusMinted, updated.Status)

	mock.ValidateResp = resp
	adapter.pollTransfersOnce()
	require.Empty(t, bridge.submitted)
	require.Len(t, mock.validateRequests(), 2)
	// 请求里始终带派生的 pkScript：侧车据此把收款输出钉住，而不是随便挑一个金额相符的输出。
	validateReqs := mock.validateRequests()
	require.Equal(t, rec.RgbSealScript, validateReqs[0].ExpectedRecipientSeal)
	require.Equal(t, rec.RgbSealScript, validateReqs[1].ExpectedRecipientSeal)
}

func Test_ValidateDepositConsignment(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	expectedSeal, err := bridge.RgbSealPkScript("addr")
	require.NoError(t, err)
	proof := testDepositProof(t, 1)
	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
		RecipientSeal:       testRecipientSeal(t, 1),
		RecipientSealScript: expectedSeal,
	}}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	rec := &ReceiveRecord{
		ReceiveID:   "recv-1",
		AssetSymbol: "RGB20_USDT",
		Chain33Addr: "addr",
		Amount:      1000,
		Status:      ReceiveStatusSettled,
		Seal:        "aaaa:0",
	}
	require.NoError(t, adapter.receives.Put(rec))

	payload := &DepositSignPayload{
		Deposit: &rtypes.DepositAsset{
			Amount:         1000,
			DepositAddress: "addr",
			AssetSymbol:    "RGB20_USDT",
			SealScript:     expectedSeal,
			// SPV 校验要求一笔规范编码的付款交易（A3：reader 必须恰好消费完）。
			TxProof: proof,
		},
		Consignment:    []byte("consignment"),
		ReceiveID:      "recv-1",
		Chain33Addr:    "addr",
		BtcBlockHeight: proof.BlockHeight,
		BtcBlockHash:   proof.BlockHash,
		BtcTxIndex:     proof.TxIndex,
	}
	require.NoError(t, adapter.ValidateDepositConsignment(payload))

	// 签名侧下发的 expected_recipient_seal 是派生的每用户 pkScript，不是 receive 的 outpoint。
	signReqs := mock.validateRequests()
	require.Len(t, signReqs, 1)
	require.Equal(t, expectedSeal, signReqs[0].ExpectedRecipientSeal)

	// 地址绑定不匹配应拒绝（TxProof 保持有效，确保拒绝来自地址绑定这一条）
	bad := *payload
	bad.Deposit = &rtypes.DepositAsset{Amount: 1000, DepositAddress: "other", AssetSymbol: "RGB20_USDT",
		TxProof: payload.Deposit.TxProof}
	require.Error(t, adapter.ValidateDepositConsignment(&bad))

	// 已 minted 去重
	rec.Status = ReceiveStatusMinted
	require.NoError(t, adapter.receives.Put(rec))
	require.Error(t, adapter.ValidateDepositConsignment(payload))
}

// Test_ValidateDepositConsignment_RejectsWrongOrEmptySeal 签名节点必须独立核对两件事：
//   - 侧车报的 recipient_seal_script 等于 (DepositAddress, TSS pubkey) 的派生；
//   - 被签名覆盖的 DepositAsset.sealScript 也等于同一个值。
//
// 任一为空/不符都拒签（链上同样会拒，但签名节点不能只信协调者填的字段）。
func Test_ValidateDepositConsignment_RejectsWrongOrEmptySeal(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	expectedSeal, err := bridge.RgbSealPkScript("addr")
	require.NoError(t, err)
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	wrongSeal := append([]byte(nil), expectedSeal...)
	wrongSeal[2] ^= 0x01
	basePayload := func() *DepositSignPayload {
		proof := testDepositProof(t, 1)
		return &DepositSignPayload{
			Deposit: &rtypes.DepositAsset{
				Amount:         1000,
				DepositAddress: "addr",
				AssetSymbol:    "RGB20_USDT",
				SealScript:     expectedSeal,
				TxProof:        proof,
			},
			Consignment:    []byte("consignment"),
			ReceiveID:      "recv-1",
			Chain33Addr:    "addr",
			BtcBlockHeight: proof.BlockHeight,
			BtcBlockHash:   proof.BlockHash,
			BtcTxIndex:     proof.TxIndex,
		}
	}
	validResp := func(recipient []byte) []*pb.ConsignmentValidation {
		return []*pb.ConsignmentValidation{{
			Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
			RecipientSeal:       testRecipientSeal(t, 1),
			RecipientSealScript: recipient,
		}}
	}

	require.NoError(t, adapter.ValidateDepositConsignment(func() *DepositSignPayload {
		mock.ValidateResp = validResp(expectedSeal)
		return basePayload()
	}()))

	mock.ValidateResp = validResp(expectedSeal)
	emptySeal := basePayload()
	emptySeal.Deposit.SealScript = nil
	require.Error(t, adapter.ValidateDepositConsignment(emptySeal))

	mock.ValidateResp = validResp(expectedSeal)
	wrongPayload := basePayload()
	wrongPayload.Deposit.SealScript = wrongSeal
	require.Error(t, adapter.ValidateDepositConsignment(wrongPayload))

	mock.ValidateResp = validResp(wrongSeal)
	require.Error(t, adapter.ValidateDepositConsignment(basePayload()))
}

// Test_ValidateDepositConsignment_AcceptsUnregisteredRgbSealScript 签名节点只认"侧车返回的脚本
// 等于本地派生值"，不查桥的登记表：用户从未绑定 BTC 充值地址（脚本未登记）时同样要通过。
func Test_ValidateDepositConsignment_AcceptsUnregisteredRgbSealScript(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{suppressRgbSealRegistration: true}
	expectedSeal, err := bridge.RgbSealPkScript("addr")
	require.NoError(t, err)
	_, registered := bridge.RgbSealScriptUser(expectedSeal)
	require.False(t, registered)
	mock.ValidateResp = []*pb.ConsignmentValidation{{
		Valid: true, Amount: 1000, AssetId: mockSidecarAssetID, SyncedHeight: 200,
		RecipientSeal:       testRecipientSeal(t, 1),
		RecipientSealScript: expectedSeal,
	}}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	proof := testDepositProof(t, 1)
	payload := &DepositSignPayload{
		Deposit: &rtypes.DepositAsset{
			Amount:         1000,
			DepositAddress: "addr",
			AssetSymbol:    "RGB20_USDT",
			SealScript:     expectedSeal,
			TxProof:        proof,
		},
		Consignment:    []byte("consignment"),
		ReceiveID:      "recv-1",
		Chain33Addr:    "addr",
		BtcBlockHeight: proof.BlockHeight,
		BtcBlockHash:   proof.BlockHash,
		BtcTxIndex:     proof.TxIndex,
	}
	require.NoError(t, adapter.ValidateDepositConsignment(payload))

	signReqs := mock.validateRequests()
	require.Len(t, signReqs, 1)
	require.Equal(t, expectedSeal, signReqs[0].ExpectedRecipientSeal)
}

// Test_DepositSignPayload_JSONRoundTrip rgb20-deposit 消息经 JSON 在 P2P 通知中传输，
// proto 字段（DepositAsset/TxProof）必须无损往返。
func Test_DepositSignPayload_JSONRoundTrip(t *testing.T) {
	payload := &DepositSignPayload{
		Deposit: &rtypes.DepositAsset{
			Amount:         1000,
			DepositAddress: "addr",
			AssetSymbol:    rtypes.RGB20USDTSymbol,
			TxProof: &rtypes.BtcTxProof{
				TxData:              []byte("txdata"),
				BlockHash:           "hash",
				BlockHeight:         100,
				TxIndex:             0,
				MerkleProof:         [][]byte{[]byte("proof")},
				CoinbaseTxData:      []byte("coinbase"),
				CoinbaseMerkleProof: [][]byte{[]byte("cb-proof")},
			},
		},
		Consignment:    []byte("consignment"),
		ReceiveID:      "recv-1",
		Chain33Addr:    "addr",
		SessionID:      "session-1",
		BtcBlockHeight: 100,
		BtcBlockHash:   "hash",
		BtcTxIndex:     0,
	}
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	got := &DepositSignPayload{}
	require.NoError(t, json.Unmarshal(b, got))
	require.Equal(t, payload.Deposit.GetAmount(), got.Deposit.GetAmount())
	require.Equal(t, payload.Deposit.GetAssetSymbol(), got.Deposit.GetAssetSymbol())
	require.Equal(t, payload.Deposit.GetTxProof().GetTxData(), got.Deposit.GetTxProof().GetTxData())
	require.Equal(t, payload.Deposit.GetTxProof().GetBlockHeight(), got.Deposit.GetTxProof().GetBlockHeight())
	require.Equal(t, payload.Deposit.GetTxProof().GetMerkleProof(), got.Deposit.GetTxProof().GetMerkleProof())
	require.Equal(t, payload.Deposit.GetTxProof().GetCoinbaseTxData(), got.Deposit.GetTxProof().GetCoinbaseTxData())
	require.Equal(t, payload.Deposit.GetTxProof().GetCoinbaseMerkleProof(), got.Deposit.GetTxProof().GetCoinbaseMerkleProof())
	require.Equal(t, payload.ReceiveID, got.ReceiveID)
	require.Equal(t, payload.SessionID, got.SessionID)
	require.Equal(t, payload.Consignment, got.Consignment)
}

// buildWithdrawValidationPSBT 构造一个能通过 ValidateWithdrawPsbt 其余检查的未签 PSBT：
// 单输入（TSS 脚本 UTXO）+ 真机提现布局（vout0 tapret host P2TR、vout1 收款 dust、vout2 找零回 TSS、
// vout3 burn OP_RETURN）。
func buildWithdrawValidationPSBT(t *testing.T, sealOutpoint string) []byte {
	t.Helper()
	tss := (&fakeBridge{}).TSSPkScript()
	op, err := wire.NewOutPointFromString(sealOutpoint)
	require.NoError(t, err)
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(op, nil, nil))
	tx.AddTxOut(tapretHostOut(546))                                    // tapret host（RGB 承诺，dust）
	tx.AddTxOut(wire.NewTxOut(546, []byte{0x51}))                      // 收款输出（dust）
	tx.AddTxOut(wire.NewTxOut(3000, tss))                              // 找零回 TSS
	tx.AddTxOut(burnCommitmentOut(t, []byte("chain33-withdraw-hash"))) // 唯一 OP_RETURN
	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo = &wire.TxOut{Value: 5000, PkScript: tss}
	attachTapretHostMeta(t, p)
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return buf.Bytes()
}

// crossCheckWithdrawValidation 构造一份"关闭 change seal"的侧车校验结果（其余字段满足门槛）。
// opened seal 必须锚定在本笔 PSBT 的 txid 上：签名节点的可支配额核对（S1）按锚定关系确认
// consignment 与本笔待签交易相关，并据此算被花 seal 面额（见 withdraw_coverage_test.go）。
// 收款输出在 vout 1（vout 0 是 tapret host）⇒ 记在"离开桥控制"一侧，面额 1000 = 提现额。
func crossCheckWithdrawValidation(t *testing.T, psbtBytes []byte, closedSeal string) *pb.ConsignmentValidation {
	t.Helper()
	return anchoredConsignment(t, psbtBytes, 1000, []string{closedSeal}, anchoredSeal{vout: 1, amount: 1000})
}

// Test_WithdrawValidate_RefreshSealStatusFromSidecar 锁住 afcb7b934 的修复：
// seal 生命周期的权威在侧车——提现的 change seal 由侧车 sync() 在其上链后提升为 minted，
// 而本地 SealIndex 只在 FinalizeWithdrawal 时把它登记为 pending-mint，此后没有路径提升。
// 因此校验前必须用侧车 ListSeals 视图对齐本地状态，否则第二笔提现会被 HR-5
// （closed seal ... is pending-mint）永久拒绝，"连续两笔提现"必失败。
//
// 反向同样要锁住：侧车仍报 pending-mint 时拒绝；侧车读不到（ListSeals 失败）时也必须
// fail-closed 拒绝，不能放行未确认或未登记的 seal。
//
// 对账是双向的（退休方向）：侧车显式报 consumed 时必须把本地条目退休为 consumed（终态），
// 否则本地与侧车分叉后留下永久垃圾条目、无自愈路径；而侧车**不认识**该 outpoint
// （账本重建后大面积出现）不是"已消费"，绝不能据此清退。
func Test_WithdrawValidate_RefreshSealStatusFromSidecar(t *testing.T) {
	const sealOutpoint = "1111111111111111111111111111111111111111111111111111111111111111:0"

	cases := []struct {
		name          string
		sidecarStatus string // 空 = 侧车列表里没有该 outpoint（账本重建 / 本桥的账本不认识它）
		localStatus   string // 本地初始状态（空 = pending-mint）
		listSealsErr  error
		wantErr       string
		wantLocal     string
	}{
		{
			name:          "sidecar minted promotes local pending-mint",
			sidecarStatus: SealStatusMinted,
			wantLocal:     SealStatusMinted,
		},
		{
			name:          "sidecar still pending-mint keeps HR-5 rejection",
			sidecarStatus: SealStatusPendingMint,
			wantErr:       "pending-mint",
			wantLocal:     SealStatusPendingMint,
		},
		{
			name:         "sidecar unavailable fails closed",
			listSealsErr: errors.New("sidecar down"),
			wantErr:      "ListSeals",
			wantLocal:    SealStatusPendingMint,
		},
		{
			name:          "sidecar consumed retires local pending-mint (no HR-5 rejection)",
			sidecarStatus: SealStatusConsumed,
			wantLocal:     SealStatusConsumed,
		},
		{
			name:          "sidecar consumed retires local minted",
			sidecarStatus: SealStatusConsumed,
			localStatus:   SealStatusMinted,
			wantLocal:     SealStatusConsumed,
		},
		{
			name:      "sidecar does not know the outpoint (ledger rebuilt) must not retire",
			wantErr:   "pending-mint",
			wantLocal: SealStatusPendingMint,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := NewMockSidecar()
			psbtBytes := buildWithdrawValidationPSBT(t, sealOutpoint)
			mock.ValidateResp = []*pb.ConsignmentValidation{crossCheckWithdrawValidation(t, psbtBytes, sealOutpoint)}
			mock.ListSealsErr = tc.listSealsErr
			if tc.sidecarStatus != "" {
				mock.seals[sealOutpoint] = &pb.SealInfo{Outpoint: sealOutpoint, Status: tc.sidecarStatus}
			}
			adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
			defer cleanup()

			// 本地视图：该 change seal 由上一笔提现的 FinalizeWithdrawal 登记为 pending-mint
			// （或被前一次对账提升为 minted）。
			local := tc.localStatus
			if local == "" {
				local = SealStatusPendingMint
			}
			require.NoError(t, adapter.seals.Add(&Seal{
				Outpoint:    sealOutpoint,
				AssetSymbol: "RGB20_USDT",
				Amount:      1000,
				Status:      local,
			}))

			err := adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
				ExpectedRecipientSeal: []byte{0x51},
				ExpectedAssetID:       mockSidecarAssetID,
				ExpectedInvoiceAmount: 1000,
				Psbt:                  psbtBytes,
				Consignment:           []byte("consignment"),
				ExpectedAmount:        1000,
				MinSyncedHeight:       100,
			})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
			}

			seal, ok := adapter.seals.Get(sealOutpoint)
			require.True(t, ok)
			require.Equal(t, tc.wantLocal, seal.Status)
			// 护栏不因退休而削弱：登记过的 outpoint（含已 consumed）一律不进 BTC 费池。
			require.True(t, adapter.seals.IsSealOutpoint(sealOutpoint))
			if tc.wantLocal == SealStatusMinted {
				require.Len(t, adapter.seals.ListMinted("RGB20_USDT"), 1)
			} else {
				require.Empty(t, adapter.seals.ListMinted("RGB20_USDT"))
			}
		})
	}
}

// Test_SealIndex_MarkConsumed_Idempotent 退休是终态：重复 MarkConsumed 不改变状态，
// 也不把条目从费池排除名单里删掉。
func Test_SealIndex_MarkConsumed_Idempotent(t *testing.T) {
	idx := newSealIndex(newMemStore())
	op := "2222222222222222222222222222222222222222222222222222222222222222:1"
	require.NoError(t, idx.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1}))
	require.NoError(t, idx.MarkMinted(op))
	require.NoError(t, idx.MarkConsumed(op))
	require.NoError(t, idx.MarkConsumed(op)) // 幂等
	seal, ok := idx.Get(op)
	require.True(t, ok)
	require.Equal(t, SealStatusConsumed, seal.Status)
	require.True(t, idx.IsSealOutpoint(op))
	require.False(t, idx.IsPendingMint(op))
	require.Empty(t, idx.ListMinted("RGB20_USDT"))
	require.Len(t, idx.ListByStatus(SealStatusConsumed, "RGB20_USDT"), 1)
}

func Test_WithdrawStickySealAndTxidMap(t *testing.T) {
	adapter, err := NewAdapter(Config{SidecarAddr: "/tmp/nonexistent.sock"}, newMemStore())
	require.NoError(t, err)

	chain33Hash := []byte("chain33-hash")
	require.NoError(t, adapter.putTxidMap("btctxid", chain33Hash))
	got, err := adapter.GetChain33HashByTxid("btctxid")
	require.NoError(t, err)
	require.Equal(t, chain33Hash, got)

	const sealA = "1111111111111111111111111111111111111111111111111111111111111111:0"
	const sealB = "2222222222222222222222222222222222222222222222222222222222222222:1"
	require.NoError(t, adapter.persistStickySeal(chain33Hash, []string{sealA, sealB}))
	// 集合按 outpoint 字典序规范化（与输入顺序无关），便于逐字节比较。
	require.Equal(t, sealA+","+sealB, adapter.GetStickySeal(chain33Hash))
	require.NoError(t, adapter.persistStickySeal(chain33Hash, []string{sealB, sealA}))
	require.Equal(t, sealA+","+sealB, adapter.GetStickySeal(chain33Hash))

	// 已存在则绝不覆盖：换一组 seal 重试必须失败（E9：否则同一笔 burn 会被换成另一组 seal 再付一次）。
	err = adapter.persistStickySeal(chain33Hash, []string{sealA})
	require.Error(t, err)
	class, unrecoverable := IsUnrecoverableWithdraw(err)
	require.True(t, unrecoverable, "err=%v", err)
	require.Equal(t, unrecoverableClassStickySealMismatch, class)
	require.Equal(t, sealA+","+sealB, adapter.GetStickySeal(chain33Hash), "记录不得被覆盖")

	// 算不出绑定的 seal（空集）一律拒绝：否则本记录与签名侧核对都形同虚设。
	err = adapter.persistStickySeal([]byte("another-hash"), nil)
	require.Error(t, err)
	_, unrecoverable = IsUnrecoverableWithdraw(err)
	require.True(t, unrecoverable, "err=%v", err)
	require.Empty(t, adapter.GetStickySeal([]byte("another-hash")))
}

// Test_Withdraw_UnrecoverableClassification 锁住"该提现永远不可能成功"的判定（A1 生产侧）：
//   - 新版侧车在 gRPC 层显式标记 FailedPrecondition；
//   - 只回文本的侧车按固定措辞兜底（账本重建 → 资产被重发 → pending 的 invoice 指向老 asset id）；
//   - 暂时性失败（侧车持仓不足，后续充值可补）必须仍然可重试，不能误判成永久失败。
func Test_Withdraw_UnrecoverableClassification(t *testing.T) {
	cases := []struct {
		name          string
		buildErr      error
		wantClass     string
		unrecoverable bool
	}{
		{
			name:          "sidecar marks failed-precondition (invoice contract mismatch)",
			buildErr:      status.Error(codes.FailedPrecondition, "invoice contract rgb:aaa != asset contract rgb:bbb"),
			wantClass:     unrecoverableClassAssetMismatch,
			unrecoverable: true,
		},
		{
			name:          "legacy sidecar, text only (invoice contract mismatch)",
			buildErr:      errors.New("rpc error: code = Unknown desc = invoice contract rgb:aaa != asset contract rgb:bbb"),
			wantClass:     unrecoverableClassAssetMismatch,
			unrecoverable: true,
		},
		{
			name:          "legacy sidecar, text only (asset not issued)",
			buildErr:      errors.New("asset USDT not issued"),
			wantClass:     unrecoverableClassAssetGone,
			unrecoverable: true,
		},
		{
			name:          "transient: insufficient seals is retryable",
			buildErr:      errors.New("insufficient USDT: need 500000, have 0 (across 0 minted seals)"),
			unrecoverable: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := NewMockSidecar()
			mock.BuildErr = tc.buildErr
			adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
			defer cleanup()

			_, err := adapter.WithdrawFlow(context.Background(), &WithdrawRequest{
				Chain33TxHash:    []byte("chain33-withdraw-hash"),
				Amount:           500000,
				RecipientInvoice: "rgb:invoice",
				AssetSymbol:      "RGB20_USDT",
			})
			require.Error(t, err)
			class, ok := IsUnrecoverableWithdraw(err)
			require.Equal(t, tc.unrecoverable, ok, "err=%v", err)
			require.Equal(t, tc.wantClass, class)
		})
	}
}
