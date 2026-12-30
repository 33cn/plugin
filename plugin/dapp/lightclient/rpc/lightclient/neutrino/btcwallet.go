package neutrino

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
)

const (
	transactionTypeDeposit      string = "deposit"
	transactionTypeWithdraw     string = "withdraw"
	transactionTypeRgb20Deposit string = "rgb20-deposit"
	_                           string = "mergeBalance"
)

const (
	// 默认确认数
	defaultRequiredConfs = 6
	// 最小找零金额（粉尘限制）
	minChangeAmount = 546
	// UTXO锁定时长
	utxoLeaseDuration = 24 * time.Hour
)

const (
	// walletRescanWatchInterval is how often the wallet checks whether its rescan is still
	// making progress.
	walletRescanWatchInterval = 20 * time.Second
	// walletRescanStallTimeout is how long the wallet's synced height may stay unchanged while
	// the chain tip is ahead before the rescan is considered dead.
	walletRescanStallTimeout = 90 * time.Second
	// walletRescanRestartCooldown keeps a restart loop from hammering a rescan that is merely slow.
	walletRescanRestartCooldown = 3 * time.Minute
	// walletRescanReorgDepth bounds how far the restart steps back to find a canonical block when
	// the persisted synced hash is no longer on the chain.
	walletRescanReorgDepth = 6
)

const (
	withdrawOpReturnPrefix    = "rgbx:" + transactionTypeWithdraw + ":"
	withdrawOpReturnDataLen   = len(withdrawOpReturnPrefix) + 32
	withdrawOpReturnScriptLen = 1 + 1 + withdrawOpReturnDataLen
)

const (
	btcwalletMonitorBucket = "rgbx-btcwallet-monitor"
	minPendingHeightKey    = "min-pending-height"
)

// withdrawInputSequence opts every withdrawal input into BIP125 replace-by-fee.
// 0xfffffffd (wire.MaxTxInSequenceNum - 2) is the conventional RBF value used by Bitcoin
// Core's wallet. Locktime stays 0, so this does not enable locktime-based semantics.
//
// nSequence is committed by the sighash and the txid, so this is a network-wide change:
// every bridge node must build and sign the same transaction (fine before launch).
const withdrawInputSequence = wire.MaxTxInSequenceNum - 2

// utxoLockID UTXO锁定ID
var utxoLockID = wtxmgr.LockID{
	'R', 'G', 'B', 'X', '-', 'L', 'O', 'C', 'K',
	'-', 'I', 'D', '-', 'V', '1', '.', '0', '.', '0',
	0, 0, 0, 0,
}

// DepositNotification 充值通知
type DepositNotification struct {
	TxHash       chainhash.Hash
	Amount       btcutil.Amount
	FromAddress  string
	Chain33Addr  string // 绑定的Chain33地址
	OpReturnData string // 原始OP_RETURN数据
}

// WithdrawNotification 提现确认通知
type WithdrawNotification struct {
	TxHash        chainhash.Hash
	ToAddress     string
	Chain33TxHash string // Chain33提现交易哈希
	OpReturnData  string // 原始OP_RETURN数据
}

// withdrawRequest 提现请求
type withdrawRequest struct {
	chain33WithdrawHash []byte
	// assetSymbol is the chain33 pending record's asset symbol (used by audit events).
	assetSymbol string
	amount      btcutil.Amount
	feeRate     btcutil.Amount // sat/byte，0表示使用默认
	toAddress   string
	// generation is the threshold-key generation recorded on the chain33 withdrawal; the
	// transaction spends that generation's main pool UTXOs and pays change back to it.
	generation uint64
	stickyUTXO *UTXO
	// bump 非 nil 表示这是一次"用户请求加价后的替换交易"。构造、校验、签名、广播仍走
	// processWithdrawRequest 同一条路径，只是费率要按 dust 上限封顶并额外做 RBF 校验。
	bump *withdrawBumpContext
}

// withdrawBumpContext 一笔 burn 的加价替换上下文。
//
// requestedFeeRate 是链上加价请求的费率（用户愿望上限）；effectiveFeeRate 由构造阶段按
// "用户输出 >= dust" 封顶后写回，是真正用于签名/校验的费率。appliedFeeRate 是本地已生效的
// 上一版费率（重启后从 DB 恢复），替换必须严格高于它。
type withdrawBumpContext struct {
	requestTxHash    []byte
	requestedFeeRate btcutil.Amount
	appliedFeeRate   btcutil.Amount
	effectiveFeeRate btcutil.Amount
	prevSignedTx     *wire.MsgTx
	prevInputAmounts []int64
}

type btcWallet struct {
	*wallet.Wallet
	client      *neutrinoClient
	chainParams chaincfg.Params
	chainClient chain.Interface
	rpcClient   *rpcclient.Client
	db          walletdb.DB

	minPendingHeight int32
	processedHeight  int32
	// notifyStalledLoggedAt 限流"钱包通知流疑似停摆"的告警，避免每分钟一条。
	notifyStalledLoggedAt time.Time

	// TSS相关
	tssAddress  btcutil.Address
	tssPubKey   *btcec.PublicKey
	tssPkScript []byte // 预计算的TSS地址脚本

	// notifyFn 可选：注入"订阅地址"的实现（默认走 chainClient.NotifyReceived），仅测试用。
	notifyFn func([]btcutil.Address) error

	// 通知channel
	depositChan       chan *btcPendingTx
	withdrawChan      chan *btcPendingTx
	addPendingChan    chan *btcPendingTx
	removePendingChan chan btcPendingKey
	// replacePendingChan 用新版本的替换交易顶替同一 burn 的旧 pending 记录（RBF 加价）。
	// 单独一条 channel：先删后加必须是原子的，否则 replay 可能选中已作废的旧版本。
	replacePendingChan chan *btcPendingTx

	// 配置
	requiredConfs int32

	// 交易监控
	//
	// Key 由 (txHash, depositAddress) 组成：同一笔 BTC 充值交易可能同时付给多个已登记用户，
	// 每个用户各有一条 pending；提现没有 depositAddress（空串），仍按 txHash 唯一。
	// pendingMu 保护 pendingTxs：monitor goroutine 写/遍历/删除，RPC 侧也会读取（pendingTxByHash）。
	// 持锁期间不得做阻塞 RPC 或 channel send。
	pendingMu  sync.RWMutex
	pendingTxs map[btcPendingKey]*btcPendingTx
	rescanDone bool

	// blockCache 按 blockHash 缓存证明所需的块内 txid/时间/高度（见 block_cache.go）。
	// nil 表示不缓存（手工构造的 btcWallet / 测试）；newBtcWallet 会装上默认缓存。
	blockCache *btcBlockCache
	// blockVerboseFn 可选：注入 getblockverbose 实现（默认走 rpcClient），仅测试用。
	blockVerboseFn btcBlockVerboseFetcher
	// coinbaseTxFn 可选：注入按 blockHash 获取 coinbase 原始交易（non-witness 序列化）
	// 的实现（默认走 rpcClient.GetBlock），仅测试用。
	coinbaseTxFn func(*chainhash.Hash) ([]byte, error)
	// txVerboseFn 可选：注入 getrawtransaction(verbose) 实现（默认走 rpcClient），仅测试用。
	txVerboseFn func(*chainhash.Hash) (*btcjson.TxRawResult, error)
	// selectInputsFn 可选：注入提现输入的选择与锁定（默认走钱包 listUnspent + LeaseOutput），仅测试用。
	selectInputsFn func(target, feeRate btcutil.Amount, sticky *UTXO) ([]*UTXO, btcutil.Amount, error)
	// selectMu 串行化**主池 UTXO 的选择与锁定**临界区（list → 过滤有效 lease → 选择 → lease）。
	//
	// BTC 提现（paymentMu）与 RGB20 费输入候选（rgb20 withdrawMu）持有不同的业务锁，彼此不排斥，
	// 但都从这里挑主池 UTXO。若选择过程并发交错，两条路径会选中同一笔 UTXO（LeaseOutput 用同一个
	// utxoLockID，不会拒绝重复租约）。因此在这里统一串行。
	selectMu sync.Mutex
	// 以下四个函数**仅测试注入**：主池 UTXO 列表、当前有效 lease 集合、单笔 lease / release。
	// 生产默认分别走 listUnspent / wtxmgr.ListLockedOutputs / Wallet.LeaseOutput / Wallet.ReleaseOutput。
	listUnspentFn     func() ([]*UTXO, error)
	leasedOutpointsFn func() (map[wire.OutPoint]struct{}, error)
	leasedOutputIDsFn func() (map[wire.OutPoint]wtxmgr.LockID, error)
	leaseOutputFn     func(wire.OutPoint) error
	releaseOutputFn   func(wire.OutPoint) error
	// sendRawTxFn 可选：注入 sendrawtransaction 实现（默认走 rpcClient / chainClient），仅测试用。
	sendRawTxFn func(tx *wire.MsgTx) error
	// walletBirthday is the wallet manager's birthday; walletFreshlyCreated is true when this
	// process created btcwallet.db instead of opening an existing one. Both feed the startup
	// self-check that warns when a fresh wallet cannot see deposits made before it existed.
	walletBirthday       time.Time
	walletFreshlyCreated bool
	// birthdayOnce makes the birthday alert fire at most once, whether it is detected at
	// startup from the persisted header tip or on the first block notification.
	birthdayOnce sync.Once

	// rescanWatchdog tracks whether the wallet's block-notification rescan is making progress.
	// It is only touched from the monitorTransactions goroutine.
	rescanWatchdog rescanWatchdog
	// 以下三个函数**仅测试注入**：钱包同步高度、链 tip 高度、重启发起的动作。
	// 生产默认分别走 Manager.SyncedTo / chainClient.GetBestBlock / restartWalletRescan。
	walletSyncedHeightFn func() int32
	chainTipHeightFn     func() int32
	restartRescanFn      func()
}

// rescanWatchdog decides when a stalled wallet rescan must be restarted.
//
// btcwallet's neutrino rescan is the only path that feeds externally received transactions into
// wtxmgr. If that goroutine exits on a transient query error, btcwallet does not restart it: the
// wallet's synced height freezes while the chain moves on, external deposits never get credited,
// and ListUnspent silently under-reports the main pool. The rescan stays silently dead, so the
// wallet has to notice the frozen height itself.
type rescanWatchdog struct {
	height      int32
	since       time.Time
	lastRestart time.Time
}

// observe records the current wallet/chain heights and reports whether the rescan should be
// restarted. The caller is expected to act on a true return (restart the rescan); this function
// records the restart so a slow rescan gets the cooldown before it is restarted again.
func (w *rescanWatchdog) observe(synced, best int32, now time.Time) bool {
	// Progress, or a wallet that is already at the tip, starts a fresh stall window.
	if synced != w.height || best <= synced {
		w.height = synced
		w.since = now
	}
	if best <= synced || now.Sub(w.since) < walletRescanStallTimeout {
		return false
	}
	if !w.lastRestart.IsZero() && now.Sub(w.lastRestart) < walletRescanRestartCooldown {
		return false
	}
	w.lastRestart = now
	w.since = now
	return true
}

// btcPendingKey identifies one pending transaction entry. A BTC deposit transaction can pay
// several deposit scripts in one tx — different users, or the same user's scripts from different
// key generations. Each script's outputs are one claim keyed by
// (txHash, depositAddress, depositAmount, depositScript), so one generation's outputs are never
// merged into another's and neither is mistaken for the other. Withdrawals have no deposit
// fields (empty/zero), so they stay unique per txHash.
type btcPendingKey struct {
	txHash         chainhash.Hash
	depositAddress string
	depositAmount  btcutil.Amount
	depositScript  string // hex pkScript; distinguishes same-user multi-generation claims
}

func withdrawPendingKey(txHash chainhash.Hash) btcPendingKey {
	return btcPendingKey{txHash: txHash}
}

func depositPendingKey(txHash chainhash.Hash, depositAddress string, amount btcutil.Amount, pkScript []byte) btcPendingKey {
	return btcPendingKey{
		txHash:         txHash,
		depositAddress: depositAddress,
		depositAmount:  amount,
		depositScript:  hex.EncodeToString(pkScript),
	}
}

// pendingKeyOf returns the pending-map key for a pending transaction. Withdraw entries carry
// empty/zero deposit fields, so their key is just the txHash.
func pendingKeyOf(p *btcPendingTx) btcPendingKey {
	if p == nil {
		return btcPendingKey{}
	}
	return btcPendingKey{
		txHash:         p.txHash,
		depositAddress: p.chain33DepositAddress,
		depositAmount:  p.depositAmount,
		depositScript:  hex.EncodeToString(p.depositPkScript),
	}
}

type btcPendingTx struct {
	tx                    *wire.MsgTx
	submitTime            time.Time
	notified              bool
	confirmations         int32
	blockHeight           int32
	blockHash             chainhash.Hash
	txHash                chainhash.Hash
	txType                string // "deposit" or "withdraw"
	depositAmount         btcutil.Amount
	withdrawAmount        btcutil.Amount
	chain33DepositAddress string // Chain33充值地址（= P2WSH 派生里的 userID，由充值脚本反解得到）
	depositPkScript       []byte // 该笔 claim 命中的 P2WSH program（同用户多代脚本各成一条 pending）
	depositGeneration     uint64 // program 所属的代次（仅日志/核对用，链上按金额+脚本选代）
	withdrawAddress       string
	chain33WithdrawTxHash []byte // Chain33提现交易哈希
	// nextResolveAt 限流：链上兜底查询每个 pending 最多每 pendingResolveInterval 一次。
	nextResolveAt time.Time
}

