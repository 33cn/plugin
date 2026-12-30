package neutrino

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/33cn/chain33/system/crypto/tss"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
)

const (
	moduleName = "dapp-lightclient-neutrino"
	// TSS pubsub topic - notification only
	tssSignNotifyTopic = "rgbx/tssSignNotify/1.0"

	// transactionTypeRgb20Withdraw RGB20 提现 PSBT 的签名通知类型：Payload = 提现上下文
	// （rgb20.WithdrawSignPayload JSON）、Psbt + Consignment。与 BTC 提现的
	// transactionTypeWithdraw（Payload = chain33 提现哈希、无 PSBT）分开是刻意的：
	// 通知类型决定签名节点跑哪一套校验，靠"PSBT 是否为空"之类的旁证来分派正是 E11
	// （空 Payload 旁路成了生产路径）的成因。
	transactionTypeRgb20Withdraw = "rgb20-withdraw"
	// transactionTypeTestSign 只给 E2E 的 sign-psbt 测试端点（见 signPsbtTestOnly）：不带任何
	// 提现上下文、签名节点不做提现核对。必须由本地配置 rgb20.testSignPsbt 显式打开，
	// 生产提现路径永远发不出这个类型。
	transactionTypeTestSign = "test-sign"
	// transactionTypeRgb20WithdrawReject 签名节点拒签回执（确定性拒签时回传协调者）。
	transactionTypeRgb20WithdrawReject = "rgb20-withdraw-reject"
	// transactionTypeBtcSweep 扫集 PSBT 的签名通知类型（C4）：Payload 为空（扫集没有链上上下文
	// 可对），Psbt = 待签的扫集交易。签名节点核对的是"这笔交易有没有把桥的钱挪出桥"——
	// 每个输入都是**已登记**的用户充值脚本、每个输出都回主池、手续费有上界；判据全部来自 PSBT
	// 与本节点自己的事实，不采信协调者的任何声称值（见 rgb20.Adapter.ValidateSweepPsbt）。
	//
	// 与 transactionTypeTestSign（无上下文的测试签名）的区别是实质性的：那个类型不做**任何**
	// 核对、必须由本地配置显式打开；扫集有自己的一套完整核对，是生产路径。
	transactionTypeBtcSweep = "btc-sweep"
	// transactionTypeRgb20Consolidate seal 合并 PSBT 的签名通知类型：Payload = 合并上下文
	// （rgb20.ConsolidateSignPayload JSON：输入 seal 集合、金额、费率、侧车构造的 RGB
	// consignment），Psbt = 待签交易。签名节点独立核对"输入正是那组 seal、输出只有一枚共享
	// seal 脚本 + 主池找零、费率在 [1, 治理上限]，且 consignment 是绑定这笔 PSBT 的有效 RGB
	// 状态转移"后参与签名（见 rgb20.Adapter.ValidateConsolidatePsbt）。
	transactionTypeRgb20Consolidate = "rgb20-consolidate"

	// Database bucket and keys
	tssBucketName  = "rgbx-tss"
	dkgResultKey   = "cggmp-dkg-result"
	dkgSessionName = "rgbx-btc-dkg"

	// refreshResultKey CGGMP refresh 阶段的产物（bucket 同 tssBucketName）。
	//
	// ⚠️ 这份记录里的 Paillier 私钥素数（paillierP/paillierQ）的**敏感度等同 share**：
	// 拿到 share + 它就能参与组签名。落盘位置、加密与备份范围必须与 dkg-result **完全一致**
	// （两者同在一个 bucket、同一个 neutrino.db 文件里，按"整个数据目录"备份即可覆盖；
	// 只备份 dkg-result 是不完整的，见 CONFIG.md §4.3.1）。
	refreshResultKey = "cggmp-refresh-result"

	// refreshSessionPrefix refresh 会话名 = 前缀 + DKG 的 rid。同一个 key 的所有节点必须用
	// **同一个**会话名（refresh 的 ZK 挑战由会话名派生，不一致会互相验不过）。用 rid 派生而不是
	// 每次随机：rid 每把钥唯一，于是"重启后发现自己缺 refresh 记录"的节点能和各节点落在同一轮。
	refreshSessionPrefix = "rgbx-btc-refresh-"

	// tssRefreshTimeout refresh 阶段的超时。
	//
	// refresh 在每个节点上现生成 2048-bit Paillier **安全素数**（本机 4 节点实测 ≈23s），
	// 而 DKG/PPK/sign 三个阶段的 30s 默认值对它明显偏紧（真实网络/较慢机器必炸）。
	// cggmp 包装器已给 refresh 单独设了 5min 默认值（F4 硬化），这里显式再给一次：
	// 它是**本桥的**运维上限（超时 ⇒ 本轮失败 ⇒ 重试），不跟着包装器默认值漂移。
	tssRefreshTimeout = 5 * time.Minute

	// tssDKGTimeout DKG（含 PPK 交换）阶段的超时。
	//
	// 与 refresh 同源的问题，但此前**只给 refresh 打了补丁**：DKG 比 refresh 更重
	// （同样要现生成 Paillier 密钥，还多出分片分发/承诺/证明若干轮），却被留在
	// cggmp 包装器的 30s 默认值上。2026-09-19 的 E2E 实测复现：4 个 para 节点
	// 同时开始 DKG，全部在 ~36s 处以 "tss listener context done: context deadline
	// exceeded" 失败 —— 正是本常量上方那句注释预言的"必炸"。
	//
	// 取 2min 而不是 refresh 那样的 5min，是为了配合 harness 的等待窗口：
	// wait_auto_dkg_commit 最多等 6min（180×2s）才判定 DKG 超时，而 DKG 失败后
	// 还要 sleep 1min 再重试（见 initTssService 的重试循环）—— 2min 的运维上限
	// 留得下"超时一次 + 重试一次"仍能落在 6min 窗口内；5min 则第一次超时就吃满窗口。
	// 同时它相对实测需求（~36s）仍有 3 倍以上余量，正常路径根本不会碰到它。
	tssDKGTimeout = 2 * time.Minute
)

// refreshRecord refresh 落盘的记录 = 结果本身 + 它对应的 DKG rid。
//
// 带上 rid 是为了载入时能判断"这份 refresh 是不是**当前这把钥**的产物"：rid 由 DKG 生成、
// 每把钥唯一，换钥/重跑 DKG 后必变。rid 不符 = 这份记录已经没用了（签名会因材料不配套而失败），
// 必须重跑 refresh。
type refreshRecord struct {
	DkgRid string               `json:"dkgRid"`
	Result *cggmp.RefreshResult `json:"result"`
}

// errTssKeyMaterialNotReady 本节点的 CGGMP 密钥材料还没就绪（DKG 或 refresh 未完成）。
// 签名前必须两道都在：DKG 给群公钥与 Birkhoff 参数，refresh 给本节点的 share 与 Paillier/Pedersen
// 材料（CGGMP 的阶段约束；签名用的 share 是 refresh 产物，不是 DKG 根 share）。
var errTssKeyMaterialNotReady = fmt.Errorf("tss key material not ready: dkg/refresh result missing on this node")

// errTssKeyMaterialLost 本节点既没有可用的 refresh 记录，DKG 记录里也没有根 share —— 材料不可恢复。
//
// 为什么意味着"不可恢复"而不是"再跑一轮 refresh"：cggmp.ProcessRefresh 要用 DKG 的根 share
// 参与多方协议（aRes.Share 来自 dkgResult.Share）。首次 refresh 成功后本节点会刻意抹掉根 share
// （见 stripDKGShare），所以"删掉 refresh 记录重跑"这条路已经不存在了。唯一可用的处置是从
// 当前这一代（群公钥/rid 相符）的离线备份恢复 neutrino.db 的 rgbx-tss bucket。
// 任何继续重试 ProcessRefresh 的循环都必然失败，因此这里必须 fail-closed。
var errTssKeyMaterialLost = fmt.Errorf("tss key material lost: the DKG record carries no root share and there " +
	"is no usable refresh record on this node. A refresh round cannot be re-run without the DKG root share " +
	"(it is stripped after the first successful refresh), so this node cannot recover by itself. Restore " +
	"neutrino.db (bucket " + tssBucketName + ") from the offline backup of the SAME key generation (same group " +
	"public key / rid); do NOT run a new DKG, which would change the group key that the chain has already pinned")

// errRedkgRefusedOnChainWithoutLocalShare **链上已有该 symbol 的 CrossChainInfo，而本节点没有
// DKG 结果** —— 拒绝自动重跑 DKG（#28）。
//
// 为什么绝不能"链上已有记录就重跑一次 DKG"：DKG 会换出新的群公钥，而链上 CrossChainInfo
// **每个 symbol 只有一份、写死不可改**（同一 symbol 的再次 CommitDKG 会被 ErrDuplicateDKGCommit 拒）。
// 于是重跑 DKG 之后：链上仍钉着旧群公钥 ⇒ 桥发出的每个 P2WSH 充值地址（= f(userID, 旧群公钥)）
// 收到的 BTC 没有任何签名能花掉，RGB20 充值的 threshold_sig 也永远验不过 —— **资金永久锁死**，
// 且表现是"静默失灵"而不是报错。
//
// 正确处置（错误信息里带上，运维要能照着做）：把与本组同一代的 neutrino.db 还原回来；
// 若整组密钥材料都必须重建，那就连链一起重建（全新链 ⇒ 没有旧记录）。
// 注意：**只换 key 材料、不换群公钥**的 refresh 只有在 DKG 根 share 还在时才可能；
// 首次 refresh 成功后根 share 已被抹掉，此后恢复只能依赖同代备份（见 errTssKeyMaterialLost）。
type errRedkgRefusedOnChainWithoutLocalShare struct {
	symbol     string
	tssAddress string
	chainPub   string
}

func (e *errRedkgRefusedOnChainWithoutLocalShare) Error() string {
	return fmt.Sprintf("refuse to run a new DKG for symbol %s: the on-chain cross chain info already exists "+
		"(tssAddress=%s, pubkey=%s) but this node has no local DKG result. A re-DKG would produce a NEW group "+
		"public key, and the on-chain record is immutable per symbol (a second CommitDKG is rejected as "+
		"duplicate), so every deposit address derived from the on-chain key would keep receiving BTC that no "+
		"signature can ever spend and every RGB20 mint proof would fail to verify — the funds would be locked "+
		"forever. Fix by restoring this node's neutrino.db from the backup of the SAME group (bucket %q); to "+
		"rebuild the whole group, wipe the chain state as well (a fresh chain has no CrossChainInfo). Rotating "+
		"key material without changing the group public key requires a refresh round, which needs the DKG root "+
		"share: it is stripped after the first successful refresh, so after that the only way back is the "+
		"same-generation backup (see CONFIG.md, tss.rank/refresh sections)",
		e.symbol, e.tssAddress, e.chainPub, tssBucketName)
}

// existingChainInfoBlocksDKG 判断"链上已有该 symbol 的 CrossChainInfo"是否必须拦住本次 DKG（#28）。
//
// 返回 nil = 链上还没有记录（或只有一份不成形的空记录，见 crossChainInfoAbsentOnChain 的口径）
// ⇒ 可以跑 DKG；返回错误 = **必须拒绝启动**（详见 errRedkgRefusedOnChainWithoutLocalShare 的说明）。
//
// 抽成函数是为了让这条规则能被单测直接钉住 —— 它是"资金永久锁死"的唯一一道闸门，
// 藏在 init() 的 goroutine 里只能靠 E2E 才发现，代价太大。
func existingChainInfoBlocksDKG(info *rtypes.CrossChainInfo) error {
	if info == nil || info.GetTssAddress() == "" {
		return nil
	}
	return &errRedkgRefusedOnChainWithoutLocalShare{
		symbol:     rtypes.BTCSymbol,
		tssAddress: info.GetTssAddress(),
		chainPub:   hexOrEmpty(info.GetPubkey()),
	}
}

// errChainGroupKeyMismatch 链上该 symbol 的 CrossChainInfo 存在，但群公钥**不是**本地这把。
// 与 errRedkgRefusedOnChainWithoutLocalShare 同类（不可自愈），区别只是本节点有没有 share。
var errChainGroupKeyMismatch = fmt.Errorf("the on-chain cross chain info carries a different tss pubkey " +
	"than this node's DKG result; the on-chain group key is immutable per symbol and a re-DKG cannot replace " +
	"it (its CommitDKG is rejected as duplicate), so this node can only produce signatures the chain rejects. " +
	"Fix by restoring the neutrino.db of the group the chain was committed with (bucket " + tssBucketName + "), " +
	"or rebuild the whole group with a fresh chain")

type signTask struct {
	idx         int
	generation  uint64
	sigHash     []byte
	sessionName string
	signers     []string
	result      chan *signResult
}

type signResult struct {
	sig []byte
	err error
}

type tssService struct {
	client *neutrinoClient
	cfg    tssConfig
	// fetchPeersFn overrides tss.FetchConnectedPeers in tests (nil uses the real P2P query).
	fetchPeersFn func(timeout time.Duration) ([]*types.Peer, error)

	// TSS related
	//
	// dkgResult / refreshResult 是 CGGMP 的**两份**密钥材料，必须成对使用（GG18 只有一份）：
	// DKG 给群公钥与 share，refresh 给签名阶段的 Paillier/Pedersen 材料。后者在签名时**复用**
	// （每把钥只跑一次 refresh），不是每签一次跑一次。
	dkgResult     *cggmp.DKGResult
	refreshResult *cggmp.RefreshResult
	tssPublicKey  *btcec.PublicKey
	tssAddress    btcutil.Address
	pkScript      []byte
	dkgCompleted  atomic.Bool
	// Multi-generation keyring (see tss_generations.go). Keyed by generation number and by
	// compressed pubkey hex respectively.
	currentGen     uint64
	materialsByGen map[uint64]*generationKeyMaterial
	materialsByPub map[string]*generationKeyMaterial

	// P2P channels
	subChan    chan *types.TopicData
	selfPeerId string
	signTaskCh chan *signTask

	// signMu 保护下面两张表（协调者侧的签名轮次状态）。
	signMu sync.Mutex
	// signRoundSigners 本节点作为协调者时，每笔 RGB20 提现（chain33 哈希 hex）所选定的签名
	// 节点集合。拒签回执是 P2P 广播、任何人都能发，用它核对回执来源确实是本轮签名节点。
	signRoundSigners map[string][]string
	// signRejections 其它签名节点对本节点发起的提现签名轮次的**确定性拒签**
	// （chain33 哈希 hex → 拒签回执）。拒签是终态（重试不会变好），因此记录保留到进程结束：
	// 后续重试据此立刻短路并归类为不可恢复，不再等组签名超时、也不再每秒重试刷屏。
	signRejections map[string]rgb20.WithdrawSignReject
	// targetRetryMu guards targetRetryKeys, the set of symbol:generation target applies
	// whose accepted-but-unrecorded background resubmission loop is already running.
	targetRetryMu   sync.Mutex
	targetRetryKeys map[string]struct{}
}

func newTssService(n *neutrinoClient) *tssService {
	t := &tssService{
		client:           n,
		subChan:          make(chan *types.TopicData, 100),
		signTaskCh:       make(chan *signTask, 1024),
		signRoundSigners: make(map[string][]string),
		signRejections:   make(map[string]rgb20.WithdrawSignReject),
		materialsByGen:   make(map[uint64]*generationKeyMaterial),
		materialsByPub:   make(map[string]*generationKeyMaterial),
	}
	t.cfg = n.cfg.Tss
	return t
}

func (t *tssService) start() {
	log.Debug("tssService start")

	// Subscribe to TSS sign notification topic
	go t.subTopic(tssSignNotifyTopic)

	// Handle subscribed messages
	go t.handleSubMsg()

	// Dedicated signing worker.
	for i := 0; i < runtime.NumCPU(); i++ {
		go t.handleSignTask()
	}

	// Ensure DKG is completed
	go t.init()
}

func (t *tssService) handleSignTask() {
	for {
		select {
		case <-t.client.ctx.Done():
			return
		case task := <-t.signTaskCh:
			task.result <- t.signMsgForGeneration(task.generation, task.sigHash, task.sessionName, task.signers)
		}
	}
}

