// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package neutrino integrate btc light client neutrino
package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/33cn/chain33/client"
	"github.com/33cn/chain33/queue"
	"github.com/33cn/chain33/rpc/grpcclient"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	"github.com/lightninglabs/neutrino/headerfs"

	"github.com/33cn/chain33/common/log/log15"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcwallet/walletdb"
	_ "github.com/btcsuite/btcwallet/walletdb/bdb"
	"github.com/lightninglabs/neutrino"
)

var log = log15.New("module", "lightclient.neutrino")

var _ lightclient.Lighter = &neutrinoClient{}

func init() {

	lightclient.Register("neutrino", newClient)
}

func newClient() lightclient.Lighter {
	return &neutrinoClient{}
}

type neutrinoClient struct {
	ctx           context.Context
	qclient       queue.Client
	chain33Api    client.QueueProtocolAPI
	mainChainGrpc types.Chain33Client
	cfg           config
	// chainTitle 本链 Title（取自 Chain33Config）：充值请求的签名消息包含它，桥出票前验签用。
	chainTitle      string
	commitAddr      string
	commitSigner    *commitSigner
	neutrinoCfg     neutrino.Config
	tss             *tssService
	neutrinoCS      *neutrino.ChainService
	bw              *btcWallet
	rgbx            *rgbx
	rgb20           *rgb20.Adapter
	bestBlock       *headerfs.BlockStamp
	lock            sync.RWMutex
	chain33FeeRate  int64
	withdrawReqChan chan *rtypes.PendingTx
	// bridgeConfig 链上桥配置（rgbx 治理）的带缓存读取器。nil 表示未初始化，取值函数
	// 一律回退到内置默认值（见 bridgeconfig.go）。
	bridgeConfig *bridgeConfigReader

	// paymentMu 串行化"付款签名/广播"与"受理放弃提现"，杜绝两者之间的检查-落盘竞态：
	// 受理方持有它重新确认 hasSignedPayment 后再写 abandoning；付款方持有它重新确认未被放弃后
	// 才签名/广播。任一时刻只有一方在推进同一笔 burn。
	paymentMu sync.Mutex
	// unlockMu 串行化 Unlock 的 CGGMP 组签名轮次（自动路径与手工路径可能同时到达）。
	unlockMu sync.Mutex
	// withdrawConfirmSignMu guards withdrawConfirmSignAt (burn hex -> last RGB20 confirm
	// signing attempt) so retry loops cannot busy-spin CGGMP rounds.
	withdrawConfirmSignMu sync.Mutex
	withdrawConfirmSignAt map[string]time.Time
	// signedPayments 已签付款的持久记录（nil = 用 walletdb 默认实现）。
	signedPayments signedPaymentKV
	// signedTxs 已签名提现的最终原始交易，用于周期重播（nil = 用 walletdb 默认实现）。
	signedTxs signedWithdrawTxStore
	// signedPaymentMem 是持久化失败时的进程内兜底：签名已经产出、但磁盘没写下去时，
	// 本进程仍必须拒绝该 burn 的 Unlock（重启后失去，那是存储故障的固有边界）。
	signedPaymentMu  sync.Mutex
	signedPaymentMem map[string]struct{}
	// signedPayoutMem 是 RGB20 提现已签名付款材料 (btcTxid, consignmentHash) 的进程内兜底，
	// 与 signedPaymentMem 同一生命周期/语义。
	signedPayoutMem map[string][]signedPayoutRecord

	// deposits 用户 P2WSH 充值脚本的 watch 集（program ↔ userID，见 deposit_address.go）。
	// **所有节点都要有**：签名节点凭它认定"这个输入脚本是用户充值脚本"（IsUserDepositScript），
	// 没有它，任何签名节点都会拒签花这笔 UTXO 的交易（C4 的跨节点分发要解决的就是这件事）。
	deposits *depositScriptSet
	// depositImporter 把充值脚本导入**本节点钱包**并订阅（只有真的在 watch 的官方节点才装）。
	// nil = 本节点不 watch（不跑交易监听），只维护登记本身。
	depositImporter func(witnessScripts [][]byte) error
	// depositsLoaded loadDepositScripts 是否已经跑完一轮（官方节点在钱包起来时跑，见
	// waitAndImportTSSAddress）。重复载入本身幂等，但会多触发一次 NotifyReceived ⇒ 一次 rescan，
	// 所以轮询那边只在没人载入过时才补一次。
	depositsLoaded atomic.Bool
	// localBtcCheckpoint is the checkpoint explicitly configured in this node's
	// [exec.sub.lightclient] (nil when absent). Used to detect divergence from the main-chain
	// lightclient anchor before the relay starts.
	localBtcCheckpoint *chaincfg.Checkpoint
	// mainChainForkGate gates chain-submitting cross-chain actions on the main-chain
	// rgbx/lightclient executor fork activation heights (see main_chain_fork_gate.go).
	mainChainForkGate *mainChainForkGate
}

