package neutrino

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	_ "github.com/btcsuite/btcwallet/walletdb/bdb"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

/*
 * C2（桥侧 P2WSH 配套）的测试。
 *
 * 派生向量与 C1 **同源**：直接读 plugin/dapp/rgbx/types/testdata/p2wsh_deposit_vectors.json
 * （C1 的冻结向量，Go 桥/Go 合约/Rust 侧车共用）。桥侧不许另造一组向量 —— 否则"三方一致"
 * 这件事就没有共同的锚了。
 */

const depositVectorsPath = "../../../../rgbx/types/testdata/p2wsh_deposit_vectors.json"

type depositVector struct {
	Name      string `json:"name"`
	UserID    string `json:"userID"`
	TssPubKey string `json:"tssPubKey"`
	// TssPrivKey 仅用于**可复现的花费验签**（C1 的 p2wsh_deposit_spend_test.go 与 C3 的
	// tss_psbt_p2wsh_test.go），是向量里公开的测试私钥，禁止用于任何真实资产。
	TssPrivKey    string            `json:"tssPrivKey"`
	WitnessScript string            `json:"witnessScript"`
	Program       string            `json:"programSHA256"`
	PkScript      string            `json:"pkScript"`
	Addresses     map[string]string `json:"addresses"`
}

func loadDepositVectors(t *testing.T) []depositVector {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(depositVectorsPath))
	require.NoError(t, err, "读 C1 的冻结向量失败（路径变了就要同步改这里）")
	var doc struct {
		Spec    string          `json:"spec"`
		Vectors []depositVector `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Equal(t, rtypes.P2WSHDepositSpecV1, doc.Spec, "向量文件的规格标签必须与链上实现一致")
	require.NotEmpty(t, doc.Vectors)
	return doc.Vectors
}

func vectorPub(t *testing.T, v depositVector) []byte {
	t.Helper()
	pub, err := hex.DecodeString(v.TssPubKey)
	require.NoError(t, err)
	return pub
}

// ---- 阶段 2a：按需 import + 地址与冻结向量同源 ----

func newTestWallet(t *testing.T, pub *btcec.PublicKey, cfg config) (*btcWallet, walletdb.DB, walletdb.DB) {
	t.Helper()
	params := chaincfg.RegressionNetParams
	dir := t.TempDir()
	_, walletDB, err := openWalletDB(dir, "btcwallet.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = walletDB.Close() })
	pubPass := []byte("hello")
	require.NoError(t, wallet.CreateWatchingOnly(walletDB, pubPass, &params, time.Now()))
	w, err := wallet.Open(walletDB, pubPass, nil, &params, 0)
	require.NoError(t, err)
	_, neutrinoDB, err := openWalletDB(dir, "neutrino.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = neutrinoDB.Close() })

	b := &btcWallet{
		Wallet:      w,
		db:          walletDB,
		chainParams: params,
		client: &neutrinoClient{
			tss:         &tssService{tssPublicKey: pub},
			cfg:         cfg,
			deposits:    newDepositScriptSet(),
			neutrinoCfg: neutrino.Config{Database: neutrinoDB},
		},
	}
	// 与生产一致：官方节点的 watch 集落在钱包库（导入与登记同一事务），client.bw 指回自己。
	b.client.bw = b
	return b, walletDB, neutrinoDB
}

// TestEnsureUserDepositScript_matchesFrozenVector 桥发放的地址必须逐字节等于 C1 冻结向量里
// 同一 (userID, tssPub) 的 regtest 地址，且钱包真的把它导入并订阅了。
func TestEnsureUserDepositScript_matchesFrozenVector(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	var notified []btcutil.Address
	b, _, _ := newTestWallet(t, pub, config{})
	b.notifyFn = func(addrs []btcutil.Address) error {
		notified = append(notified, addrs...)
		return nil
	}

	addr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)
	assert.Equal(t, v.Addresses["regtest"], addr, "桥发放的地址必须与冻结向量一致（与 C1 同源）")

	// 钱包确实"看见"了这条脚本：地址管理器里有它，且它的 pkScript 就是链上会比对的 program。
	info, err := b.Wallet.AddressInfo(mustWitnessAddr(t, addr))
	require.NoError(t, err, "地址必须已导入钱包地址管理器")
	assert.Equal(t, waddrmgr.WitnessScript, info.AddrType())
	assert.Equal(t, v.PkScript, hex.EncodeToString(mustPkScript(info.Address())),
		"导入的脚本必须派生出向量里的 program（导入错脚本=收不到钱）")
	require.Len(t, notified, 1, "新脚本必须订阅给链客户端")
	assert.Equal(t, addr, notified[0].String())

	// 幂等：重复请求不会再 import/订阅一次，watch 集也不增长。
	addrAgain, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)
	assert.Equal(t, addr, addrAgain)
	assert.Len(t, notified, 1, "重复请求不得重复订阅")
	assert.Equal(t, 1, b.client.deposits.size())
}

// TestEnsureUserDepositScript_persistsAndReloads 重启后 watch 集从 neutrino.db 载入并重新导入。
func TestEnsureUserDepositScript_persistsAndReloads(t *testing.T) {
	vectors := loadDepositVectors(t)
	v1, v2 := vectors[0], vectors[1]
	pub, err := btcec.ParsePubKey(vectorPub(t, v1))
	require.NoError(t, err)
	params := chaincfg.RegressionNetParams

	b, walletDB, neutrinoDB := newTestWallet(t, pub, config{})
	b.notifyFn = func([]btcutil.Address) error { return nil }
	addr1, err := b.ensureUserDepositScript(v1.UserID)
	require.NoError(t, err)
	addr2, err := b.ensureUserDepositScript(v2.UserID)
	require.NoError(t, err)
	// 第二个 userID 用的是**同一个**群公钥（钱包只有一把），所以与向量的地址不相等
	// （向量 v2 配的是它自己的 tssPub）—— 这里比的是同一份派生函数的输出。
	want2, err := rtypes.DeriveDepositAddress(v2.UserID, pub.SerializeCompressed(), &params)
	require.NoError(t, err)
	require.Equal(t, want2, addr2)
	require.NotEqual(t, addr1, addr2, "不同 userID 必须得到不同地址")
	require.Equal(t, 2, b.client.deposits.size())

	// 模拟重启：同一批 DB 上新建一个 btcWallet，载入 watch 集。
	w, err := wallet.Open(walletDB, []byte("hello"), nil, &params, 0)
	require.NoError(t, err)
	reloaded := &btcWallet{
		Wallet:      w,
		db:          walletDB,
		chainParams: params,
		client: &neutrinoClient{
			tss:         &tssService{tssPublicKey: pub},
			cfg:         config{},
			deposits:    newDepositScriptSet(),
			neutrinoCfg: neutrino.Config{Database: neutrinoDB},
		},
	}
	reloaded.client.bw = reloaded
	// 模拟官方节点：载入时要把脚本重新导入钱包（测试里链客户端没起，订阅用注入的 notifyFn）。
	reloaded.client.depositImporter = func(ws [][]byte) error {
		_, err := reloaded.importDepositWitnessScripts(ws)
		return err
	}
	reloaded.notifyFn = func([]btcutil.Address) error { return nil }
	reloaded.client.loadDepositScripts()
	assert.Equal(t, 2, reloaded.client.deposits.size(), "重启后 watch 集必须从钱包库恢复")
	userID, ok := reloaded.client.deposits.lookupUser(mustPkScriptHex(t, addr1, &params))
	assert.True(t, ok)
	assert.Equal(t, v1.UserID, userID)

	// 换成另一把群公钥（re-DKG 后）：旧条目全部作废，载入时必须跳过而不是继续 watch。
	otherPriv, _ := btcec.PrivKeyFromBytes([]byte{0x77})
	reloaded.client.tss.tssPublicKey = otherPriv.PubKey()
	reloaded.client.deposits = newDepositScriptSet()
	reloaded.client.loadDepositScripts()
	assert.Equal(t, 0, reloaded.client.deposits.size(), "旧世代的 watch 条目必须被跳过（地址已作废）")
}

// TestEnsureUserDepositScript_oneCommitForWalletAndRegistry 一次发放后，钱包 watch 与登记必须
// 同时可见，而且两者都落在钱包库里（同一个 bolt 事务，O6）。
func TestEnsureUserDepositScript_oneCommitForWalletAndRegistry(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	b, _, neutrinoDB := newTestWallet(t, pub, config{})
	b.notifyFn = func([]btcutil.Address) error { return nil }

	addr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)

	// 钱包侧：脚本已导入地址管理器。
	_, err = b.Wallet.AddressInfo(mustWitnessAddr(t, addr))
	require.NoError(t, err, "地址必须已导入钱包地址管理器")

	// 登记侧：主库（钱包库）里能按 userID 读到**两条** program（BTC 充值 + RGB seal），且旧库不再增长。
	pkScript, err := hex.DecodeString(v.PkScript)
	require.NoError(t, err)
	rgbPkScript, err := rtypes.DeriveRgbSealPkScript(v.UserID, pub.SerializeCompressed())
	require.NoError(t, err)
	primary, err := readDepositScriptEntries(b.db)
	require.NoError(t, err)
	require.Len(t, primary, 2, "发放一次应写 BTC 充值脚本与 RGB seal 脚本各一条")
	byKind := map[uint32]depositScriptEntry{}
	for _, e := range primary {
		byKind[e.kind] = e
	}
	require.Contains(t, byKind, depositScriptKindBtc)
	require.Contains(t, byKind, depositScriptKindRgbSeal)
	assert.Equal(t, v.UserID, byKind[depositScriptKindBtc].userID)
	assert.Equal(t, pkScript, byKind[depositScriptKindBtc].pkScript)
	assert.Equal(t, rgbPkScript, byKind[depositScriptKindRgbSeal].pkScript)

	legacy, err := readDepositScriptEntries(neutrinoDB)
	require.NoError(t, err)
	assert.Empty(t, legacy, "新写入不得再落旧库（否则又会变回两次提交）")
}

// TestImportAndSaveDepositScript_rollsBackOnPersistFailure 模拟事务的第二段（登记写入）
// 失败：钱包导入必须一并回滚，不能出现"钱包导入了但 watch 集没记"的半状态。
func TestImportAndSaveDepositScript_rollsBackOnPersistFailure(t *testing.T) {
	pub, err := btcec.ParsePubKey(vectorPub(t, loadDepositVectors(t)[0]))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	b.notifyFn = func([]btcutil.Address) error { return nil }

	userID := "1RollbackUserForTheSameGroupKey"
	ws, err := rtypes.DeriveDepositWitnessScript(userID, pub.SerializeCompressed())
	require.NoError(t, err)
	pkScript, err := rtypes.DeriveDepositPkScript(userID, pub.SerializeCompressed())
	require.NoError(t, err)
	addr, err := rtypes.DeriveDepositAddress(userID, pub.SerializeCompressed(), &b.chainParams)
	require.NoError(t, err)

	// 空 userID 让事务的第二段（bucket.Put）返回 ErrKeyRequired —— 导入已经在这个事务里执行过，
	// 整笔必须回滚。
	_, err = b.importAndSaveDepositScript("", ws, pkScript)
	require.Error(t, err)

	_, err = b.Wallet.AddressInfo(mustWitnessAddr(t, addr))
	require.Error(t, err, "事务失败后钱包不得留下导入的脚本")
	stored, err := readDepositScriptEntries(b.db)
	require.NoError(t, err)
	assert.Empty(t, stored, "事务失败后登记不得留下任何条目")
}

// TestEnsureUserDepositScript_rejectsBadRequests 输入校验与上限：拿不到地址就必须报错，
// 绝不能返回一个"没被 watch 的地址"。
func TestEnsureUserDepositScript_rejectsBadRequests(t *testing.T) {
	vectors := loadDepositVectors(t)
	pub, err := btcec.ParsePubKey(vectorPub(t, vectors[0]))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{MaxWatchedDepositScripts: 1})
	b.notifyFn = func([]btcutil.Address) error { return nil }

	_, err = b.ensureUserDepositScript("")
	assert.Error(t, err, "空 userID")
	_, err = b.ensureUserDepositScript("0000000000000000000000000000000000000000000000000000000000000000:0")
	assert.Error(t, err, "UTXO 形态不是合法充值 userID（链上同样拒）")
	_, err = b.ensureUserDepositScript("not-a-chain33-address")
	assert.Error(t, err, "非法 chain33 地址")

	// userID 超过最小 push 上限（75 字节）时派生失败，不得发出地址。
	_, err = b.ensureUserDepositScript(string(make([]byte, rtypes.MaxDepositUserIDLen+1)))
	assert.Error(t, err, "超长 userID 无法进入 P2WSH 脚本，必须拒发")

	// 达到 watch 集上限：拒发新地址（明确失败优于静默漏认）。
	_, err = b.ensureUserDepositScript(vectors[0].UserID)
	require.NoError(t, err)
	_, err = b.ensureUserDepositScript(vectors[1].UserID)
	require.Error(t, err, "watch 集满时必须拒发新地址")
	assert.Contains(t, err.Error(), "maxWatchedDepositScripts")

	// DKG 未完成（没有群公钥）时不发地址。
	b2, _, _ := newTestWallet(t, pub, config{})
	b2.notifyFn = func([]btcutil.Address) error { return nil }
	b2.client.tss.tssPublicKey = nil
	_, err = b2.ensureUserDepositScript(vectors[0].UserID)
	assert.Error(t, err)
}

// ---- 阶段 2b：归因（按派生 program 反解 userID，不依赖 OP_RETURN）----

func newAttributionWallet(t *testing.T, vectors []depositVector) (*btcWallet, []byte, []byte) {
	t.Helper()
	pub, err := btcec.ParsePubKey(vectorPub(t, vectors[0]))
	require.NoError(t, err)
	params := chaincfg.RegressionNetParams
	b := &btcWallet{
		chainParams: params,
		client:      &neutrinoClient{deposits: newDepositScriptSet()},
	}
	for _, v := range vectors[:2] {
		script, derr := rtypes.DeriveDepositPkScript(v.UserID, pub.SerializeCompressed())
		require.NoError(t, derr)
		b.client.deposits.add(v.UserID, script)
	}
	return b, pub.SerializeCompressed(), pub.SerializeUncompressed()
}

func depositPkScript(t *testing.T, userID string, pub []byte) []byte {
	t.Helper()
	script, err := rtypes.DeriveDepositPkScript(userID, pub)
	require.NoError(t, err)
	return script
}

// TestAnalyzeTransaction_attributesDepositByDerivedScript 充值归因只看"付给了谁的派生脚本"：
// 不带任何 OP_RETURN 也必须归到正确的 userID（这是硬切后唯一的绑定）。
func TestAnalyzeTransaction_attributesDepositByDerivedScript(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, pub, _ := newAttributionWallet(t, vectors)
	user1, user2 := vectors[0].UserID, vectors[1].UserID

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(120_000, depositPkScript(t, user1, pub))) // 充值输出
	tx.AddTxOut(wire.NewTxOut(50_000, mustPkScriptOfAddr(t, "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080", &b.chainParams)))

	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 1, "付给用户充值脚本的交易必须被认成充值")
	assert.Equal(t, transactionTypeDeposit, pendings[0].txType)
	assert.Equal(t, user1, pendings[0].chain33DepositAddress, "必须归到派生脚本对应的 userID")
	assert.Equal(t, btcutil.Amount(120_000), pendings[0].depositAmount)

	// 付给 user2 的脚本 → 只能归到 user2（换人不能错认）。
	tx2 := wire.NewMsgTx(wire.TxVersion)
	tx2.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 0}, nil, nil))
	tx2.AddTxOut(wire.NewTxOut(7_000, depositPkScript(t, user2, pub)))
	hash2 := tx2.TxHash()
	pendings2 := b.analyzeTransaction(&hash2, tx2)
	require.Len(t, pendings2, 1)
	assert.Equal(t, user2, pendings2[0].chain33DepositAddress)
	assert.Equal(t, btcutil.Amount(7_000), pendings2[0].depositAmount)
}

// TestAnalyzeTransaction_depositDoesNotDependOnOpReturn 归因不依赖 OP_RETURN：
//   - 有派生脚本输出、没有 OP_RETURN → 充值（上一条用例已覆盖，这里再显式断言一次）；
//   - 有 `rgbx:deposit:` OP_RETURN 但钱付给主池脚本 → **不是充值**（OP_RETURN 不再是承诺）；
//   - 有派生脚本输出、同时又带 deposit OP_RETURN → 仍然按脚本归因。
func TestAnalyzeTransaction_depositDoesNotDependOnOpReturn(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, pub, _ := newAttributionWallet(t, vectors)
	user1 := vectors[0].UserID
	// 主池脚本（P2WPKH）：硬切后不再是充值地址。
	poolAddr, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &b.chainParams)
	require.NoError(t, err)
	b.tssPkScript = mustPkScript(poolAddr)

	depositOpReturn, err := txscript.NullDataScript([]byte("rgbx:deposit:" + user1))
	require.NoError(t, err)

	// ① OP_RETURN 冒充充值承诺，但钱付给了主池 → 不是充值。
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x03}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(9_000, b.tssPkScript))
	tx.AddTxOut(wire.NewTxOut(0, depositOpReturn))
	hash := tx.TxHash()
	assert.Empty(t, b.analyzeTransaction(&hash, tx),
		"OP_RETURN 不再是充值承诺：钱没付给派生脚本就不能算充值")

	// ② 钱付给了派生脚本、同时带 deposit OP_RETURN → 归因仍来自脚本（不是 OP_RETURN）。
	tx2 := wire.NewMsgTx(wire.TxVersion)
	tx2.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x04}, Index: 0}, nil, nil))
	tx2.AddTxOut(wire.NewTxOut(9_000, depositPkScript(t, user1, pub)))
	tx2.AddTxOut(wire.NewTxOut(0, depositOpReturn))
	hash2 := tx2.TxHash()
	pendings := b.analyzeTransaction(&hash2, tx2)
	require.Len(t, pendings, 1)
	assert.Equal(t, user1, pendings[0].chain33DepositAddress)
	assert.Equal(t, btcutil.Amount(9_000), pendings[0].depositAmount)
}

// TestAnalyzeTransaction_multiUserDeposit 一笔 tx 付给多个用户的充值脚本：链上按
// (btc txid, depositAddress) 去重，每个命中用户各生成一条 pending，金额为该用户脚本收到的
// 金额之和，并按 userID 确定顺序排列。
func TestAnalyzeTransaction_multiUserDeposit(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, pub, _ := newAttributionWallet(t, vectors)
	user1, user2 := vectors[0].UserID, vectors[1].UserID
	require.Less(t, user1, user2, "test vectors keep user1 < user2 for deterministic ordering")

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x05}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_000, depositPkScript(t, user1, pub)))
	tx.AddTxOut(wire.NewTxOut(2_500, depositPkScript(t, user1, pub)))
	tx.AddTxOut(wire.NewTxOut(5_000, depositPkScript(t, user2, pub)))
	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 2, "every paying user gets its own pending")
	assert.Equal(t, user1, pendings[0].chain33DepositAddress)
	assert.Equal(t, btcutil.Amount(3_500), pendings[0].depositAmount, "outputs to one user are summed")
	assert.Equal(t, user2, pendings[1].chain33DepositAddress)
	assert.Equal(t, btcutil.Amount(5_000), pendings[1].depositAmount)
}

// TestHandleTransaction_multiUserDepositKeepsSeparatePending 同一 BTC tx 的多条 pending 按
// (txHash, depositAddress) 分别缓存、互相不覆盖；重复通知不重复添加；未确认通知会重置各自状态。
func TestHandleTransaction_multiUserDepositKeepsSeparatePending(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, pub, _ := newAttributionWallet(t, vectors)
	b.pendingTxs = make(map[btcPendingKey]*btcPendingTx)
	user1, user2 := vectors[0].UserID, vectors[1].UserID

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x0a}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_000, depositPkScript(t, user1, pub)))
	tx.AddTxOut(wire.NewTxOut(5_000, depositPkScript(t, user2, pub)))
	hash := tx.TxHash()
	blockHash := chainhash.Hash{0xbb}
	summary := &wallet.TransactionSummary{Hash: &hash, Tx: tx}

	b.handleTransaction(summary, 100, blockHash)
	require.Len(t, b.pendingTxs, 2, "both deposits must be cached independently")
	key1 := depositPendingKey(hash, user1, 1_000, depositPkScript(t, user1, pub))
	key2 := depositPendingKey(hash, user2, 5_000, depositPkScript(t, user2, pub))
	p1 := b.pendingTxs[key1]
	p2 := b.pendingTxs[key2]
	require.NotNil(t, p1)
	require.NotNil(t, p2)
	assert.Equal(t, btcutil.Amount(1_000), p1.depositAmount)
	assert.Equal(t, btcutil.Amount(5_000), p2.depositAmount)
	assert.Equal(t, int32(100), p1.blockHeight)
	assert.Equal(t, int32(100), p2.blockHeight)

	// Duplicate notification must not add entries nor overwrite each other.
	b.handleTransaction(summary, 101, blockHash)
	require.Len(t, b.pendingTxs, 2)
	assert.Equal(t, int32(101), b.pendingTxs[key1].blockHeight)
	assert.Equal(t, int32(101), b.pendingTxs[key2].blockHeight)

	// Unmined notification resets every pending entry for the tx.
	b.handleUnminedTransaction(hash)
	for _, key := range []btcPendingKey{key1, key2} {
		p := b.pendingTxs[key]
		require.NotNil(t, p)
		assert.Equal(t, int32(-1), p.blockHeight)
		assert.False(t, p.notified)
	}
}

// TestAnalyzeTransaction_withdrawStillUsesCommitment 提现路径不变：主池输入 + 非主池输出 +
// `rgbx:withdraw:<txhash>` 承诺才认提现；OP_RETURN 格式不符时不给链上提现哈希。
func TestAnalyzeTransaction_withdrawStillUsesCommitment(t *testing.T) {
	vectors := loadDepositVectors(t)
	b, _, _ := newAttributionWallet(t, vectors)
	priv, _ := btcec.PrivKeyFromBytes([]byte{0x31})
	b.tssPubKey = priv.PubKey()

	withdrawHash := make([]byte, 32)
	for i := range withdrawHash {
		withdrawHash[i] = byte(i)
	}
	commitment, err := txscript.NullDataScript(append([]byte(withdrawOpReturnPrefix), withdrawHash...))
	require.NoError(t, err)
	dest := mustPkScriptOfAddr(t, "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080", &b.chainParams)

	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{0x06}, Index: 0},
		Witness:          [][]byte{{0x01}, b.tssPubKey.SerializeCompressed()},
	})
	tx.AddTxOut(wire.NewTxOut(30_000, dest))
	tx.AddTxOut(wire.NewTxOut(0, commitment))
	hash := tx.TxHash()
	pendings := b.analyzeTransaction(&hash, tx)
	require.Len(t, pendings, 1)
	assert.Equal(t, transactionTypeWithdraw, pendings[0].txType)
	assert.Equal(t, withdrawHash, pendings[0].chain33WithdrawTxHash)

	// 同一笔但 OP_RETURN 不是提现承诺（充值前缀）→ 不能当成提现哈希。
	badCommitment, err := txscript.NullDataScript([]byte("rgbx:deposit:" + vectors[0].UserID))
	require.NoError(t, err)
	tx2 := wire.NewMsgTx(wire.TxVersion)
	tx2.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{0x07}, Index: 0},
		Witness:          [][]byte{{0x01}, b.tssPubKey.SerializeCompressed()},
	})
	tx2.AddTxOut(wire.NewTxOut(30_000, dest))
	tx2.AddTxOut(wire.NewTxOut(0, badCommitment))
	hash2 := tx2.TxHash()
	pendings2 := b.analyzeTransaction(&hash2, tx2)
	require.Len(t, pendings2, 1)
	assert.Equal(t, transactionTypeWithdraw, pendings2[0].txType)
	assert.Empty(t, pendings2[0].chain33WithdrawTxHash, "非提现承诺的 OP_RETURN 不得被当成提现哈希")
}

// TestValidatePendingDeposit 待提交充值的门控：归属必须是派生反解出来的 chain33 地址。
func TestValidatePendingDeposit(t *testing.T) {
	vectors := loadDepositVectors(t)
	valid := &btcPendingTx{
		tx:                    wire.NewMsgTx(wire.TxVersion),
		depositAmount:         1_000,
		chain33DepositAddress: vectors[0].UserID,
	}
	require.NoError(t, validatePendingDeposit(valid))

	cases := []struct {
		name string
		tx   *btcPendingTx
	}{
		{"nil", nil},
		{"no tx", &btcPendingTx{depositAmount: 1, chain33DepositAddress: vectors[0].UserID}},
		{"zero amount", &btcPendingTx{tx: valid.tx, chain33DepositAddress: vectors[0].UserID}},
		{"no attribution", &btcPendingTx{tx: valid.tx, depositAmount: 1}},
		{"utxo form attribution", &btcPendingTx{tx: valid.tx, depositAmount: 1,
			chain33DepositAddress: "0000000000000000000000000000000000000000000000000000000000000000:0"}},
		{"garbage attribution", &btcPendingTx{tx: valid.tx, depositAmount: 1, chain33DepositAddress: "garbage"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Error(t, validatePendingDeposit(tc.tx))
		})
	}
}

// TestBuildWithdrawTx_refusesUserDepositScript 冻结不变式：桥的自有付款不得落到用户充值脚本上
// （否则收款用户能把那笔付款当充值证明再铸一次）。提现侧按 watch 集直接拒付。
func TestBuildWithdrawTx_refusesUserDepositScript(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)
	b, _, _ := newTestWallet(t, pub, config{})
	b.notifyFn = func([]btcutil.Address) error { return nil }
	addr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)

	depositAddr := addr
	_, _, _, err = b.buildWithdrawTx(&withdrawRequest{toAddress: depositAddr, amount: 10_000, feeRate: 1})
	require.Error(t, err, "付给用户充值脚本的提现必须被拒")
	assert.Contains(t, err.Error(), "deposit script")

	// 普通地址（非 watch 集）不会被这条护栏挡住 —— 走到"钱不够"而不是"护栏"。
	_, _, _, err = b.buildWithdrawTx(&withdrawRequest{
		toAddress: "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080", amount: 10_000, feeRate: 1})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "deposit script")
}

// ---- 小工具 ----

func mustPkScriptOfAddr(t *testing.T, addrStr string, params *chaincfg.Params) []byte {
	t.Helper()
	addr, err := btcutil.DecodeAddress(addrStr, params)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	return script
}

func mustWitnessAddr(t *testing.T, addrStr string) btcutil.Address {
	t.Helper()
	addr, err := btcutil.DecodeAddress(addrStr, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	return addr
}

func mustPkScriptHex(t *testing.T, addrStr string, params *chaincfg.Params) []byte {
	t.Helper()
	return mustPkScriptOfAddr(t, addrStr, params)
}

// TestEnsureUserDepositScript 充值地址的派生与 watch 集导入：地址必须与冻结向量一致，
// 重复导入幂等，非法 userID / 未完成 DKG 都必须是明确错误（绝不返回一个没被 watch 的地址）。
func TestEnsureUserDepositScript(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)
	b, _, _ := newTestWallet(t, pub, config{})
	b.notifyFn = func([]btcutil.Address) error { return nil }

	addr, err := b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)
	assert.Equal(t, v.Addresses["regtest"], addr, "派生的地址必须与冻结向量一致")
	assert.Equal(t, 1, b.client.deposits.size())

	// 幂等：同一个地址再次导入不增长 watch 集。
	addr, err = b.ensureUserDepositScript(v.UserID)
	require.NoError(t, err)
	assert.Equal(t, v.Addresses["regtest"], addr)
	assert.Equal(t, 1, b.client.deposits.size(), "重复导入不得让 watch 集增长")

	// 非法 userID：明确失败。
	_, err = b.ensureUserDepositScript("not-an-address")
	require.Error(t, err)
	assert.Equal(t, 1, b.client.deposits.size(), "失败请求不得改变 watch 集")
}

// ---- 阶段 C4：跨节点 watch 集分发 ----

// TestMergeRemoteDepositScripts_learnsAnotherNodesEntry 跨节点补齐的核心：
// 侧车回带的**并集**里可以有一条本节点从没发放过的地址 —— 只要它按 (userID, 本节点的 tssPub)
// 能重新派生出同一个 program，就必须被收下（这正是签名节点"各自必须持有登记"的落地方式）。
func TestMergeRemoteDepositScripts_learnsAnotherNodesEntry(t *testing.T) {
	vectors := loadDepositVectors(t)
	v2 := vectors[1]
	pub, err := btcec.ParsePubKey(vectorPub(t, v2))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	b.client.depositImporter = func(ws [][]byte) error { _, err := b.importDepositWitnessScripts(ws); return err }
	var notified []btcutil.Address
	b.notifyFn = func(addrs []btcutil.Address) error {
		notified = append(notified, addrs...)
		return nil
	}
	require.Equal(t, 0, b.client.deposits.size())

	pkScript, err := hex.DecodeString(v2.PkScript)
	require.NoError(t, err)
	b.client.mergeRemoteDepositScripts([]*pb.DepositScriptEntry{
		{UserId: v2.UserID, PkScript: pkScript},
	})

	require.Equal(t, 1, b.client.deposits.size(), "别的节点发放过的条目必须被收下")
	userID, ok := b.client.deposits.lookupUser(pkScript)
	assert.True(t, ok, "收下之后，反解归属必须能命中（充值归因/签名归属核对都靠它）")
	assert.Equal(t, v2.UserID, userID)
	require.Len(t, notified, 1, "官方节点必须把新脚本导入钱包并订阅")
	assert.Equal(t, v2.Addresses["regtest"], notified[0].String())

	// 幂等：同一条重复推来不会重复 import/订阅/watch 增长。
	b.client.mergeRemoteDepositScripts([]*pb.DepositScriptEntry{
		{UserId: v2.UserID, PkScript: pkScript},
	})
	assert.Equal(t, 1, b.client.deposits.size())
	assert.Len(t, notified, 1)
}

// TestMergeRemoteDepositScripts_skipsMismatchedEntries 反向验证：推送内容**不被采信**。
// 一份与自己群公钥/模板对不上的条目（换过钥、或对方写坏了）必须被丢掉 —— 收下它等于把一个
// 本节点根本花不掉的脚本记成"用户充值脚本"，让签名节点为不可花费的 UTXO 背书。
func TestMergeRemoteDepositScripts_skipsMismatchedEntries(t *testing.T) {
	vectors := loadDepositVectors(t)
	v1, v2 := vectors[0], vectors[1]
	pub, err := btcec.ParsePubKey(vectorPub(t, v1))
	require.NoError(t, err)

	b, _, _ := newTestWallet(t, pub, config{})
	var notified []btcutil.Address
	b.notifyFn = func(addrs []btcutil.Address) error {
		notified = append(notified, addrs...)
		return nil
	}
	// v2 的 program 是用 v1 的公钥派生不出来的（向量 1 的 userID 配向量 0 的公钥）。
	pkScriptV2, err := hex.DecodeString(v2.PkScript)
	require.NoError(t, err)
	b.client.mergeRemoteDepositScripts([]*pb.DepositScriptEntry{
		{UserId: v2.UserID, PkScript: pkScriptV2},
		{}, // 空条目
		{UserId: "not-an-address", PkScript: pkScriptV2},
	})
	assert.Equal(t, 0, b.client.deposits.size(), "对不上的条目一条都不能落地")
	assert.Empty(t, notified, "被丢弃的条目不得触发钱包导入")
}

// TestDepositScriptSetEntriesRoundTrip 下发前要把 watch 集导出成 (userID, pkScript) 列表，
// 导出必须与入库时逐字节一致（下发的是字节，错一个字节侧车就核对不过）。
func TestDepositScriptSetEntriesRoundTrip(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pkScript, err := hex.DecodeString(v.PkScript)
	require.NoError(t, err)

	s := newDepositScriptSet()
	s.add(v.UserID, pkScript)
	entries := s.entries()
	require.Len(t, entries, 1)
	assert.Equal(t, v.UserID, entries[0].userID)
	assert.Equal(t, pkScript, entries[0].pkScript, "导出的 pkScript 必须与入库的逐字节一致")
}

// TestMergeRemoteDepositScripts_learnsWithoutAWallet 验证节点（非官方节点）**没有 btcWallet**：
// 它不跑交易监听、看不见充值，但它必须持有同一份登记 —— 它是签名节点，"这个输入脚本是不是用户
// 充值脚本"正是它决定签不签的依据（IsUserDepositScript）。
//
// 这条用例对应一个真实踩过的坑：登记此前挂在 btcWallet 上，而 btcWallet 只在官方节点创建，
// 于是跨节点分发形同虚设 —— 扫集/提现的 PSBT 到了验证节点全被拒签（"not a registered user
// deposit script"），GG18 超时，钱出不来。
func TestMergeRemoteDepositScripts_learnsWithoutAWallet(t *testing.T) {
	vectors := loadDepositVectors(t)
	v := vectors[0]
	pub, err := btcec.ParsePubKey(vectorPub(t, v))
	require.NoError(t, err)

	n := &neutrinoClient{
		tss:      &tssService{tssPublicKey: pub},
		cfg:      config{},
		deposits: newDepositScriptSet(),
	}
	pkScript, err := hex.DecodeString(v.PkScript)
	require.NoError(t, err)

	// 没有 depositImporter（= 没有钱包在 watch）：登记照样要落地。
	n.mergeRemoteDepositScripts([]*pb.DepositScriptEntry{{UserId: v.UserID, PkScript: pkScript}})
	assert.Equal(t, 1, n.deposits.size(), "没有钱包的验证节点也必须持有登记")
	userID, ok := n.IsUserDepositScript(pkScript)
	assert.True(t, ok, "签名节点认不出用户充值脚本 ⇒ 花这笔 UTXO 的交易会被它拒签")
	assert.Equal(t, v.UserID, userID)

	// 同一份登记在**官方节点**上则还要真的导入钱包（它得看得见那笔充值）。
	b, _, _ := newTestWallet(t, pub, config{})
	var notified []btcutil.Address
	b.notifyFn = func(addrs []btcutil.Address) error {
		notified = append(notified, addrs...)
		return nil
	}
	b.client.depositImporter = func(ws [][]byte) error {
		_, err := b.importDepositWitnessScripts(ws)
		return err
	}
	b.client.mergeRemoteDepositScripts([]*pb.DepositScriptEntry{{UserId: v.UserID, PkScript: pkScript}})
	require.Len(t, notified, 1, "官方节点必须把登记里的脚本导入钱包并订阅")
	assert.Equal(t, v.Addresses["regtest"], notified[0].String())
}