func (t *tssService) init() {
	// 配置自检：CGGMP 的 rank 是 **Birkhoff rank**（导数阶，不是节点序号），alice 要求
	// rank + 1 < threshold（见 cggmp README 的 Notes）。取错值不是"性能差一点"，而是 DKG 直接被
	// alice 拒（utils.EnsureRank）⇒ 每 60s 重试一次、永远起不来。所以在这里 fail-closed：
	// 4 节点 + threshold=3 的正确取值是 {0,1,1,1}（照抄 GG18 那套 0,1,2,3 的 2/3 会被拒）。
	if err := validateCggmpRank(t.cfg.Rank, t.cfg.Threshold); err != nil {
		log.Error("init tssService invalid tss rank, refuse to start", "err", err, "rank", t.cfg.Rank,
			"threshold", t.cfg.Threshold)
		panic(err)
	}

	// Phase 5 DKG 修复：本地已有 DKG 结果（重启 / 数据目录保留）时**不重跑** DKG
	// —— 但载入之后**必须**继续做链上核对与提交（见 ensureDKGOnChain）。
	//
	// 为什么不能载入即 return（踩过一次）：para 首启时 nodegroup 往往还没 approve，
	// CommitDKG 必被拒，本进程会一直卡在 commitDKGToChain；环境就绪后重启，才轮到这次"载入 + 提交"。
	// 载入即 return 会跳过提交 ⇒ 链上永远没有 CrossChainInfo，而且客户端一路"看起来正常"
	// （E2E 表现为 wait_auto_dkg_commit 超时，para 侧连一行 "commitDKG submitted" 都没有）。
	//
	// DB 优先（而不是先查主链）是因为主链 grpc 的 QueryChain 在并发/时序下可能永久 hang，
	// 卡在 tss init 第一步会拖住 dkgCompleted → client.Start → rgb20.Start/serveHTTP(17000)。
	if err := t.loadDKGFromDB(); err == nil {
		log.Info("ensureDKG load from local db", "currentGeneration", t.currentGen,
			"targetGeneration", t.cfg.Generation, "materials", len(t.allGenerationMaterials()))
		t.resolveMaterialGenerations()
		targetMissing := t.cfg.Generation > 0 && t.materialForGeneration(t.cfg.Generation) == nil
		if !targetMissing {
			if err := t.completeLoadedGenerationMaterial(t.verifyGenerationOnChainLoop); err != nil {
				log.Error("init tssService loaded generation key material rejected or unrecoverable, refuse to start",
					"generation", t.cfg.Generation, "err", err)
				panic(err)
			}
			t.dkgCompleted.Store(true)
			// Phase 5 修复：loadDKGFromDB 分支也必须设置 selfPeerId，否则 handleSignNotify 的
			// isSigner 检查永远失败（selfPeerId 空），该节点不参与组签名（sign-psbt 超时）。
			t.waitSelfPeerId()
			return
		}
		log.Info("init tssService target generation material missing in local keyring; running DKG",
			"generation", t.cfg.Generation)
	}
	// A node configured for a newer generation runs a generation-specific DKG. For an existing
	// symbol the target generation must be the next sequential generation and must not already
	// exist on chain: the chain's generation list is append-only, so a DKG for an existing/older
	// generation would produce a key the chain rejects and the node would sign with an
	// unrecognised key. A symbol with no record is onboarded directly at the target generation
	// (anchored to BTC's latest recorded generation). Fail closed like the gen0 gate below.
	// Initial generation (0) keeps the strict "chain already has a record and no local share ⇒
	// refuse to re-DKG" gate.
	if t.cfg.Generation > 0 {
		if err := t.ensureGenerationDKGAllowed(t.cfg.Generation); err != nil {
			log.Error("init tssService refuse to start generation DKG", "generation", t.cfg.Generation, "err", err)
			panic(err)
		}
		t.runDKGForGeneration(t.cfg.Generation)
		return
	}

	// Wait for the rgbx executor fork and the cross chain info to be available. Checking the
	// fork gate first avoids error spam while the main-chain executor is not loaded yet.
	info := t.client.getCrossChainInfoForDKG()
	for info == nil {
		time.Sleep(3 * time.Second)
		log.Debug("ensureDKG getCrossChainInfo wait 3 seconds...")
		info = t.client.getCrossChainInfoForDKG()
	}

	if err := existingChainInfoBlocksDKG(info); err != nil {
		// #28：链上**已经有**该 symbol 的 CrossChainInfo，而本节点没有 DKG 结果
		// （容器重建 / 数据目录被清 / 换过钥）。这里**必须拒绝启动**，不能像以前那样"重跑一次 DKG"。
		//
		// 为什么是 panic 而不是"打日志等运维"：这是不可自愈且**后果不可逆**的形态，
		// 安静地跑起来（甚至只是安静地重跑 DKG）都会把损失从"这台机器"扩大到"整条跨链桥"。
		// 与 client.go 的 share 自检同一处置风格（fail-closed，逃生阀只在那边）。
		log.Error("init tssService refuse to start", "err", err)
		panic(err)
	}
	log.Info("init tssService starting new DKG process")

	// Perform DKG process with retry
	var dkgResult *cggmp.DKGResult
	var err error
	for {
		// peers 必须包含本节点，且各节点用同一份列表；threshold 由配置给定。
		// 显式给 DKG 超时（理由见 tssDKGTimeout 的注释）。
		//
		// 重试**刻意复用同一个 dkgSessionName**：alice 的 DKG ZK 挑战由 sid 派生，各节点的会话名
		// 必须一致，随手换个随机名会把四个节点拆到不同轮次。同名重试可行是 chain33 侧的契约
		// （cggmp/session.go：注册全有或全无 ⇒ 失败后同名重注册必成功），别在这里改成随机名。
		dkgResult, err = cggmp.ProcessDKG(t.cfg.Peers, t.cfg.Threshold, t.cfg.Rank, dkgSessionName,
			cggmp.WithTimeout(tssDKGTimeout))
		if err == nil {
			break
		}
		log.Error("init tssService ProcessDKG retry", "err", err)
		time.Sleep(time.Minute)
	}

	t.dkgResult = dkgResult

	// Extract public key from DKG result (PubX, PubY coordinates)
	pubkey, err := groupPubKeyFromDKG(dkgResult)
	if err != nil {
		log.Error("init tssService groupPubKeyFromDKG error", "err", err)
		return
	}
	t.tssPublicKey = pubkey

	// Generate Bitcoin address from public key
	err = t.generateTssAddress()
	if err != nil {
		log.Error("init tssService generateTssAddress error", "err", err)
		return
	}

	// 落盘顺序刻意如此：DKG 结果（share）**先于** refresh 落盘。refresh 只是把签名用的
	// Paillier/Pedersen 材料 provision 出来，丢了可以重跑；share 丢了就只能从备份还原。
	// 两者都落盘之后才置 dkgCompleted（签名需要两份材料齐备）。
	t.saveDKGToDB()
	if mat, merr := t.buildGenerationMaterial(0, t.dkgResult, nil); merr == nil {
		t.ensureMaterialMaps()
		t.registerMaterial(mat)
		t.currentGen = 0
		if perr := t.persistGenerationMaterial(mat); perr != nil {
			log.Error("init tssService persist generation 0 material", "err", perr)
		}
	}

	t.ensureDKGOnChain()

	// refresh 放在提交之后：提交只依赖 DKG 的群公钥，而 refresh 要在每个节点上现生成 2048-bit
	// Paillier 安全素数（本机 4 节点实测 ≈23s）。先提交能让链上 CrossChainInfo 尽早落地，
	// 不被 refresh 拖慢（E2E 的 wait_auto_dkg_commit 等的就是它）。
	if err := t.ensureRefreshResult(); err != nil {
		log.Error("init tssService unrecoverable tss key material, refuse to start", "err", err)
		panic(err)
	}

	t.dkgCompleted.Store(true)
	t.waitSelfPeerId()
}

// validateCggmpRank 校验本地配置的 rank 满足 CGGMP 的约束：rank 是 Birkhoff rank，取值必须
// <= threshold-2（等价于 alice 的 rank+1 < threshold）。threshold < 2 时无解（CGGMP 至少要 2-of-n）。
func validateCggmpRank(rank, threshold uint32) error {
	if threshold < 2 {
		return fmt.Errorf("invalid tss threshold %d: cggmp needs a threshold of at least 2", threshold)
	}
	if rank > threshold-2 {
		return fmt.Errorf("invalid tss rank %d: cggmp's rank is the Birkhoff rank of this node and must "+
			"satisfy rank+1 < threshold (rank <= %d for threshold %d); it is NOT an index — with 4 nodes and "+
			"threshold 3 the valid ranks are {0,1,1,1}", rank, threshold-2, threshold)
	}
	return nil
}

// groupPubKeyFromDKG 取 CGGMP DKG 结果的群公钥（btcec 形式）。
//
// tss.ParseBtcecPublicKey 只读 PubX/PubY 两个坐标，而 CGGMP 的 DKGResult 与 GG18 的同一形态
// （cggmp README：群公钥与签名的格式与 GG18 一致），所以直接复用它——下游的地址派生、验签、
// CommitDKG 载荷口径因此与切换前**完全一致**，不需要各写一份。
func groupPubKeyFromDKG(d *cggmp.DKGResult) (*btcec.PublicKey, error) {
	if d == nil {
		return nil, types.ErrInvalidParam
	}
	return tss.ParseBtcecPublicKey(&tss.DKGResult{PubX: d.PubX, PubY: d.PubY})
}

// ensureDKGOnChain 让链上每个 symbol 的 CrossChainInfo 达到"存在、且群公钥 == 本地群公钥"，阻塞到达成。
//
// 首次 DKG 之后与"从 DB 载入 DKG"之后都要走这一遍，且两处**不能只做一次**：本节点可能
// 之前提交过但被拒（nodegroup 未 approve / 钱包未解锁），重启后才轮得到成功提交。
//
// 成功判据是**链上状态**而不是"提交没报错"，载荷与核对逻辑见 tss_commit.go。
func (t *tssService) ensureDKGOnChain() {
	err := t.ensureDKGOnChainWith(t.client.ctx, t.client.shareCheckSymbols(),
		t.client.queryCrossChainInfoBounded, t.submitDKGToMainChain)
	if err != nil {
		// 链上已钉着另一把群公钥（errChainGroupKeyMismatch）：不可自愈的形态，且**不能**靠
		// 重跑 DKG 修（换钥上不了链）。与 client.go 的 share 自检同一处置：拒绝启动。
		log.Error("ensureDKGOnChain unrecoverable on-chain group key mismatch, refuse to start", "err", err)
		panic(err)
	}
}

// ensureDKGOnChainWith 是 ensureDKGOnChain 的实现，symbol 集合与两个依赖显式传入（便于单测）。
//
// symbols 用 shareCheckSymbols()：BTC + 配置里的每个 RGB20 合约，去重且跳过空 symbol ——
// 与自检（checkTssShareAgainstChain）覆盖**同一集合**，两处不能各说各话。
//
// 返回非 nil 只有一个来源：链上该 symbol 的记录是**另一把群公钥**（不可自愈）。
func (t *tssService) ensureDKGOnChainWith(ctx context.Context, symbols []string,
	query func(symbol string) (*rtypes.CrossChainInfo, error),
	submit func(exec, action string, payload *rtypes.CommitDKG) (string, error)) error {

	for _, symbol := range symbols {
		// 与 BTC 同一套判据（提交后核对链上 pubkey）：4 个 guardian 都会提交，先到者创建记录，
		// 其余节点拿到 ErrDuplicateDKGCommit —— 但"被拒为重复"本身不是成功的判据，链上那把钥
		// 必须逐字节等于本地群公钥，否则该 symbol 的充值/提现（RGB20 的 thresholdSig 校验）
		// 或 BTC 充值地址（P2WSH = f(userID, tssPub)）会静默失灵。
		if err := t.commitDKGToChainWith(ctx, t.buildCommitDKGPayload(symbol), query, submit); err != nil {
			return err
		}
		log.Info("ensureDKGOnChain commitDKG", "symbol", symbol)
	}
	return nil
}

// waitSelfPeerId 等待 P2P 自节点 peer id 就绪（CGGMP 签名时 handleSignNotify 的 isSigner 检查依赖它）。
func (t *tssService) waitSelfPeerId() {
	for {
		peers, err := tss.FetchConnectedPeers(t.client.qclient, time.Second*3)
		if err == nil && len(peers) > 0 && peers[len(peers)-1].Self {
			t.selfPeerId = peers[len(peers)-1].Name
			break
		}
		log.Debug("init tssService waitForSelfPeerId FetchConnectedPeers retry", "err", err)
		time.Sleep(time.Second * 3)
	}
}

// readTssRecord 从 neutrino.db 的 tss bucket 读一条记录。bucket/key 不存在也返回 error。
func (t *tssService) readTssRecord(key string) ([]byte, error) {
	var data []byte
	err := walletdb.View(t.client.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte(tssBucketName))
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		data = bucket.Get([]byte(key))
		if data == nil {
			return types.ErrNotFound
		}
		return nil
	})
	return data, err
}

// writeTssRecord 把一条记录写进 neutrino.db 的 tss bucket，返回本次写入的错误。
// 重试策略由调用方决定：启动路径上的 DKG 落盘必须重试到成功；抹 share 的收尾写入失败则
// 只记 error、下次启动重试（不能让进程卡在一条收尾写入上）。
func (t *tssService) writeTssRecord(key string, data []byte) error {
	err := walletdb.Update(t.client.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte(tssBucketName))
		if err != nil {
			return err
		}
		return bucket.Put([]byte(key), data)
	})
	if err != nil {
		log.Error("writeTssRecord", "key", key, "err", err)
		return err
	}
	log.Debug("writeTssRecord success", "key", key, "len", len(data))
	return nil
}

// completeLoadedGenerationMaterial finishes startup from persisted key material.
//
// For generation > 0 the refresh material must be recovered/created BEFORE on-chain
// verification: an absent-symbol CommitDKG requires usable signing material (readyForSign),
// and a crash between persisting the DKG (with root share) and persisting the refresh record
// is recoverable by rerunning refresh. Verifying first would see public-only material and
// panic with a refusal before the recoverable refresh had a chance to run. Unrecoverable
// material (root share already stripped and refresh record missing) still fails closed in
// ensureRefreshResult.
func (t *tssService) completeLoadedGenerationMaterial(verify func(*generationKeyMaterial) error) error {
	if t.cfg.Generation > 0 {
		target := t.materialForGeneration(t.cfg.Generation)
		if target == nil || target.PublicKey == nil {
			return &errGenerationDKGRefused{
				Symbol:     rtypes.BTCSymbol,
				Generation: t.cfg.Generation,
				Reason:     "local key material for the target generation is missing",
			}
		}
		// Read-only compatibility pre-check before running a multi-party refresh or
		// stripping the root share: a deterministic chain/anchor conflict is refused
		// first, so destructive refresh side effects only happen for compatible material.
		if refusal := t.precheckLoadedTargetOnChain(target); refusal != nil {
			return refusal
		}
		if err := t.ensureRefreshForTarget(target); err != nil {
			return err
		}
		if !target.readyForSign() {
			return &errGenerationDKGRefused{
				Symbol:     rtypes.BTCSymbol,
				Generation: target.Generation,
				Reason:     "target generation material is not usable for signing after refresh recovery",
			}
		}
		if verify == nil {
			return fmt.Errorf("no generation verification callback configured")
		}
		return verify(target)
	}
	t.ensureDKGOnChain()
	return t.ensureRefreshResult()
}

// precheckLoadedTargetOnChain performs a read-only compatibility check of the loaded target
// material against chain state before refresh recovery (which can run a live refresh round and
// strip the DKG root share). Deterministic refusals are returned; transient query failures and
// retryable generation/anchor waits are deferred to the post-refresh verification loop.
func (t *tssService) precheckLoadedTargetOnChain(target *generationKeyMaterial) error {
	if t == nil || t.client == nil || target == nil {
		return nil
	}
	for _, symbol := range t.client.shareCheckSymbols() {
		items, err := t.client.queryChainGenerations(symbol)
		if err != nil {
			if !errors.Is(err, errCrossChainInfoNotOnChain) {
				log.Warn("precheckLoadedTargetOnChain query failed; deferring to post-refresh verification",
					"symbol", symbol, "err", err)
				continue
			}
			if aerr := checkAbsentSymbolAnchor(symbol, target,
				t.client.queryChainGenerations, t.client.getMainChainHeightBounded); aerr != nil {
				var refusal *errGenerationDKGRefused
				if errors.As(aerr, &refusal) {
					return aerr
				}
			}
			continue
		}
		if _, _, perr := t.nextGenerationApplyMaterial(symbol, items, target); perr != nil {
			return perr
		}
	}
	return nil
}

// ensureRefreshForTarget ensures the configured target generation itself has usable refresh
// material (readyForSign). resolveMaterialGenerations may have made an older chain-active
// generation active, so ensureRefreshResult must be scoped to the target material explicitly;
// afterwards the previous active material is restored and the chain-active generation is
// re-resolved (so a gen1 target is refreshed even while the chain still records gen0 active).
func (t *tssService) ensureRefreshForTarget(target *generationKeyMaterial) error {
	if target == nil {
		return fmt.Errorf("target generation material is missing")
	}
	if target.readyForSign() {
		return nil
	}
	var prevGen uint64
	var prev *generationKeyMaterial
	hasPrevGen := false
	if p := t.activeMaterial(); p != nil {
		prev = p
		prevGen = p.Generation
		hasPrevGen = t.materialForGeneration(prevGen) != nil
	}
	t.setActiveMaterial(target)
	err := t.ensureRefreshResult()
	// Restore the previously active material and re-resolve the chain-active generation.
	if hasPrevGen {
		if pm := t.materialForGeneration(prevGen); pm != nil {
			t.setActiveMaterial(pm)
		}
	} else if prev != nil {
		t.setActiveMaterial(prev)
	}
	t.resolveMaterialGenerations()
	if err != nil {
		return err
	}
	if !target.readyForSign() {
		return &errGenerationDKGRefused{
			Symbol:     rtypes.BTCSymbol,
			Generation: target.Generation,
			Reason:     "target generation refresh recovery did not produce usable signing material",
		}
	}
	return nil
}

// loadDKGFromDB 载入 CGGMP DKG 结果（bucket rgbx-tss / key cggmp-dkg-result，JSON）。
//
// 用 JSON 而不是原来的 proto（types.Encode）：CGGMP 的 DKGResult 里带 map-of-points（Bks /
// PartialPubKeys），proto 表达啰嗦，而它只做本节点本地持久化、不走共识（见 cggmp README 的
// "Kept separate" 一节：两个 DKG 结果类型刻意不合并，各自序列化）。
//
// 记录里的 Share 可能为空：首次 refresh 成功后它会被刻意抹掉（见 stripDKGShare），
// 只剩签名与链上核对需要的公开参数。
func (t *tssService) loadDKGFromDB() error {
	mats, err := t.loadStoredMaterials()
	if err != nil {
		return err
	}
	if len(mats) == 0 {
		return fmt.Errorf("no local cggmp key material")
	}
	t.ensureMaterialMaps()
	for _, m := range mats {
		t.registerMaterial(m)
	}
	// Prefer the configured target generation, then the base generation, then the lowest
	// stored one. resolveMaterialGenerations later re-selects the chain-current generation.
	var chosen *generationKeyMaterial
	for _, m := range mats {
		if m.Generation == t.cfg.Generation {
			chosen = m
			break
		}
	}
	if chosen == nil {
		chosen = mats[0]
	}
	t.setActiveMaterial(chosen)
	// Extract public key from DKG result coordinates
	if t.tssPublicKey == nil {
		pubKey, perr := groupPubKeyFromDKG(t.dkgResult)
		if perr != nil {
			log.Error("loadDKGFromDB groupPubKeyFromDKG error", "err", perr)
			return perr
		}
		t.tssPublicKey = pubKey
	}
	// Generate Bitcoin address
	return t.generateTssAddress()
}

// saveDKGToDB saves DKG result to database with retry until success.
// 启动路径必须保证 DKG 记录（首次运行时含 share）确实落盘，因此这里保持"重试到成功"。
func (t *tssService) saveDKGToDB() {
	dkgData, err := json.Marshal(t.dkgResult)
	if err != nil {
		log.Error("saveDKGToDB marshal", "err", err)
		return
	}
	for {
		if err := t.writeTssRecord(dkgResultKey, dkgData); err == nil {
			return
		}
		time.Sleep(time.Second * 3)
	}
}