func newBtcWallet(n *neutrinoClient) (*btcWallet, error) {
	bw := &btcWallet{
		client:             n,
		chainParams:        n.neutrinoCfg.ChainParams,
		depositChan:        make(chan *btcPendingTx, 100),
		withdrawChan:       make(chan *btcPendingTx, 100),
		addPendingChan:     make(chan *btcPendingTx, 100),
		removePendingChan:  make(chan btcPendingKey, 100),
		replacePendingChan: make(chan *btcPendingTx, 100),
		requiredConfs:      int32(n.cfg.BlockConfirmations),
		pendingTxs:         make(map[btcPendingKey]*btcPendingTx),
		blockCache:         newBtcBlockCache(defaultBtcBlockCacheSize),
	}

	if n.cfg.BtcRPC.Host != "" {
		connCfg, err := n.cfg.BtcRPC.toConnConfig()
		if err != nil {
			log.Error("newBtcWallet btc rpc conn config error", "err", err)
			return nil, err
		}
		rpcCli, err := rpcclient.New(connCfg, nil)
		if err != nil {
			log.Error("newBtcWallet create btc rpc client error", "err", err)
			return nil, err
		}
		bw.rpcClient = rpcCli
	}

	configuredBirthday, birthdayConfigured, err := n.cfg.configuredWalletBirthday()
	if err != nil {
		// Init already validated this; keep the guard so no code path can create a wallet with a
		// silently wrong scan baseline.
		log.Error("newBtcWallet invalid btcWalletBirthday", "err", err)
		return nil, err
	}

	exist, db, err := openWalletDB(n.neutrinoCfg.DataDir, "btcwallet.db")
	if err != nil {
		log.Error("newBtcWallet open db error", "err", err)
		return nil, err
	}

	pubPass := []byte("hello")
	if !exist {
		birthday, warning := walletBirthdayForCreate(configuredBirthday, birthdayConfigured, types.Now())
		if warning != "" {
			log.Error(warning)
		}
		err = wallet.CreateWatchingOnly(db, pubPass, &bw.chainParams, birthday)
		if err != nil {
			log.Error("newBtcWallet create wallet error", "err", err)
			_ = db.Close()
			return nil, err
		}
	}

	w, err := wallet.Open(db, pubPass, nil, &bw.chainParams, 0)
	if err != nil {
		log.Error("newBtcWallet open wallet error", "err", err)
		_ = db.Close()
		return nil, err
	}
	log.Info("newBtcWallet open wallet success", "wallet birthtime", w.Manager.Birthday().Unix(),
		"freshlyCreated", !exist)
	bw.db = db
	bw.Wallet = w
	bw.walletBirthday = w.Manager.Birthday()
	bw.walletFreshlyCreated = !exist
	// Startup self-check for the unified deployment baseline: a wallet whose persisted birthday is
	// later than configured expects will miss deposits between the two. The G7 probe in start()
	// still covers the fresh-wallet-on-a-non-empty-chain case; this check covers existing wallets too.
	if warning, later := checkWalletBirthdayBaseline(bw.walletBirthday, configuredBirthday, birthdayConfigured); warning != "" {
		if later {
			log.Error("ALERT wallet birthday does not cover the configured btcWalletBirthday baseline: " + warning)
		} else {
			log.Warn("wallet birthday differs from the configured btcWalletBirthday baseline: " + warning)
		}
	}
	bw.chainClient = chain.NewNeutrinoClient(&bw.chainParams, n.neutrinoCS)
	return bw, nil
}

// checkWalletBirthday reports a problem when the wallet was created by this process while the
// chain already had history: the wallet's address manager only starts scanning from its
// birthday, so deposits made before then are absent from the wallet store and cannot be replayed
// by the bridge (its replay reads the wallet store, not the chain). Returns "" when there is
// nothing to report.
func checkWalletBirthday(fresh bool, birthday time.Time, firstChainHeight int32) string {
	if !fresh || firstChainHeight <= 0 {
		return ""
	}
	return "btcwallet.db was created fresh at birthday " + birthday.UTC().Format(time.RFC3339) +
		" while the chain is already at height " + strconv.FormatInt(int64(firstChainHeight), 10) +
		"; deposits made before the wallet existed are not in its store and will be missed. " +
		"Restore btcwallet.db from a backup taken before the loss instead of letting the node " +
		"create a new wallet."
}

// alertFreshWalletBehindChain logs the birthday alert when this process created the wallet
// while the chain already has blocks, at most once per btcWallet. A zero or unknown height
// leaves the check to the first block notification.
func (b *btcWallet) alertFreshWalletBehindChain(chainHeight int32) {
	if !b.walletFreshlyCreated || chainHeight <= 0 {
		return
	}
	b.birthdayOnce.Do(func() {
		if warning := checkWalletBirthday(true, b.walletBirthday, chainHeight); warning != "" {
			log.Error("ALERT wallet birthday cannot cover chain history: " + warning)
		}
	})
}

func (b *btcWallet) start() error {
	if err := b.chainClient.Start(); err != nil {
		log.Error("btcwallet chainclient start error", "err", err)
		return err
	}

	b.Wallet.Start()
	// Check right away when the node already has a header tip: a fresh wallet on a chain
	// with history is already wrong, and the next block notification (which also checks)
	// may not arrive for a long time. On regtest no block arrives unless the harness mines.
	if _, height, err := b.chainClient.GetBestBlock(); err == nil {
		b.alertFreshWalletBehindChain(height)
	}
	// 从这里起钱包才真的在 watch：把"导入 + 订阅"装上，watch 集的载入/补齐（见 deposit_address.go）
	// 会通过它把脚本真正导进钱包。非官方节点不装（它没有可 watch 的钱包）。
	// The "addrindex" deposit source deliberately does not import user scripts into the wallet:
	// discovery goes through the btcd address index instead (see deposit_addrindex.go). The
	// registry is still loaded for signing (IsUserDepositScript); loadDepositScripts and
	// mergeRemoteDepositScripts only import when depositImporter is set.
	if b.client.cfg.walletImportsDepositScripts() {
		b.client.depositImporter = func(witnessScripts [][]byte) error {
			_, err := b.importDepositWitnessScripts(witnessScripts)
			return err
		}
	}

	// 启动交易监听
	go b.monitorTransactions()

	return nil
}

func (b *btcWallet) stop() {
	b.Wallet.Stop()
	b.chainClient.Stop()
	if b.rpcClient != nil {
		b.rpcClient.Shutdown()
	}
	_ = b.db.Close()
}

// waitAndImportTSSAddress 等待TSS地址生成并导入
func (b *btcWallet) waitAndImportTSSAddress() {

	materials := b.client.tss.allGenerationMaterials()
	if active := b.client.tss.activeMaterial(); active != nil {
		b.tssPubKey = active.PublicKey
		b.tssPkScript = active.PkScript
		b.tssAddress = active.Address
	}
	if len(materials) == 0 {
		b.tssPubKey = b.client.tss.tssPublicKey
		b.tssPkScript = b.client.tss.pkScript
		b.tssAddress = b.client.tss.tssAddress
	}
	if b.tssAddress == nil {
		log.Warn("waitAndImportTSSAddress no active tss address yet")
		return
	}
	log.Debug("waitAndImportTSSAddress", "address", b.tssAddress.String(), "generations", len(materials))
	b.client.waitUntilDone("waitImportTSSAddress", func() bool {
		// 显式导入每一代 TSS 公钥到钱包：旧代会次的主池 UTXO 仍需被钱包监视与签名路由。
		if len(materials) == 0 {
			materials = []*generationKeyMaterial{{
				PublicKey: b.tssPubKey, Address: b.tssAddress, PkScript: b.tssPkScript,
			}}
		}
		for _, m := range materials {
			if m.Address == nil {
				continue
			}
			if _, err := b.Wallet.AddressInfo(m.Address); err != nil {
				if !waddrmgr.IsError(err, waddrmgr.ErrAddressNotFound) {
					log.Error("waitAndImportTSSAddress AddressInfo failed", "generation", m.Generation, "err", err)
					return false
				}
				if err = b.importTSSPublicKeyFor(m.PublicKey); err != nil {
					log.Error("waitAndImportTSSAddress ImportPublicKey failed", "generation", m.Generation, "err", err)
					return false
				}
			}
		}
		return true
	}, time.Second*3)
	log.Info("waitAndImportTSSAddress success", "address", b.tssAddress.String(), "generations", len(materials))
	// 用户充值脚本的 watch 集（P2WSH 每用户地址）：从 neutrino.db 载入并重新导入钱包，
	// 见 deposit_address.go。必须在钱包打开之后（这里）、HTTP 发放地址之前完成。
	b.client.loadDepositScripts()
}

func (b *btcWallet) importTSSPublicKey() error {
	return b.importTSSPublicKeyFor(b.tssPubKey)
}

func (b *btcWallet) importTSSPublicKeyFor(pub *btcec.PublicKey) error {
	if pub == nil {
		return fmt.Errorf("nil tss public key")
	}
	err := b.Wallet.ImportPublicKey(pub, waddrmgr.WitnessPubKey)
	if err == nil {
		return nil
	}
	// Old/external wallet DBs might miss BIP84 scope (m/84'/coin'). Create it
	// on-demand and retry importing the TSS key.
	if !waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound) {
		return err
	}
	if _, err = b.ensureScopedKeyManager(waddrmgr.KeyScopeBIP0084); err != nil {
		return err
	}
	return b.Wallet.ImportPublicKey(pub, waddrmgr.WitnessPubKey)
}

// poolPkScriptForGeneration returns the main pool P2WPKH script of a generation. When no
// keyring is loaded (legacy/single-generation tests) it falls back to the cached script; when
// a keyring is loaded an unknown generation is an explicit error so the caller never builds
// a withdrawal with a nil pool/change script.
func (b *btcWallet) poolPkScriptForGeneration(generation uint64) ([]byte, error) {
	if b.client != nil && b.client.tss != nil && len(b.client.tss.materialsByGen) > 0 {
		if script := b.client.tss.pkScriptForGeneration(generation); len(script) > 0 {
			return script, nil
		}
		return nil, fmt.Errorf("no main pool script for generation %d", generation)
	}
	if len(b.tssPkScript) == 0 {
		return nil, fmt.Errorf("main pool script unavailable")
	}
	return b.tssPkScript, nil
}

// isPoolScript reports whether script is the main pool script of any locally held generation.
func (b *btcWallet) isPoolScript(script []byte) bool {
	if b.client != nil && b.client.tss != nil && len(b.client.tss.materialsByGen) > 0 {
		for _, m := range b.client.tss.allGenerationMaterials() {
			if len(m.PkScript) > 0 && bytes.Equal(m.PkScript, script) {
				return true
			}
		}
		return false
	}
	return len(b.tssPkScript) > 0 && bytes.Equal(b.tssPkScript, script)
}

// isPoolPubKey reports whether pub is the group public key of any locally held generation.
func (b *btcWallet) isPoolPubKey(pub []byte) bool {
	if b.client != nil && b.client.tss != nil && len(b.client.tss.materialsByGen) > 0 {
		for _, m := range b.client.tss.allGenerationMaterials() {
			if m.PublicKey != nil && bytes.Equal(m.PublicKey.SerializeCompressed(), pub) {
				return true
			}
		}
		return false
	}
	return b.tssPubKey != nil && bytes.Equal(b.tssPubKey.SerializeCompressed(), pub)
}

// ensureScopedKeyManager 取指定 scope 的 key manager；旧/外部钱包库可能没有该 scope
// （BIP84 = m/84'/coin'），按需创建后重取。
//
// 为什么用户充值脚本的导入也要走它：钱包（尤其全新 watching-only 库）默认可能没有 BIP84，
// 而导入脚本必须落在某个 scope 的 imported account 上。不依赖"TSS 公钥已经导入过所以 scope 一定在"
// 这种隐含顺序 —— 那种顺序一旦被改动（例如以后 TSS 主池换成别的地址类型）就会变成运行时失败。
func (b *btcWallet) ensureScopedKeyManager(scope waddrmgr.KeyScope) (*waddrmgr.ScopedKeyManager, error) {
	manager, err := b.Wallet.Manager.FetchScopedKeyManager(scope)
	if err == nil {
		return manager, nil
	}
	if !waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound) {
		return nil, err
	}
	schema, ok := waddrmgr.ScopeAddrMap[scope]
	if !ok {
		return nil, err
	}
	if _, addErr := b.Wallet.AddScopeManager(scope, schema); addErr != nil {
		log.Warn("ensureScopedKeyManager AddScopeManager failed, retry fetch anyway",
			"scope", scope, "err", addErr)
	}
	return b.Wallet.Manager.FetchScopedKeyManager(scope)
}

func (b *btcWallet) loadMinPendingHeight() int32 {
	var height int32
	err := walletdb.View(b.client.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte(btcwalletMonitorBucket))
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		val := bucket.Get([]byte(minPendingHeightKey))
		if len(val) == 0 {
			return nil
		}
		reply := &types.Int64{}
		if err := types.Decode(val, reply); err != nil {
			return err
		}
		height = int32(reply.GetData())
		return nil
	})
	log.Debug("loadMinPendingHeight", "height", height, "err", err)
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		log.Error("loadMinPendingHeight", "err", err)
	}
	return height
}

func (b *btcWallet) saveMinPendingHeight(height int32) {
	err := walletdb.Update(b.client.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte(btcwalletMonitorBucket))
		if err != nil {
			return err
		}
		if height <= 0 {
			return bucket.Delete([]byte(minPendingHeightKey))
		}
		data := types.Encode(&types.Int64{Data: int64(height)})
		return bucket.Put([]byte(minPendingHeightKey), data)
	})
	log.Debug("saveMinPendingHeight", "height", height, "err", err)
	if err != nil {
		log.Error("saveMinPendingHeight", "err", err, "height", height)
	}
}

func (b *btcWallet) updateMinPendingHeight() {
	minHeight := int32(0)
	b.pendingMu.RLock()
	pendingCount := len(b.pendingTxs)
	for _, pending := range b.pendingTxs {
		if pending == nil || pending.blockHeight <= 0 {
			continue
		}
		if minHeight == 0 || pending.blockHeight < minHeight {
			minHeight = pending.blockHeight
		}
	}
	b.pendingMu.RUnlock()
	log.Debug("updateMinPendingHeight", "minHeight", minHeight,
		"processedHeight", b.processedHeight, "bestHeight", b.client.getBestBlockHeight(),
		"b.minPendingHeight", b.minPendingHeight, "pendingTxs", pendingCount)
	if minHeight > 0 && minHeight != b.minPendingHeight {
		b.minPendingHeight = minHeight
		b.saveMinPendingHeight(minHeight)
	}
}