// Init init client context
func (n *neutrinoClient) Init(ctx context.Context, q queue.Queue, cfg *lightclient.Config) error {

	n.ctx = ctx
	n.qclient = q.Client()
	n.chain33Api, _ = client.New(n.qclient, nil)
	n.chain33FeeRate = 100000
	n.commitAddr = cfg.CommitAddr
	signer, err := newCommitSigner(n.commitAddr)
	if err != nil {
		return fmt.Errorf("init commit signer: %w", err)
	}
	n.commitSigner = signer
	if cfg.CommitKey != "" {
		_, key, err := getPrivKey(secp256k1.Name, cfg.CommitKey)
		if err != nil {
			return err
		}
		n.commitSigner.setKey(key)
	}
	subCfg, _ := json.Marshal(cfg.Neutrino)
	types.MustDecode(subCfg, &n.cfg)
	chainCfg := q.GetConfig()
	n.chainTitle = chainCfg.GetTitle()
	n.mainChainGrpc, err = grpcclient.NewMainChainClient(chainCfg, "")
	if err != nil {
		panic("init main chain grpc client err:" + err.Error())
	}
	n.mainChainForkGate = newMainChainForkGate(n.mainChainGrpc, defaultMainChainForkGateTTL)
	// 链上桥配置（rgbx 治理）：费率上限与 RGB20 提现手续费都从这里读，见 bridgeconfig.go。
	n.bridgeConfig = newBridgeConfigReader(n.queryBridgeConfig, defaultBridgeConfigTTL)
	n.tss = newTssService(n)
	err = n.initNeutrinoConfig(chainCfg)
	if err != nil {
		log.Error("Init", "initNeutrinoConfig error", err)
		return err
	}
	// RGB20 适配器：所有节点都需要（签名节点只读校验 ValidateConsignment/交叉核对）。
	// 不能放在 IsOfficialNode 分支里，否则 para2-4（validator）不创建 adapter，
	// handleRgb20DepositSign/handleRgb20WithdrawSign 报 "rgb20 adapter not configured"，
	// 不参与 deposit/withdraw 的 CGGMP 组签名（组签名超时）。
	if err := n.initRgb20Adapter(); err != nil {
		log.Error("Init", "initRgb20Adapter error", err)
		return err
	}
	// watch 集必须在**所有**节点上存在（含不跑钱包的验证节点）：它是签名节点判断"这个输入脚本
	// 是不是用户充值脚本"的依据，见 IsUserDepositScript。
	n.deposits = newDepositScriptSet()
	if !n.cfg.IsOfficialNode {
		return nil
	}
	n.withdrawReqChan = make(chan *rtypes.PendingTx, 256)
	// The neutrino ChainService and btcwallet are created in Start, after the relay resolves the
	// main-chain anchor (which may need to wait for the main chain to become ready).
	return nil

}

// initOfficialNeutrinoRuntime resolves the relay's effective BTC checkpoints against the
// main-chain lightclient executor anchor, then creates the neutrino chain service and btcwallet.
// It runs at the start of Start for the official node; transient main-chain unavailability is
// retried until a definitive fork status is available (never treated as "no anchor"), and a
// local/main-chain checkpoint mismatch fails closed.
func (n *neutrinoClient) initOfficialNeutrinoRuntime() error {
	baseParams := ltypes.GetBtcChainParams(n.cfg.NetName)
	var report btcHeaderReportLimiter
	status, err := waitMainChainForkDecision(n.ctx, func() forkActivationStatus {
		return n.mainChainForkStatus(mainChainForkLightclient)
	}, btcAnchorResolveRetryInterval, &report)
	if err != nil {
		return err
	}
	effective, err := n.resolveInitialRelayAnchorParams(baseParams, status, &report)
	if err != nil {
		return err
	}
	log.Info("btc header anchor resolved for neutrino relay", "netName", n.cfg.NetName,
		"checkpoints", len(effective.Checkpoints),
		"startHeight", btcHeaderStartHeight(effective))
	n.neutrinoCfg.ChainParams = *effective
	cs, err := neutrino.NewChainService(n.neutrinoCfg)
	if err != nil {
		log.Error("initOfficialNeutrinoRuntime NewChainService error", "err", err)
		_ = n.neutrinoCfg.Database.Close()
		return err
	}
	n.neutrinoCS = cs
	bw, err := newBtcWallet(n)
	if err != nil {
		log.Error("initOfficialNeutrinoRuntime newBtcWallet error", "err", err)
		return err
	}
	n.bw = bw
	n.rgbx = newRGBX()
	return nil
}

// resolveInitialRelayAnchorParams picks the relay's initial effective params from a definitive
// main-chain fork status. Inactive/disabled starts local P2P sync with the local effective
// checkpoints; active resolves the main-chain executor anchor before creating the ChainService.
func (n *neutrinoClient) resolveInitialRelayAnchorParams(baseParams *chaincfg.Params,
	status forkActivationStatus, report *btcHeaderReportLimiter) (*chaincfg.Params, error) {
	if !status.Active {
		// Definitive inactive/disabled: before the lightclient executor fork activates the
		// main-chain anchor query cannot succeed. Do not block local P2P neutrino sync on it:
		// start with the local effective checkpoints and let the header relay wait for
		// activation. Once active, the relay resolves the main-chain anchor and fails closed if
		// the local config diverges.
		effective, err := ltypes.BtcChainParamsWithCheckpoint(baseParams, n.localBtcCheckpoint)
		if err != nil {
			return nil, err
		}
		log.Info("main-chain lightclient fork is not active yet; starting local btc p2p sync "+
			"with local checkpoints, header relay will wait for activation",
			"netName", n.cfg.NetName, "startHeight", btcHeaderStartHeight(effective),
			"forkHeight", status.ForkHeight, "mainHeight", status.MainHeight, "disabled", status.Disabled)
		return effective, nil
	}
	return resolveBtcAnchorWithRetry(n.ctx, n.fetchOnChainBtcCheckpoint,
		baseParams, n.localBtcCheckpoint, btcAnchorResolveRetryInterval, func(retryErr error) {
			if report == nil || report.allow("anchor-query") {
				log.Warn("waiting for the main-chain lightclient btc checkpoint anchor; retrying",
					"err", retryErr)
			}
		})
}

// waitMainChainForkDecision waits until the main-chain fork query returns a definitive status
// (active, not yet active, or disabled). Transient RPC errors/timeouts are retried with
// rate-limited warnings; only context cancellation returns an error.
func waitMainChainForkDecision(ctx context.Context, check func() forkActivationStatus,
	interval time.Duration, report *btcHeaderReportLimiter) (forkActivationStatus, error) {
	if interval <= 0 {
		interval = btcAnchorResolveRetryInterval
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		status := check()
		if status.Err == nil {
			return status, nil
		}
		if err := ctx.Err(); err != nil {
			return status, err
		}
		if report == nil || report.allow("fork-status") {
			log.Warn("cannot query main-chain fork activation status; failing closed and waiting before "+
				"resolving the btc checkpoint anchor", "fork", status.Fork, "err", status.Err)
		}
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return status, ctx.Err()
		}
	}
}