// loadRefreshFromDB 载入本节点已落盘的 CGGMP refresh 产物，并核对它是不是**当前这把钥**的
// （rid 相符）。rid 不符或记录损坏都算"没有可用记录"，由调用方决定重跑 refresh。
func (t *tssService) loadRefreshFromDB() error {
	if t.dkgResult == nil {
		return errTssKeyMaterialNotReady
	}
	if m := t.activeMaterial(); m != nil && m.Refresh != nil && m.DKG != nil &&
		len(t.materialsByGen) > 0 {
		t.refreshResult = m.Refresh
		return nil
	}
	data, err := t.readTssRecord(refreshResultKey)
	if err != nil {
		return err
	}
	var rec refreshRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("decode local cggmp refresh result: %w", err)
	}
	if rec.Result == nil {
		return fmt.Errorf("local cggmp refresh record carries no result")
	}
	if rec.DkgRid != hex.EncodeToString(t.dkgResult.Rid) {
		return fmt.Errorf("local cggmp refresh result belongs to another key (record rid=%s, current rid=%s)",
			rec.DkgRid, hex.EncodeToString(t.dkgResult.Rid))
	}
	t.refreshResult = rec.Result
	return nil
}

// saveRefreshToDB 落盘 refresh 产物（连同它对应的 DKG rid）。⚠️ 含 Paillier 私钥素数，
// 敏感度等同 share，备份范围必须覆盖（见 refreshResultKey 的说明）。
//
// 返回 error 是必须的：调用方只有在**确认这份材料已落盘**之后才允许抹掉 DKG 根 share
// （见 ensureRefreshResult / stripDKGShare）。
func (t *tssService) saveRefreshToDB() error {
	rec := &refreshRecord{DkgRid: hex.EncodeToString(t.dkgResult.Rid), Result: t.refreshResult}
	data, err := json.Marshal(rec)
	if err != nil {
		log.Error("saveRefreshToDB marshal", "err", err)
		return err
	}
	if err = t.writeTssRecord(refreshResultKey, data); err != nil {
		return err
	}
	if m := t.activeMaterial(); m != nil && m.DKG != nil && len(t.materialsByGen) > 0 {
		m.Refresh = t.refreshResult
		if perr := t.persistGenerationMaterial(m); perr != nil {
			log.Error("saveRefreshToDB persist generation material", "generation", m.Generation, "err", perr)
			return perr
		}
	}
	return nil
}

// refreshSessionName refresh 轮的会话名：由 DKG 的 rid 派生，同一个 key 的所有节点一致。
func refreshSessionName(rid []byte) string {
	return refreshSessionPrefix + hex.EncodeToString(rid)
}

// processRefresh 是 cggmp.ProcessRefresh 的可替换入口：单测用它驱动
// ensureRefreshResult 的成功/落盘失败路径，生产环境从不改写。
var processRefresh = cggmp.ProcessRefresh

// dkgSharePresent 本节点的 DKG 记录里是否还带着根 share。首次 refresh 成功后它会被抹掉，
// 因此"没有 share"在稳态下是正常形态，不能据此判定材料缺失 —— 还要看 refresh 记录。
func (t *tssService) dkgSharePresent() bool {
	return t.dkgResult != nil && len(t.dkgResult.Share) > 0
}

// stripDKGShare 在 refresh 材料已确认落盘之后，抹掉 DKG 根 share（内存 + 持久化记录），
// 只保留公开参数（PubX/PubY/Bks/Rid/PartialPubKeys）。
//
// 为什么根 share 可以丢：签名用的是 refresh 产物里的 share（cggmp.ProcessSign 传给 alice 的是
// refreshRes.Share），DKG 只提供群公钥与 Birkhoff 参数；refresh 落盘后本节点不再需要根 share，
// 留着它只会多出一份"能重构私钥的完整分片"的危害。
//
// 幂等：内存里已经空了就直接返回（重启后记录里也没有 share）。
// 持久化失败只记 error、不阻塞：下次启动 loadRefreshFromDB 成功后会再次走到这里重试；
// 在此之前内存里的 share 已经清掉，不影响本次进程签名（refresh 记录已在）。
func (t *tssService) stripDKGShare() {
	if !t.dkgSharePresent() {
		return
	}
	t.dkgResult.Share = nil
	data, err := json.Marshal(t.dkgResult)
	if err != nil {
		log.Error("stripDKGShare marshal", "err", err)
		return
	}
	if err := t.writeTssRecord(dkgResultKey, data); err != nil {
		log.Error("stripDKGShare persist stripped dkg record failed, will retry on next startup",
			"err", err, "dkgRid", hexOrEmpty(t.dkgResult.Rid))
		return
	}
	if m := t.activeMaterial(); m != nil && m.DKG != nil && len(t.materialsByGen) > 0 {
		m.DKG.Share = nil
		if perr := t.persistGenerationMaterial(m); perr != nil {
			log.Error("stripDKGShare persist stripped generation material failed",
				"generation", m.Generation, "err", perr)
			return
		}
	}
	log.Info("stripDKGShare removed the dkg root share after refresh material was persisted",
		"dkgRid", hexOrEmpty(t.dkgResult.Rid))
}

// sleepRetry 等待 d 后返回 true；客户端 context 结束（进程关闭）时立即返回 false，
// 让 refresh 的重试循环能退出而不是把 init goroutine 永远挂住。
func (t *tssService) sleepRetry(d time.Duration) bool {
	if t.client == nil || t.client.ctx == nil {
		time.Sleep(d)
		return true
	}
	select {
	case <-t.client.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// ensureRefreshResult 保证内存里有"当前这把钥的" CGGMP refresh 结果：先从 DB 载入，没有再跑一轮。
//
// refresh 是 CGGMP 的**必经阶段**（不是可选）：DKG 之后每把钥必须跑一次 refresh 才能签名，
// 产物（本节点 share + Paillier 私钥素数 + 各 peer 的 Pedersen/ppk/y 参数）落盘后由**每次签名复用**
// —— 不要每签一次就跑一次 refresh。
//
// 补跑 refresh（本节点缺记录）为什么要发一轮新协议：refresh 是多方协议，单节点无法凭空造出材料。
// 会话名由 rid 派生 ⇒ 所有缺记录的节点会落在**同一轮**；已经持有记录的节点不参与。因此补跑的
// 前提是**缺记录的节点一起重启**（正常路径不会出现部分节点缺记录：DKG 与 refresh 的落盘是
// 同一条启动路径上先后两步，中断只可能发生在两者之间）。重跑失败按分钟重试，不置 dkgCompleted
// —— 没有 refresh 材料就签不了名，"看起来起来了"比不起来更危险。
//
// 首次 refresh 成功并落盘后，DKG 根 share 会被抹掉（见 stripDKGShare）。因此当本节点
// 既没有 refresh 记录、DKG 里也没有根 share 时，重跑 refresh 注定失败 ⇒ 返回
// errTssKeyMaterialLost，由 init fail-closed（调用方 panic）。
func (t *tssService) ensureRefreshResult() error {
	if err := t.loadRefreshFromDB(); err == nil {
		log.Info("ensureRefresh load refresh result from local db", "dkgRid", hexOrEmpty(t.dkgResult.Rid))
		t.stripDKGShare()
		return nil
	} else if !t.dkgSharePresent() {
		tssAddress := ""
		if t.tssAddress != nil {
			tssAddress = t.tssAddress.String()
		}
		log.Error("ensureRefresh no usable refresh record and the DKG record carries no root share; "+
			"this node cannot recover by rerunning refresh. Restore neutrino.db (bucket "+tssBucketName+") "+
			"from the offline backup of the same key generation (same group public key / rid).",
			"err", err, "dkgRid", hexOrEmpty(dkgRidOf(t.dkgResult)), "tssAddress", tssAddress)
		return fmt.Errorf("%w (dkgRid=%s, tssAddress=%s)", errTssKeyMaterialLost,
			hexOrEmpty(dkgRidOf(t.dkgResult)), tssAddress)
	} else {
		log.Warn("ensureRefresh no usable local refresh result, running a refresh round "+
			"(every signing node that lacks one must join; restart them together so they share the round)",
			"err", err, "dkgRid", hexOrEmpty(t.dkgResult.Rid))
	}

	for {
		res, err := processRefresh(t.cfg.Peers, t.cfg.Threshold, t.dkgResult,
			refreshSessionName(t.dkgResult.Rid), cggmp.WithTimeout(tssRefreshTimeout))
		if err == nil {
			t.refreshResult = res
			if err := t.saveRefreshToDB(); err != nil {
				// 落盘失败 ⇒ 绝不 strip：根 share 是重跑 refresh 的前提，留着它下次启动还能重试。
				t.refreshResult = nil
				log.Error("ensureRefresh persist refresh result failed, keeping the dkg root share and retrying",
					"err", err, "dkgRid", hexOrEmpty(t.dkgResult.Rid))
				if !t.sleepRetry(time.Minute) {
					return nil
				}
				continue
			}
			// 顺序刻意如此：refresh 材料**确认落盘之后**才抹根 share。反过来的话，
			// 若 refresh 落盘失败，本节点就永久失去重跑 refresh 的能力（只能靠离线备份恢复）。
			t.stripDKGShare()
			log.Info("ensureRefresh refresh round done", "dkgRid", hexOrEmpty(t.dkgResult.Rid))
			return nil
		}
		log.Error("ensureRefresh ProcessRefresh retry", "err", err, "dkgRid", hexOrEmpty(t.dkgResult.Rid))
		if !t.sleepRetry(time.Minute) {
			return nil
		}
	}
}

// dkgRidOf 取 DKG 结果的 rid（nil 安全），只用于日志/错误信息。
func dkgRidOf(dkg *cggmp.DKGResult) []byte {
	if dkg == nil {
		return nil
	}
	return dkg.Rid
}

// generateBitcoinAddress generates Bitcoin address from TSS public key
func (t *tssService) generateTssAddress() error {
	if t.tssPublicKey == nil {
		return types.ErrInvalidParam
	}

	// Generate Bitcoin address (P2WPKH format)
	chainParams := &t.client.neutrinoCfg.ChainParams
	pubKeyHash := btcutil.Hash160(t.tssPublicKey.SerializeCompressed())
	addr, err := btcutil.NewAddressWitnessPubKeyHash(pubKeyHash, chainParams)
	if err != nil {
		log.Error("generateTssAddress NewAddressWitnessPubKeyHash", "pubkey", hex.EncodeToString(t.tssPublicKey.SerializeCompressed()), "err", err)
		return err
	}

	t.tssAddress = addr
	t.pkScript, err = txscript.PayToAddrScript(addr)
	if err != nil {
		panic("generateTssAddress payToAddrScript error , address: " + addr.String() + " err: " + err.Error())
	}
	log.Info("generateTssAddress", "address", addr.String())

	return nil
}

// waitForSufficientSigners 等到"能凑出一个合法签名者组合"为止，返回**恰好 threshold 个**签名节点。
//
// CGGMP 与 GG18 在这里有个必须理解的差别（切换时最容易踩的坑）：alice 的 cggmp.ProcessSign
// 要求 `len(peers) == threshold`，而且要签的这 threshold 个节点的 Birkhoff rank 升序后满足
// rank_i <= i。因此**不能**沿用 GG18 的写法"把连上的合法节点全塞进去"：4 节点的 rank 是
// {0,1,1,1}，全塞进去是 4 个 ≠ threshold 3，会被 ProcessSign 直接拒
// （cggmp: sign: len(peers)=4, threshold=3）。
func (t *tssService) waitForSufficientSigners() []string {
	var signers []string
	t.client.waitUntilDone("waitForSufficientSigners", func() bool {
		signers = t.pickSigners()
		return len(signers) > 0
	}, time.Second*3)
	return signers
}

// dkgBks 取本轮 DKG 的 Birkhoff 参数表（DKG 结果缺失时返回 nil，调用方的查表自然失败）。
func (t *tssService) dkgBks() map[string]*tss.BK {
	if t.dkgResult == nil {
		return nil
	}
	return t.dkgResult.Bks
}

// pickSigners 从"已连接且在本轮 DKG 里持有 bk"的节点里选出恰好 threshold 个签名者。
func (t *tssService) pickSigners() []string {
	if t.dkgResult == nil {
		return nil
	}
	connected, err := tss.FetchConnectedPeers(t.client.qclient, 3*time.Second)
	if err != nil {
		log.Warn("pickSigners FetchConnectedPeers", "err", err)
		return nil
	}
	candidates := make([]string, 0, len(connected))
	for _, peer := range connected {
		if bk, ok := t.dkgResult.Bks[peer.Name]; ok && bk != nil {
			candidates = append(candidates, peer.Name)
		}
	}
	return selectSignerCombination(candidates, t.dkgResult.Bks, t.cfg.Threshold)
}

// selectSignerCombination 从候选节点里选出**恰好 threshold 个**满足 CGGMP Birkhoff 条件的签名者；
// 凑不出来返回 nil（调用方等下一轮）。
//
// 选法：按 (rank, peerID) 升序取前 threshold 个。**按 rank 再按 peerID 排序是关键**——签名者集合
// 必须所有参与节点一致（每个节点都把消息发给"自己那份名单"，名单不一致会导致部分节点收不到消息、
// 整轮失败），而 peerID 是各节点都看得到的同一串，排序结果因此与"谁在看"无关，只与"看到了哪些
// 节点"有关。4 节点 {0,1,1,1} + threshold 3 ⇒ 取到 rank [0,1,1]（rank0 必须在场，另两个是 peerID
// 最小的 rank1 节点）。
func selectSignerCombination(candidates []string, bks map[string]*tss.BK, threshold uint32) []string {
	if threshold == 0 || len(candidates) < int(threshold) {
		return nil
	}
	sorted := append([]string(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool {
		ri, rj := bks[sorted[i]].GetRank(), bks[sorted[j]].GetRank()
		if ri != rj {
			return ri < rj
		}
		return sorted[i] < sorted[j]
	})
	pick := sorted[:threshold]
	if err := validateSignerCombination(pick, bks, threshold); err != nil {
		log.Debug("selectSignerCombination no valid combination", "err", err, "candidates", len(candidates))
		return nil
	}
	return pick
}

// validateSignerCombination 校验签名者集合满足 CGGMP 的签名条件：恰好 threshold 个、每个都有 bk、
// 且 Birkhoff rank 升序后 rank_i <= i。判据与 chain33 `tss.GetValidPeerCombination` 内部那条一致
// （alice 的 Birkhoff 插值系数就要求这个条件）。
//
// 签名节点收到协调者下发的 Signers 时也用它核对：集合不合法 ⇒ 组签名必然失败，
// 早拒（有自己的判据）比等到超时好定位，也不让协调者用一份畸形名单把本节点拖进必败的轮次。
func validateSignerCombination(signers []string, bks map[string]*tss.BK, threshold uint32) error {
	if uint32(len(signers)) != threshold {
		return fmt.Errorf("signer count %d != threshold %d", len(signers), threshold)
	}
	ranks := make([]uint32, 0, len(signers))
	seen := make(map[string]bool, len(signers))
	for _, s := range signers {
		if seen[s] {
			return fmt.Errorf("duplicate signer %s", s)
		}
		seen[s] = true
		bk, ok := bks[s]
		if !ok || bk == nil {
			return fmt.Errorf("signer %s has no birkhoff parameter in this key", s)
		}
		ranks = append(ranks, bk.GetRank())
	}
	sort.Slice(ranks, func(i, j int) bool { return ranks[i] < ranks[j] })
	for i := uint32(0); i < threshold; i++ {
		if ranks[i] > i {
			return fmt.Errorf("invalid birkhoff rank combination %v for threshold %d "+
				"(need rank_i <= i after sorting)", ranks, threshold)
		}
	}
	return nil
}

// tssSignOptions 携带 BTC 提现加价替换的额外上下文（首次提现为 nil）。
// 这些字段会随签名通知下发；签名节点只把它们当作"待验证的声称"，链上请求与交易本身才是真值。
type tssSignOptions struct {
	// generation picks the key material used to sign this BTC transaction (the generation
	// recorded on the withdrawal's chain33 PendingTx).
	generation        uint64
	prevBtcTxData     []byte
	prevInputAmounts  []int64
	bumpRequestTxHash []byte
}

// processSignBtcTx processes a Bitcoin transaction using TSS protocol
// This is called by the main node to initiate TSS signing
func (t *tssService) processSignBtcTx(tx *wire.MsgTx, txType string, inputAmounts []int64, payload []byte,
	opts *tssSignOptions) error {

	generation := t.activeGeneration()
	if opts != nil {
		generation = opts.generation
	}
	signers := t.waitForSufficientSignersForGeneration(generation)
	if len(signers) == 0 {
		return fmt.Errorf("no tss signers available for generation %d", generation)
	}
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSizeStripped()))
	err := tx.SerializeNoWitness(buf)
	if err != nil {
		log.Error("processSignBtcTx SerializeNoWitness", "err", err)
		return err
	}
	notify := &ltypes.TssSignNotify{
		InputAmounts: inputAmounts,
		TxType:       txType,
		Payload:      payload,
		BtcTxData:    buf.Bytes(),
		Signers:      signers,
		SessionNonce: nextSignSessionNonce(),
	}
	if opts != nil {
		notify.PrevBtcTxData = opts.prevBtcTxData
		notify.PrevInputAmounts = opts.prevInputAmounts
		notify.BumpRequestTxHash = opts.bumpRequestTxHash
	}
	// Publish notification to all TSS nodes
	t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	log.Debug("signMsg published notification", "txType", txType, "payload", hex.EncodeToString(payload),
		"signers", signers, "generation", generation)
	return t.signBtcTxForGeneration(tx, inputAmounts, signers, notify.SessionNonce, generation)
}

// signSessionNonceSeed 是签名轮次标识的进程内种子。会话名带上轮次标识后，同一笔内容的
// 重试落在不同会话名下，上一轮残留的 P2P 消息不会被灌进新一轮。
var signSessionNonceSeed = uint64(time.Now().UnixNano())

// nextSignSessionNonce 返回一个本进程内唯一的轮次标识（发起方生成，随通知下发给所有签名节点）。
func nextSignSessionNonce() uint64 {
	return atomic.AddUint64(&signSessionNonceSeed, 1)
}

// signSessionName 由"被签内容派生的基名"与"轮次标识"拼出 CGGMP 会话名。
// 同一轮的所有节点必须同名：发起方把 nonce 放进签名通知，各节点据此拼出同一个名字；
// 重试会换一个 nonce，因此不会与上一轮的会话名（及其残留消息缓冲）撞名。
func signSessionName(base string, nonce uint64) string {
	return fmt.Sprintf("%s-%016x", base, nonce)
}

// validateSignSessionNonce 拒绝没有轮次标识的签名通知：会话名必须每轮不同，
// 缺失说明通知来自旧版本或被构造过，宁可不签。
func validateSignSessionNonce(nonce uint64) error {
	if nonce == 0 {
		return fmt.Errorf("sign notification carries no session nonce: refusing to start a signing round")
	}
	return nil
}

// signMsg 跑一轮 CGGMP 阈值签名（4 轮）。
//
// 与 GG18 的差别：多传 threshold 与 refresh 产物（Paillier/Pedersen 在 refresh 阶段一次性
// provision 好，签名时复用，不在每轮现生成），且 signers 必须**恰好** threshold 个
// （见 waitForSufficientSigners）。产物用 cggmp.ToBtcecSignature 转成与 GG18 同形的 btcec 签名。
func (t *tssService) signMsg(msg []byte, sessionName string, signers []string) *signResult {
	return t.signMsgForGeneration(t.activeGeneration(), msg, sessionName, signers)
}

// signMsgForGeneration runs one CGGMP signing round with the key material of generation gen.
func (t *tssService) signMsgForGeneration(generation uint64, msg []byte, sessionName string, signers []string) *signResult {
	result := &signResult{}
	mat := t.materialForGeneration(generation)
	if mat == nil || mat.DKG == nil || mat.Refresh == nil {
		log.Error("signMsg key material not ready", "generation", generation,
			"hasMaterial", mat != nil)
		result.err = errTssKeyMaterialNotReady
		return result
	}
	if len(mat.DKG.Bks) > 0 {
		if err := validateSignerCombination(signers, mat.DKG.Bks, t.cfg.Threshold); err != nil {
			log.Error("signMsg invalid signer combination for generation", "generation", generation,
				"signers", signers, "err", err)
			result.err = fmt.Errorf("invalid signers for generation %d: %w", generation, err)
			return result
		}
	}
	sigResult, err := cggmp.ProcessSign(signers, t.cfg.Threshold, msg, mat.DKG, mat.Refresh, sessionName)
	if err != nil {
		log.Error("signMsg ProcessSign", "generation", generation, "err", err)
		result.err = err
		return result
	}

	signature, err := cggmp.ToBtcecSignature(sigResult)
	if err != nil {
		log.Error("signMsg ToBtcecSignature", "err", err)
		result.err = err
		return result
	}
	signatureBytes := signature.Serialize()
	log.Debug("signMsg success", "generation", generation, "signature", hex.EncodeToString(signatureBytes))
	result.sig = signatureBytes
	return result
}

func (t *tssService) signBtcTx(tx *wire.MsgTx, inputAmounts []int64, signers []string, sessionNonce uint64) error {
	return t.signBtcTxForGeneration(tx, inputAmounts, signers, sessionNonce, t.activeGeneration())
}

func (t *tssService) signBtcTxForGeneration(tx *wire.MsgTx, inputAmounts []int64, signers []string,
	sessionNonce uint64, generation uint64) error {
	if len(tx.TxIn) != len(inputAmounts) {
		return fmt.Errorf("input count mismatch: tx=%d inputAmounts=%d", len(tx.TxIn), len(inputAmounts))
	}
	mat := t.materialForGeneration(generation)
	if mat == nil || mat.PublicKey == nil || len(mat.PkScript) == 0 {
		return fmt.Errorf("no tss key material for generation %d", generation)
	}
	if mat.DKG != nil && len(mat.DKG.Bks) > 0 {
		if err := validateSignerCombination(signers, mat.DKG.Bks, t.cfg.Threshold); err != nil {
			return fmt.Errorf("invalid signers for generation %d: %w", generation, err)
		}
	}
	poolScript := mat.PkScript
	prevOutFetcher := txscript.NewMultiPrevOutFetcher(make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn)))
	for idx, txIn := range tx.TxIn {
		prevOutFetcher.AddPrevOut(txIn.PreviousOutPoint, &wire.TxOut{
			Value:    inputAmounts[idx],
			PkScript: poolScript,
		})
	}

	txSigHashes := txscript.NewTxSigHashes(tx, prevOutFetcher)
	txHash := tx.TxID()
	pubKeyBytes := mat.PublicKey.SerializeCompressed()
	sigTasks := make([]*signTask, 0, len(tx.TxIn))
	for idx := range tx.TxIn {
		// 计算签名哈希（使用预计算的脚本）
		sigHash, err := txscript.CalcWitnessSigHash(poolScript, txSigHashes, txscript.SigHashAll, tx, idx, inputAmounts[idx])
		if err != nil {
			return fmt.Errorf("calc sig hash failed for input %d: %w", idx, err)
		}

		sigTask := &signTask{
			idx:         idx,
			generation:  generation,
			sigHash:     sigHash,
			sessionName: signSessionName(fmt.Sprintf("btctx-%s-%d", txHash, idx), sessionNonce),
			signers:     signers,
			result:      make(chan *signResult, 1),
		}
		sigTasks = append(sigTasks, sigTask)
		t.signTaskCh <- sigTask
	}

	for _, sigTask := range sigTasks {
		result := <-sigTask.result
		if result.err != nil {
			return fmt.Errorf("signMsg failed for input %d: %w", sigTask.idx, result.err)
		}
		sigWithHashType := append(result.sig, byte(txscript.SigHashAll))
		tx.TxIn[sigTask.idx].Witness = wire.TxWitness{sigWithHashType, pubKeyBytes}
		log.Debug("signBtcTx applied signature to input", "idx", sigTask.idx)
	}

	return nil
}