func (b *btcWallet) rescanWalletTxs(start, end int32, rescanChan chan *wallet.GetTransactionsResult) error {
	b.client.waitUntilDone("walletTxsRescan", func() bool {
		return b.Wallet.ChainSynced()
	}, time.Second*2)
	log.Debug("rescanWalletTxs", "start", start, "end", end, "bestHeight", b.client.getBestBlockHeight())
	startBlock := wallet.NewBlockIdentifierFromHeight(start)
	endBlock := wallet.NewBlockIdentifierFromHeight(end)
	res, err := b.Wallet.GetTransactions(startBlock, endBlock, "", b.client.ctx.Done())
	if err != nil {
		log.Error("rescanWalletTxs GetTransactions error", "err", err)
		return err
	}
	rescanChan <- res
	return nil

}

// walletSyncedHeight reports the block height the wallet store has processed.
func (b *btcWallet) walletSyncedHeight() int32 {
	if b.walletSyncedHeightFn != nil {
		return b.walletSyncedHeightFn()
	}
	if b.Manager == nil {
		return 0
	}
	return b.Manager.SyncedTo().Height
}

// chainTipHeight reports the best block height known to the chain backend.
func (b *btcWallet) chainTipHeight() int32 {
	if b.chainTipHeightFn != nil {
		return b.chainTipHeightFn()
	}
	if b.chainClient == nil {
		return 0
	}
	_, height, err := b.chainClient.GetBestBlock()
	if err != nil {
		return 0
	}
	return height
}

// maybeRestartWalletRescan restarts a wallet rescan that has stopped advancing. See
// rescanWatchdog for why this is needed. Only called from monitorTransactions.
func (b *btcWallet) maybeRestartWalletRescan(now time.Time) {
	synced, best := b.walletSyncedHeight(), b.chainTipHeight()
	if !b.rescanWatchdog.observe(synced, best, now) {
		return
	}
	log.Warn("wallet rescan stopped advancing; restarting from the wallet's synced tip",
		"walletSynced", synced, "chainTip", best)
	if b.restartRescanFn != nil {
		go b.restartRescanFn()
		return
	}
	go b.restartWalletRescan()
}

// restartWalletRescan re-creates the neutrino rescan from the wallet's persisted synced height.
//
// It deliberately calls the chain client directly instead of wallet.Wallet.Rescan: the wallet's
// rescan batch manager only submits its next batch when it sees a RescanFinished for the current
// one, and a rescan that died with a query error never produces one. Calling Wallet.Rescan after
// such a death would block forever. The chain client call replaces the dead rescan and the wallet
// still receives the rescan's notifications, so external transactions flow into wtxmgr again.
func (b *btcWallet) restartWalletRescan() {
	if err := b.restartWalletRescanErr(); err != nil {
		log.Error("restartWalletRescan failed", "err", err)
	}
}