// defaultGatewayMetricsInterval 指标推送的默认间隔（配置项为空时）。
const defaultGatewayMetricsInterval = 30 * time.Second

// gatewayMetricsInterval parses the gatewayMetricsInterval configuration value. An empty value
// means the default; an explicit "0s" or a negative duration disables pushing. An unparseable
// value is loud but non-fatal: metrics are an observability aid, not a money-path feature, so a
// typo falls back to the default instead of refusing to start the bridge.
func gatewayMetricsInterval(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultGatewayMetricsInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Warn("rgb20 invalid gatewayMetricsInterval; using default",
			"value", raw, "default", defaultGatewayMetricsInterval, "err", err)
		return defaultGatewayMetricsInterval
	}
	return d
}

// rgb20NodeID returns the stable identifier the gateway keys this node's metrics snapshot by.
// There is no dedicated node-name option, so it is built from configuration that is already
// per-node: chain title, hostname and the Birkhoff rank. Hostnames keep nodes apart even when
// several share a rank (the normal 4-node setup uses {0,1,1,1}); commitAddr is the fallback
// when the OS does not report a hostname.
func (n *neutrinoClient) rgb20NodeID() string {
	title := strings.TrimSpace(n.chainTitle)
	if title == "" {
		title = "rgbx"
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = n.commitAddr
	}
	if strings.TrimSpace(host) == "" {
		host = "unknown"
	}
	id := fmt.Sprintf("%s/%s/rank-%d", title, host, n.cfg.Tss.Rank)
	if len(id) > 128 {
		id = id[:128]
	}
	return id
}

// errBridgeGuardianTitleMismatch marks a *definitive* mismatch between the bridge's ChainTitle
// and the on-chain rgbx guardianParachainTitle (fail permanent, unlike a transient RPC failure).
var errBridgeGuardianTitleMismatch = errors.New("bridge chain title mismatch")

func isBridgeGuardianTitleMismatch(err error) bool {
	return errors.Is(err, errBridgeGuardianTitleMismatch)
}

// checkBridgeGuardianTitle fail-closes when the bridge's ChainTitle (what it verifies and asks
// the gateway to use) differs from the rgbx executor's guardianParachainTitle (what the chain
// verifies user-signed deposit requests with). Mismatch would make every deposit request fail
// on chain after the bridge has already issued an invoice.
func (n *neutrinoClient) checkBridgeGuardianTitle() error {
	ctx, cancel := context.WithTimeout(n.ctx, shareCheckQueryTimeout)
	defer cancel()
	reply, err := n.mainChainGrpc.QueryChain(ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "GetGuardianParachainTitle",
		Param:    types.Encode(&types.ReqNil{}),
	})
	if err != nil {
		return fmt.Errorf("query rgbx guardianParachainTitle: %w", err)
	}
	if !reply.GetIsOk() {
		// A chain-level error reply is a failed query, not a title verdict.
		return fmt.Errorf("query rgbx guardianParachainTitle: node returned failure: %s",
			strings.TrimSpace(string(reply.GetMsg())))
	}
	guardian := &types.ReplyString{}
	if err := types.Decode(reply.GetMsg(), guardian); err != nil {
		return fmt.Errorf("decode rgbx guardianParachainTitle: %w", err)
	}
	return validateBridgeGuardianTitle(n.chainTitle, guardian.GetData())
}

func validateBridgeGuardianTitle(chainTitle, guardianTitle string) error {
	if strings.TrimSpace(chainTitle) != strings.TrimSpace(guardianTitle) {
		return fmt.Errorf("%w: bridge chain title %q does not match rgbx guardianParachainTitle %q: "+
			"deposit requests signed with one will be rejected by the other",
			errBridgeGuardianTitleMismatch, chainTitle, guardianTitle)
	}
	return nil
}

// recheckBridgeGuardianTitle retries the guardian-title query in the background after a transient
// startup failure (main-chain gRPC/RPC not ready). A real mismatch still fails closed.
func (n *neutrinoClient) recheckBridgeGuardianTitle(interval time.Duration) {
	if interval <= 0 {
		interval = time.Second * 3
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
		}
		if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
			continue
		}
		err := n.checkBridgeGuardianTitle()
		if err == nil {
			log.Info("bridge chain title / rgbx guardianParachainTitle verified")
			return
		}
		if isBridgeGuardianTitleMismatch(err) {
			log.Error("bridge chain title / rgbx guardianParachainTitle mismatch, refuse to continue", "err", err)
			panic(err)
		}
		log.Debug("bridge chain title / rgbx guardianParachainTitle recheck deferred", "err", err)
	}
}