// normalizeLowS 将高-S 签名归一化为低-S（BIP146 规范），保证广播前签名合法。
// 注意：下游 Sig.Serialize() 自己也会归一化（decred secp256k1 v4.4.0 ecdsa/signature.go），
// 此处不是 low-S 不变量的唯一保障——别因此以为它可以删，也别以为摘掉它广播仍一定安全。
func normalizeLowS(sig *ecdsa.Signature) *ecdsa.Signature {
	if sig != nil {
		r := sig.R()
		s := sig.S()
		if s.IsOverHalfOrder() {
			sNeg := new(btcec.ModNScalar).NegateVal(&s)
			return ecdsa.NewSignature(&r, sNeg)
		}
	}
	return sig
}

// computeRgb20DepositMsg 计算 RGB20 充值 TSS 签名的消息：直接复用 rtypes.DepositSignDigest
// （带 "rgbx/deposit/v1" domain separation），与 rgbx 合约 computeDepositSignMessage 同一实现。
func computeRgb20DepositMsg(dep *rtypes.DepositAsset) []byte {
	return rtypes.DepositSignDigest(dep)
}

// signPsbt 解析 PSBT，逐输入签名（CGGMP），写 partial_sigs，广播前 low-S 归一化。
// 侧车 BuildWithdrawal 产出的 PSBT 已固定输入/输出与 RGB 承诺锚点，TSS 只签 witness（Spike 2 §5 结论）。
// psbtSignFunc 对单个输入的 sigHash 进行签名，返回 CGGMP 阈值签名（DER）。
type psbtSignFunc func(generation uint64, sigHash []byte, sessionName string) *signResult

// signPsbt 协调者侧发起 RGB20 提现签名：发布 rgb20-withdraw 签名通知（**带完整提现上下文**，
// E11）让其它签名节点独立核对后入场，再本地参与 CGGMP 组签名。
//
// 上下文（chain33 提现哈希 + 金额/费率/高度门槛/收款 invoice + consignment）是签名节点唯一
// 的核对依据：不带上下文的签名通知一律被拒签（签名节点无从执行 ValidateWithdrawPsbt），
// 测试用的无上下文签名走 signPsbtTestOnly 那条独立路径。
func (t *tssService) signPsbt(req *rgb20.WithdrawSignRequest) ([]byte, []string, error) {
	if req == nil || len(req.Psbt) == 0 || len(req.Chain33TxHash) == 0 || len(req.Consignment) == 0 {
		return nil, nil, fmt.Errorf("invalid rgb20 withdraw sign request: psbt/hash/consignment required")
	}
	// 本笔已收到确定性拒签回执 ⇒ 直接按不可恢复返回：不再发通知、不再等组签名超时，
	// 也不再被协调者的重试循环每秒重复一遍（见 handleRgb20WithdrawReject）。
	if err := t.takeSignRejection(req.Chain33TxHash); err != nil {
		return nil, nil, err
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(req.Psbt), false)
	if err != nil {
		return nil, nil, fmt.Errorf("decode psbt: %w", err)
	}
	payload, err := json.Marshal(&req.WithdrawSignPayload)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal withdraw sign payload: %w", err)
	}
	mats, err := t.psbtSigningMaterials(p)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve psbt input generations: %w", err)
	}
	// The payout must also be valid for the generation that locked the withdrawal (recorded on
	// the chain33 pending tx): its locked UTXO / seal may use a generation that is not an input
	// generation of this PSBT (e.g. fee inputs from the active pool).
	if t.client == nil {
		return nil, nil, fmt.Errorf("no chain33 bridge")
	}
	pending, err := t.client.getRgbxPendingTxByHash(req.Chain33TxHash)
	if err != nil {
		return nil, nil, fmt.Errorf("read withdrawal pending tx: %w", err)
	}
	if pending == nil {
		return nil, nil, fmt.Errorf("withdrawal pending tx not found for %x", req.Chain33TxHash)
	}
	lockGen := pending.GetGeneration()
	lockMat := t.materialForGeneration(lockGen)
	if lockMat == nil || (lockMat.DKG == nil && len(t.materialsByGen) > 0) {
		return nil, nil, fmt.Errorf("no tss key material for withdrawal lock generation %d", lockGen)
	}
	mats = appendGenerationMaterial(mats, lockMat)
	signers, err := t.waitForSufficientSignersForMaterials(mats)
	if err != nil {
		return nil, nil, err
	}
	// Always enforce the lock generation explicitly, even when its material was added to mats
	// after input-generation resolution (and even if the lock generation is not an input one).
	if lockMat.DKG != nil && len(lockMat.DKG.Bks) > 0 {
		if err := validateSignerCombination(signers, lockMat.DKG.Bks, t.cfg.Threshold); err != nil {
			return nil, nil, fmt.Errorf("invalid signers for withdrawal lock generation %d: %w", lockGen, err)
		}
	}
	// 每轮签名换一个轮次标识：重试同一笔时不会与上一轮的会话名相撞（见 signSessionName）。
	sessionNonce := nextSignSessionNonce()
	if len(signers) > 0 {
		t.setSignRoundSigners(req.Chain33TxHash, signers)
		notify := &ltypes.TssSignNotify{
			TxType:       transactionTypeRgb20Withdraw,
			Payload:      payload,
			Psbt:         req.Psbt,
			Consignment:  req.Consignment,
			Signers:      signers,
			SessionNonce: sessionNonce,
		}
		t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	}
	signed, err := t.signPsbtWithSigners(p, signers, sessionNonce, func(generation uint64, sigHash []byte, sessionName string) *signResult {
		return t.signMsgForGeneration(generation, sigHash, sessionName, signers)
	})
	if err != nil {
		// 组签名失败：若期间收到了确定性拒签回执，按拒签原因归类（不可恢复），而不是把
		// "缺签名"当成可重试失败——否则协调者会每秒重试、无限刷屏。
		if rerr := t.takeSignRejection(req.Chain33TxHash); rerr != nil {
			return nil, nil, rerr
		}
		return nil, nil, err
	}
	return signed, copySigners(signers), nil
}

// signPsbtTestOnly 仅 E2E 的 sign-psbt 测试端点：无提现上下文 ⇒ 签名节点无法做任何提现核对，
// 因此必须由本地配置 rgb20.testSignPsbt 显式打开（默认关闭），且走独立的通知类型
// （transactionTypeTestSign）——生产提现路径永远发不出这个类型。
func (t *tssService) signPsbtTestOnly(psbtBytes []byte) ([]byte, error) {
	if !t.testSignEnabled() {
		return nil, fmt.Errorf("test sign-psbt disabled: set rgb20.testSignPsbt to enable it in test environments")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		return nil, fmt.Errorf("decode psbt: %w", err)
	}
	mats, err := t.psbtSigningMaterials(p)
	if err != nil {
		return nil, fmt.Errorf("resolve psbt input generations: %w", err)
	}
	signers, err := t.waitForSufficientSignersForMaterials(mats)
	if err != nil {
		return nil, err
	}
	sessionNonce := nextSignSessionNonce()
	if len(signers) > 0 {
		notify := &ltypes.TssSignNotify{
			TxType:       transactionTypeTestSign,
			Psbt:         psbtBytes,
			Signers:      signers,
			SessionNonce: sessionNonce,
		}
		t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	}
	log.Warn("signPsbtTestOnly signing psbt WITHOUT any withdrawal validation (test-only)", "psbtLen", len(psbtBytes))
	return t.signPsbtWithSigners(p, signers, sessionNonce, func(generation uint64, sigHash []byte, sessionName string) *signResult {
		return t.signMsgForGeneration(generation, sigHash, sessionName, signers)
	})
}

// sweepSignFeeRate 签名节点核对扫集手续费区间时用的**上界参考费率**（sat/vB）。
//
// 与提现不同，扫集没有链上 pending 可作真值。上界读 BTC 符号生效的链上治理配置
// withdrawMaxFeeRateSatPerVbyte（资产记录优先、未配置回落全局；与协调者选费率时用的是
// 同一个值，见 bridgeconfig.go），
// 因此各节点天然一致，不会因为本地配置不同而拒签合法扫集。取值偏大只会放松上界（对签名的
// 币安全影响很小：输出已经全部被钉回主池，能被"多付"的只有矿工费），取值偏小则可能误拒合法扫集。
//
// 治理未设置（链上值为 0）或查询从未成功过时回退到内置默认值 defaultSweepMaxFeeRate ——
// 这是一个有界的安全默认，也是协调者同一情形下采用的上限，签名端不会因此拒签合法交易。
// 0 = 跳过区间检查（输出不离开桥这条仍然强制）；只有 client 未初始化时才返回 0。
func (t *tssService) sweepSignFeeRate() uint32 {
	if t == nil || t.client == nil {
		return 0
	}
	return t.client.withdrawMaxFeeRateSatPerVbyteForSymbol(rtypes.BTCSymbol)
}

// signSweepPsbt 协调者侧发起扫集签名：先在自己这里过一遍 ValidateSweepPsbt，再发布 btc-sweep
// 签名通知让其它签名节点独立核对后入场，最后本地参与 CGGMP 组签名。
func (t *tssService) signSweepPsbt(psbtBytes []byte) ([]byte, error) {
	if len(psbtBytes) == 0 {
		return nil, fmt.Errorf("invalid sweep sign request: empty psbt")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		return nil, fmt.Errorf("decode psbt: %w", err)
	}
	// 协调者自己也要过同一套核对（签名节点入场时各跑一遍，但协调者没有理由把自己排除在外：
	// 它一旦发布通知就已经在"要求别人核对"，先自检能让不合规的构建在本地就停下）。
	if t.client.rgb20 == nil {
		return nil, fmt.Errorf("rgb20 adapter not configured")
	}
	if err := t.client.rgb20.ValidateSweepPsbt(&rgb20.ValidateSweepRequest{
		Psbt:    psbtBytes,
		FeeRate: t.sweepSignFeeRate(),
	}); err != nil {
		return nil, fmt.Errorf("validate btc sweep before signing: %w", err)
	}
	mats, err := t.psbtSigningMaterials(p)
	if err != nil {
		return nil, fmt.Errorf("resolve psbt input generations: %w", err)
	}
	signers, err := t.waitForSufficientSignersForMaterials(mats)
	if err != nil {
		return nil, err
	}
	sessionNonce := nextSignSessionNonce()
	if len(signers) > 0 {
		notify := &ltypes.TssSignNotify{
			TxType:       transactionTypeBtcSweep,
			Psbt:         psbtBytes,
			Signers:      signers,
			SessionNonce: sessionNonce,
		}
		t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	}
	log.Info("signSweepPsbt signing sweep psbt", "psbtLen", len(psbtBytes), "signers", len(signers))
	return t.signPsbtWithSigners(p, signers, sessionNonce, func(generation uint64, sigHash []byte, sessionName string) *signResult {
		return t.signMsgForGeneration(generation, sigHash, sessionName, signers)
	})
}