// restartWalletRescanErr is restartWalletRescan with the failure surfaced to the caller. A nil
// return means the rescan was restarted (or there was no chain client / manager to restart with).
func (b *btcWallet) restartWalletRescanErr() error {
	if b.chainClient == nil || b.Manager == nil {
		return nil
	}
	addrs, outpoints, err := b.rescanWatchData()
	if err != nil {
		return fmt.Errorf("read wallet watch data: %w", err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("no watched addresses; refusing to restart")
	}

	synced := b.Manager.SyncedTo()
	startHeight := synced.Height
	startHash := synced.Hash
	// If the persisted stamp was reorged out, the rescan must start from a canonical block.
	// Otherwise neutrino starts at genesis: a full-history rescan instead of a short catch-up.
	if _, err := b.chainClient.GetBlockHeader(&startHash); err != nil {
		var canonical *chainhash.Hash
		var hashErr error
		for tries := int32(0); tries <= walletRescanReorgDepth && startHeight > 0; tries++ {
			canonical, hashErr = b.chainClient.GetBlockHash(int64(startHeight))
			if hashErr == nil {
				break
			}
			startHeight--
		}
		if hashErr != nil {
			return fmt.Errorf("synced block is not canonical and no replacement was found (height=%d hash=%s): %w",
				synced.Height, synced.Hash.String(), err)
		}
		startHash = *canonical
	}
	if err := b.chainClient.Rescan(&startHash, addrs, outpoints); err != nil {
		return fmt.Errorf("chain rescan failed (startHash=%s): %w", startHash.String(), err)
	}
	log.Info("wallet rescan restarted", "startHeight", startHeight,
		"startHash", startHash.String(), "addrs", len(addrs), "outpoints", len(outpoints))
	return nil
}

// rescanWatchData returns the addresses and unspent outpoints the restarted rescan must watch.
// Missing them would only make the rescan late to notice future transactions, so errors are
// returned to the caller (which then skips the restart) rather than silently narrowing the watch
// set.
func (b *btcWallet) rescanWatchData() ([]btcutil.Address, map[wire.OutPoint]btcutil.Address, error) {
	if b.db == nil || b.Manager == nil || b.TxStore == nil {
		return nil, nil, fmt.Errorf("wallet database is not ready")
	}
	var addrs []btcutil.Address
	outpoints := make(map[wire.OutPoint]btcutil.Address)
	err := walletdb.View(b.db, func(tx walletdb.ReadTx) error {
		addrmgrNs := tx.ReadBucket([]byte(waddrmgrNamespaceKey))
		txmgrNs := tx.ReadBucket(wtxmgrNamespaceKey)
		if addrmgrNs == nil || txmgrNs == nil {
			return fmt.Errorf("wallet namespaces are missing")
		}
		if err := b.Manager.ForEachRelevantActiveAddress(addrmgrNs, func(addr btcutil.Address) error {
			addrs = append(addrs, addr)
			return nil
		}); err != nil {
			return err
		}
		credits, err := b.TxStore.OutputsToWatch(txmgrNs)
		if err != nil {
			return err
		}
		for _, credit := range credits {
			addr := b.tssAddress
			if _, creditAddrs, _, err := txscript.ExtractPkScriptAddrs(credit.PkScript, &b.chainParams); err == nil && len(creditAddrs) > 0 {
				addr = creditAddrs[0]
			}
			if addr != nil {
				outpoints[credit.OutPoint] = addr
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	// The TSS address is the main pool. Keep it in the watch set even if waddrmgr temporarily has
	// no active addresses, so the fee pool cannot silently stop growing.
	if len(addrs) == 0 && b.tssAddress != nil {
		addrs = append(addrs, b.tssAddress)
	}
	return addrs, outpoints, nil
}

func (b *btcWallet) handleNotify(attachedBlocks []wallet.Block, unminedTxs []wallet.TransactionSummary) {

	log.Debug("handleNotify", "attachedBlocks", len(attachedBlocks), "unminedTxs", len(unminedTxs))
	// 处理已确认交易， attachedBlocks是btc链上新添加的区块
	for _, block := range attachedBlocks {
		log.Debug("handleNotify block", "height", block.Height, "hash", block.Hash.String(), "transactions", len(block.Transactions))
		for _, tx := range block.Transactions {
			b.handleTransaction(&tx, block.Height, *block.Hash)
		}
		b.processedHeight = block.Height
	}

	// 处理未确认交易（重置确认数）
	for _, tx := range unminedTxs {
		b.handleUnminedTransaction(*tx.Hash)
	}
}

// monitorTransactions 监听交易通知
func (b *btcWallet) monitorTransactions() {

	client := b.Wallet.NtfnServer.TransactionNotifications()
	b.Wallet.SynchronizeRPC(b.chainClient)
	b.waitAndImportTSSAddress()
	// 读/重放窗口：**有 watermark（min-pending-height）就用 watermark；没有就从钱包自己的最早点读起**
	// （rescanHeight=0 = 不设下限，交给 tx store 自己的游标）。
	//
	// 为什么不留任何"最低高度"（无论来自配置还是锚点+1）：钱包能"看见"哪些 BTC 交易完全由它自己的
	// 生日决定（生日 = btcwallet.db 创建时刻，neutrino 的 rescan 用 StartTime=生日 截断，生日之前的块
	// 根本不会被下载 filter），所以任何最小值都扩大不了"发现历史充值"的能力。而生日 ≥ 桥启动 ≥
	// 锚点+1 意味着这类下限**永远不会 binding**（一个恒为常量的下限没有信息量）；更糟的是钱包从备份
	// 恢复时（历史早于那个常量），下限反而会**截断本该重放的历史**。从 0 读起也不贵：store 读按
	// "有交易的块"走游标，成本与区间长度无关。
	rescanHeight := b.loadMinPendingHeight()
	bestHeight := b.client.getBestBlockHeight()
	if rescanHeight > 0 {
		log.Debug("monitorTransactions resume from the minPendingHeight watermark",
			"height", rescanHeight, "bestHeight", bestHeight)
	} else {
		log.Info("monitorTransactions no minPendingHeight watermark, replay the wallet's own tx store",
			"height", rescanHeight, "bestHeight", bestHeight)
	}
	b.minPendingHeight = rescanHeight
	interval := b.client.cfg.BtcBlockInterval/2 + 1
	ticker := time.NewTicker(time.Second * time.Duration(interval))
	defer ticker.Stop()
	// Replay signed-but-unconfirmed withdrawals. It runs in this goroutine because it reads
	// b.pendingTxs (protected by pendingMu), and is driven by persisted records so a
	// restarted process still replays.
	replayTicker := time.NewTicker(signedTxReplayInterval)
	defer replayTicker.Stop()
	// Watch the wallet's rescan progress separately from the (much slower) block-interval ticker:
	// a dead rescan must be noticed in under a minute, not after the next block interval.
	rescanTicker := time.NewTicker(walletRescanWatchInterval)
	defer rescanTicker.Stop()
	rescanChan := make(chan *wallet.GetTransactionsResult, 1)
	firstProcessFlag := true
	for {
		select {
		case <-b.client.ctx.Done():
			client.Done()
			return
		case res := <-rescanChan:
			b.handleNotify(res.MinedTransactions, res.UnminedTransactions)
			b.rescanDone = true

		case ntfn := <-client.C:
			if ntfn == nil {
				continue
			}
			// 首次处理检测是否需要重新扫描
			if firstProcessFlag && len(ntfn.AttachedBlocks) > 0 {
				log.Debug("monitorTransactions first process", "height", ntfn.AttachedBlocks[0].Height, "rescanHeight", rescanHeight)
				firstProcessFlag = false
				b.alertFreshWalletBehindChain(ntfn.AttachedBlocks[0].Height)
				if ntfn.AttachedBlocks[0].Height > rescanHeight {
					go b.rescanWalletTxs(rescanHeight, ntfn.AttachedBlocks[0].Height-1, rescanChan)
				} else {
					b.rescanDone = true
				}
			}
			b.handleNotify(ntfn.AttachedBlocks, ntfn.UnminedTransactions)

		case pending := <-b.addPendingChan:
			b.pendingMu.Lock()
			b.pendingTxs[pendingKeyOf(pending)] = pending
			b.pendingMu.Unlock()
			log.Debug("addPendingTx", "txHash", pending.txHash.String(), "txType", pending.txType)
		case pending := <-b.replacePendingChan:
			// 一笔 burn 的任何时刻只能有一版交易可能在链上确认：先移除同一 burn 的旧版本，
			// 再放入替换版本（两个动作在同一事件里完成，replay 不会看到中间态）。
			b.pendingMu.Lock()
			for key, existing := range b.pendingTxs {
				if existing != nil && existing.txType == transactionTypeWithdraw &&
					bytes.Equal(existing.chain33WithdrawTxHash, pending.chain33WithdrawTxHash) {
					delete(b.pendingTxs, key)
				}
			}
			b.pendingTxs[pendingKeyOf(pending)] = pending
			b.pendingMu.Unlock()
			log.Debug("replacePendingTx", "txHash", pending.txHash.String(),
				"burnTxHash", hex.EncodeToString(pending.chain33WithdrawTxHash))
		case key := <-b.removePendingChan:
			b.pendingMu.Lock()
			delete(b.pendingTxs, key)
			pendingCount := len(b.pendingTxs)
			b.pendingMu.Unlock()
			log.Debug("removePendingTx", "txHash", key.txHash.String(), "depositAddress", key.depositAddress,
				"txLen", pendingCount, "processedHeight", b.processedHeight, "minPendingHeight", b.minPendingHeight)
			if pendingCount > 0 {
				b.updateMinPendingHeight()
			}
		case <-ticker.C:
			b.pendingMu.RLock()
			pendingCount := len(b.pendingTxs)
			b.pendingMu.RUnlock()
			if b.rescanDone && pendingCount == 0 && b.processedHeight > b.minPendingHeight {
				b.minPendingHeight = b.processedHeight
				b.saveMinPendingHeight(b.minPendingHeight)
				log.Debug("monitorTransactions update minPendingHeight",
					"minPendingHeight", b.minPendingHeight, "bestHeight", b.client.getBestBlockHeight())
			}
			b.updateTransactionConfirmations()
			b.warnIfNotifyStreamStalled()
		case <-replayTicker.C:
			b.replaySignedWithdrawTxs()
		case <-rescanTicker.C:
			b.maybeRestartWalletRescan(time.Now())
		}
	}
}

// handleTransaction 处理单个交易
func (b *btcWallet) handleTransaction(tx *wallet.TransactionSummary, blockHeight int32, blockHash chainhash.Hash) {
	txHash := *tx.Hash

	log.Debug("handleTransaction processing", "txHash", txHash.String(), "blockHeight", blockHeight,
		"inputs", len(tx.Tx.TxIn), "outputs", len(tx.Tx.TxOut))

	// 先更新已登记的 pending：提现/充值可能在 Finalize 阶段就已写入，而已知 RGB 交易会被
	// analyzeTransaction 跳过，若不在这里补上 blockHeight/blockHash 就永远不会确认。
	b.updatePendingBlock(txHash, blockHeight, blockHash)

	// 分析交易类型和相关信息。一笔 BTC tx 可能同时给多个充值脚本（多个用户，或同一用户的
	// 多代脚本）付款，因此可能产出多条 pending；每条按 (txHash, depositAddress, amount, script)
	// 单独缓存，互不覆盖。
	pendings := b.analyzeTransaction(tx.Hash, tx.Tx)
	if len(pendings) == 0 {
		log.Debug("handleTransaction no new pending from analysis", "txHash", txHash.String())
		return
	}
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	for _, pending := range pendings {
		if pending == nil {
			continue
		}
		pending.tx = tx.Tx
		pending.blockHeight = blockHeight
		pending.blockHash = blockHash
		pending.txHash = txHash
		key := pendingKeyOf(pending)
		if existing, exists := b.pendingTxs[key]; exists {
			existing.blockHeight = blockHeight
			existing.blockHash = blockHash
			log.Debug("handleTransaction already in pending", "txHash", txHash.String(),
				"depositAddress", key.depositAddress, "depositAmount", key.depositAmount,
				"depositScript", key.depositScript)
			continue
		}
		// 记录关键交易信息
		log.Info("handleTransaction detected "+pending.txType, "blockHeight", blockHeight,
			"txHash", txHash.String(), "depositAddress", pending.chain33DepositAddress,
			"depositAmount", pending.depositAmount, "withdrawAmount", pending.withdrawAmount)

		// 添加到待确认列表
		b.pendingTxs[key] = pending
	}
}

// updatePendingBlock 把已存在 pending 的确认高度/区块哈希更新为钱包通知的值。
func (b *btcWallet) updatePendingBlock(txHash chainhash.Hash, blockHeight int32, blockHash chainhash.Hash) {
	updated := 0
	b.pendingMu.Lock()
	for key, pending := range b.pendingTxs {
		if key.txHash != txHash || pending == nil {
			continue
		}
		pending.blockHeight = blockHeight
		pending.blockHash = blockHash
		updated++
	}
	b.pendingMu.Unlock()
	if updated > 0 {
		log.Debug("handleTransaction updated existing pending block", "txHash", txHash.String(),
			"blockHeight", blockHeight, "count", updated)
	}
}

// handleUnminedTransaction 处理未确认交易（重置确认数）
func (b *btcWallet) handleUnminedTransaction(txHash chainhash.Hash) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	for key, pending := range b.pendingTxs {
		if key.txHash != txHash || pending == nil || pending.blockHeight <= 0 {
			continue
		}
		// 重置确认数和区块高度
		oldConfirmations := pending.confirmations
		oldBlockHeight := pending.blockHeight

		pending.confirmations = 0
		pending.blockHeight = -1
		pending.notified = false

		log.Debug("handleUnminedTransaction reset confirmations", "txHash", txHash.String(),
			"depositAddress", key.depositAddress,
			"oldConfirmations", oldConfirmations, "oldBlockHeight", oldBlockHeight, "type", pending.txType)
	}
}

// updateTransactionConfirmations 更新已存在交易的确认数
func (b *btcWallet) updateTransactionConfirmations() {
	bestHeight := b.client.getBestBlockHeight()
	// 先快照条目再释放锁：resolvePendingBlockFromChain 可能走阻塞 RPC，
	// sendTransactionNotification 可能阻塞在 channel 上，都不能在持锁期间做。
	type pendingEntry struct {
		key     btcPendingKey
		pending *btcPendingTx
	}
	b.pendingMu.RLock()
	entries := make([]pendingEntry, 0, len(b.pendingTxs))
	for key, pending := range b.pendingTxs {
		entries = append(entries, pendingEntry{key: key, pending: pending})
	}
	b.pendingMu.RUnlock()
	log.Debug("updateTransactionConfirmations", "bestBlock", bestHeight, "pendingTxs", len(entries))
	for _, entry := range entries {
		key, pending := entry.key, entry.pending
		if pending == nil {
			continue
		}
		if pending.blockHeight <= 0 && !pending.notified {
			b.resolvePendingBlockFromChain(key.txHash, pending)
		}
		if pending.blockHeight > 0 && bestHeight > 0 {
			pending.confirmations = bestHeight - pending.blockHeight + 1
		}
		// 如果达到要求的确认数，发送通知
		if !pending.notified && pending.confirmations >= b.requiredConfs {
			log.Debug("updateTransactionConfirmations ready for notification", "txHash", key.txHash.String(),
				"depositAddress", key.depositAddress, "type", pending.txType,
				"confirmations", pending.confirmations, "required", b.requiredConfs)
			b.sendTransactionNotification(key.txHash, pending)
			pending.notified = true
		}

	}

}

// pendingResolveInterval 是链上兜底查询的节流间隔。
const pendingResolveInterval = 30 * time.Second

// txVerboseEndpoint returns the getrawtransaction(verbose) implementation to use, if any.
// The injected fetcher takes precedence so tests never need a live btcd.
func (b *btcWallet) txVerboseEndpoint() func(*chainhash.Hash) (*btcjson.TxRawResult, error) {
	if b.txVerboseFn != nil {
		return b.txVerboseFn
	}
	if b.rpcClient != nil {
		return b.rpcClient.GetRawTransactionVerbose
	}
	return nil
}

// resolvePendingBlockFromChain asks the node where a pending transaction landed.
//
// The confirmation path normally learns the block from the wallet's notification stream: a
// broadcast transaction is registered with blockHeight = -1 and only the notification fills it in.
// If that stream stops (the neutrino rescan goroutine exits, for example), confirmations stay 0
// forever and the chain33 burn of a withdrawal never gets confirmed even though the payout is
// deeply mined. Fall back to a direct node lookup so confirmation does not depend on that stream.
// Only unconfirmed entries are queried, and the wallet path keeps precedence whenever it runs.
func (b *btcWallet) resolvePendingBlockFromChain(txHash chainhash.Hash, pending *btcPendingTx) {
	if pending == nil || pending.blockHeight > 0 {
		return
	}
	now := time.Now()
	if now.Before(pending.nextResolveAt) {
		return
	}
	pending.nextResolveAt = now.Add(pendingResolveInterval)

	verbose := b.txVerboseEndpoint()
	if verbose == nil {
		return
	}
	raw, err := verbose(&txHash)
	if err != nil || raw == nil || raw.Confirmations <= 0 || raw.BlockHash == "" {
		return
	}
	blockHash, err := chainhash.NewHashFromStr(raw.BlockHash)
	if err != nil {
		return
	}
	blocks := b.blockVerboseEndpoint()
	if blocks == nil {
		return
	}
	block, err := blocks(blockHash)
	if err != nil || block == nil || block.Height <= 0 {
		return
	}
	pending.blockHeight = int32(block.Height)
	pending.blockHash = *blockHash
	log.Info("resolvePendingBlockFromChain filled a pending tx the wallet notify stream missed",
		"txHash", txHash.String(), "blockHeight", block.Height, "type", pending.txType)
}

// notifyStalledGap 是"钱包通知流疑似停摆"的判定差距：还有 pending 且钱包处理高度落后链 tip 超过这个值。
const (
	notifyStalledGap         = 6
	notifyStalledLogInterval = 10 * time.Minute
)

// warnIfNotifyStreamStalled surfaces a dead wallet notification stream. It is the only signal
// that the notify path stopped while blocks keep arriving; without it a stalled stream looks
// exactly like "nothing happened yet".
func (b *btcWallet) warnIfNotifyStreamStalled() {
	b.pendingMu.RLock()
	pendingCount := len(b.pendingTxs)
	b.pendingMu.RUnlock()
	if pendingCount == 0 || b.processedHeight <= 0 || b.client == nil {
		return
	}
	bestHeight := b.client.getBestBlockHeight()
	if bestHeight <= 0 || bestHeight-b.processedHeight < notifyStalledGap {
		return
	}
	now := time.Now()
	if now.Before(b.notifyStalledLoggedAt.Add(notifyStalledLogInterval)) {
		return
	}
	b.notifyStalledLoggedAt = now
	log.Error("wallet notify stream looks stalled: pending txs exist while the chain tip moves on",
		"chainTip", bestHeight, "walletProcessed", b.processedHeight, "pendingTxs", pendingCount)
}

func (b *btcWallet) addPendingTx(pending *btcPendingTx) {
	b.addPendingChan <- pending
}

// removePendingTx removes one pending entry by its exact key (withdrawals are keyed by txHash
// alone; deposits also carry depositAddress, amount and script).
func (b *btcWallet) removePendingTx(key btcPendingKey) {
	b.removePendingChan <- key
}

// pendingTxByHash returns any pending entry for txHash (deposits can have several, one per
// deposit address). Used by callers that only need the transaction bytes.
func (b *btcWallet) pendingTxByHash(txHash chainhash.Hash) *btcPendingTx {
	b.pendingMu.RLock()
	defer b.pendingMu.RUnlock()
	for key, pending := range b.pendingTxs {
		if key.txHash == txHash && pending != nil {
			return pending
		}
	}
	return nil
}

// replacePendingTx 以新版本交易顶替同一 burn 的旧 pending 记录（RBF 替换）。
func (b *btcWallet) replacePendingTx(pending *btcPendingTx) {
	if b == nil || b.replacePendingChan == nil || pending == nil {
		return
	}
	b.replacePendingChan <- pending
}

// parseWithdrawCommitment 解析提现承诺 OP_RETURN：`rgbx:withdraw:<32 字节 chain33 提现哈希>`。
//
// 只有提现放款走 OP_RETURN（所有资产含 RGB20 都带该承诺），充值侧已硬切到 P2WSH 派生 —— 归属由
// "付给了谁的派生脚本" 认定，tx 里不需要（也不再接受）任何充值承诺。
// 严格校验前缀与总长：旧实现按 ":" 切分取第 3 段，格式不符时会把任意 OP_RETURN 的
// 中段当成提现哈希。
func parseWithdrawCommitment(pkScript []byte) ([]byte, bool) {
	// OP_RETURN + 长度字节 + 数据（<76 字节走最小 push，前缀 14 + 32 字节哈希）
	if len(pkScript) != 2+withdrawOpReturnDataLen || pkScript[0] != txscript.OP_RETURN ||
		pkScript[1] != byte(withdrawOpReturnDataLen) {
		return nil, false
	}
	payload := pkScript[2:]
	if !bytes.HasPrefix(payload, []byte(withdrawOpReturnPrefix)) {
		return nil, false
	}
	return payload[len(withdrawOpReturnPrefix):], true
}

// depositOutputGroup aggregates the outputs paying one registered P2WSH script.
type depositOutputGroup struct {
	userID     string
	pkScript   []byte
	generation uint64
	amount     btcutil.Amount
}

// analyzeTransaction 分析交易类型，返回该交易产生的全部 pending：
//   - 充值：一笔 BTC tx 可以同时付给多个已登记用户的 P2WSH 充值脚本，每个命中用户各产出
//     一条 pending（金额为该用户脚本收到金额之和），并按 userID 升序排列；
//   - 提现：至多一条；
//   - 都不是：nil。
func (b *btcWallet) analyzeTransaction(hash *chainhash.Hash, tx *wire.MsgTx) []*btcPendingTx {
	info := &btcPendingTx{}
	txHash := chainhash.Hash{}
	if hash != nil {
		txHash = *hash
	} else if tx != nil {
		txHash = tx.TxHash()
	}

	// 分类排除（BL-5/HR-2 定案：侧车状态排除）：
	// 先查"已知 RGB txid"集合（来自侧车 ListTransfers 轮询 + RGB20 提现 txid 映射）。
	// - 是已知 RGB 充值 receive 交易 → 跳过 BTC 充值路径（RGB 铸币走侧车路径，避免双入账）；
	// - 是已知 RGB20 提现交易 → 跳过 BTC 提现路径（否则 getPendingTxBlockIndex("") 死循环）。
	if b.client != nil && b.client.rgb20 != nil && hash != nil && b.client.rgb20.IsKnownRgbTxid(hash.String()) {
		log.Debug("analyzeTransaction skip known rgb tx", "txHash", txHash.String())
		return nil
	}

	// 检查输出。三类的判定口径：
	//   - 用户 P2WSH 充值脚本（watch 集反解 userID）→ 充值候选，**归属就是这个 userID**；
	//   - 主池 TSS P2WPKH 脚本 → 提现找零/扫集回池，**不构成充值**（充值已硬切到 P2WSH）；
	//   - 其余 → 提现目标地址候选（取第一个）。
	var withdrawAmount btcutil.Amount
	var firstNonTssOutputAddress string
	var withdrawTxHash []byte
	// 充值按 **脚本** 分组而不是按 userID 汇总：同一用户换代后用两代脚本收款时，两代脚本各自
	// 是一条独立的链上认领（链上按 (脚本, 输出金额) 选代），合并成总额会让链上匹配失败。
	deposits := make(map[string]*depositOutputGroup)

	for i, output := range tx.TxOut {
		if payload, ok := parseWithdrawCommitment(output.PkScript); ok {
			withdrawTxHash = payload
			log.Debug("analyzeTransaction withdraw commitment found", "txHash", txHash.String(),
				"outputIndex", i, "chain33WithdrawHash", hex.EncodeToString(payload))
			continue
		}

		// 充值归因：**只看脚本**。program 是按 (userID, tssPub) 派生的，链上执行器用同一份派生
		// 认定归属，所以"能反解出 userID"就等于"链上会把这笔算给该 userID"。
		if entry, ok := b.client.deposits.lookupDepositEntry(output.PkScript); ok {
			scriptKey := hex.EncodeToString(output.PkScript)
			group := deposits[scriptKey]
			if group == nil {
				group = &depositOutputGroup{
					userID:     entry.userID,
					pkScript:   append([]byte(nil), output.PkScript...),
					generation: entry.generation,
				}
				deposits[scriptKey] = group
			}
			group.amount += btcutil.Amount(output.Value)
			log.Debug("analyzeTransaction user deposit script found", "txHash", txHash.String(),
				"outputIndex", i, "userID", entry.userID, "generation", entry.generation,
				"amount", btcutil.Amount(output.Value))
			continue
		}

		// 主池脚本：既不是充值（不再有 OP_RETURN 承诺），也不是提现目标。
		if b.isPoolScript(output.PkScript) {
			log.Debug("analyzeTransaction tss pool output found", "txHash", txHash.String(),
				"outputIndex", i, "amount", btcutil.Amount(output.Value))
			continue
		}

		withdrawAmount += btcutil.Amount(output.Value)
		if firstNonTssOutputAddress == "" {
			// 提取第一个非TSS地址输出（提现地址）
			_, addrs, _, err := txscript.ExtractPkScriptAddrs(output.PkScript, &b.chainParams)
			if err == nil && len(addrs) > 0 {
				firstNonTssOutputAddress = addrs[0].String()
				log.Debug("analyzeTransaction non-TSS output found", "txHash", txHash.String(),
					"outputIndex", i, "address", firstNonTssOutputAddress, "amount", btcutil.Amount(output.Value))
			}
		}
	}

	hasTssInput := false
	// 检查输入：直接从witness解析公钥验证是否来自任一已知代次的 TSS 地址
	// （仅支持 P2WPKH，不支持 Taproot/嵌套 SegWit）。
	if len(tx.TxIn) > 0 {
		if witness := tx.TxIn[0].Witness; len(witness) == 2 && b.isPoolPubKey(witness[1]) {
			hasTssInput = true
		}
	}

	// 根据规则判断交易类型。
	// 提现交易特征：有TSS输入，有非TSS输出。顺序不能反：桥的自有付款若落到用户 P2WSH
	// （被 E15-a 与提现护栏挡住，但顺序在这里是第二道），也必须是提现而不是充值。
	if hasTssInput && firstNonTssOutputAddress != "" {
		info.tx = tx
		info.txHash = txHash
		info.withdrawAddress = firstNonTssOutputAddress
		info.txType = transactionTypeWithdraw
		info.withdrawAmount = withdrawAmount
		info.chain33WithdrawTxHash = withdrawTxHash
		return []*btcPendingTx{info}
	}

	// 充值交易特征：无TSS输入，且付给了用户 P2WSH 充值脚本（不看 OP_RETURN）。
	// 链上去重键是 (btc txid, depositAddress, amount)，同用户多代脚本按 (脚本, 输出金额) 匹配：
	// 这里按脚本分组，每个命中脚本各生成一条 pending（金额为该脚本收到的金额之和），
	// 同用户的不同代脚本绝不合并成一条。
	if len(deposits) > 0 && !hasTssInput {
		scriptKeys := make([]string, 0, len(deposits))
		for scriptKey := range deposits {
			scriptKeys = append(scriptKeys, scriptKey)
		}
		// Deterministic order: userID, then script key (same user may have several generations).
		sort.Slice(scriptKeys, func(i, j int) bool {
			a, b := deposits[scriptKeys[i]], deposits[scriptKeys[j]]
			if a.userID != b.userID {
				return a.userID < b.userID
			}
			return scriptKeys[i] < scriptKeys[j]
		})
		out := make([]*btcPendingTx, 0, len(scriptKeys))
		for _, scriptKey := range scriptKeys {
			group := deposits[scriptKey]
			out = append(out, &btcPendingTx{
				tx:                    tx,
				txHash:                txHash,
				txType:                transactionTypeDeposit,
				depositAmount:         group.amount,
				chain33DepositAddress: group.userID,
				depositPkScript:       group.pkScript,
				depositGeneration:     group.generation,
			})
		}
		if len(scriptKeys) > 1 {
			log.Info("analyzeTransaction one btc tx pays several deposit scripts; each script gets its own pending",
				"txHash", txHash.String(), "claims", len(scriptKeys))
		}
		return out
	}

	// 不符合充值或提现特征，可能是小额合并交易
	log.Debug("analyzeTransaction not deposit/withdraw", "txHash", txHash.String(),
		"hasTssInput", hasTssInput, "depositUsers", len(deposits), "firstNonTssAddress", firstNonTssOutputAddress)
	return nil
}

// sendTransactionNotification 发送交易确认通知
func (b *btcWallet) sendTransactionNotification(_ chainhash.Hash, pending *btcPendingTx) {
	if pending.txType == "deposit" {
		b.depositChan <- pending
	} else {
		b.withdrawChan <- pending
	}
}

// buildWithdrawTx 构建提现交易
// 返回: (交易, 输入金额列表, 已锁定的UTXO列表, 错误)
// 注意: 如果返回错误，UTXO锁定会自动释放；如果成功，调用方需要在广播失败时调用releaseUTXOs
func (b *btcWallet) buildWithdrawTx(req *withdrawRequest) (*wire.MsgTx, []int64, []*UTXO, error) {
	outputs, err := b.withdrawOutputs(req)
	if err != nil {
		return nil, nil, nil, err
	}
	// 加价替换与首次提现共用同一套交易构造（见 bump_withdraw_fee.go）；唯一差别是费率要先按
	// "用户输出不得低于 dust" 封顶。
	if req.bump != nil {
		return b.buildWithdrawReplacementTx(req, outputs)
	}

	// 手动选择UTXO并构建交易（按提现所属代的代次选池/找零）
	poolScript, err := b.poolPkScriptForGeneration(req.generation)
	if err != nil {
		return nil, nil, nil, err
	}
	tx, inputAmounts, lockedUTXOs, err := b.buildTransactionForPool(outputs, req.feeRate, req.chain33WithdrawHash, true, req.stickyUTXO, poolScript)
	if err != nil {
		return nil, nil, nil, err
	}

	log.Debug("buildWithdrawTx", "to", req.toAddress, "amount", req.amount, "feeRate", req.feeRate,
		"inputs", len(tx.TxIn), "outputs", len(tx.TxOut), "lockedUTXOs", len(lockedUTXOs))

	return tx, inputAmounts, lockedUTXOs, nil
}

// withdrawOutputs 构造提现的用户输出，并执行"不得付给用户充值脚本"这一桥侧护栏。
func (b *btcWallet) withdrawOutputs(req *withdrawRequest) ([]*wire.TxOut, error) {
	// 解析目标地址
	toAddr, err := btcutil.DecodeAddress(req.toAddress, &b.chainParams)
	if err != nil {
		return nil, fmt.Errorf("invalid to address: %w", err)
	}

	// 构建输出
	pkScript, err := txscript.PayToAddrScript(toAddr)
	if err != nil {
		return nil, fmt.Errorf("create pk script failed: %w", err)
	}

	// 护栏（不动式）：桥的自有付款不得落到用户 P2WSH 充值脚本上。
	// 违反它的后果见 rgbx/executor/validate_proof.go 的"冻结不变式"：桥自己付出去的那笔交易，
	// 收款用户可以拿回来当**充值证明**再铸一次（链上分不清付款方）。链上挡"发起人自己的充值地址"
	// （checkWithdraw 的 E15-a），并用 RegisterDepositScript 登记门禁要求认领 BTC 充值的地址必须
	// 先登记（checkDepositScriptRegistered）——所以能认领 BTC 充值的脚本都会进 watch 集；这里再做一道：
	// watch 集里的脚本命中即拒。
	// 只拒"我们自己发放过的脚本"，普通 P2WSH（交易所/多签/闪电通道）不受影响。
	if userID, ok := b.client.isWatchedDepositScript(pkScript); ok {
		log.Error("buildWithdrawTx refuse to pay a user deposit script (bridge self-payment invariant)",
			"toAddress", req.toAddress, "depositUserID", userID)
		return nil, fmt.Errorf("withdraw target %s is a user deposit script (userID %s): "+
			"paying it would let the payee re-claim the same btc tx as a deposit (double mint), refused",
			req.toAddress, userID)
	}

	return []*wire.TxOut{{
		Value:    int64(req.amount),
		PkScript: pkScript,
	}}, nil
}

// buildTransaction 手动构建交易
// 返回: (交易, 输入金额列表, 选中的UTXO列表, 错误)
func (b *btcWallet) buildTransaction(outputs []*wire.TxOut, feeRate btcutil.Amount, chain33Hash []byte,
	receiverPaysFee bool, stickyUTXO *UTXO) (*wire.MsgTx, []int64, []*UTXO, error) {
	return b.buildTransactionForPool(outputs, feeRate, chain33Hash, receiverPaysFee, stickyUTXO, b.tssPkScript)
}

func (b *btcWallet) buildTransactionForPool(outputs []*wire.TxOut, feeRate btcutil.Amount, chain33Hash []byte,
	receiverPaysFee bool, stickyUTXO *UTXO, poolScript []byte) (*wire.MsgTx, []int64, []*UTXO, error) {
	// 计算输出总额
	var outputTotal btcutil.Amount
	for _, output := range outputs {
		outputTotal += btcutil.Amount(output.Value)
	}

	hashStr := hex.EncodeToString(chain33Hash)
	selectionFeeRate := feeRate
	if receiverPaysFee {
		selectionFeeRate = 0
	}
	selectedUTXOs, inputTotal, err := b.selectWithdrawInputsForPool(outputTotal, selectionFeeRate, stickyUTXO, nil, poolScript)
	if err != nil {
		log.Error("buildTransaction select withdraw inputs failed", "hash", hashStr, "targetAmount", outputTotal, "err", err)
		return nil, nil, nil, err
	}

	tx, inputAmounts, err := b.buildTransactionFromInputsForPool(outputs, selectedUTXOs, inputTotal, feeRate, receiverPaysFee, chain33Hash, poolScript)
	if err != nil {
		// 构建失败时释放锁定（sticky 输入按既有口径保留）。
		b.releaseUTXOsExcept(selectedUTXOs, stickyUTXO)
		return nil, nil, nil, err
	}
	return tx, inputAmounts, selectedUTXOs, nil
}

// buildTransactionFromInputs 用**已选定并锁定**的输入组装交易。首次提现与加价替换共用它，
// 保证两条路径的输入顺序、OP_RETURN 承诺、找零与费率计算完全一致。
func (b *btcWallet) buildTransactionFromInputs(outputs []*wire.TxOut, selectedUTXOs []*UTXO,
	inputTotal btcutil.Amount, feeRate btcutil.Amount, receiverPaysFee bool,
	chain33Hash []byte) (*wire.MsgTx, []int64, error) {
	return b.buildTransactionFromInputsForPool(outputs, selectedUTXOs, inputTotal, feeRate,
		receiverPaysFee, chain33Hash, b.tssPkScript)
}

func (b *btcWallet) buildTransactionFromInputsForPool(outputs []*wire.TxOut, selectedUTXOs []*UTXO,
	inputTotal btcutil.Amount, feeRate btcutil.Amount, receiverPaysFee bool,
	chain33Hash []byte, poolScript []byte) (*wire.MsgTx, []int64, error) {

	if len(poolScript) == 0 {
		return nil, nil, fmt.Errorf("cannot build withdrawal without a target-generation pool script")
	}
	var outputTotal btcutil.Amount
	for _, output := range outputs {
		outputTotal += btcutil.Amount(output.Value)
	}
	hashStr := hex.EncodeToString(chain33Hash)

	// 创建交易
	tx := wire.NewMsgTx(wire.TxVersion)

	// 添加输入（全部 signal BIP125 RBF）
	inputAmounts := make([]int64, 0, len(selectedUTXOs))
	for _, utxo := range selectedUTXOs {
		txIn := wire.NewTxIn(&utxo.OutPoint, nil, nil)
		txIn.Sequence = withdrawInputSequence
		tx.AddTxIn(txIn)
		inputAmounts = append(inputAmounts, int64(utxo.Amount))
	}

	buf := make([]byte, 0, withdrawOpReturnDataLen)
	buf = append(buf, []byte(withdrawOpReturnPrefix)...)
	buf = append(buf, chain33Hash...)
	opScript, err := txscript.NullDataScript(buf)
	if err != nil {
		log.Error("build tx op script failed", "hash", hashStr, "err", err)
		return nil, nil, err
	}
	tx.AddTxOut(wire.NewTxOut(0, opScript))
	// 添加输出
	for _, output := range outputs {
		tx.AddTxOut(output)
	}

	// 计算实际手续费
	fee := estimateBtcFee(tx, feeRate)

	// 计算找零
	change := inputTotal - outputTotal
	if receiverPaysFee {
		// 提现输出金额过小，则不构建交易
		if fee+minChangeAmount >= outputTotal {
			log.Error("buildTransaction withdraw amount too small for fee", "hash", hashStr, "targetAmount", outputTotal,
				"fee", fee, "change", change)
			return nil, nil, fmt.Errorf("withdraw amount too small for fee: amount %d, fee %d", outputTotal, fee)
		}
		outputs[0].Value = int64(outputTotal - fee)
	} else {
		change = inputTotal - outputTotal - fee
	}

	// 注意：如果找零过小，会被用于交易费，由平台承担
	// 还有种方案是将这部分补贴给提现地址，减少用户提现成本
	if change > minChangeAmount {
		// 添加找零输出（使用该代次的预计算脚本）
		tx.AddTxOut(wire.NewTxOut(int64(change), poolScript))
	} else if change < 0 {
		// 资金不足
		log.Error("buildTransaction insufficient funds", "hash", hashStr, "targetAmount", outputTotal,
			"fee", fee, "change", change)
		return nil, nil, fmt.Errorf("insufficient funds: need %d, have %d", outputTotal+fee, inputTotal)
	}

	log.Debug("buildTransaction success", "inputs", len(selectedUTXOs), "inputTotal", inputTotal,
		"outputTotal", outputTotal, "fee", fee, "change", change)

	return tx, inputAmounts, nil
}

// errWithdrawBumpRateNotHigher 本次加价无法产出严格更高的费率：要么用户请求的费率不高于已生效
// 费率（过期/重复请求），要么按 dust 上限封顶后仍无法比上一版至少高 1 sat/vB（BIP125 的替换要求）。
// 调用方按"本次不签"处理（WARN），不写终态、不报错。
var errWithdrawBumpRateNotHigher = errors.New("withdraw bump cannot produce a higher fee rate")

// buildWithdrawReplacementTx 构造一笔加价替换交易。
//
// 复用首次提现的选择/组装逻辑，只额外保证：
//   - 绑定输入（sticky）必须作为输入出现，保证两版交易互斥，最多一笔能上链；
//   - 费率取 min(用户请求, dust 上限)：用户输出 = 原 pending 金额 - 手续费，必须 >= dust；
//   - 实际费率必须严格高于本地已生效费率（BIP125 要求至少 +1 sat/vB）。
func (b *btcWallet) buildWithdrawReplacementTx(req *withdrawRequest,
	outputs []*wire.TxOut) (*wire.MsgTx, []int64, []*UTXO, error) {

	if req.bump == nil || req.stickyUTXO == nil {
		return nil, nil, nil, fmt.Errorf("withdraw replacement requires a bump context and the bound sticky input")
	}
	requested := int64(req.bump.requestedFeeRate)
	applied := int64(req.bump.appliedFeeRate)
	if requested <= applied {
		return nil, nil, nil, errWithdrawBumpRateNotHigher
	}

	// 选择规则与首次提现完全一致（receiverPaysFee ⇒ 输入选择不预留手续费），sticky 会被追加为
	// 最后一个输入；主池不够时再补其它 UTXO。
	//
	// 上一版已签名的输入仍处于本笔提现的 lease 中（同一个 utxoLockID），它们不是"别人在用"的
	// UTXO：替换交易必须能把它们重新选回来（否则紧资金池下加价会失败、旧 lease 还会悬挂）。
	// 这里只把**上一版自己的输入**放进 allow 白名单，其它 lease 仍一律排除。
	poolScript, err := b.poolPkScriptForGeneration(req.generation)
	if err != nil {
		return nil, nil, nil, err
	}
	allowLeased := previousWithdrawInputOutpoints(req.bump.prevSignedTx)
	selected, inputTotal, err := b.selectWithdrawInputsForPool(req.amount, 0, req.stickyUTXO, allowLeased, poolScript)
	if err != nil {
		return nil, nil, nil, err
	}
	release := func() { b.releaseUTXOsExcept(selected, req.stickyUTXO) }

	// 硬要求：sticky 必须真的在输入集合里，否则无法保证与上一版互斥。
	if !containsOutPoint(selected, req.stickyUTXO.OutPoint) {
		release()
		return nil, nil, nil, fmt.Errorf("withdraw replacement did not reuse the bound sticky input %s",
			req.stickyUTXO.OutPoint.String())
	}

	// 手续费按"尚未加入找零输出"的交易大小计算（与 buildTransactionFromInputs 同口径）。
	// 交易结构（输入数量、目标脚本长度）与费率无关，所以先用 0 费率组装一次探测交易，
	// 从它反解出精确的计费大小；这样不必假设收款地址是 P2WPKH。
	probe, _, err := b.buildTransactionFromInputsForPool(outputs, selected, inputTotal, 0, true, req.chain33WithdrawHash, poolScript)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	baseSize, err := withdrawFeeBaseSize(probe, poolScript)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	maxFeasible := maxWithdrawFeeRate(int64(req.amount), baseSize)
	if maxFeasible <= 0 {
		release()
		return nil, nil, nil, fmt.Errorf("withdraw %s is too small to pay a replacement fee while keeping the output above dust",
			hex.EncodeToString(req.chain33WithdrawHash))
	}
	effective := requested
	if effective > maxFeasible {
		effective = maxFeasible
	}
	if effective <= applied {
		release()
		return nil, nil, nil, errWithdrawBumpRateNotHigher
	}
	req.bump.effectiveFeeRate = btcutil.Amount(effective)

	tx, inputAmounts, err := b.buildTransactionFromInputsForPool(outputs, selected, inputTotal,
		btcutil.Amount(effective), true, req.chain33WithdrawHash, poolScript)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	// 签名端还要求"新交易绝对手续费严格高于上一版"。输入集合可能变化（上一版多选了 UTXO），
	// 高费率不必然带来高绝对手续费；在发起 TSS 轮次前先算清楚，避免签名端拒签后干等超时。
	if req.bump.prevSignedTx != nil &&
		len(req.bump.prevInputAmounts) == len(req.bump.prevSignedTx.TxIn) {
		var prevFee int64
		for _, amount := range req.bump.prevInputAmounts {
			prevFee += amount
		}
		for _, out := range req.bump.prevSignedTx.TxOut {
			prevFee -= out.Value
		}
		var newFee int64
		for _, amount := range inputAmounts {
			newFee += amount
		}
		for _, out := range tx.TxOut {
			newFee -= out.Value
		}
		if prevFee > 0 && newFee <= prevFee {
			release()
			return nil, nil, nil, fmt.Errorf("%w: new absolute fee %d is not above the previous fee %d",
				errWithdrawBumpRateNotHigher, newFee, prevFee)
		}
	}
	// 后续 validateWithdrawTx 用同一费率核对手续费。
	req.feeRate = btcutil.Amount(effective)

	log.Info("buildWithdrawReplacementTx", "burnTxHash", hex.EncodeToString(req.chain33WithdrawHash),
		"requestedFeeRate", requested, "effectiveFeeRate", effective, "maxFeasibleFeeRate", maxFeasible,
		"stickyInput", req.stickyUTXO.OutPoint.String(), "inputs", len(selected),
		"btcTxid", tx.TxHash().String())
	return tx, inputAmounts, selected, nil
}

// containsOutPoint 判断输入集合里是否有指定 outpoint。
func containsOutPoint(utxos []*UTXO, op wire.OutPoint) bool {
	for _, utxo := range utxos {
		if utxo != nil && utxo.OutPoint == op {
			return true
		}
	}
	return false
}

// maxWithdrawFeeRate 是"用户输出仍 >= dust"允许的最大费率（sat/vB，向下取整）。
// 与 buildTransactionFromInputs 的边界保持一致：fee + minChangeAmount >= amount 即拒绝。
func maxWithdrawFeeRate(amount int64, baseSize int) int64 {
	if baseSize <= 0 {
		return 0
	}
	maxFee := amount - minChangeAmount - 1
	if maxFee <= 0 {
		return 0
	}
	return maxFee / int64(baseSize)
}

// withdrawFeeBaseSize 返回提现交易的"计费大小"：未签交易的序列化大小 + 每输入 108 字节的
// witness 估算，再扣除找零输出（手续费在加入找零输出之前计算，见 buildTransactionFromInputs）。
// 它让签名节点能从交易本身反解出实际费率，而不需要相信通知里的任何声称值。
func withdrawFeeBaseSize(tx *wire.MsgTx, poolScript []byte) (int, error) {
	if tx == nil || len(tx.TxIn) == 0 {
		return 0, fmt.Errorf("withdraw tx has no inputs")
	}
	size := tx.SerializeSize() + len(tx.TxIn)*108
	if len(poolScript) > 0 {
		for _, out := range tx.TxOut {
			if bytes.Equal(out.PkScript, poolScript) {
				size -= 8 + wire.VarIntSerializeSize(uint64(len(out.PkScript))) + len(out.PkScript)
			}
		}
	}
	if size <= 0 {
		return 0, fmt.Errorf("withdraw tx fee base size is not positive")
	}
	return size, nil
}

// listUnspent 获取可用UTXO
func (b *btcWallet) listUnspent() ([]*UTXO, error) {
	return b.listUnspentForPool(b.tssPkScript)
}

// listUnspentForPool lists unspent UTXOs belonging to one generation's main pool script.
func (b *btcWallet) listUnspentForPool(poolScript []byte) ([]*UTXO, error) {

	// 获取钱包中的未花费输出
	unspentOutputs, err := b.Wallet.ListUnspent(b.requiredConfs, math.MaxInt32, "")
	if err != nil {
		return nil, fmt.Errorf("list unspent from wallet failed: %w", err)
	}

	var utxos []*UTXO
	totalAmount := btcutil.Amount(0)
	for _, output := range unspentOutputs {
		// 解析OutPoint
		txHash, err := chainhash.NewHashFromStr(output.TxID)
		if err != nil {
			log.Error("listUnspent invalid txid", "txid", output.TxID, "err", err)
			continue
		}

		// 转换金额
		amount, err := btcutil.NewAmount(output.Amount)
		if err != nil {
			log.Error("listUnspent invalid amount", "amount", output.Amount, "err", err)
			continue
		}

		// 解析脚本
		pkScript, err := hex.DecodeString(output.ScriptPubKey)
		if err != nil {
			log.Error("listUnspent invalid script", "script", output.ScriptPubKey, "err", err)
			continue
		}
		if !bytes.Equal(pkScript, poolScript) {
			log.Debug("listUnspent skip non-tss utxo", "txid", output.TxID, "vout", output.Vout, "amount", amount)
			continue
		}
		// RGB seal 排除（HR-5）：seal（含 pending-mint）不得进 BTC 提现费池，否则会花掉 RGB 资产背书。
		if b.client.rgb20 != nil {
			op := wire.OutPoint{Hash: *txHash, Index: output.Vout}
			if b.client.rgb20.IsSealOutpoint(op.String()) {
				log.Debug("listUnspent skip rgb seal", "outpoint", op.String(), "amount", amount)
				continue
			}
		}

		utxo := &UTXO{
			OutPoint: wire.OutPoint{
				Hash:  *txHash,
				Index: output.Vout,
			},
			Amount:   amount,
			PkScript: pkScript,
		}
		utxos = append(utxos, utxo)
		totalAmount += amount
	}

	log.Debug("listUnspent", "count", len(utxos), "totalAmount", totalAmount.ToBTC())
	return utxos, nil
}

// selectWithdrawInputs lists, selects and leases the inputs of a withdrawal. Tests may
// inject selectInputsFn when no wallet is available.
func (b *btcWallet) selectWithdrawInputs(target, feeRate btcutil.Amount, sticky *UTXO,
	allowLeased map[wire.OutPoint]struct{}) ([]*UTXO, btcutil.Amount, error) {
	return b.selectWithdrawInputsForPool(target, feeRate, sticky, allowLeased, b.tssPkScript)
}

func (b *btcWallet) selectWithdrawInputsForPool(target, feeRate btcutil.Amount, sticky *UTXO,
	allowLeased map[wire.OutPoint]struct{}, poolScript []byte) ([]*UTXO, btcutil.Amount, error) {
	// 整个「列出 → 过滤有效 lease → 选择 → 锁定」必须与 RGB20 费输入预留互斥，否则两条路径会
	// 选中同一笔主池 UTXO（见 selectMu 注释）。
	b.selectMu.Lock()
	defer b.selectMu.Unlock()
	// Refresh fail-closed and reject a registered seal used as sticky input inside the
	// selection critical section: a seal registered by another path while this caller was
	// waiting for selectMu must be visible before any UTXO is listed.
	if err := b.refreshRgbSealsBeforeFeeSelection(); err != nil {
		return nil, 0, err
	}
	if err := b.rejectRgbSealAsSticky(sticky); err != nil {
		return nil, 0, err
	}
	if b.selectInputsFn != nil {
		return b.selectInputsFn(target, feeRate, sticky)
	}
	utxos, err := b.selectableUnspentForPool(allowLeased, poolScript)
	if err != nil {
		return nil, 0, fmt.Errorf("list unspent failed: %w", err)
	}
	// sticky 会由 selectAndLockUTXOs 作为独立输入追加并计入金额：若它仍留在候选列表里，会被
	// 重复选中/重复计额，产出含重复输入的无效交易。先从候选里移除。
	if sticky != nil {
		utxos = removeOutpoint(utxos, sticky.OutPoint)
	}
	// 选择并锁定UTXO（防止并发双花）
	return b.selectAndLockUTXOs(utxos, target, feeRate, sticky)
}

// refreshRgbSealsBeforeFeeSelection refreshes the local RGB seal index fail-closed before
// selecting main-pool fee inputs.
//
// The local SealIndex may be missing seals the sidecar already knows (for example a freshly
// issued genesis seal). They must be pulled and registered before listUnspentForPool runs;
// otherwise the seal is treated as a plain main-pool UTXO and spent as a BTC withdrawal fee
// input, burning the RGB asset backing. Callers must call this while holding selectMu so a
// seal registered by another path during lock wait is visible before listing UTXOs.
// With no rgb20 adapter configured (phase1 BTC-only) this is a no-op; when configured, a
// refresh failure refuses to continue selection.
func (b *btcWallet) refreshRgbSealsBeforeFeeSelection() error {
	if b == nil || b.client == nil || b.client.rgb20 == nil {
		return nil
	}
	if err := b.client.rgb20.RefreshSealStatusesForFeeSelection(); err != nil {
		return fmt.Errorf("refresh rgb seal index before selecting main-pool fee inputs: %w", err)
	}
	return nil
}

// rejectRgbSealAsSticky refuses to use a registered RGB seal as a sticky bound input (for
// example a fee-bump rebuild reusing inputs from the previous version). Sticky inputs are
// appended directly as transaction inputs without passing through listUnspent's seal filter,
// so they need a separate guard.
func (b *btcWallet) rejectRgbSealAsSticky(sticky *UTXO) error {
	if sticky == nil || b == nil || b.client == nil || b.client.rgb20 == nil {
		return nil
	}
	if b.client.rgb20.IsSealOutpoint(sticky.OutPoint.String()) {
		return fmt.Errorf("withdraw sticky input %s is a registered rgb seal; refusing to spend RGB backing",
			sticky.OutPoint.String())
	}
	return nil
}

// selectableUnspent 返回可用于选择的 UTXO 列表，并排除当前仍有效的 lease（allowLeased 中的
// outpoint 例外，仅供加价替换复用上一版自己的输入）。
//
// btcwallet 的 ListUnspent **不读** wtxmgr 的持久 lease（它只过滤内存里的 Wallet.LockedOutpoint），
// 而提现/候选预留用的是 LeaseOutput（落在 wtxmgr）。所以必须显式减去有效 lease，否则上一次
// (或另一条路径) 已锁定但还没花的 UTXO 会被重复选中。
func (b *btcWallet) selectableUnspent(allowLeased map[wire.OutPoint]struct{}) ([]*UTXO, error) {
	return b.selectableUnspentForPool(allowLeased, nil)
}

func (b *btcWallet) selectableUnspentForPool(allowLeased map[wire.OutPoint]struct{}, poolScript []byte) ([]*UTXO, error) {
	if len(poolScript) == 0 {
		// Callers that do not target a specific generation (fee-input reservation) use the
		// active main pool script; a nil script must never compare equal to no UTXO.
		poolScript = b.tssPkScript
	}
	var utxos []*UTXO
	var err error
	if b.listUnspentFn != nil {
		utxos, err = b.listUnspentFn()
	} else {
		utxos, err = b.listUnspentForPool(poolScript)
	}
	if err != nil {
		return nil, err
	}
	leased, err := b.leasedOutpoints()
	if err != nil {
		// 读不到 lease 就不能安全选择：fail-closed，绝不忽略 lease 再选一遍。
		return nil, fmt.Errorf("read live utxo leases: %w", err)
	}
	return excludeLeasedOutpoints(utxos, leased, allowLeased), nil
}

// excludeLeasedOutpoints 返回 utxos 中"未被 lease"或"在 allowLeased 白名单里"的子集（新切片）。
//
// allowLeased 只供加价替换使用：上一版已签名的输入是同一笔提现在上一次构建时锁定的，必须允许
// 复用（RBF 替换要在它们之上加价）。其它任何 lease 一律排除。
func excludeLeasedOutpoints(utxos []*UTXO, leased, allowLeased map[wire.OutPoint]struct{}) []*UTXO {
	if len(leased) == 0 {
		return utxos
	}
	out := make([]*UTXO, 0, len(utxos))
	for _, utxo := range utxos {
		if _, ok := leased[utxo.OutPoint]; ok {
			if _, allowed := allowLeased[utxo.OutPoint]; !allowed {
				continue
			}
		}
		out = append(out, utxo)
	}
	return out
}

// removeOutpoint 返回去掉指定 outpoint 的 UTXO 列表（新切片）。
func removeOutpoint(utxos []*UTXO, op wire.OutPoint) []*UTXO {
	out := make([]*UTXO, 0, len(utxos))
	for _, utxo := range utxos {
		if utxo.OutPoint == op {
			continue
		}
		out = append(out, utxo)
	}
	return out
}

// previousWithdrawInputOutpoints 返回上一版已签名提现交易的输入 outpoint 集合（加价替换的
// lease 白名单）。tx 为空时返回 nil（调用方随后仍会按缺 bump 上下文拒绝）。
func previousWithdrawInputOutpoints(tx *wire.MsgTx) map[wire.OutPoint]struct{} {
	if tx == nil || len(tx.TxIn) == 0 {
		return nil
	}
	out := make(map[wire.OutPoint]struct{}, len(tx.TxIn))
	for _, in := range tx.TxIn {
		out[in.PreviousOutPoint] = struct{}{}
	}
	return out
}

// wtxmgrNamespaceKey 是 btcwallet 里 wtxmgr 的顶层桶名。
//
// btcwallet 的 wallet.wtxmgrNamespaceKey 未导出、无法直接引用，这里按字面对齐
// （其定义就是 []byte("wtxmgr")）。**升级 btcwallet 时必须核对该桶名是否变化**，否则 lease
// 过滤会静默失效、退回到"只看列表面"的错误行为。
var wtxmgrNamespaceKey = []byte("wtxmgr")

// leasedOutputLockIDs 返回 wtxmgr 中当前仍有效的 lease outpoint -> LockID 映射（已过期的
// 由 ListLockedOutputs 跳过）。注入的 leasedOutpointsFn 没有 LockID 信息，按"其它路径的
// lease"处理（用非 utxoLockID 的占位值），保持 fail-closed。
//
// b.db / b.Wallet / b.TxStore 为空（手写或测试钱包）时降级为不过滤（返回空集合）。
func (b *btcWallet) leasedOutputLockIDs() (map[wire.OutPoint]wtxmgr.LockID, error) {
	if b.leasedOutputIDsFn != nil {
		return b.leasedOutputIDsFn()
	}
	if b.leasedOutpointsFn != nil {
		leased, err := b.leasedOutpointsFn()
		if err != nil {
			return nil, err
		}
		ids := make(map[wire.OutPoint]wtxmgr.LockID, len(leased))
		for op := range leased {
			ids[op] = wtxmgr.LockID{1} // legacy test injection: treat as another path
		}
		return ids, nil
	}
	if b.db == nil || b.Wallet == nil || b.TxStore == nil {
		return nil, nil
	}
	leased := make(map[wire.OutPoint]wtxmgr.LockID)
	err := walletdb.View(b.db, func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(wtxmgrNamespaceKey)
		if ns == nil {
			return nil
		}
		outputs, err := b.TxStore.ListLockedOutputs(ns)
		if err != nil {
			return err
		}
		for _, o := range outputs {
			leased[o.Outpoint] = o.LockID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return leased, nil
}

// leasedOutpoints 返回 wtxmgr 中当前仍有效的 lease outpoint 集合（已过期的由 ListLockedOutputs 跳过）。
//
// b.db / b.Wallet / b.TxStore 为空（手写或测试钱包）时降级为不过滤（返回空集合）。
func (b *btcWallet) leasedOutpoints() (map[wire.OutPoint]struct{}, error) {
	ids, err := b.leasedOutputLockIDs()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	leased := make(map[wire.OutPoint]struct{}, len(ids))
	for op := range ids {
		leased[op] = struct{}{}
	}
	return leased, nil
}

// leaseOutput 锁定单笔主池 UTXO（默认 Wallet.LeaseOutput，测试可注入）。
func (b *btcWallet) leaseOutput(op wire.OutPoint) (time.Time, error) {
	if b.leaseOutputFn != nil {
		return time.Time{}, b.leaseOutputFn(op)
	}
	return b.Wallet.LeaseOutput(utxoLockID, op, utxoLeaseDuration)
}

// selectUTXOs 找到最少数量的UTXO组合
// 策略：按金额从大到小排序，依次选择直到满足需求
func (b *btcWallet) selectUTXOs(utxos []*UTXO, targetAmount, feeRate btcutil.Amount, stickyCount int) ([]*UTXO, btcutil.Amount, error) {
	// 按金额从小到大排序
	sorted := make([]*UTXO, len(utxos))
	copy(sorted, utxos)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Amount < sorted[j].Amount
	})

	//从小到大，找第一个大于等于amount的UTXO索引，如果没有则返回最大的
	findFirstGreaterOrEqual := func(sorted []*UTXO, amount btcutil.Amount) int {

		for i := 0; i < len(sorted); i++ {
			if sorted[i].Amount >= amount {
				return i
			}
		}
		return len(sorted) - 1
	}

	var selected []*UTXO
	var total btcutil.Amount
	for len(sorted) > 0 {
		// 估算当前手续费
		txSize := b.estimateTxSize(len(selected)+stickyCount+1, 2, withdrawOpReturnScriptLen)
		fee := btcutil.Amount(txSize) * feeRate
		needed := targetAmount + fee - total
		idx := findFirstGreaterOrEqual(sorted, needed)
		selected = append(selected, sorted[idx])
		total += sorted[idx].Amount
		sorted = sorted[:idx]
		// 检查是否满足需求
		if targetAmount+fee <= total {
			log.Debug("selectUTXOs success", "selected", len(selected), "total", total,
				"target", targetAmount, "fee", fee, "waste", total-targetAmount-fee)
			return selected, total, nil
		}
	}

	log.Debug("selectUTXOs insufficient funds", "target", targetAmount, "total", total)
	return nil, 0, fmt.Errorf("insufficient funds: need %d, have %d", targetAmount, total)
}

// estimateTxSize 估算交易大小
// inputCount: 输入数量
// p2wpkhOutputCount: P2WPKH输出数量
// opReturnScriptSize: OP_RETURN脚本长度（字节）
// 返回: 交易大小（字节）
func (b *btcWallet) estimateTxSize(inputCount, p2wpkhOutputCount, opReturnScriptSize int) int {
	// 基本交易大小
	baseSize := 10 // version(4) + locktime(4) + input_count(1) + output_count(1)

	// P2WPKH输入大小
	// - OutPoint: 36字节 (txid:32 + index:4)
	// - ScriptSig: 1字节 (空)
	// - Sequence: 4字节
	// - Witness: ~108字节 (signature:72 + pubkey:33 + witness_count:1 + lengths:2)
	inputSize := inputCount * (36 + 1 + 4 + 108)

	// P2WPKH输出大小
	// - Value: 8字节
	// - ScriptPubKey: 23字节 (OP_0 + 20字节pubkey hash)
	outputSize := p2wpkhOutputCount * (8 + 23)
	if opReturnScriptSize > 0 {
		outputSize += 8 + 1 + opReturnScriptSize // value + script len + script
	}

	return baseSize + inputSize + outputSize
}

// selectAndLockUTXOs 选择并锁定UTXO（用于提现交易）
// 使用wallet.LeaseOutput实现持久化锁定，防止UTXO被重复使用
func (b *btcWallet) selectAndLockUTXOs(utxos []*UTXO, targetAmount, feeRate btcutil.Amount, stickyUTXO *UTXO) ([]*UTXO, btcutil.Amount, error) {

	log.Debug("selectAndLockUTXOs", "total", len(utxos), "targetAmount", targetAmount,
		"feeRate", feeRate, "stickyUTXO", stickyUTXO != nil)

	stickyCount := 0
	if stickyUTXO != nil {
		targetAmount -= stickyUTXO.Amount
		// 如果剩余所需金额为0，且没有其他UTXO，则直接返回指定输入
		if len(utxos) == 0 && targetAmount <= 0 {
			return []*UTXO{stickyUTXO}, stickyUTXO.Amount, nil
		}
		stickyCount = 1
	}

	selected, total, err := b.selectUTXOs(utxos, targetAmount, feeRate, stickyCount)
	if err != nil {
		log.Error("selectAndLockUTXOs selectUTXOs failed", "utxos", len(utxos), "targetAmount", targetAmount,
			"feeRate", feeRate, "err", err)
		return nil, 0, err
	}
	// 如果存在指定输入，则将其添加到选中的UTXO列表中，并累加金额
	if stickyUTXO != nil {
		selected = append(selected, stickyUTXO)
		total += stickyUTXO.Amount
	}

	// 锁定选中的UTXO
	lockedUTXOs := make([]*UTXO, 0, len(selected))
	for _, utxo := range selected {
		// 锁定选中的 UTXO（生产走 wallet.LeaseOutput，测试可注入）。
		expiry, err := b.leaseOutput(utxo.OutPoint)
		if err != nil {
			log.Error("selectAndLockUTXOs lease output failed", "outpoint", utxo.OutPoint.String(), "err", err)
			// 锁定失败，释放已锁定的UTXO
			b.releaseUTXOsExcept(lockedUTXOs, stickyUTXO)
			return nil, 0, fmt.Errorf("lease output failed: %w", err)
		}

		lockedUTXOs = append(lockedUTXOs, utxo)
		log.Debug("selectAndLockUTXOs locked UTXO", "outpoint", utxo.OutPoint.String(), "amount", utxo.Amount, "expiry", expiry)
	}

	log.Debug("selectAndLockUTXOs success", "utxos", len(utxos), "selected", len(lockedUTXOs),
		"totalAmount", total, "targetAmount", targetAmount, "feeRate", feeRate)

	return lockedUTXOs, total, nil
}

// selectFeeCandidateUTXOs 从已列出的主池 UTXO 里按金额降序选取，直到覆盖 target，最多 maxInputs 笔。
//
// 覆盖不了（金额不足，或在 maxInputs 笔内凑不够）就返回错误（fail-closed）：调用方据此在构建
// 提现之前失败，而不是让侧车自己去挑 UTXO。maxInputs 是有界的输入数上界（见 rgb20withdraw.go），
// 它同时限制预留数量与最坏情况的交易体积。
func selectFeeCandidateUTXOs(utxos []*UTXO, target btcutil.Amount, maxInputs int) ([]*UTXO, error) {
	if target <= 0 {
		return nil, nil
	}
	if maxInputs <= 0 {
		return nil, fmt.Errorf("fee candidate input bound must be positive, got %d", maxInputs)
	}
	sorted := make([]*UTXO, len(utxos))
	copy(sorted, utxos)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Amount > sorted[j].Amount })

	selected := make([]*UTXO, 0, maxInputs)
	var total btcutil.Amount
	for _, utxo := range sorted {
		if len(selected) >= maxInputs {
			break
		}
		selected = append(selected, utxo)
		total += utxo.Amount
		if total >= target {
			return selected, nil
		}
	}
	return nil, fmt.Errorf(
		"insufficient main-pool BTC to reserve rgb20 fee inputs: need %d sat within %d inputs, have %d sat",
		target, maxInputs, total)
}

// reserveMainPoolUTXOs 列出主池（listUnspent 已排除 RGB seal）、排除当前有效 lease、按确定规则
// 选出覆盖 target 的有界 UTXO 集合，并用 LeaseOutput 逐笔锁定。任何一步失败都会释放已锁定的部分。
//
// 整个临界区与 BTC 提现的选择共用 selectMu（见其注释），且同样减去有效 lease，因此 BTC 提现与
// RGB20 费输入候选不会选中同一笔主池 UTXO。
//
// 这是 RGB20 提现费输入的唯一选池入口：选池、锁池、seal 排除都收敛在这里，侧车不再自行挑选。
func (b *btcWallet) reserveMainPoolUTXOs(target btcutil.Amount, maxInputs int) ([]*UTXO, error) {
	b.selectMu.Lock()
	defer b.selectMu.Unlock()
	// Refresh inside selectMu so seals registered while waiting for the lock are excluded
	// before listing main-pool UTXOs (fail-closed).
	if err := b.refreshRgbSealsBeforeFeeSelection(); err != nil {
		return nil, err
	}
	utxos, err := b.selectableUnspent(nil)
	if err != nil {
		return nil, fmt.Errorf("list unspent for fee candidates: %w", err)
	}
	selected, err := selectFeeCandidateUTXOs(utxos, target, maxInputs)
	if err != nil {
		return nil, err
	}
	locked := make([]*UTXO, 0, len(selected))
	for _, utxo := range selected {
		if _, err := b.leaseOutput(utxo.OutPoint); err != nil {
			log.Error("reserveMainPoolUTXOs lease output failed",
				"outpoint", utxo.OutPoint.String(), "err", err)
			b.releaseUTXOsExcept(locked, nil)
			return nil, fmt.Errorf("lease fee-input candidate %s: %w", utxo.OutPoint.String(), err)
		}
		locked = append(locked, utxo)
	}
	return locked, nil
}

// leaseMainPoolOutpoints 按 outpoint 精确锁定主池（TSS 脚本）UTXO，供 sticky 重放的旧费输入使用。
//
// 与 reserveMainPoolUTXOs 共用 selectMu，并逐项核验：outpoint 必须仍在主池未花列表里
// （listUnspent 已排除 RGB seal / 非 TSS 脚本）；当前 lease 若是本钱包同一 utxoLockID 的
// 残留（例如签名阶段崩溃留下的 24h 租约），接受并续租（wtxmgr.LockOutput 对同 LockID 幂等
// 且刷新到期时间）；被其它 LockID 租用的仍 fail-closed。任一 outpoint 不满足或 lease 失败
// → 释放本次已锁定的部分并返回错误。
func (b *btcWallet) leaseMainPoolOutpoints(outpoints []string) ([]*UTXO, error) {
	b.selectMu.Lock()
	defer b.selectMu.Unlock()
	// Same fail-closed seal refresh as the other main-pool selection entrypoints, under the
	// same lock as listUnspent so a new seal is excluded before replay fee inputs are checked.
	if err := b.refreshRgbSealsBeforeFeeSelection(); err != nil {
		return nil, err
	}

	var all []*UTXO
	var err error
	if b.listUnspentFn != nil {
		all, err = b.listUnspentFn()
	} else {
		all, err = b.listUnspent()
	}
	if err != nil {
		return nil, fmt.Errorf("list unspent for replayed fee inputs: %w", err)
	}
	byOp := make(map[wire.OutPoint]*UTXO, len(all))
	for _, u := range all {
		byOp[u.OutPoint] = u
	}
	leased, err := b.leasedOutputLockIDs()
	if err != nil {
		return nil, fmt.Errorf("read live utxo leases: %w", err)
	}
	seen := make(map[wire.OutPoint]struct{}, len(outpoints))
	selected := make([]*UTXO, 0, len(outpoints))
	for _, raw := range outpoints {
		op, err := wire.NewOutPointFromString(raw)
		if err != nil {
			b.releaseUTXOsExcept(selected, nil)
			return nil, fmt.Errorf("invalid replayed fee input outpoint %q: %w", raw, err)
		}
		if _, dup := seen[*op]; dup {
			continue
		}
		seen[*op] = struct{}{}
		if id, busy := leased[*op]; busy && id != utxoLockID {
			b.releaseUTXOsExcept(selected, nil)
			return nil, fmt.Errorf("replayed fee input %s is leased by another path", raw)
		}
		u, ok := byOp[*op]
		if !ok {
			b.releaseUTXOsExcept(selected, nil)
			return nil, fmt.Errorf("replayed fee input %s is no longer an unspent main-pool utxo", raw)
		}
		if _, err := b.leaseOutput(u.OutPoint); err != nil {
			b.releaseUTXOsExcept(selected, nil)
			return nil, fmt.Errorf("lease replayed fee input %s: %w", raw, err)
		}
		selected = append(selected, u)
	}
	return selected, nil
}

// releaseUTXOsExcept 释放UTXO锁定，可选保留指定输入不释放
func (b *btcWallet) releaseUTXOsExcept(utxos []*UTXO, keep *UTXO) {
	if len(utxos) == 0 {
		return
	}

	log.Debug("releaseUTXOs start", "count", len(utxos))

	for _, utxo := range utxos {
		if keep != nil && utxo.OutPoint == keep.OutPoint {
			log.Debug("releaseUTXOsExcept keep sticky UTXO", "outpoint", utxo.OutPoint.String(), "amount", utxo.Amount)
			continue
		}
		release := func(op wire.OutPoint) error {
			if b.releaseOutputFn != nil {
				return b.releaseOutputFn(op)
			}
			if b.Wallet == nil {
				return fmt.Errorf("btc wallet not started")
			}
			return b.Wallet.ReleaseOutput(utxoLockID, op)
		}
		err := release(utxo.OutPoint)
		if err != nil {
			log.Error("releaseUTXOs release output failed",
				"outpoint", utxo.OutPoint.String(),
				"err", err)
		}
	}
}

// UTXO 结构
type UTXO struct {
	OutPoint wire.OutPoint
	Amount   btcutil.Amount
	PkScript []byte
}

// sendRawTransaction submits a fully signed transaction without logging. Callers choose
// the log policy (initial broadcast vs. periodic replay).
func (b *btcWallet) sendRawTransaction(tx *wire.MsgTx) error {
	if b.sendRawTxFn != nil {
		return b.sendRawTxFn(tx)
	}
	if b.rpcClient != nil {
		_, err := b.rpcClient.SendRawTransaction(tx, false)
		return err
	}
	_, err := b.chainClient.SendRawTransaction(tx, false)
	return err
}

// broadcastTransaction 广播交易
// lockedUTXOs: 已锁定的UTXO列表，广播失败时会自动释放
func (b *btcWallet) broadcastTransaction(tx *wire.MsgTx, btcTxHash string) error {
	if err := b.sendRawTransaction(tx); err != nil {
		log.Error("BroadcastTransaction failed", "txHash", btcTxHash, "err", err)
		return err
	}
	log.Debug("broadcastTransaction success", "txHash", btcTxHash)
	return nil
}

// broadcastSignedWithdrawTx broadcasts a signed withdrawal and, once the broadcast has
// succeeded, records its final bytes for periodic replay. A persistence failure is logged
// but does not fail the call: the broadcast already happened.
func (b *btcWallet) broadcastSignedWithdrawTx(tx *wire.MsgTx, btcTxHash string, burnTxHash []byte,
	meta ...*signedWithdrawReplayMeta) error {
	if err := b.broadcastTransaction(tx, btcTxHash); err != nil {
		return err
	}
	if b.client != nil {
		if len(meta) > 0 && meta[0] != nil {
			b.client.persistSignedWithdrawTxBestEffortWithMeta(burnTxHash, tx, meta[0])
		} else {
			b.client.persistSignedWithdrawTxBestEffort(burnTxHash, tx)
		}
	}
	return nil
}

func buildBtcSpv(txHash, blockHash string, blockTime int64, blockHeight uint64, txs [][]byte, txIndex uint32) *ltypes.BtcSpv {
	return &ltypes.BtcSpv{
		TxHash:      txHash,
		Time:        blockTime,
		Height:      blockHeight,
		BlockHash:   blockHash,
		TxIndex:     txIndex,
		BranchProof: merkle.GetMerkleBranch(txs, txIndex),
	}
}

func buildTxHashesFromVerbose(txIDs []string, targetTxHash string) ([][]byte, uint32, error) {
	txs := make([][]byte, 0, len(txIDs))
	txIndex := uint32(0)
	found := false
	for idx, txID := range txIDs {
		hash, err := chainhash.NewHashFromStr(txID)
		if err != nil {
			return nil, 0, err
		}
		txs = append(txs, hash.CloneBytes())
		if txID == targetTxHash {
			txIndex = uint32(idx)
			found = true
		}
	}
	if !found {
		return nil, 0, fmt.Errorf("tx not found in block")
	}
	return txs, txIndex, nil
}

func buildTxHashesFromBlockTxs(blockTxs []*wire.MsgTx, targetTxHash chainhash.Hash) ([][]byte, uint32, error) {
	txs := make([][]byte, 0, len(blockTxs))
	txIndex := uint32(0)
	found := false
	for idx, tx := range blockTxs {
		hash := tx.TxHash()
		txs = append(txs, hash.CloneBytes())
		if hash == targetTxHash {
			txIndex = uint32(idx)
			found = true
		}
	}
	if !found {
		return nil, 0, fmt.Errorf("tx not found in block")
	}
	return txs, txIndex, nil
}

// btcExistenceProof bundles the legacy BtcSpv fields with the coinbase inclusion data
// required by BtcTxProof (coinbaseTxData + coinbaseMerkleProof).
type btcExistenceProof struct {
	spv                 *ltypes.BtcSpv
	coinbaseTxData      []byte
	coinbaseMerkleProof [][]byte
}

// rawCoinbaseTx returns the raw non-witness-serialized coinbase transaction of blockHash.
func (b *btcWallet) rawCoinbaseTx(blockHash chainhash.Hash) ([]byte, error) {
	if b.coinbaseTxFn != nil {
		return b.coinbaseTxFn(&blockHash)
	}
	if b.rpcClient == nil {
		return nil, fmt.Errorf("coinbase tx source unavailable")
	}
	block, err := b.rpcClient.GetBlock(&blockHash)
	if err != nil {
		return nil, err
	}
	if block == nil || len(block.Transactions) == 0 {
		return nil, fmt.Errorf("block has no transactions")
	}
	return btcproof.SerializeNoWitness(block.Transactions[0])
}

// validateCoinbaseForBlock strictly parses raw coinbase transaction bytes and checks
// that they are the block's first transaction (txIDs[0]).
func validateCoinbaseForBlock(txIDs []string, coinbaseTxData []byte) error {
	if len(txIDs) == 0 {
		return fmt.Errorf("block has no transactions")
	}
	coinbaseTx, err := btcproof.ParseCoinbaseStrict(coinbaseTxData)
	if err != nil {
		return err
	}
	if got := coinbaseTx.TxHash().String(); got != txIDs[0] {
		return fmt.Errorf("coinbase txid %s does not match block tx[0] %s", got, txIDs[0])
	}
	return nil
}

// buildTxExistenceProof 计算交易存在性证明（SPV）
// 输入: pendingTx（需要包含 tx 和 blockHash）
// 输出: ltypes.BtcSpv（不含 coinbase 数据；需要完整 BtcTxProof 字段时用
// buildTxExistenceProofWithCoinbase）
//
// getblockverbose 路径带块级缓存：同一区块里的 N 笔充值只取一次块。缓存键是 blockHash，
// 块内容对给定 hash 不可变（重组后是同高度、不同 hash 的另一个块），因此无需失效逻辑。
// 缓存取块失败时退回原来的 neutrino 路径；缓存本身绝不会让证明失败或返回空证明。
func (b *btcWallet) buildTxExistenceProof(pending *btcPendingTx) (*ltypes.BtcSpv, error) {
	proof, err := b.buildTxExistenceProofWithCoinbase(pending)
	if err != nil {
		return nil, err
	}
	return proof.spv, nil
}

// buildTxExistenceProofWithCoinbase computes the SPV proof together with the block's
// coinbase tx bytes and its merkle branch. Any failure to obtain a valid coinbase is
// fail-closed: the verbose path falls back to the neutrino block path, and if that is
// unavailable the proof build returns an error instead of emitting an invalid proof.
func (b *btcWallet) buildTxExistenceProofWithCoinbase(pending *btcPendingTx) (*btcExistenceProof, error) {
	if pending == nil || pending.tx == nil {
		return nil, fmt.Errorf("pending tx data missing")
	}
	if pending.blockHeight <= 0 {
		return nil, fmt.Errorf("invalid pending block height")
	}
	txHashStr := pending.tx.TxHash().String()
	if fetch := b.blockVerboseEndpoint(); fetch != nil {
		meta, err := b.blockCache.getOrLoad(pending.blockHash, func(hash chainhash.Hash) (*btcBlockMeta, error) {
			block, err := fetch(&hash)
			if err != nil {
				return nil, err
			}
			if block == nil || len(block.Tx) == 0 {
				return nil, fmt.Errorf("empty block result")
			}
			coinbaseTxData, err := b.rawCoinbaseTx(hash)
			if err != nil {
				return nil, fmt.Errorf("fetch coinbase tx: %w", err)
			}
			if err := validateCoinbaseForBlock(block.Tx, coinbaseTxData); err != nil {
				return nil, fmt.Errorf("invalid coinbase tx: %w", err)
			}
			return &btcBlockMeta{
				txIDs:          block.Tx,
				time:           block.Time,
				height:         block.Height,
				coinbaseTxData: coinbaseTxData,
			}, nil
		})
		if err != nil {
			log.Error("buildTxExistenceProof GetBlockVerbose failed, fallback neutrino",
				"txHash", txHashStr, "blockHash", pending.blockHash.String(), "err", err)
		} else {
			txs, txIndex, err := buildTxHashesFromVerbose(meta.txIDs, txHashStr)
			if err != nil {
				log.Error("buildTxExistenceProof buildTxHashesFromVerbose failed",
					"txHash", txHashStr, "blockHash", pending.blockHash.String(), "err", err)
				return nil, err
			}
			return &btcExistenceProof{
				spv: buildBtcSpv(
					txHashStr, pending.blockHash.String(), meta.time, uint64(meta.height), append([][]byte(nil), txs...), txIndex,
				),
				coinbaseTxData:      meta.coinbaseTxData,
				coinbaseMerkleProof: merkle.GetMerkleBranch(txs, 0),
			}, nil
		}
	}

	if b.chainClient == nil {
		return nil, fmt.Errorf("btc block source unavailable")
	}
	block, err := b.chainClient.GetBlock(&pending.blockHash)
	if err != nil {
		log.Error("buildTxExistenceProof GetBlock failed",
			"txHash", txHashStr, "blockHash", pending.blockHash.String(), "err", err)
		return nil, err
	}
	if block == nil || len(block.Transactions) == 0 {
		return nil, fmt.Errorf("block has no transactions")
	}

	txs, txIndex, err := buildTxHashesFromBlockTxs(block.Transactions, pending.txHash)
	if err != nil {
		log.Error("buildTxExistenceProof buildTxHashesFromBlockTxs failed",
			"txHash", txHashStr, "blockHash", pending.blockHash.String(), "err", err)
		return nil, err
	}
	coinbaseTxData, err := btcproof.SerializeNoWitness(block.Transactions[0])
	if err != nil {
		return nil, fmt.Errorf("serialize coinbase tx: %w", err)
	}
	if _, err := btcproof.ParseCoinbaseStrict(coinbaseTxData); err != nil {
		return nil, fmt.Errorf("invalid coinbase tx: %w", err)
	}
	return &btcExistenceProof{
		spv: buildBtcSpv(
			txHashStr, pending.blockHash.String(), block.Header.Timestamp.Unix(), uint64(pending.blockHeight), append([][]byte(nil), txs...), txIndex,
		),
		coinbaseTxData:      coinbaseTxData,
		coinbaseMerkleProof: merkle.GetMerkleBranch(txs, 0),
	}, nil
}

// GetBalance 获取余额
func (b *btcWallet) getBalance() (btcutil.Amount, error) {

	// 获取已确认余额
	balance, err := b.Wallet.CalculateBalance(b.requiredConfs)
	if err != nil {
		return 0, fmt.Errorf("calculate balance failed: %w", err)
	}

	return balance, nil
}

// GetDepositChannel 获取充值通知channel
func (b *btcWallet) GetDepositChannel() <-chan *btcPendingTx {
	return b.depositChan
}

// GetWithdrawChannel 获取提现通知channel
func (b *btcWallet) GetWithdrawChannel() <-chan *btcPendingTx {
	return b.withdrawChan
}