// initRgb20Adapter 按配置构造 RGB20 侧车适配器（所有节点都需要：签名节点用只读校验）。
func (n *neutrinoClient) initRgb20Adapter() error {
	if !n.cfg.rgb20Enabled() {
		// 未配置侧车，跳过（BTC-only 部署）。
		log.Debug("initRgb20Adapter rgb20 not configured")
		return nil
	}
	rgbCfg := rgb20.Config{
		SidecarAddr:      n.cfg.Rgb20.SidecarAddr,
		SidecarAuthToken: n.cfg.Rgb20.SidecarAuthToken,
		TestListen:       n.cfg.Rgb20.TestListen,
		ChangeAddress:    n.cfg.Rgb20.ChangeAddress,
		MinConfirmations: n.cfg.BlockConfirmations,
		// 标准 transport：invoice 里写公网 endpoint，桥自己轮询内网 gateway。
		TransportEndpoint: n.cfg.Rgb20.TransportEndpoint,
		TransportGateway:  n.cfg.Rgb20.TransportGateway,
		GatewayToken:      n.cfg.Rgb20.GatewayToken,
		// 指标推送间隔：配置为空用默认 30s；显式 0/负值关闭（见 rgb20/metrics.go）。
		GatewayMetricsInterval: gatewayMetricsInterval(n.cfg.Rgb20.GatewayMetricsInterval),
		// 节点标识：chain title + hostname + Birkhoff rank（见 rgb20NodeID）。
		// hostname 保证同 rank 的多个节点在网关侧仍是不同的 series。
		NodeID:     n.rgb20NodeID(),
		ChainTitle: n.chainTitle,
		// Transport/侧车安全配置：默认 fail-closed，需显式 opt-in 才允许明文/内网。
		AllowInsecureTransports:     n.cfg.Rgb20.AllowInsecureTransports,
		AllowInsecureGatewayHTTP:    n.cfg.Rgb20.AllowInsecureGatewayHTTP,
		AllowInsecureSidecarTCP:     n.cfg.Rgb20.AllowInsecureSidecarTCP,
		WithdrawDeliveryMaxAttempts: n.cfg.Rgb20.WithdrawDeliveryMaxAttempts,
		// 无上下文的测试签名（E2E 的 sign-psbt 端点）：按配置透传，默认关闭。
		TestSignPsbt: n.cfg.Rgb20.TestSignPsbt,
		// 头链保留深度 B：头链只提交到 best - B，充值提交前的本地深度门控据此把链上判据换算成本地判据。
		// 与头链提交（bitcoin.go 的 btcConfirmedHeight）取同一个配置项，不允许各自取值。
		HeaderRelayConfirmations: n.cfg.BlockConfirmations,
		ConsignmentPublish: rgb20.ConsignmentPublishConfig{
			URL:            n.cfg.Rgb20.ConsignmentPublish.URL,
			Token:          n.cfg.Rgb20.ConsignmentPublish.Token,
			TimeoutSeconds: n.cfg.Rgb20.ConsignmentPublish.TimeoutSeconds,
		},
		Safety: rgb20.SafetyConfig{
			DisableDeposits:        n.cfg.Rgb20.Safety.DisableDeposits,
			DisableWithdrawals:     n.cfg.Rgb20.Safety.DisableWithdrawals,
			MaxPayoutMismatchBurns: n.cfg.Rgb20.Safety.MaxPayoutMismatchBurns,
		},
	}
	for _, c := range n.cfg.Rgb20.Contracts {
		rgbCfg.Contracts = append(rgbCfg.Contracts, rgb20.Contract{
			Symbol:        c.Symbol,
			SidecarSymbol: c.SidecarSymbol,
			AssetID:       c.AssetID,
			MinDeposit:    c.MinDeposit,
			MinWithdraw:   c.MinWithdraw,
		})
	}
	adapter, err := rgb20.NewAdapter(rgbCfg, rgb20.NewWalletStore(n.neutrinoCfg.Database))
	if err != nil {
		return err
	}
	adapter.SetBridge(n) // n 实现 rgb20.Chain33Bridge
	// 提现手续费的唯一来源是链上 rgbx 治理配置（rgb20WithdrawFee，按 symbol），
	// 不再有本地 rgb20.contracts[].withdrawFee。
	adapter.SetWithdrawFeeSource(n.rgb20WithdrawFeeForSymbol)
	n.rgb20 = adapter
	log.Info("initRgb20Adapter", "sidecarAddr", n.cfg.Rgb20.SidecarAddr,
		"contracts", len(rgbCfg.Contracts))
	return nil
}