// handleBtcSweepSign 签名节点处理扫集 PSBT：
//  1. 通知必须带 PSBT（扫集没有 payload：没有链上上下文可声称，也就没有可被伪造的声称值）；
//  2. ValidateSweepPsbt 独立核对（输入全为已登记用户充值脚本 + 各自带 witnessScript、
//     输出全回主池、手续费区间）；
//  3. 全部通过才参与 CGGMP 组签名。
//
// 与提现路径不同，这里**没有**"Payload 为空就跳过校验"的旁路：空 Payload 在本类型下是正常的
// （本来就没有上下文），所以判据只能是 PSBT 自己 —— 拒绝核对就等于拒绝签名。
func (t *tssService) handleBtcSweepSign(notify *ltypes.TssSignNotify) error {
	if notify == nil || len(notify.Psbt) == 0 {
		return fmt.Errorf("btc sweep sign notify without psbt")
	}
	if t.client.rgb20 == nil {
		return fmt.Errorf("rgb20 adapter not configured")
	}
	if err := t.client.rgb20.ValidateSweepPsbt(&rgb20.ValidateSweepRequest{
		Psbt:    notify.Psbt,
		FeeRate: t.sweepSignFeeRate(),
	}); err != nil {
		return fmt.Errorf("validate btc sweep: %w", err)
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	if _, err := t.signPsbtInternal(notify.Psbt, notify.Signers, notify.SessionNonce); err != nil {
		return fmt.Errorf("sign btc sweep psbt: %w", err)
	}
	log.Info("handleBtcSweepSign signed sweep psbt", "psbtLen", len(notify.Psbt))
	return nil
}

// testSignEnabled 本地是否允许无上下文的测试签名（rgb20.testSignPsbt，默认关闭）。
func (t *tssService) testSignEnabled() bool {
	return t.client != nil && t.client.cfg.Rgb20.TestSignPsbt
}

// consolidateValidateRequest 组装合并的签名核对输入。MaxFeeRate 由本节点自己的链上治理配置
// 填充，且**按本地 SealIndex 从 PSBT 实际 seal 输入解析出的资产符号**查询——不拿协调者
// 未验证的 payload.AssetSymbol 去抬高上限。协调者声称的符号只作为待 ValidateConsolidatePsbt
// 与本地事实核对的值传入。
func (t *tssService) consolidateValidateRequest(psbtBytes []byte, payload *rgb20.ConsolidateSignPayload) (*rgb20.ValidateConsolidateRequest, error) {
	if payload == nil {
		return nil, fmt.Errorf("consolidation sign payload is required")
	}
	if t == nil || t.client == nil || t.client.rgb20 == nil {
		return nil, fmt.Errorf("rgb20 adapter not configured")
	}
	actualSymbol, err := t.client.rgb20.ResolveConsolidateAssetSymbol(psbtBytes)
	if err != nil {
		return nil, fmt.Errorf("resolve consolidation asset: %w", err)
	}
	maxRate := int64(t.client.withdrawMaxFeeRateSatPerVbyteForSymbol(actualSymbol))
	return &rgb20.ValidateConsolidateRequest{
		Psbt:        psbtBytes,
		Consignment: payload.Consignment,
		AssetSymbol: payload.AssetSymbol,
		InputSeals:  payload.InputSeals,
		Amount:      payload.Amount,
		FeeRate:     payload.FeeRate,
		MaxFeeRate:  maxRate,
	}, nil
}

// signConsolidatePsbt 协调者侧发起合并签名：先在本节点过一遍 ValidateConsolidatePsbt，再发布
// rgb20-consolidate 签名通知让其它签名节点独立核对后入场，最后本地参与 CGGMP 组签名。
func (t *tssService) signConsolidatePsbt(req *rgb20.ConsolidateSignRequest) ([]byte, error) {
	if req == nil || len(req.Psbt) == 0 {
		return nil, fmt.Errorf("invalid consolidation sign request: empty psbt")
	}
	if len(req.Consignment) == 0 {
		return nil, fmt.Errorf("invalid consolidation sign request: missing RGB consignment")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(req.Psbt), false)
	if err != nil {
		return nil, fmt.Errorf("decode consolidation psbt: %w", err)
	}
	if t.client.rgb20 == nil {
		return nil, fmt.Errorf("rgb20 adapter not configured")
	}
	valReq, err := t.consolidateValidateRequest(req.Psbt, &req.ConsolidateSignPayload)
	if err != nil {
		return nil, fmt.Errorf("validate rgb seal consolidation before signing: %w", err)
	}
	if err := t.client.rgb20.ValidateConsolidatePsbt(valReq); err != nil {
		return nil, fmt.Errorf("validate rgb seal consolidation before signing: %w", err)
	}
	body, err := json.Marshal(req.ConsolidateSignPayload)
	if err != nil {
		return nil, fmt.Errorf("encode consolidation sign payload: %w", err)
	}
	mats, err := t.psbtSigningMaterials(p)
	if err != nil {
		return nil, fmt.Errorf("resolve psbt input generations: %w", err)
	}
	signers, err := t.waitForSufficientSignersForMaterials(mats)
	if err != nil {
		return nil, err
	}
	sessionNonce := nextSignSessionNonce()
	if len(signers) > 0 {
		notify := &ltypes.TssSignNotify{
			TxType:       transactionTypeRgb20Consolidate,
			Payload:      body,
			Psbt:         req.Psbt,
			Signers:      signers,
			SessionNonce: sessionNonce,
		}
		t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	}
	log.Info("signConsolidatePsbt signing consolidation psbt", "psbtLen", len(req.Psbt),
		"seals", len(req.InputSeals), "signers", len(signers))
	return t.signPsbtWithSigners(p, signers, sessionNonce, func(generation uint64, sigHash []byte, sessionName string) *signResult {
		return t.signMsgForGeneration(generation, sigHash, sessionName, signers)
	})
}

// handleRgb20ConsolidateSign 签名节点处理合并 PSBT：解析上下文，独立核对后参与组签名。
func (t *tssService) handleRgb20ConsolidateSign(notify *ltypes.TssSignNotify) error {
	if notify == nil || len(notify.Psbt) == 0 {
		return fmt.Errorf("rgb20 consolidation sign notify without psbt")
	}
	if t.client.rgb20 == nil {
		return fmt.Errorf("rgb20 adapter not configured")
	}
	payload := &rgb20.ConsolidateSignPayload{}
	if err := json.Unmarshal(notify.Payload, payload); err != nil {
		return fmt.Errorf("decode consolidation sign payload: %w", err)
	}
	valReq, err := t.consolidateValidateRequest(notify.Psbt, payload)
	if err != nil {
		return fmt.Errorf("validate rgb20 consolidation: %w", err)
	}
	if err := t.client.rgb20.ValidateConsolidatePsbt(valReq); err != nil {
		return fmt.Errorf("validate rgb20 consolidation: %w", err)
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	if _, err := t.signPsbtInternal(notify.Psbt, notify.Signers, notify.SessionNonce); err != nil {
		return fmt.Errorf("sign rgb20 consolidation psbt: %w", err)
	}
	log.Info("handleRgb20ConsolidateSign signed consolidation psbt", "psbtLen", len(notify.Psbt),
		"seals", len(payload.InputSeals))
	return nil
}

// setSignRoundSigners 记录本节点为某笔提现选定的签名节点（拒签回执的来源核对用）。
func (t *tssService) setSignRoundSigners(chain33Hash []byte, signers []string) {
	t.signMu.Lock()
	defer t.signMu.Unlock()
	t.signRoundSigners[hex.EncodeToString(chain33Hash)] = signers
}

// expectedSigners 取本节点为某笔提现选定的签名节点集合。
func (t *tssService) expectedSigners(chain33Hash []byte) []string {
	t.signMu.Lock()
	defer t.signMu.Unlock()
	return t.signRoundSigners[hex.EncodeToString(chain33Hash)]
}

// takeSignRejection 取出某笔提现已记录的确定性拒签回执并还原成不可恢复错误；无记录返回 nil。
func (t *tssService) takeSignRejection(chain33Hash []byte) error {
	t.signMu.Lock()
	r, ok := t.signRejections[hex.EncodeToString(chain33Hash)]
	t.signMu.Unlock()
	if !ok {
		return nil
	}
	return rgb20.NewUnrecoverableWithdrawError(r.Class,
		fmt.Errorf("signer %s rejected the withdrawal: %s", r.Rejector, r.Reason))
}

// recordSignRejection 记录拒签回执。只接受来自**本轮签名节点**的回执：回执走 P2P 广播，
// 任何人都能发，否则伪造一份回执就能让一笔合法提现被永久判为不可恢复（DoS）。
//
// 两道核对（缺一不可）：
//   - Rejector 必须是本节点为这笔提现选定的签名节点之一；
//   - Rejector 必须与 P2P 报文的来源（TopicData.From，libp2p 记录的发布者）一致，
//     否则任何节点都能冒名顶替某个签名节点发回执。
//
// 仍然无法区分"签名节点真的拒签"与"该签名节点谎称拒签"——但后者本来就能靠不参与签名达到
// 同样的阻断效果（组签名超时），所以这里不引入新的信任假设。
func (t *tssService) recordSignRejection(reject *rgb20.WithdrawSignReject, from string) {
	if reject == nil || len(reject.Chain33TxHash) == 0 {
		return
	}
	if from != "" && from != reject.Rejector {
		log.Error("recordSignRejection rejector does not match the publisher",
			"rejector", reject.Rejector, "from", from,
			"chain33Hash", hex.EncodeToString(reject.Chain33TxHash))
		return
	}
	signers := t.expectedSigners(reject.Chain33TxHash)
	isSigner := false
	for _, s := range signers {
		if s == reject.Rejector {
			isSigner = true
			break
		}
	}
	if !isSigner {
		log.Error("recordSignRejection not from a signer of this round",
			"rejector", reject.Rejector, "from", from, "signers", signers,
			"chain33Hash", hex.EncodeToString(reject.Chain33TxHash))
		return
	}
	t.signMu.Lock()
	defer t.signMu.Unlock()
	if _, ok := t.signRejections[hex.EncodeToString(reject.Chain33TxHash)]; ok {
		return // 已有记录（本笔是终态），不覆盖
	}
	t.signRejections[hex.EncodeToString(reject.Chain33TxHash)] = *reject
	log.Error("recordSignRejection stop retrying this withdraw",
		"chain33Hash", hex.EncodeToString(reject.Chain33TxHash),
		"class", reject.Class, "reason", reject.Reason)
}

// publishSignRejection 签名节点把**确定性拒签**回传协调者。
//
// 不这样做的话，本节点拒签只表现为"组签名少了一个 signer ⇒ 超时"，协调者会把这笔当可重试、
// 每秒重试刷屏（rgb20.UnrecoverableWithdrawError 的设计目的正是让这类失败被识别为终态）。
// 只回传可分类的拒签：其余失败（pending 查不到、consignment 校验暂时失败等）是可重试的，
// 回传会把"暂时失败"误判成终态。
func (t *tssService) publishSignRejection(payloadBytes []byte, err error) {
	class, unrecoverable := rgb20.IsUnrecoverableWithdraw(err)
	if !unrecoverable {
		return
	}
	payload := &rgb20.WithdrawSignPayload{}
	if jsonErr := json.Unmarshal(payloadBytes, payload); jsonErr != nil || len(payload.Chain33TxHash) == 0 {
		return
	}
	reject := &rgb20.WithdrawSignReject{
		Chain33TxHash: payload.Chain33TxHash,
		Class:         class,
		Reason:        err.Error(),
		Rejector:      t.selfPeerId,
	}
	body, jsonErr := json.Marshal(reject)
	if jsonErr != nil {
		log.Error("publishSignRejection marshal", "err", jsonErr)
		return
	}
	t.pubMsg(tssSignNotifyTopic, types.Encode(&ltypes.TssSignNotify{
		TxType:  transactionTypeRgb20WithdrawReject,
		Payload: body,
	}))
}

// signPsbtInternal 签名节点参与 PSBT 组签名（不发布通知，避免递归）。
//
// signers 是**协调者下发的那份名单**（notify.Signers），不是本地重算的：CGGMP 要求
// len(peers) == threshold 且各参与节点名单完全一致，而"本地重算"在连通性视图不完全一致时
// 会算出不同的子集（组签名里每个节点只把消息发给自己名单上的人 ⇒ 名单不一致直接整轮失败）。
// 协调者给出的名单由 handleSignNotify 统一校验过（恰好 threshold 个 + Birkhoff 条件）。
func (t *tssService) signPsbtInternal(psbtBytes []byte, signers []string, sessionNonce uint64) ([]byte, error) {
	if len(signers) == 0 {
		return nil, fmt.Errorf("no signers for this round")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		return nil, fmt.Errorf("decode psbt: %w", err)
	}
	return t.signPsbtWithSigners(p, signers, sessionNonce, func(generation uint64, sigHash []byte, sessionName string) *signResult {
		return t.signMsgForGeneration(generation, sigHash, sessionName, signers)
	})
}

// materialForPsbtInput picks the key generation for one PSBT input from its script:
//   - P2WSH inputs carry their witnessScript, whose frozen template embeds the group pubkey;
//   - P2WPKH pool inputs match a generation's P2WPKH script exactly.
//
// A keyring-backed service fails closed when the script matches no local generation. Only the
// explicit legacy no-keyring path (materialsByGen empty) falls back to the cached tssPub.
func (t *tssService) materialForPsbtInput(witnessScript, prevOutScript []byte) (*generationKeyMaterial, error) {
	mats := t.allGenerationMaterials()
	if len(mats) == 0 {
		return nil, errTssKeyMaterialNotReady
	}
	if len(witnessScript) > 0 {
		if mat := t.materialForWitnessScript(witnessScript); mat != nil {
			return mat, nil
		}
	}
	if mat := t.materialForP2WPKHScript(prevOutScript); mat != nil {
		return mat, nil
	}
	if len(t.materialsByGen) == 0 {
		if active := t.activeMaterial(); active != nil {
			return active, nil
		}
	}
	return nil, fmt.Errorf("no tss key generation matches input script %x (witnessScript %d bytes)",
		prevOutScript, len(witnessScript))
}

// psbtSigningMaterials returns the distinct generation materials required by a PSBT's inputs.
// Every input must match a local generation exactly (see materialForPsbtInput); a missing
// generation fails before any signer notification is published.
func (t *tssService) psbtSigningMaterials(p *psbt.Packet) ([]*generationKeyMaterial, error) {
	if p == nil || p.UnsignedTx == nil {
		return nil, fmt.Errorf("psbt invalid: missing unsigned tx")
	}
	if len(p.UnsignedTx.TxIn) != len(p.Inputs) {
		return nil, fmt.Errorf("psbt invalid: tx=%d inputs=%d", len(p.UnsignedTx.TxIn), len(p.Inputs))
	}
	byGen := make(map[uint64]*generationKeyMaterial)
	for i := range p.Inputs {
		op := p.UnsignedTx.TxIn[i].PreviousOutPoint
		var prevOut *wire.TxOut
		if p.Inputs[i].WitnessUtxo != nil {
			prevOut = p.Inputs[i].WitnessUtxo
		} else if p.Inputs[i].NonWitnessUtxo != nil {
			if int(op.Index) >= len(p.Inputs[i].NonWitnessUtxo.TxOut) {
				return nil, fmt.Errorf("input %d non-witness utxo out of range", i)
			}
			prevOut = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index]
		} else {
			return nil, fmt.Errorf("input %d missing witness/non-witness utxo", i)
		}
		_, witnessScript, err := resolvePsbtInputScriptCode(&p.Inputs[i], prevOut, i)
		if err != nil {
			return nil, err
		}
		mat, err := t.materialForPsbtInput(witnessScript, prevOut.PkScript)
		if err != nil {
			return nil, fmt.Errorf("input %d: %w", i, err)
		}
		byGen[mat.Generation] = mat
	}
	out := make([]*generationKeyMaterial, 0, len(byGen))
	for _, m := range byGen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Generation < out[j].Generation })
	return out, nil
}

// appendGenerationMaterial adds mat to a generation-sorted material list, replacing any existing
// entry with the same generation (and skipping nil entries), so each generation appears once.
func appendGenerationMaterial(mats []*generationKeyMaterial, mat *generationKeyMaterial) []*generationKeyMaterial {
	out := make([]*generationKeyMaterial, 0, len(mats)+1)
	replaced := false
	for _, m := range mats {
		if m == nil {
			continue
		}
		if mat != nil && m.Generation == mat.Generation {
			if !replaced {
				out = append(out, mat)
				replaced = true
			}
			continue
		}
		out = append(out, m)
	}
	if mat != nil && !replaced {
		out = append(out, mat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Generation < out[j].Generation })
	return out
}

// psbtSignerWaitTimeout bounds how long waitForSufficientSignersForMaterials polls for a
// connected signer combination that satisfies every involved generation's Birkhoff table.
var psbtSignerWaitTimeout = 10 * time.Second

// psbtSignerPollInterval is the polling interval while waiting for sufficient signers.
const psbtSignerPollInterval = 500 * time.Millisecond

// waitForSufficientSignersForMaterials selects signers valid for every generation touched by
// the round. On a keyring-backed service all involved generations must share enough connected
// peers to satisfy each Birkhoff table; otherwise it fails closed instead of falling back to
// the active generation.
func (t *tssService) waitForSufficientSignersForMaterials(mats []*generationKeyMaterial) ([]string, error) {
	if len(t.materialsByGen) == 0 {
		signers := t.waitForSufficientSigners()
		if len(signers) == 0 {
			return nil, fmt.Errorf("no tss signers available")
		}
		return signers, nil
	}
	if len(mats) == 0 {
		return nil, fmt.Errorf("no key material for psbt inputs")
	}
	bksList, err := generationSignerBks(mats)
	if err != nil {
		return nil, err
	}
	gens := make([]uint64, 0, len(mats))
	common := make(map[string]bool)
	for i, m := range mats {
		gens = append(gens, m.Generation)
		for peer, bk := range m.DKG.Bks {
			if bk == nil {
				continue
			}
			if i == 0 {
				common[peer] = true
			}
		}
	}
	// Intersect the first generation's peers with every other involved generation.
	for i := 1; i < len(mats); i++ {
		for peer := range common {
			if bk, ok := mats[i].DKG.Bks[peer]; !ok || bk == nil {
				delete(common, peer)
			}
		}
	}
	if len(common) < int(t.cfg.Threshold) {
		return nil, fmt.Errorf("no signer set can satisfy generations %v: only %d common peers, need %d",
			gens, len(common), t.cfg.Threshold)
	}
	commonPeers := make([]string, 0, len(common))
	for peer := range common {
		commonPeers = append(commonPeers, peer)
	}
	if len(selectSignerCombinationForMaterials(commonPeers, bksList, t.cfg.Threshold)) == 0 {
		return nil, fmt.Errorf("no signer combination satisfies all Birkhoff tables for generations %v",
			gens)
	}
	pick := func() []string {
		connected, err := t.fetchConnectedPeers(3 * time.Second)
		if err != nil {
			return nil
		}
		names := make([]string, 0, len(connected))
		for _, peer := range connected {
			names = append(names, peer.Name)
		}
		return selectSignerCombinationForMaterials(names, bksList, t.cfg.Threshold)
	}
	signers := pick()
	if len(signers) > 0 {
		return signers, nil
	}
	timeout := time.NewTimer(psbtSignerWaitTimeout)
	defer timeout.Stop()
	ticker := time.NewTicker(psbtSignerPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-t.client.ctx.Done():
			return nil, fmt.Errorf("wait for signers for generations %v: %w", gens, t.client.ctx.Err())
		case <-timeout.C:
			return nil, fmt.Errorf("timed out after %s waiting for a connected signer combination satisfying generations %v",
				psbtSignerWaitTimeout, gens)
		case <-ticker.C:
			signers = pick()
			if len(signers) > 0 {
				return signers, nil
			}
		}
	}
}