// Start starting routine
func (n *neutrinoClient) Start() {

	if n.cfg.IsOfficialNode {
		if err := n.initOfficialNeutrinoRuntime(); err != nil {
			if errors.Is(err, context.Canceled) {
				log.Info("Start neutrino runtime init cancelled", "err", err)
				return
			}
			log.Error("Start initOfficialNeutrinoRuntime error", "err", err)
			panic(err)
		}
	}
	n.commitSigner.initWalletKey(n)
	// TSS share ↔ 链上组公钥一致性自检（fail-closed，见 checkTssShareAgainstChain）。
	// 放在 tss/rgbx 任何后台流程之前：不一致的节点一旦跑起来，就会以"能参与签名但产出无人认"
	// 的静默失灵形态存在，比直接拒绝启动危险得多。
	if err := n.checkTssShareAgainstChain(); err != nil {
		if !n.cfg.Tss.AllowShareMismatch {
			log.Error("Start tss share consistency check failed, refuse to start", "err", err)
			panic(err)
		}
		log.Error("Start tss share consistency check failed, tolerated by tss.allowShareMismatch=true (escape hatch)",
			"err", err)
	}
	if n.rgb20 != nil {
		if err := n.checkBridgeGuardianTitle(); err != nil {
			if isBridgeGuardianTitleMismatch(err) {
				log.Error("Start bridge chain title / rgbx guardianParachainTitle check failed, refuse to start", "err", err)
				panic(err)
			}
			// Transient failure (main chain gRPC/RPC not ready yet, decode error): do not
			// crash-loop at startup; recheck in the background and fail closed on a real mismatch.
			log.Warn("Start bridge chain title / rgbx guardianParachainTitle check deferred: "+
				"main chain not ready, rechecking in background", "err", err)
			go n.recheckBridgeGuardianTitle(shareCheckQueryTimeout)
		}
	}
	n.tss.start()
	go n.subMsg()
	go n.cleanUp()
	// RGB20 侧车连接：所有节点都需要（签名节点只读校验 ValidateConsignment/交叉核对）。
	// 侧车可能晚于本节点启动（需先拿到 TSS 群公钥再起侧车），这里后台重试。
	if n.rgb20 != nil {
		go func() {
			n.waitUntilDone("rgb20 connect", func() bool {
				err := n.rgb20.Connect(n.ctx)
				if err == nil {
					return true
				}
				if errors.Is(err, rgb20.ErrContractPrecisionUnusable) {
					// 合约没有可用的精度声明（没声明 / 超出链上口径 / 侧车不认识这个合约）——
					// **静态分歧**，重试多少次也不会变。金额换算的精度只能来自合约
					// （见 rgb20.ContractPrecisions），按一个错的值换算会让金额整体差 10^n 倍且
					// 全程静默，所以这里与 TSS share 自检同一取向，fail-closed 拒绝启动，
					// 而不是带着一个会算错钱的桥继续跑。
					log.Error("Start rgb20 contract precision check failed, refuse to start", "err", err)
					panic(err)
				}
				log.Debug("Start rgb20 connect retry", "err", err)
				return false
			}, time.Second*3)
			log.Info("Start rgb20 sidecar connected")
			// 侧车连上之后把合约精度与链上记录对齐（必要时回填上链），不一致则拒绝启动。
			// 放在这里而不是 Connect 里：它要用主链（查询 + 提交），而适配器只面向侧车。
			n.ensureCrossChainAssetPrecisions()
		}()
	}
	// 跨节点 watch 集补齐（C4）：**每个节点**都下发自己那份登记并接收侧车持有的并集 ——
	// 签名节点必须各自持有"哪些脚本是用户充值脚本"的登记，才能为花费它的交易出签名
	// （IsUserDepositScript）。见 deposit_address.go 的 syncDepositScriptsWithSidecar。
	if n.deposits != nil {
		go n.depositScriptSyncWorker()
	}
	if !n.cfg.IsOfficialNode {
		return
	}
	if err := n.neutrinoCS.Start(); err != nil {
		log.Error("Start", "neutrinoCS start error", err)
		_ = n.neutrinoCfg.Database.Close()
		panic(err)
	}

	go n.handleBlockSync()
	go n.submitBitcoinHeaders()
	// 依赖tss地址的任务需要等待tss完成
	n.waitUntilDone("waitDKGCompleted", func() bool {
		return n.tss.isDKGCompleted()
	}, time.Second*3)
	if err := n.bw.start(); err != nil {
		log.Error("Start", "btcwallet start error", err)
		n.bw.stop()
		panic(err)
	}
	go n.depositWatcher()
	go n.withdrawalProcessor()
	// 手工放弃提现：与结算重试跑在同一个协调者进程里（见 abandon.go）。
	go n.abandonWorker()
	// 已 released 提现的侧车占用释放对账（独立 goroutine，侧车慢/失败不阻塞主循环，见 release.go）。
	go n.releaseWorker()
	// 链上充值地址登记 → 钱包 watch 集（见 deposit_registry.go）。
	go n.depositRegistryWorker()
	// Address-index deposit discovery (depositSource=addrindex, see deposit_addrindex.go). In the
	// default "watch" mode this is a no-op and the wallet notification path stays in charge.
	if n.cfg.depositSourceMode() == depositSourceAddrIndex {
		go n.depositAddrIndexWorker()
	}
	// 用户请求加价 → 桥重签替换交易（BTC 提现，见 bump_withdraw_fee.go）。
	go n.bumpWithdrawFeeWorker()
	// 充值地址发放 HTTP（每用户 P2WSH 脚本按需 import，见 deposit_http.go / deposit_address.go）。
	// 未配置时不开启，但要把后果说清楚：桥不会 watch 任何新用户的充值脚本，打到每用户地址上的
	// BTC 除非已在 watch 集里（重启后从 neutrino.db 载入）否则**看不见**。
	// 扫集（C4）：把用户 P2WSH 上的充值 UTXO 闲时归集回主池 —— 没有它，P2WSH 充值地址上线后
	// 提现会因为"主池没有 BTC 可花"而卡死（钱进得去、出不来）。只在发放充值地址的那个节点上开。
	if n.cfg.UserDepositSweep.Enable {
		go n.sweepWorker()
	} else {
		log.Info("user deposit sweep is disabled (neutrino.userDepositSweep.enable=false): " +
			"BTC deposited to per-user P2WSH addresses stays there until it is swept, so withdrawals " +
			"have no main-pool BTC to spend unless something else refills the pool")
	}
	// RGB seal 合并：把同一资产的多枚 minted seal 合并成一枚（共享 seal 脚本），控制提现输入
	// 数量。与扫集一样，只在官方节点开启（需要 btcwallet 费池与 TSS 协调者身份）。
	if n.cfg.Rgb20Consolidation.Enable {
		go n.consolidationWorker()
	} else {
		log.Info("rgb seal consolidation is disabled (neutrino.rgb20Consolidation.enable=false): " +
			"RGB deposits leave one dust seal each and the withdrawal input count keeps growing")
	}
	// Deposit addresses are registered on chain (RegisterDepositScript) and imported into the
	// wallet by depositRegistryWorker; the bridge exposes no HTTP endpoint for them.
	n.rgbx.start(n)
	// RGB20 官方节点：充值轮询 + HTTP（consignment 上传/充值请求）。Start 非阻塞，后台等待侧车连接。
	if n.rgb20 != nil {
		if err := n.rgb20.Start(n.ctx); err != nil {
			log.Error("Start", "rgb20 start error", err)
		}
	}
}

// handle subscription messages
func (n *neutrinoClient) subMsg() {

	n.qclient.Sub(moduleName)
	for {

		select {
		case <-n.ctx.Done():
			return
		case msg := <-n.qclient.Recv():

			if msg == nil {
				log.Error("SubMsg", "err", "receive nil msg")
				return
			}
			data, ok := msg.Data.(*types.TopicData)
			if msg.Ty == types.EventReceiveSubData && ok && data.Topic == tssSignNotifyTopic {
				n.tss.subChan <- data
			} else {
				log.Error("SubMsg receive invalid msg", "ty", msg.Ty, "ok", ok)
			}
		}
	}
}

func (n *neutrinoClient) cleanUp() {

	<-n.ctx.Done()
	if n.rgb20 != nil {
		n.rgb20.Stop()
	}
	if n.cfg.IsOfficialNode {
		if n.neutrinoCS != nil {
			if err := n.neutrinoCS.Stop(); err != nil {
				log.Error("cleanUp Unable to stop neutrino server", "err", err)
			}
		}
		if n.bw != nil {
			n.bw.stop()
		}
	}
	if n.neutrinoCfg.Database != nil {
		if err := n.neutrinoCfg.Database.Close(); err != nil {
			log.Error("cleanUp Unable to close neutrino db", "err", err)
		}
	}
}

func (n *neutrinoClient) handleBlockSync() {

	n.syncBestBlock()
	interval := time.Duration(n.cfg.BtcBlockInterval)/3 + 1
	ticker := time.NewTicker(time.Second * interval)
	checkTipTicker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer checkTipTicker.Stop()
	for {

		select {

		case <-n.ctx.Done():
			return
		case <-ticker.C:

			n.syncBestBlock()
		case <-checkTipTicker.C:
			_, blkTip, err1 := n.neutrinoCS.BlockHeaders.ChainTip()
			_, filTip, err2 := n.neutrinoCS.RegFilterHeaders.ChainTip()
			if err1 != nil || err2 != nil {
				log.Warn("read header tip failed", "blkErr", err1, "filErr", err2)
				return
			}
			log.Info("checkTip", "blockTip", blkTip, "filterTip", filTip, "isCurrent", n.neutrinoCS.IsCurrent())
			if blkTip > filTip+1 {
				// 已经有 block header 但 cfheader 跟不上，且不是仅差 1 的同步窗口
				log.Error("cfheaders lagging block headers; check btcd --peerblockfilters",
					"blockTip", blkTip, "filterTip", filTip)
			}
		}
	}
}

func (n *neutrinoClient) syncBestBlock() {
	blk, err := n.neutrinoCS.BestBlock()
	if err != nil {
		log.Error("syncBestBlock", "err", err)
		return
	}
	// log.Debug("syncBestBlock", "height", blk.Height, "hash", blk.Hash.String())
	n.setBestBlock(blk)
}

func (n *neutrinoClient) getBestBlock() *headerfs.BlockStamp {
	n.lock.RLock()
	defer n.lock.RUnlock()
	return n.bestBlock
}

func (n *neutrinoClient) setBestBlock(blk *headerfs.BlockStamp) {
	n.lock.Lock()
	defer n.lock.Unlock()
	if blk != nil {
		n.bestBlock = blk
	}
}

func (n *neutrinoClient) getBestBlockHeight() int32 {
	n.lock.RLock()
	defer n.lock.RUnlock()
	if n.bestBlock != nil {
		return n.bestBlock.Height
	}
	return 0
}

// ----------------------------------------------------------------------------
// TSS share ↔ 链上组公钥一致性自检（启动路径，见 Start）
//
// 危险态：某节点的 share 与链上 CrossChainInfo.pubkey 不一致（share 丢失后自动 re-DKG、换过钥、
// 或从别的环境恢复过数据）。该节点仍能"参与签名"，但产出的签名链上/其他节点不认 —— 表现是
// 静默失灵而不是报错：链上 CrossChainInfo 每个 symbol 只有一份、且写死不可改，re-DKG 换出的新
// 组公钥永远提交不上去（CommitDKG 被 `duplicate` 静默吞掉，见 submitMainChainTxUntilSuccess）。
//
// 自检在中继启动路径上做一次，不一致即 ERROR + 拒绝启动（fail-closed；逃生阀 tss.allowShareMismatch
// 默认关闭）。三种情形**不判定**（不把正常的当异常）：
//  1. 链上还没有该 symbol 的 CrossChainInfo（DKG 尚未 commit，或主链查询不可用 / 不支持）→ 不判定；
//  2. 本地还没有 DKG 结果（首次启动、DKG 还没跑）→ 不判定；
//  3. 本地 DKG 结果读出来但解不开（记录损坏）→ 不判定（WARN；这条路径的既有处置是重新 DKG，
//     不在这里改变它的行为）。
const (
	// shareCheckQueryTimeout 单次链上查询的超时。主链 grpc 的 QueryChain 在并发/时序下可能
	// 永久 hang（见 rpc.go getCrossChainInfo 的说明），而自检位于启动路径，不允许卡死启动。
	shareCheckQueryTimeout = 8 * time.Second
	// shareCheckQueryAttempts 查询失败时的总尝试次数。
	shareCheckQueryAttempts = 2
	// shareCheckQueryInterval 相邻两次尝试的间隔。
	shareCheckQueryInterval = time.Second
)

// errTssShareMismatch 本地 share 与链上 CrossChainInfo 不一致（危险态，默认拒绝启动）。
// 错误信息自带处置办法：panic 出去的栈里只有它，运维要能照着做。
type errTssShareMismatch struct {
	mismatches []string
}

func (e *errTssShareMismatch) Error() string {
	return fmt.Sprintf("local tss share does not match the on-chain cross chain info: [%s]; "+
		"the on-chain group key is per-symbol and immutable (a re-DKG cannot replace it, its CommitDKG "+
		"is rejected as duplicate), so this node would keep producing signatures that the chain and the "+
		"other nodes reject; fix by restoring the matching neutrino.db, or rebuild the whole group with a "+
		"fresh chain. Escape hatch (only to get a node up temporarily, do NOT leave it on): "+
		"tss.allowShareMismatch=true in [rpc.sub.light.neutrino.tss]",
		strings.Join(e.mismatches, " | "))
}

// checkTssShareAgainstChain 自检本地 share（DKG 组公钥）与每个已知 symbol 的链上 CrossChainInfo。
// 返回 nil 表示一致或无法判定；返回 *errTssShareMismatch 表示两边都有且不一致。
func (n *neutrinoClient) checkTssShareAgainstChain() error {
	localPubs, err := n.loadTssGroupPubKeysFromDB()
	if err != nil {
		log.Warn("checkTssShareAgainstChain local dkg result unreadable, skip check", "err", err)
		return nil
	}
	if len(localPubs) == 0 {
		// 情形②：本地还没有 DKG 结果（首次启动 / DKG 还没跑）。
		log.Info("checkTssShareAgainstChain no local dkg result, skip check")
		return nil
	}
	symbols := n.shareCheckSymbols()
	mismatches := checkShareAgainstChainGenerations(localPubs, symbols, n.queryChainGenerations)
	if len(mismatches) > 0 {
		return &errTssShareMismatch{mismatches: mismatches}
	}
	keys := make([]string, 0, len(localPubs))
	for _, pub := range localPubs {
		keys = append(keys, fmt.Sprintf("%x", pub.SerializeCompressed()))
	}
	log.Info("checkTssShareAgainstChain passed", "symbols", symbols, "localGroupPubkeys", keys)
	return nil
}