// signPsbtWithSigners 对 PSBT 逐输入签名并写 partial_sigs（signFn 可注入，便于单测）。
// 侧车 BuildWithdrawal 产出的 PSBT 已固定输入/输出与 RGB 承诺锚点，TSS 只签 witness（Spike 2 §5 结论）。
func (t *tssService) signPsbtWithSigners(p *psbt.Packet, signers []string, sessionNonce uint64, signFn psbtSignFunc) ([]byte, error) {
	if p == nil || p.UnsignedTx == nil {
		return nil, fmt.Errorf("psbt invalid: missing unsigned tx")
	}
	if len(p.UnsignedTx.TxIn) != len(p.Inputs) {
		return nil, fmt.Errorf("psbt invalid: tx=%d inputs=%d", len(p.UnsignedTx.TxIn), len(p.Inputs))
	}
	prevOutFetcher := txscript.NewMultiPrevOutFetcher(make(map[wire.OutPoint]*wire.TxOut, len(p.Inputs)))
	for i := range p.Inputs {
		op := p.UnsignedTx.TxIn[i].PreviousOutPoint
		if p.Inputs[i].WitnessUtxo != nil {
			prevOutFetcher.AddPrevOut(op, p.Inputs[i].WitnessUtxo)
		} else if p.Inputs[i].NonWitnessUtxo != nil {
			if int(op.Index) >= len(p.Inputs[i].NonWitnessUtxo.TxOut) {
				return nil, fmt.Errorf("input %d non-witness utxo out of range", i)
			}
			prevOutFetcher.AddPrevOut(op, p.Inputs[i].NonWitnessUtxo.TxOut[op.Index])
		} else {
			return nil, fmt.Errorf("input %d missing witness/non-witness utxo", i)
		}
	}
	txSigHashes := txscript.NewTxSigHashes(p.UnsignedTx, prevOutFetcher)
	txHash := p.UnsignedTx.TxHash()
	sessions := make([]string, len(p.Inputs))
	sigHashes := make([][]byte, len(p.Inputs))
	inputMaterials := make([]*generationKeyMaterial, len(p.Inputs))
	// p2wshScripts[i] 非空 = 第 i 个输入是原生 P2WSH，值是该输入的 witnessScript（= scriptCode）。
	// **逐输入承载**：同一笔 tx 的不同输入可以属于不同 witnessScript（扫集/提现会把多个用户的
	// 充值 UTXO 与主池 UTXO 拼在一起），绝不能假设"整笔只有一个脚本"。每个输入的 sighash
	// 用它自己的 scriptCode 算（BIP143 就是逐输入定义），签名轮次也按输入下标独立
	// （sessions[i] = "psbt-<txid>-<i>"，见下）。
	p2wshScripts := make([][]byte, len(p.Inputs))
	for i := range p.Inputs {
		op := p.UnsignedTx.TxIn[i].PreviousOutPoint
		prevOut := prevOutFetcher.FetchPrevOutput(op)
		scriptCode, witnessScript, err := resolvePsbtInputScriptCode(&p.Inputs[i], prevOut, i)
		if err != nil {
			return nil, err
		}
		p2wshScripts[i] = witnessScript
		sigHashType, err := psbtInputSighashType(&p.Inputs[i], i)
		if err != nil {
			return nil, err
		}
		sigHash, err := txscript.CalcWitnessSigHash(scriptCode, txSigHashes, sigHashType, p.UnsignedTx, i, prevOut.Value)
		if err != nil {
			return nil, fmt.Errorf("calc sig hash for input %d: %w", i, err)
		}
		sigHashes[i] = sigHash
		// 会话名由被签内容与轮次标识共同派生（不是纯随机的）：**各参与节点必须算出同一个名**，
		// 否则收不到彼此的消息（见 cggmp README 的 ssid 说明）。轮次标识由协调者随签名通知下发，
		// 因此同一轮各节点同名、而同一笔内容的重试会换一个新名 —— 上一轮迟到/残留的消息按旧名
		// 缓存，不会在注册新会话时被灌进新一轮（见 chain33 cggmp/session.go 的会话注册表）。
		sessions[i] = signSessionName(fmt.Sprintf("psbt-%s-%d", txHash, i), sessionNonce)
		mat, merr := t.materialForPsbtInput(witnessScript, prevOut.PkScript)
		if merr != nil {
			return nil, fmt.Errorf("input %d: %w", i, merr)
		}
		inputMaterials[i] = mat
	}
	for i := range p.Inputs {
		mat := inputMaterials[i]
		if mat != nil && mat.DKG != nil && len(mat.DKG.Bks) > 0 {
			if verr := validateSignerCombination(signers, mat.DKG.Bks, t.cfg.Threshold); verr != nil {
				return nil, fmt.Errorf("invalid signers for input %d generation %d: %w", i, mat.Generation, verr)
			}
		}
		generation := uint64(0)
		var pubKeyBytes []byte
		if mat != nil {
			generation = mat.Generation
			pubKeyBytes = mat.pubBytes()
		}
		result := signFn(generation, sigHashes[i], sessions[i])
		if result == nil || result.err != nil {
			if result == nil {
				return nil, fmt.Errorf("sign psbt input %d: nil result", i)
			}
			return nil, fmt.Errorf("sign psbt input %d: %w", i, result.err)
		}
		// low-S 归一化（广播前检查）
		sig, err := ecdsa.ParseDERSignature(result.sig)
		if err != nil {
			return nil, fmt.Errorf("parse sig input %d: %w", i, err)
		}
		sig = normalizeLowS(sig)
		sigHashType, err := psbtInputSighashType(&p.Inputs[i], i)
		if err != nil {
			return nil, err
		}
		sigWithHash := append(sig.Serialize(), byte(sigHashType))
		p.Inputs[i].PartialSigs = append(p.Inputs[i].PartialSigs, &psbt.PartialSig{
			PubKey:    pubKeyBytes,
			Signature: sigWithHash,
		})
		log.Debug("signPsbt applied partial sig", "input", i, "generation", generation,
			"p2wsh", len(p2wshScripts[i]) > 0)
	}
	// Phase 5 修复：签完所有输入后 finalize（partial sig → final witness）。
	// 根因：sign-psbt 之前返回只含 partial_sigs 的未 finalize PSBT，侧车 extract_tx()
	// 会丢弃 partial sig 得到无 witness 交易，广播报 "Witness program hash mismatch"。
	//
	// P2WSH 输入必须**自建** final witness，不能交给 psbt.MaybeFinalizeAll：上游 finalizer 对
	// P2WSH 只支持多签（finalizer.go 顶部注释 "p2sh (legacy) and p2wsh currently support only
	// multisig and no other custom script"），我们的充值脚本 `<push userID> OP_DROP
	// <push tssPub> OP_CHECKSIG` 走上去会 ErrUnsupportedScriptType。
	// 先自建 P2WSH 的（MaybeFinalize 对已 finalized 的输入直接返回成功），再把剩下的交给上游，
	// 这样"一笔 tx 里同时有 P2WSH 与 P2WPKH 输入"也能各自走对路径。
	for i := range p.Inputs {
		if len(p2wshScripts[i]) == 0 {
			continue
		}
		if err := finalizeP2WSHInput(&p.Inputs[i], p2wshScripts[i]); err != nil {
			return nil, fmt.Errorf("finalize p2wsh input %d: %w", i, err)
		}
	}
	if err := psbt.MaybeFinalizeAll(p); err != nil {
		return nil, fmt.Errorf("finalize psbt: %w", err)
	}
	var buf bytes.Buffer
	if err := p.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize psbt: %w", err)
	}
	return buf.Bytes(), nil
}

// psbtInputSighashType 只接受 SIGHASH_ALL（或未设置时的默认值，按 BIP174 缺省即 SIGHASH_ALL）。
// NONE/SINGLE/ANYONECANPAY 不承诺已校验的输入输出集合，持阈值签名的一方可在收齐签名后改写交易，
// 因此在这里（签名前）同样 fail closed，不依赖调用方先跑 Validate*Psbt。
func psbtInputSighashType(in *psbt.PInput, idx int) (txscript.SigHashType, error) {
	if in == nil {
		return 0, fmt.Errorf("input %d missing psbt input", idx)
	}
	switch in.SighashType {
	case 0, txscript.SigHashAll:
		return txscript.SigHashAll, nil
	default:
		return 0, fmt.Errorf("input %d has unsupported sighash type %#x (only SIGHASH_ALL is allowed)", idx, in.SighashType)
	}
}

// resolvePsbtInputScriptCode 求某个 PSBT 输入在 BIP143 下计算 sighash 所需的 **scriptCode**，
// 并返回"这个输入是不是原生 P2WSH"（非 nil 的第二个返回值即该输入的 witnessScript）。
//
//   - 原生 P2WSH（prevout = `OP_0 <sha256(witnessScript)>`）：scriptCode **就是 witnessScript**，
//     取自 PSBT_IN_WITNESS_SCRIPT。
//   - 其余（P2WPKH）：scriptCode = prevout.PkScript —— BIP143 对 P2WPKH 要求的正是 p2pkh 形态
//     脚本，btcd 的 CalcWitnessSigHash 内部会由 pubkey hash 重建，直接传 pkScript 即可。
//
// 传错 scriptCode 不是"轻微偏差"而是**签名必废**：同一条 witnessScript 与它的 output program
// （34 字节的 `00 20 || program`）会算出两个不同的 sighash，用后者签出的签名在链上必被
// OP_CHECKSIG 拒（可复现证明见 rgbx/types/p2wsh_deposit_spend_test.go）。
//
// 三条 fail-closed 校验都在签名之前做：
//   - P2WSH 输入必须带 witnessScript（缺了就没有正确的 scriptCode，签出来的只会是废签名）；
//   - **witnessScript 的 sha256 必须等于 prevout 的 program** —— 这条把"被签的消息"钉死在这笔
//     UTXO 上。没有它，一份构造过的 PSBT 就能让 TSS 组对任意脚本（乃至任意语义的 scriptCode）
//     出签名，等于把签名轮次变成通用签名预言机；
//   - 不得携带 redeemScript（原生 P2WSH 没有嵌套 P2SH 那一层，带了说明形态不是我们要签的）。
func resolvePsbtInputScriptCode(in *psbt.PInput, prevOut *wire.TxOut, idx int) (scriptCode, witnessScript []byte, err error) {
	if in == nil || prevOut == nil {
		return nil, nil, fmt.Errorf("input %d: prevout unavailable", idx)
	}
	if !txscript.IsPayToWitnessScriptHash(prevOut.PkScript) {
		return prevOut.PkScript, nil, nil
	}
	if len(in.WitnessScript) == 0 {
		return nil, nil, fmt.Errorf("input %d is p2wsh but the psbt carries no witness script: "+
			"BIP143 scriptCode must be the witnessScript itself, not the 34-byte output program %x",
			idx, prevOut.PkScript)
	}
	if len(in.RedeemScript) != 0 {
		return nil, nil, fmt.Errorf("input %d is native p2wsh but carries a redeem script", idx)
	}
	sum := sha256.Sum256(in.WitnessScript)
	if !bytes.Equal(sum[:], witnessProgramOf(prevOut.PkScript)) {
		return nil, nil, fmt.Errorf("input %d witness script does not hash to the prevout program "+
			"(refusing to sign an unbound scriptCode)", idx)
	}
	return in.WitnessScript, in.WitnessScript, nil
}

// witnessProgramOf 取 `OP_0 <push 32> <program>` 里的 program（调用方已用
// txscript.IsPayToWitnessScriptHash 确认过形态，这里只做边界防御）。
func witnessProgramOf(pkScript []byte) []byte {
	if len(pkScript) < 34 {
		return nil
	}
	return pkScript[2:]
}

// finalizeP2WSHInput 为**原生 P2WSH** 输入自建 final witness（partial sig → witness 栈）。
//
// witness 栈就是 [sig||sighashType, witnessScript] 两项：userID 在脚本里只被 push 后立即
// OP_DROP，是纯标签、不需要花费方提供（见 rgbx/types/p2wsh_deposit.go 与
// p2wsh_deposit_spend_test.go 的 CleanStack 断言）。
//
// 为什么不能交给 psbt.MaybeFinalizeAll：上游 finalizer 对 P2WSH 只认多签，非多签脚本会
// ErrUnsupportedScriptType；即便强行走通也会在栈顶塞一个 CHECKMULTISIG 的 dummy nil，
// 产出非标准的 [nil, sig, witnessScript]（语义上仍能过验证，但属于靠运气）。
//
// 只接受**恰好 1 个** partial sig：多签/多钥形态不在本方案里，宁可失败也不猜。
func finalizeP2WSHInput(in *psbt.PInput, witnessScript []byte) error {
	if in == nil {
		return fmt.Errorf("nil input")
	}
	if len(in.PartialSigs) != 1 {
		return fmt.Errorf("expected exactly 1 partial sig for the p2wsh script, got %d", len(in.PartialSigs))
	}
	var buf bytes.Buffer
	// psbt.WriteTxWitness 就是 PSBT final_script_witness 的线格式（varint 项数 + 逐项 varbytes），
	// 与上游 finalizer 写 final witness 用的是同一个函数。
	if err := psbt.WriteTxWitness(&buf, wire.TxWitness{in.PartialSigs[0].Signature, witnessScript}); err != nil {
		return fmt.Errorf("write witness: %w", err)
	}
	in.FinalScriptWitness = buf.Bytes()
	// 与上游 Finalize 的收尾一致：final witness 落定后清掉中间态（partial sig / sighash type），
	// 避免同一份 PSBT 里"已 finalize"与"待 finalize"两种状态并存被下游误读。
	// witnessScript 与 witness_utxo 在**内存结构**里保留（MaybeFinalizeAll 对已 finalized 的输入
	// 直接跳过，不会因为 witnessScript 在场而重跑）。
	//
	// 注意：**线格式里它们不会一起传出去** —— btcd 的 PSBT 序列化器只在输入未 finalize 时写
	// partial_sigs/sighash_type/redeem_script/witness_script（见 btcutil/psbt 的
	// `partial_input.go`），已 finalize 的输入只留 final_script_witness。所以任何**拿到已签
	// PSBT 后**还需要那段脚本的下游，只能从 final witness 的栈顶取（侧车的 `finalize_sweep`
	// 就是这么做的），别指望 `witness_script` 还在。
	in.PartialSigs = nil
	in.SighashType = 0
	return nil
}

// rgbDepositSigningGeneration resolves the active on-chain generation whose key material signs
// this RGB20 deposit. It follows the deposit's seal script so a consignment bound to an older
// generation's seal inside the rotation transition window is signed by that generation's key,
// not silently by the current one; unknown/retired seals and missing local key material fail
// closed with a clear error.
func (t *tssService) rgbDepositSigningGeneration(payload *rgb20.DepositSignPayload) (uint64, error) {
	if payload == nil || payload.Deposit == nil {
		return 0, fmt.Errorf("invalid rgb20-deposit payload: nil deposit")
	}
	if t == nil || t.client == nil {
		return 0, fmt.Errorf("tss client unavailable, cannot resolve rgb seal signing generation")
	}
	gen, _, err := t.client.rgbSealSignGeneration(payload.Deposit.GetDepositAddress(), payload.Deposit.GetSealScript())
	if err != nil {
		return 0, err
	}
	return gen, nil
}

// processSignRgb20Deposit 发起 rgb20-deposit TSS 签名轮次（BL-3/HR-6）：
// 下发 txType=rgb20-deposit 通知（payload=DepositSignPayload JSON），签名节点独立验证后签 C；
// 主节点本地也参与签名并返回阈值签名。
func (t *tssService) processSignRgb20Deposit(payload *rgb20.DepositSignPayload) ([]byte, error) {
	if payload == nil || payload.Deposit == nil {
		return nil, types.ErrInvalidParam
	}
	generation, err := t.rgbDepositSigningGeneration(payload)
	if err != nil {
		return nil, fmt.Errorf("resolve rgb seal signing generation: %w", err)
	}
	signers := t.waitForSufficientSignersForGeneration(generation)
	if len(signers) == 0 {
		return nil, fmt.Errorf("no tss signers available for rgb seal generation %d", generation)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal deposit payload: %w", err)
	}
	notify := &ltypes.TssSignNotify{
		TxType:  transactionTypeRgb20Deposit,
		Payload: payloadBytes,
		Signers: signers,
	}
	t.pubMsg(tssSignNotifyTopic, types.Encode(notify))
	log.Debug("processSignRgb20Deposit published", "receiveId", payload.ReceiveID,
		"sessionId", payload.SessionID, "signers", signers, "generation", generation)

	// 主节点本地签名（CGGMP 组内产生同一阈值签名）
	msg := computeRgb20DepositMsg(payload.Deposit)
	res := t.signMsgForGeneration(generation, msg, payload.SessionID, signers)
	if res.err != nil {
		return nil, res.err
	}
	return res.sig, nil
}

func (t *tssService) parseTxFromNotify(notify *ltypes.TssSignNotify) (*wire.MsgTx, []int64, error) {
	if notify == nil {
		return nil, nil, types.ErrInvalidParam
	}
	if len(notify.BtcTxData) == 0 {
		return nil, nil, fmt.Errorf("empty BtcTxData")
	}
	if len(notify.InputAmounts) == 0 {
		return nil, nil, fmt.Errorf("empty input amounts")
	}
	var tx wire.MsgTx
	if err := tx.DeserializeNoWitness(bytes.NewReader(notify.BtcTxData)); err != nil {
		return nil, nil, fmt.Errorf("deserialize tx failed: %w", err)
	}
	if len(tx.TxIn) != len(notify.InputAmounts) {
		return nil, nil, fmt.Errorf("input count mismatch: tx=%d inputAmounts=%d", len(tx.TxIn), len(notify.InputAmounts))
	}
	return &tx, notify.InputAmounts, nil
}