// loadTssGroupPubKeysFromDB reads every local generation's group pubkey (legacy primary key
// plus the multi-generation keyring).
func (n *neutrinoClient) loadTssGroupPubKeysFromDB() ([]*btcec.PublicKey, error) {
	if n.neutrinoCfg.Database == nil {
		return nil, nil
	}
	return loadLocalGroupPubKeysFromDB(n.neutrinoCfg.Database)
}

// shareCheckSymbols 自检覆盖的 symbol 集合：BTC（链上 CrossChainInfo 不带 pubkey，按 hash160 比对）
// + 配置里的每个 RGB20 合约，去重并保持顺序。
func (n *neutrinoClient) shareCheckSymbols() []string {
	symbols := make([]string, 0, 1+len(n.cfg.Rgb20.Contracts))
	seen := make(map[string]bool, 1+len(n.cfg.Rgb20.Contracts))
	add := func(symbol string) {
		if symbol == "" || seen[symbol] {
			return
		}
		seen[symbol] = true
		symbols = append(symbols, symbol)
	}
	add(rtypes.BTCSymbol)
	for _, c := range n.cfg.Rgb20.Contracts {
		add(c.Symbol)
	}
	return symbols
}

// loadTssGroupPubKeyFromDB 从中继自己的 neutrino.db 读 CGGMP DKG 结果（bucket rgbx-tss /
// key cggmp-dkg-result，与 tss.go 的 loadDKGFromDB 同一份数据）并解出组公钥。
//
// 读不到（bucket/key 不存在 = 首次启动、DKG 还没跑、数据目录被清）返回 (nil, nil) —— 情形②；
// 读得到但解不开（记录损坏）返回 error —— 情形③，由调用方按"不判定"处理。
//
// 不复用 tssService.loadDKGFromDB：那个方法顺带写 t.tssPublicKey/t.tssAddress，从启动路径调用会与
// tss 自己的 goroutine 并发写同一批字段。这里只读 DB，不碰 tss 状态。
func (n *neutrinoClient) loadTssGroupPubKeyFromDB() (*btcec.PublicKey, error) {
	if n.neutrinoCfg.Database == nil {
		return nil, nil
	}
	var dkgData []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte(tssBucketName))
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		dkgData = bucket.Get([]byte(dkgResultKey))
		if dkgData == nil {
			return types.ErrNotFound
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, types.ErrNotFound) || errors.Is(err, walletdb.ErrBucketNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var dkgResult cggmp.DKGResult
	if err := json.Unmarshal(dkgData, &dkgResult); err != nil {
		return nil, fmt.Errorf("decode local cggmp dkg result: %w", err)
	}
	pub, err := groupPubKeyFromDKG(&dkgResult)
	if err != nil {
		return nil, fmt.Errorf("parse local dkg group pubkey: %w", err)
	}
	return pub, nil
}

// errCrossChainInfoNotOnChain 链上还没有该 symbol 的 CrossChainInfo（DKG 尚未 commit）。
// 与"查询不可用"分开只为了日志级别与重试策略：前者是启动早期的正常形态（Info、不重试），
// 后者才是故障（WARN、可重试）。
var errCrossChainInfoNotOnChain = errors.New("cross chain info not found on chain")

// crossChainInfoAbsentOnChain 判断链上是否**没有**该 symbol 的 CrossChainInfo。
//
// 判据必须落在**记录内容**上，不能只看查询有没有报错：执行器的 Query_GetCrossChainInfo
// （plugin/dapp/rgbx/executor/query.go）在 symbol 不存在时返回**空结构体 + nil error**
// （既有契约，被 executor/query_test.go 钉住），于是"查得到"与"链上有"是两件事。
//
// 为什么这条判据曾经缺失、以及为什么它必须存在（踩过一次，别再踩）：
//   - 缺了它，空记录会以 err == nil 流进 commitDKGToChain 的"链上是另一把钥"分支（那是
//     **不可自愈**的形态：同一 symbol 只能提交一次，换钥会被 ErrDuplicateDKGCommit 挡住），
//     于是该节点永远不会去提交，链上永远没有记录 —— 表现是 DKG 阶段**死锁**，不是慢。
//   - 以前没暴露是因为旧环境是**原地续跑**的：链上早已有旧代码提交的 CrossChainInfo，
//     commitDKGToChain 走"确认分支"就过了，压根没进过提交分支。只有全新 reset
//     （链上没有任何 CrossChainInfo）才必须真的走提交分支，那时才会撞上这个误判。
func crossChainInfoAbsentOnChain(info *rtypes.CrossChainInfo) bool {
	return info.GetTssAddress() == "" && len(info.GetPubkey()) == 0
}

// queryCrossChainInfoBounded 查询链上 CrossChainInfo，带超时与有限重试。
//
// 不复用 rpc.go 的 getCrossChainInfo：那个函数把 n.ctx（进程级、不超时）直接传给 QueryChain，
// 而自检在启动路径上，不能被主链 grpc 的 hang 拖住启动（该 hang 在本仓库有据可查）。
// 重试只针对传输层错误（不可达 / 超时）：执行器明确回"没有"是业务结果，重试不会变好。
//
// 空记录在这里就翻译成 errCrossChainInfoNotOnChain（见 crossChainInfoAbsentOnChain），
// 让**两个调用方**（commitDKGToChain 的提交/核对、自检的比对）都拿到"链上还没有"这个正确判据。
func (n *neutrinoClient) queryCrossChainInfoBounded(symbol string) (*rtypes.CrossChainInfo, error) {
	var lastErr error
	for i := 0; i < shareCheckQueryAttempts; i++ {
		if i > 0 {
			time.Sleep(shareCheckQueryInterval)
		}
		ctx, cancel := context.WithTimeout(n.ctx, shareCheckQueryTimeout)
		reply, err := n.mainChainGrpc.QueryChain(ctx, &types.ChainExecutor{
			Driver:   rtypes.RgbxX,
			FuncName: "GetCrossChainInfo",
			Param:    types.Encode(&types.ReqString{Data: symbol}),
		})
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if !reply.GetIsOk() {
			return nil, fmt.Errorf("%w: symbol=%s msg=%s", errCrossChainInfoNotOnChain, symbol, string(reply.GetMsg()))
		}
		info := &rtypes.CrossChainInfo{}
		if err := types.Decode(reply.GetMsg(), info); err != nil {
			lastErr = err
			continue
		}
		if crossChainInfoAbsentOnChain(info) {
			// 查得到，但链上没有这条记录（执行器对不存在的 symbol 就是回空记录 + nil error）。
			return nil, fmt.Errorf("%w: symbol=%s msg=%s", errCrossChainInfoNotOnChain, symbol, string(reply.GetMsg()))
		}
		return info, nil
	}
	return nil, lastErr
}

// checkShareAgainstChainInfos 纯比对逻辑（与链的耦合只有 query 一个入口，便于单测）。
//
// localPub 是本地 DKG 组公钥，query 按 symbol 查链上 CrossChainInfo（error 表示查询不可用）。
// 返回所有不一致的 symbol 描述，空 = 全部一致或全部不判定。
func checkShareAgainstChainInfos(localPub *btcec.PublicKey, symbols []string,
	query func(symbol string) (*rtypes.CrossChainInfo, error)) []string {
	return checkShareAgainstChainGenerations([]*btcec.PublicKey{localPub}, symbols,
		func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
			info, err := query(symbol)
			if err != nil {
				return nil, err
			}
			return crossChainInfoToGenerations(info), nil
		})
}

// crossChainInfoToGenerations adapts an effective CrossChainInfo response (single-generation
// or fallback) to the generation list shape.
func crossChainInfoToGenerations(info *rtypes.CrossChainInfo) []*rtypes.CrossChainGenerationInfo {
	if info == nil || info.GetTssAddress() == "" {
		return nil
	}
	items := []*rtypes.CrossChainGenerationInfo{{
		Generation:       info.GetGeneration(),
		TssAddress:       info.GetTssAddress(),
		PkScript:         info.GetPkScript(),
		Pubkey:           info.GetPubkey(),
		ActivationHeight: info.GetActivationHeight(),
		Status:           "active",
	}}
	for _, gen := range info.GetGenerations() {
		if gen == nil {
			continue
		}
		items = append(items, &rtypes.CrossChainGenerationInfo{
			Generation:       gen.GetGeneration(),
			TssAddress:       gen.GetTssAddress(),
			PkScript:         gen.GetPkScript(),
			Pubkey:           gen.GetPubkey(),
			ActivationHeight: gen.GetActivationHeight(),
		})
	}
	return items
}

// checkShareAgainstChainGenerations verifies that every symbol on chain matches at least one of
// the locally held generations (current or historical). A node that still only holds an old
// generation's share is allowed to start (it can still route/sweep old-generation funds).
func checkShareAgainstChainGenerations(localPubs []*btcec.PublicKey, symbols []string,
	query func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error)) []string {
	localBytes := make([][]byte, 0, len(localPubs))
	localHashes := make([][]byte, 0, len(localPubs))
	for _, pub := range localPubs {
		if pub == nil {
			continue
		}
		b := pub.SerializeCompressed()
		localBytes = append(localBytes, b)
		localHashes = append(localHashes, btcutil.Hash160(b))
	}
	var mismatches []string
	for _, symbol := range symbols {
		items, err := query(symbol)
		if err != nil {
			if errors.Is(err, errCrossChainInfoNotOnChain) {
				log.Info("checkShareAgainstChainGenerations cross chain info not committed yet, skip symbol",
					"symbol", symbol)
			} else {
				log.Warn("checkShareAgainstChainGenerations query cross chain info failed, skip symbol",
					"symbol", symbol, "err", err)
			}
			continue
		}
		var pubItems, scriptItems []*rtypes.CrossChainGenerationInfo
		for _, it := range items {
			if it == nil || it.GetTssAddress() == "" {
				continue
			}
			if len(it.GetPubkey()) > 0 {
				pubItems = append(pubItems, it)
			} else if isP2WPKHScript(it.GetPkScript()) {
				scriptItems = append(scriptItems, it)
			}
		}
		if len(pubItems) == 0 && len(scriptItems) == 0 {
			log.Info("checkShareAgainstChainGenerations no comparable on-chain field, skip symbol", "symbol", symbol)
			continue
		}
		matched := false
		for _, it := range pubItems {
			for _, lb := range localBytes {
				if bytes.Equal(it.GetPubkey(), lb) {
					matched = true
				}
			}
		}
		for _, it := range scriptItems {
			for _, lh := range localHashes {
				if bytes.Equal(lh, it.GetPkScript()[2:]) {
					matched = true
				}
			}
		}
		if matched {
			continue
		}
		// Build a diagnostic mentioning the on-chain keys and the local keys.
		var chainKeys []string
		for _, it := range items {
			if it == nil {
				continue
			}
			key := hex.EncodeToString(it.GetPubkey())
			if key == "" {
				key = fmt.Sprintf("pkscript:%x", it.GetPkScript())
			}
			chainKeys = append(chainKeys, fmt.Sprintf("gen=%d pub=%s addr=%s",
				it.GetGeneration(), key, it.GetTssAddress()))
		}
		var locals []string
		for _, lb := range localBytes {
			locals = append(locals, hex.EncodeToString(lb))
		}
		msg := fmt.Sprintf("symbol=%s localGroupPubkeys=%v chainGenerations=[%s]",
			symbol, locals, strings.Join(chainKeys, "; "))
		if len(scriptItems) > 0 && len(localHashes) > 0 {
			msg += fmt.Sprintf(" localGroupPubkeyHash160=%x chainPkScript=%x",
				localHashes[0], scriptItems[0].GetPkScript())
		}
		mismatches = append(mismatches, msg)
	}
	return mismatches
}

// isP2WPKHScript pkScript 是否是 P2WPKH（OP_0 <20 字节 hash>）。
func isP2WPKHScript(pkScript []byte) bool {
	return len(pkScript) == 22 && pkScript[0] == txscript.OP_0 && pkScript[1] == 0x14
}