func (t *tssService) validateWithdrawTx(tx *wire.MsgTx, inputAmounts []int64, req *withdrawRequest) error {

	poolScript := t.pkScriptForGeneration(req.generation)
	if len(poolScript) == 0 {
		return fmt.Errorf("no main pool script for generation %d", req.generation)
	}
	btcAddr, err := btcutil.DecodeAddress(req.toAddress, &t.client.neutrinoCfg.ChainParams)
	if err != nil {
		log.Error("validateWithdrawTx decode address", "err", err, "address", req.toAddress,
			"withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash))
		return fmt.Errorf("decode address failed")
	}
	btcAddrScript, err := txscript.PayToAddrScript(btcAddr)
	if err != nil {
		log.Error("validateWithdrawTx pay to addr script", "address", req.toAddress,
			"withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash), "err", err)
		return fmt.Errorf("pay to addr script failed")
	}
	var withdrawAmount, changeAmount int64
	for _, output := range tx.TxOut {
		if len(output.PkScript) > 0 && output.PkScript[0] == txscript.OP_RETURN {
			continue
		}
		if len(poolScript) > 0 && bytes.Equal(output.PkScript, poolScript) {
			changeAmount += output.Value
			continue
		}
		if !bytes.Equal(output.PkScript, btcAddrScript) {
			log.Error("validateWithdrawTx unexpected output script", "address", req.toAddress,
				"expected", hex.EncodeToString(btcAddrScript), "actual", hex.EncodeToString(output.PkScript),
				"withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash))
			return fmt.Errorf("unexpected output script")
		}
		withdrawAmount += output.Value
	}

	var totalInput int64
	for _, amount := range inputAmounts {
		totalInput += amount
	}
	var totalOutput int64
	for _, out := range tx.TxOut {
		totalOutput += out.Value
	}
	fee := totalInput - totalOutput
	expectedFee := int64(estimateBtcFee(tx, req.feeRate))
	// 控制手续费在合理范围内
	if fee > 2*expectedFee || fee < 0 {
		log.Error("validateWithdrawSignNotify invalid fee", "fee", fee, "expected", expectedFee,
			"withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash))
		return fmt.Errorf("invalid fee")
	}
	// 验证提现的关键是总支出不能超过提现金额，允许的最大磨损不能超过最小找零金额
	if totalInput-changeAmount > int64(req.amount)+minChangeAmount {
		log.Error("validateWithdrawSignNotify withdraw overflowed",
			"actualWithdraw", withdrawAmount, "changeAmount", changeAmount,
			"totalInput", totalInput, "expectWithdraw", int64(req.amount),
			"withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash))
		return fmt.Errorf("withdraw overflowed")
	}
	if withdrawAmount > int64(req.amount) || withdrawAmount < minChangeAmount {
		log.Error("validateWithdrawSignNotify invalid withdraw amount", "actualWithdraw", withdrawAmount,
			"expectWithdraw", int64(req.amount), "withdrawTxHash", hex.EncodeToString(req.chain33WithdrawHash))
		return fmt.Errorf("invalid withdraw amount")
	}
	return nil
}

// isWithdrawBumpNotify 签名通知是否声明为一次"加价替换"。任一加价字段出现即按替换处理：
// 字段不全时 validateWithdrawReplacement 直接拒绝（fail-closed），不会退回普通提现校验。
func isWithdrawBumpNotify(notify *ltypes.TssSignNotify) bool {
	if notify == nil {
		return false
	}
	return len(notify.PrevBtcTxData) > 0 || len(notify.PrevInputAmounts) > 0 || len(notify.BumpRequestTxHash) > 0
}

// validateWithdrawReplacement 是签名节点对加价替换交易的独立校验，返回实际生效费率。
//
// 签名节点不掌握协调者的本地状态，因此只用两类**可独立验证**的事实：
//   - 链上：该 burn 的加价请求（按通知里的 requestTxHash 从链上查，不信任通知声称的费率）；
//   - 交易本身：输入金额由通知给出，但输入/输出结构与费率都由签名节点自己重算。
//
// 规则：
//  1. 必须是同一笔未确认提现、OP_RETURN 承诺仍是原 burn；
//  2. 预期费率（即构造用户输出所用的费率）必须等于 min(链上请求费率, dust 上限)，且严格高于
//     原始提现费率。dust 上限由交易自身大小反解，因此请求费率被协调者封顶时，签名节点算出的
//     期望值同样是被封顶后的值 —— 不是无脑信任请求费率。实际手续费允许比预期多出不足 dust 的
//     找零零头（构造器把 <= dust 的找零并入手续费），用户输出必须精确等于"pending 金额 -
//     baseSize*预期费率"；
//  3. 新交易必须与上一版已签交易至少共享一个输入（互斥，保证同一 burn 最多一笔能上链）；
//  4. 新交易的绝对手续费必须严格高于上一版。
func (t *tssService) validateWithdrawReplacement(tx *wire.MsgTx, inputAmounts []int64,
	req *withdrawRequest, pending *rtypes.PendingTx, notify *ltypes.TssSignNotify) (btcutil.Amount, error) {

	if req == nil || pending == nil || notify == nil {
		return 0, fmt.Errorf("invalid replacement context")
	}
	if len(notify.PrevBtcTxData) == 0 || len(notify.BumpRequestTxHash) == 0 ||
		len(notify.PrevInputAmounts) == 0 {
		return 0, fmt.Errorf("replacement notify is missing prev tx, prev input amounts or bump request hash")
	}
	if len(inputAmounts) != len(tx.TxIn) {
		return 0, fmt.Errorf("input count mismatch: tx=%d amounts=%d", len(tx.TxIn), len(inputAmounts))
	}
	for idx, txIn := range tx.TxIn {
		if txIn.Sequence != withdrawInputSequence {
			return 0, fmt.Errorf("replacement input %d does not signal opt-in RBF (sequence %d)",
				idx, txIn.Sequence)
		}
	}

	// 1. OP_RETURN 承诺必须仍是原 burn。
	commitmentOK := false
	for _, out := range tx.TxOut {
		if commitment, ok := parseWithdrawCommitment(out.PkScript); ok &&
			bytes.Equal(commitment, req.chain33WithdrawHash) {
			commitmentOK = true
			break
		}
	}
	if !commitmentOK {
		return 0, fmt.Errorf("replacement lacks the burn commitment for %s",
			hex.EncodeToString(req.chain33WithdrawHash))
	}

	var fee int64
	for _, amount := range inputAmounts {
		fee += amount
	}
	for _, out := range tx.TxOut {
		fee -= out.Value
	}
	poolScript := t.pkScriptForGeneration(req.generation)
	if len(poolScript) == 0 {
		return 0, fmt.Errorf("no main pool script for generation %d", req.generation)
	}
	baseSize, err := withdrawFeeBaseSize(tx, poolScript)
	if err != nil {
		return 0, err
	}
	if fee <= 0 {
		return 0, fmt.Errorf("replacement has a non-positive fee %d", fee)
	}

	item, err := t.client.findBumpWithdrawFeeRequest(req.chain33WithdrawHash,
		pending.GetTxBlockHeight(), notify.BumpRequestTxHash)
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(item.GetWithdrawalTxHash(), req.chain33WithdrawHash) {
		return 0, fmt.Errorf("bump request %s does not belong to burn %s",
			hex.EncodeToString(item.GetTxHash()), hex.EncodeToString(req.chain33WithdrawHash))
	}
	if item.GetFeeRate() <= pending.GetFeeRate() {
		return 0, fmt.Errorf("bump request fee rate %d is not above the original withdraw fee rate %d",
			item.GetFeeRate(), pending.GetFeeRate())
	}
	// 2. 链上请求是上限；实际可用费率还要受 dust 约束（与协调者同一口径）。
	maxFeasible := maxWithdrawFeeRate(pending.GetAmount(), baseSize)
	if maxFeasible <= 0 {
		return 0, fmt.Errorf("withdraw amount %d cannot pay any replacement fee while keeping the output above dust",
			pending.GetAmount())
	}
	expected := btcutil.Amount(item.GetFeeRate())
	if expected > btcutil.Amount(maxFeasible) {
		expected = btcutil.Amount(maxFeasible)
	}
	// 构造器按 expected 计算用户输出 = pending 金额 - baseSize*expected；若找零 <= dust 未单独成
	// 输出，那部分零头会被并入手续费。因此实际手续费落在 [baseSize*expected,
	// baseSize*expected + dust] 内。用户输出仍必须精确等于 baseSize*expected 对应的金额。
	intendedFee := int64(baseSize) * int64(expected)
	if fee < intendedFee || fee > intendedFee+minChangeAmount {
		return 0, fmt.Errorf("replacement fee %d is outside the range implied by the on-chain request "+
			"after the dust cap (requested %d, maxFeasible %d, expected %d, baseSize %d)",
			fee, item.GetFeeRate(), maxFeasible, expected, baseSize)
	}
	if expected <= btcutil.Amount(pending.GetFeeRate()) {
		return 0, fmt.Errorf("replacement fee rate %d is not above the original withdraw fee rate %d",
			expected, pending.GetFeeRate())
	}

	// 用户输出必须精确等于"原 pending 金额 - 预期手续费"：只校验上限会让协调者把差额挪进
	// 找零（桥自己的输出），用户实际到手变少而费率看起来仍然正确。
	destAddr, err := btcutil.DecodeAddress(req.toAddress, &t.client.neutrinoCfg.ChainParams)
	if err != nil {
		return 0, fmt.Errorf("decode replacement target address: %w", err)
	}
	destScript, err := txscript.PayToAddrScript(destAddr)
	if err != nil {
		return 0, fmt.Errorf("build replacement target script: %w", err)
	}
	var destAmount int64
	for _, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, destScript) {
			destAmount += out.Value
		}
	}
	if destAmount != pending.GetAmount()-intendedFee {
		return 0, fmt.Errorf("replacement pays the target %d, want %d (pending amount %d minus fee %d)",
			destAmount, pending.GetAmount()-intendedFee, pending.GetAmount(), intendedFee)
	}

	// 3/4. 与上一版共享输入，且绝对手续费更高。
	var prevTx wire.MsgTx
	if err = prevTx.Deserialize(bytes.NewReader(notify.PrevBtcTxData)); err != nil {
		return 0, fmt.Errorf("decode previous signed withdraw tx: %w", err)
	}
	if len(prevTx.TxIn) != len(notify.PrevInputAmounts) {
		return 0, fmt.Errorf("previous input amount count mismatch: tx=%d amounts=%d",
			len(prevTx.TxIn), len(notify.PrevInputAmounts))
	}
	newInputs := make(map[wire.OutPoint]int64, len(tx.TxIn))
	for idx, txIn := range tx.TxIn {
		newInputs[txIn.PreviousOutPoint] = inputAmounts[idx]
	}
	shared := false
	for idx, txIn := range prevTx.TxIn {
		newAmount, ok := newInputs[txIn.PreviousOutPoint]
		if !ok {
			continue
		}
		if newAmount != notify.PrevInputAmounts[idx] {
			return 0, fmt.Errorf("shared input %s amount mismatch: replacement=%d previous=%d",
				txIn.PreviousOutPoint.String(), newAmount, notify.PrevInputAmounts[idx])
		}
		shared = true
	}
	if !shared {
		return 0, fmt.Errorf("replacement shares no input with the previous signed transaction")
	}
	var prevFee int64
	for _, amount := range notify.PrevInputAmounts {
		prevFee += amount
	}
	for _, out := range prevTx.TxOut {
		prevFee -= out.Value
	}
	if prevFee <= 0 {
		return 0, fmt.Errorf("previous signed transaction has a non-positive fee %d", prevFee)
	}
	if fee <= prevFee {
		return 0, fmt.Errorf("replacement absolute fee %d is not above the previous fee %d", fee, prevFee)
	}
	return expected, nil
}

func (t *tssService) checkNonOfficialWithdrawSign(chain33WithdrawHash []byte) (*rtypes.PendingTx, error) {

	txHash := hex.EncodeToString(chain33WithdrawHash)
	pendingTx, err := t.client.getRgbxPendingTxByHash(chain33WithdrawHash)
	if err != nil {
		log.Error("checkNonOfficialWithdrawSign getRgbxPendingTxByHash", "txHash", txHash, "err", err)
		return nil, err
	}
	if pendingTx.GetConfirmed() {
		return nil, fmt.Errorf("withdraw already confirmed")
	}
	return pendingTx, nil
}

func (t *tssService) checkStickyInput(chain33WithdrawHash []byte, tx *wire.MsgTx) error {
	if len(tx.TxIn) == 0 {
		return fmt.Errorf("withdraw tx has no inputs")
	}
	stickyOutPoint := tx.TxIn[len(tx.TxIn)-1].PreviousOutPoint.String()
	// 验证绑定的哈希是否一致
	expectedHash := t.client.getExpectedWithdrawHash(stickyOutPoint)
	if len(expectedHash) > 0 && !bytes.Equal(expectedHash, chain33WithdrawHash) {
		log.Error("checkStickyInput sticky input mismatch", "expected", hex.EncodeToString(expectedHash),
			"actual", hex.EncodeToString(chain33WithdrawHash), "stickyOutPoint", stickyOutPoint)
		return fmt.Errorf("invalid sticky input")
	}

	// 如果本地已记录过成功签名的绑定utxo，后续请求必须一致
	expectUTXO := t.client.getWithdrawStickyUTXO(chain33WithdrawHash)
	if expectUTXO != nil && expectUTXO.OutPoint.String() != stickyOutPoint {
		log.Error("checkStickyInput sticky input changed", "expected", expectUTXO.OutPoint.String(),
			"actual", stickyOutPoint, "chain33WithdrawHash", hex.EncodeToString(chain33WithdrawHash))
		return fmt.Errorf("invalid sticky input")
	}
	return nil
}

// handleSignNotify handles incoming TSS sign notifications
// All nodes (including main node) receive this and participate in signing
func (t *tssService) handleSignNotify(data *types.TopicData) {

	defer func() {
		if r := recover(); r != nil {
			log.Error("handleSignNotify panic", "err", r)
		}
	}()
	if !t.dkgCompleted.Load() {
		log.Error("handleSignNotify", "err", "DKG not completed")
		return
	}

	notify := &ltypes.TssSignNotify{}
	err := types.Decode(data.GetData(), notify)
	if err != nil {
		log.Error("handleSignNotify Decode", "err", err)
		return
	}

	// 拒签回执是广播事实（不属于任何签名轮次的"参与"），必须在下面的 isSigner 门槛之前处理：
	// 回执的 Signers 为空，过不了 isSigner 检查。
	if notify.TxType == transactionTypeRgb20WithdrawReject {
		reject := &rgb20.WithdrawSignReject{}
		if err := json.Unmarshal(notify.Payload, reject); err != nil {
			log.Error("handleSignNotify decode sign reject", "err", err)
			return
		}
		t.recordSignRejection(reject, data.GetFrom())
		return
	}

	// 名单本身要先合规：CGGMP 要求恰好 threshold 个签名者、且 Birkhoff rank 升序后 rank_i <= i。
	// 不合规的名单（数量不对 / 缺 rank0 / 混入非本轮参与者）组签名必然失败，与其等超时，
	// 不如在这里用**本节点自己的判据**直接拒（名单是协调者给的，不能因为"它这么说"就照单全收）。
	if err := t.validateSignersAnyGeneration(notify.Signers); err != nil {
		log.Error("handleSignNotify invalid signer combination", "err", err,
			"signers", notify.Signers, "type", notify.TxType)
		return
	}

	isSigner := false
	for _, signer := range notify.Signers {
		if signer == t.selfPeerId {
			isSigner = true
			break
		}
	}
	if !isSigner {
		log.Debug("handleSignNotify not signer", "signers", notify.Signers, "selfPeerId", t.selfPeerId, "type", notify.TxType)
		return
	}

	// RGB20 分支：rgb20-deposit 签名轮次 / RGB20 提现 PSBT 签名 / 无上下文的测试签名。
	// 分派只看 TxType：生产提现必须走 transactionTypeRgb20Withdraw 并携带完整上下文。
	switch notify.TxType {
	case transactionTypeRgb20Deposit:
		if err := t.handleRgb20DepositSign(notify); err != nil {
			log.Error("handleSignNotify handleRgb20DepositSign", "err", err)
		}
		return
	case transactionTypeRgb20Withdraw:
		if err := t.handleRgb20WithdrawSign(notify); err != nil {
			log.Error("handleSignNotify handleRgb20WithdrawSign", "err", err)
			// 确定性拒签回传协调者（否则只表现为组签名超时 ⇒ 协调者每秒重试刷屏）。
			t.publishSignRejection(notify.Payload, err)
		}
		return
	case transactionTypeTestSign:
		if err := t.handleTestSignNotify(notify); err != nil {
			log.Error("handleSignNotify handleTestSignNotify", "err", err)
		}
		return
	case transactionTypeBtcSweep:
		if err := t.handleBtcSweepSign(notify); err != nil {
			log.Error("handleSignNotify handleBtcSweepSign", "err", err)
		}
		return
	case transactionTypeRgb20Consolidate:
		if err := t.handleRgb20ConsolidateSign(notify); err != nil {
			log.Error("handleSignNotify handleRgb20ConsolidateSign", "err", err)
		}
		return
	case transactionTypeRgbxUnlock:
		if err := t.handleUnlockSign(notify); err != nil {
			log.Error("handleSignNotify handleUnlockSign", "err", err)
		}
		return
	case transactionTypeRgbxWithdrawConfirm:
		if err := t.handleWithdrawConfirmSign(notify); err != nil {
			log.Error("handleSignNotify handleWithdrawConfirmSign", "err", err)
		}
		return
	case transactionTypeWithdraw:
		t.handleWithdrawSignNotify(notify)
		return
	default:
		// Fail closed: unknown or unsupported TxType must never reach parsing/signing.
		// In particular transactionTypeDeposit is not a signing request type.
		log.Error("handleSignNotify unsupported tx type, refusing to sign", "type", notify.TxType,
			"payload", hex.EncodeToString(notify.Payload))
		return
	}
}

// handleWithdrawSignNotify validates and signs a legacy native BTC withdrawal (including bump/replacement).
// Only called for transactionTypeWithdraw.
func (t *tssService) handleWithdrawSignNotify(notify *ltypes.TssSignNotify) {
	tx, inputAmounts, err := t.parseTxFromNotify(notify)
	if err != nil {
		log.Error("handleSignNotify parseTxFromNotify", "type", notify.TxType, "err", err)
		return
	}

	chain33WithdrawHash := notify.Payload
	if err = t.checkStickyInput(chain33WithdrawHash, tx); err != nil {
		log.Error("handleSignNotify checkStickyInput", "err", err,
			"withDrawHash", hex.EncodeToString(chain33WithdrawHash), "btcHash", tx.TxHash().String())
		return
	}
	pendingTx, err := t.checkNonOfficialWithdrawSign(chain33WithdrawHash)
	if err != nil {
		log.Error("handleSignNotify checkNonOfficialWithdrawSign", "type", notify.TxType,
			"withDrawHash", hex.EncodeToString(chain33WithdrawHash), "btcHash", tx.TxHash().String(), "err", err)
		return
	}
	req := pending2WithdrawRequest(pendingTx)
	withdrawGeneration := req.generation
	if isWithdrawBumpNotify(notify) {
		// 加价替换：先在链上加价请求/上一版交易的约束下核对交易本身的费率，
		// 再用同一套提现校验（目标地址、金额、dust、费用区间）复核一遍。
		effective, verr := t.validateWithdrawReplacement(tx, inputAmounts, req, pendingTx, notify)
		if verr != nil {
			log.Error("handleSignNotify validateWithdrawReplacement", "err", verr,
				"withdrawHash", hex.EncodeToString(chain33WithdrawHash), "btcTxid", tx.TxHash().String())
			return
		}
		// validateWithdrawTx 用 req.feeRate 做手续费区间校验；替换的合法费率来自链上请求
		// （经 dust 封顶），不是原始提现费率。
		req.feeRate = effective
	}
	err = t.validateWithdrawTx(tx, inputAmounts, req)
	if err != nil {
		log.Error("handleSignNotify validateWithdrawTx", "err", err,
			"withdrawHash", hex.EncodeToString(chain33WithdrawHash), "btcTxid", tx.TxHash().String())
		return
	}

	if err = validateSignSessionNonce(notify.SessionNonce); err != nil {
		log.Error("handleSignNotify", "type", notify.TxType, "err", err)
		return
	}
	// Every participating signer persists "I signed a payment for this burn" immediately after
	// its signing round succeeds and before the handler reports success. The record is what
	// makes this node refuse a later Unlock for the same burn (threshold-intersection safety).
	err = t.signAndRecordOnParticipant(notify.Payload, func() error {
		return t.signBtcTxForGeneration(tx, inputAmounts, notify.Signers, notify.SessionNonce, withdrawGeneration)
	})
	if err != nil {
		log.Error("handleSignNotify signBtcTx", "type", notify.TxType, "err", err)
		return
	}
	stickyUTXO := &UTXO{
		OutPoint: tx.TxIn[len(tx.TxIn)-1].PreviousOutPoint,
	}
	if err = t.client.setWithdrawStickyUTXO(notify.Payload, stickyUTXO); err != nil {
		log.Error("handleSignNotify setWithdrawStickyUTXO", "err", err,
			"withdrawHash", hex.EncodeToString(notify.Payload), "btcHash", tx.TxHash().String())
	}
	log.Debug("handleSignNotify success", "txType", notify.TxType,
		"payload", hex.EncodeToString(notify.Payload), "btcHash", tx.TxHash().String())
}

// handleRgb20DepositSign 签名节点处理 rgb20-deposit 轮次：
// 独立验证（本地 receive 去重 + 地址绑定 + 金额 + 侧车 ValidateConsignment + 同步高度门槛），
// 通过后签 C。
func (t *tssService) handleRgb20DepositSign(notify *ltypes.TssSignNotify) error {
	if t.client.rgb20 == nil {
		return fmt.Errorf("rgb20 adapter not configured")
	}
	payload := &rgb20.DepositSignPayload{}
	if err := json.Unmarshal(notify.Payload, payload); err != nil {
		return fmt.Errorf("decode rgb20-deposit payload: %w", err)
	}
	if payload.Deposit == nil {
		return fmt.Errorf("invalid rgb20-deposit payload: nil deposit")
	}
	// 签名节点独立验证（BL-3）
	if err := t.client.rgb20.ValidateDepositConsignment(payload); err != nil {
		return fmt.Errorf("validate rgb20 deposit: %w", err)
	}
	// 按充值绑定的 seal 所属代选密钥材料签名；老代 seal 在过渡窗口内用老代材料签。
	generation, err := t.rgbDepositSigningGeneration(payload)
	if err != nil {
		return fmt.Errorf("resolve rgb seal signing generation: %w", err)
	}
	msg := computeRgb20DepositMsg(payload.Deposit)
	res := t.signMsgForGeneration(generation, msg, payload.SessionID, notify.Signers)
	if res.err != nil {
		return res.err
	}
	log.Debug("handleRgb20DepositSign signed", "receiveId", payload.ReceiveID,
		"sessionId", payload.SessionID, "generation", generation)
	return nil
}

// handleRgb20WithdrawSign 签名节点处理 RGB20 提现 PSBT：
//  1. 解出协调者下发的提现上下文（**声称值**）；
//  2. 按 chain33 提现哈希取链上 pending（**真值**）并逐项比对声称值（payload 是协调者给的，
//     不能只信它）；
//  3. ValidateWithdrawPsbt 独立交叉核对（BL-4/HR-3：金额覆盖 S1、费用区间、dust cap、同步
//     高度、closed-seal 非 pending-mint），并在**同一份已验证事实**上做 sticky seal 核对（E9-B）；
//  4. 全部通过才参与 GG18 签名；sticky 记录只在签名成功之后写（一次失败签名不得锁死合法重试）。
//
// 注意这里**没有**"Payload 为空就跳过校验"的旁路：无上下文的签名走 transactionTypeTestSign
// 那条独立路径，且必须由本地配置显式开启。
func (t *tssService) handleRgb20WithdrawSign(notify *ltypes.TssSignNotify) error {
	payload, psbtBytes, consignment, err := parseRgb20WithdrawNotify(notify)
	if err != nil {
		return err
	}
	if t.client.rgb20 == nil {
		return fmt.Errorf("rgb20 adapter not configured")
	}
	pendingTx, err := t.checkNonOfficialWithdrawSign(payload.Chain33TxHash)
	if err != nil {
		return err
	}
	// The coordinator's signer set must be valid for the generation that locked the withdrawal.
	if err := t.validateSignersForGeneration(notify.Signers, pendingTx.GetGeneration()); err != nil {
		return fmt.Errorf("withdraw sign refused: %w", err)
	}
	spentSeals, err := t.validateRgb20WithdrawSign(payload, psbtBytes, consignment, pendingTx)
	if err != nil {
		return err
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	btcTxid, consignmentHash, err := rgb20WithdrawPayoutMaterial(psbtBytes, consignment)
	if err != nil {
		return err
	}
	// Every participating signer persists the signed-payment fact and the payout material it
	// validated (btc txid + consignment hash) after its PSBT signing round succeeds and before
	// reporting success; a failed write fails the handler (the signed PSBT is not released).
	// This is what lets the node refuse a later Unlock for the same burn, and it binds any later
	// confirm threshold signature to the payout this node actually validated and signed.
	if err := t.signAndRecordPayoutOnParticipant(payload.Chain33TxHash, btcTxid, consignmentHash, notify.Signers, func() error {
		_, err := t.signPsbtInternal(psbtBytes, notify.Signers, notify.SessionNonce)
		return err
	}); err != nil {
		return fmt.Errorf("sign rgb20 withdrawal psbt: %w", err)
	}
	// sticky 记录只在签名成功之后写（镜像 BTC 侧 handleSignNotify → setWithdrawStickyUTXO）：
	// 签名前写会把一次失败签名变成对该笔提现的永久拒绝。
	if err := t.client.rgb20.SetStickySeal(payload.Chain33TxHash, spentSeals); err != nil {
		log.Error("handleRgb20WithdrawSign SetStickySeal", "err", err,
			"chain33Hash", hex.EncodeToString(payload.Chain33TxHash))
	}
	log.Debug("handleRgb20WithdrawSign signed psbt", "chain33Hash", hex.EncodeToString(payload.Chain33TxHash))
	return nil
}

// parseRgb20WithdrawNotify 解出提现签名通知里的提现上下文与材料，并强制三样东西都在：
// 上下文（payload）、PSBT、consignment。缺任何一项都拒签——没有上下文就没有可核对的东西，
// 签名节点不可能"只签名不核对"（那正是 E11 的漏洞形态）。
func parseRgb20WithdrawNotify(notify *ltypes.TssSignNotify) (*rgb20.WithdrawSignPayload, []byte, []byte, error) {
	if notify == nil || len(notify.Psbt) == 0 {
		return nil, nil, nil, fmt.Errorf("rgb20 withdraw sign notify without psbt")
	}
	if len(notify.Payload) == 0 {
		return nil, nil, nil, fmt.Errorf("rgb20 withdraw sign notify without payload")
	}
	if len(notify.Consignment) == 0 {
		return nil, nil, nil, fmt.Errorf("rgb20 withdraw sign notify without consignment")
	}
	payload := &rgb20.WithdrawSignPayload{}
	if err := json.Unmarshal(notify.Payload, payload); err != nil {
		return nil, nil, nil, fmt.Errorf("decode rgb20-withdraw payload: %w", err)
	}
	if len(payload.Chain33TxHash) == 0 {
		return nil, nil, nil, fmt.Errorf("invalid rgb20-withdraw payload: empty chain33 withdraw hash")
	}
	return payload, notify.Psbt, notify.Consignment, nil
}

// validateRgb20WithdrawSign 是签名节点对一笔提现签名请求的**全部判定**（不签名、不发布、不落盘）：
//
//	payload（协调者声称值） vs pendingTx（链上真值）→ ValidateWithdrawPsbt（BL-4/HR-3 交叉核对
//	+ S1 金额覆盖 + 费用区间 + dust cap + 同步高度 + closed-seal 非 pending-mint）
//	→ 同一份已验证事实上的 sticky seal 核对（E9-B）
//
// 返回本笔实际花掉且被 consignment 关闭的 RGB seal 集合（签名成功后由调用方落盘）。
// 任一环节失败都返回错误 ⇒ 拒签。
func (t *tssService) validateRgb20WithdrawSign(payload *rgb20.WithdrawSignPayload, psbtBytes, consignment []byte,
	pendingTx *rtypes.PendingTx) ([]string, error) {
	// 签名节点用自己的链上治理视图取费率上限；不采信协调者的任何声称值。
	maxFeeRate := int64(0)
	if t.client != nil {
		maxFeeRate = int64(t.client.withdrawMaxFeeRateSatPerVbyteForSymbol(pendingTx.GetAssetSymbol()))
	}
	// 信任边界：payload 只是协调者的声称值，必须与链上 pending（真值）逐项一致才继续。
	if err := checkWithdrawClaims(payload, pendingTx, maxFeeRate); err != nil {
		return nil, err
	}
	// 提现手续费的应发金额：与协调者同一口径，但用**本节点自己**的链上治理配置算
	// （rgbx 治理的 rgb20WithdrawFee，按 symbol；见 Adapter.ExpectedWithdrawPayout），不采信
	// 协调者下发的任何"应发多少"声称 —— 否则等于让签名节点替桥垫那笔手续费背书（签名节点要
	// 独立判定"这笔放款有没有少收用户的手续费"）。手续费为 0 时返回 pending 本身，精确比对照常
	// 生效；只有本节点没有 rgb20 适配器时字段才留 0（ValidateWithdrawPsbt 跳过该项比对）。
	var expectedPayout int64
	if t.client.rgb20 != nil {
		payout, _, err := t.client.rgb20.ExpectedWithdrawPayout(pendingTx.GetAssetSymbol(), pendingTx.GetAmount())
		if err != nil {
			// 链上 pending 连配置的手续费都不够（或手续费查询失败）：这笔提现按配置就不该放款，拒签。
			return nil, fmt.Errorf("withdraw fee check: %w", err)
		}
		expectedPayout = payout
	}
	// A1：把链上 pending 的 TargetAddress（用户 invoice）解析成收款脚本 / 合约 id / 金额；
	// 签名节点独立解析（不采信协调者下发的脚本），作为本次交付必须匹配的目标。
	expectedAssetID := t.client.rgb20.AssetIDForSymbol(pendingTx.GetAssetSymbol())
	if expectedAssetID == "" {
		return nil, fmt.Errorf("withdraw asset %s contract id not configured on this signer", pendingTx.GetAssetSymbol())
	}
	invoiceBinding, err := t.client.rgb20.ResolveWithdrawInvoice(pendingTx.GetTargetAddress(), expectedAssetID)
	if err != nil {
		return nil, fmt.Errorf("resolve withdraw invoice: %w", err)
	}
	var spentSeals []string
	valReq := &rgb20.ValidateWithdrawRequest{
		Psbt:        psbtBytes,
		Consignment: consignment,
		// 金额/费率/高度门槛一律取链上 pending（真值），不取 payload 的声称值。
		ExpectedAmount:             pendingTx.GetAmount(),
		ExpectedPayout:             expectedPayout,
		ExpectedRecipientSeal:      invoiceBinding.RecipientSealScript,
		ExpectedAssetID:            expectedAssetID,
		ExpectedInvoiceAmount:      invoiceBinding.Amount,
		MinSyncedHeight:            uint64(pendingTx.GetTxBlockHeight()),
		ExpectedWithdrawCommitment: pendingTx.GetTxHash(),
		// 费率来自协调者声称值（payload），但已在 checkWithdrawClaims 里核对落在 [1, 治理上限]；
		// 链上 pending 的 feeRate 恒为 0（RGB20 不接受用户费率），不能再用它做核对。
		FeeRate:    payload.FeeRate,
		MaxFeeRate: maxFeeRate,
		// sticky seal 核对（E9-B）：一笔 chain33 burn 只能绑定一组 RGB seal。核对失败
		// （含"算不出绑定的 seal"）会作为本次校验的错误上抛 ⇒ 拒签 + 回执。
		CheckSpentSeals: func(seals []string) error {
			spentSeals = seals
			return t.client.rgb20.CheckStickySeal(payload.Chain33TxHash, seals)
		},
	}
	if err := t.client.rgb20.ValidateWithdrawPsbt(valReq); err != nil {
		return nil, fmt.Errorf("validate rgb20 withdrawal: %w", err)
	}
	return spentSeals, nil
}

// checkWithdrawClaims 核对协调者声称的提现上下文与链上 pending（真值）是否一致。
// 任何一项不一致都拒签：签名节点签的是"链上这笔提现"，而它只能通过自己的链上视图确认这一点。
// 费率一项是例外：链上 pending 只记录"未设置用户费率"（必须为 0），实际使用的是桥选费率，
// 只需落在 [1, maxFeeRate]（maxFeeRate 由调用方从本节点链上治理配置读取）。
func checkWithdrawClaims(payload *rgb20.WithdrawSignPayload, pendingTx *rtypes.PendingTx,
	maxFeeRate int64) error {

	if payload.Amount != pendingTx.GetAmount() {
		return fmt.Errorf("withdraw amount mismatch: claim=%d chain=%d", payload.Amount, pendingTx.GetAmount())
	}
	// RGB20 提现不接受用户费率：链上 pending 的 feeRate 必须为 0，协调者声称的是桥选值，
	// 只需落在 [1, 治理上限]。不要求与签名节点自己的估算相等（estimatesmartfee 是本地读数，
	// 各节点可能不同），只要求它落在双方共用的治理区间内。
	if pendingTx.GetFeeRate() != 0 {
		return fmt.Errorf("rgb20 withdraw carries a non-zero chain fee rate: chain=%d", pendingTx.GetFeeRate())
	}
	if payload.FeeRate < 1 || (maxFeeRate > 0 && payload.FeeRate > maxFeeRate) {
		return fmt.Errorf("withdraw fee rate out of range: claim=%d cap=%d", payload.FeeRate, maxFeeRate)
	}
	if payload.TxBlockHeight != pendingTx.GetTxBlockHeight() {
		return fmt.Errorf("withdraw block height mismatch: claim=%d chain=%d",
			payload.TxBlockHeight, pendingTx.GetTxBlockHeight())
	}
	if payload.RecipientInvoice != pendingTx.GetTargetAddress() {
		return fmt.Errorf("withdraw recipient invoice mismatch: claim=%q chain=%q",
			payload.RecipientInvoice, pendingTx.GetTargetAddress())
	}
	return nil
}

// handleTestSignNotify 仅 E2E 的 sign-psbt 测试端点使用：不带提现上下文 ⇒ 不做任何提现核对，
// 只参与 CGGMP 组签名。必须由本地配置 rgb20.testSignPsbt 显式开启（默认关闭），否则拒签。
func (t *tssService) handleTestSignNotify(notify *ltypes.TssSignNotify) error {
	if !t.testSignEnabled() {
		return fmt.Errorf("test sign notify refused: rgb20.testSignPsbt is not enabled on this node")
	}
	if len(notify.Psbt) == 0 {
		return fmt.Errorf("test sign notify without psbt")
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	log.Warn("handleTestSignNotify signing psbt WITHOUT any withdrawal validation (test-only)",
		"psbtLen", len(notify.Psbt))
	if _, err := t.signPsbtInternal(notify.Psbt, notify.Signers, notify.SessionNonce); err != nil {
		return err
	}
	return nil
}

// subTopic subscribes to a P2P topic
func (t *tssService) subTopic(topic string) {
	data := &types.SubTopic{Topic: topic, Module: moduleName}

	for {
		err := t.sendP2PMsg(types.EventSubTopic, data)
		if err == nil {
			log.Info("subTopic success", "topic", topic)
			break
		}
		log.Debug("subTopic", "topic", topic, "err", err)
		time.Sleep(time.Second)
	}
}

// pubMsg publishes a message to a P2P topic
func (t *tssService) pubMsg(topic string, msg []byte) {
	data := &types.PublishTopicMsg{Topic: topic, Msg: msg}
	tryCount := 0

	for {
		tryCount++
		err := t.sendP2PMsg(types.EventPubTopicMsg, data)
		if err == nil || tryCount >= 3 {
			break
		}
		log.Error("pubMsg", "topic", topic, "tryCount", tryCount, "err", err)
		time.Sleep(time.Second)
	}
}

func (t *tssService) sendP2PMsg(ty int64, data interface{}) error {
	msg := t.client.qclient.NewMessage("p2p", ty, data)
	err := t.client.qclient.Send(msg, true)
	if err != nil {
		return err
	}

	resp, err := t.client.qclient.WaitTimeout(msg, time.Second*5)
	if err != nil {
		return err
	}

	reply, ok := resp.GetData().(*types.Reply)
	if !ok {
		return types.ErrTypeAsset
	}

	if !reply.GetIsOk() {
		return types.ErrInvalidParam
	}

	return nil
}

// handleSubMsg handles subscribed messages from P2P network
func (t *tssService) handleSubMsg() {
	for {
		select {
		case <-t.client.ctx.Done():
			return

		case data := <-t.subChan:
			if data.Topic == tssSignNotifyTopic {
				t.handleSignNotify(data)
			}
		}
	}
}

// isDKGCompleted checks if DKG is completed using atomic operation
func (t *tssService) isDKGCompleted() bool {
	return t.dkgCompleted.Load()
}
