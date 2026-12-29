package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// mainChainQueryTimeout 向主链做只读查询（充值提交前的深度门控）的超时。
const mainChainQueryTimeout = 5 * time.Second

// 以下方法使 neutrinoClient 实现 rgb20.Chain33Bridge（充值侧）。

// GetMainChainHeight 返回主链最新高度。
func (n *neutrinoClient) GetMainChainHeight() int64 {
	return n.getMainChainHeight()
}

// BtcBestHeight 返回本节点 BTC 视图的 best height（中继自己的头链视图）。
//
// 用途：充值提交前的本地深度门控（rgb20/deposit.go 的 checkSubmitDepth）。这里必须与**头链提交**
// 用同一个 best：中继提交头链时只提交到 best - B（B = cfg.BlockConfirmations，见 bitcoin.go 的
// btcConfirmedHeight 与 btcwallet.go 的通知阈值），链上可见 tip 由此推出 —— 用别的来源（例如 BTC
// 全节点 RPC 高度）会得到一个与链上实际可见高度不一致的数，门控就失去意义。
//
// 取不到（neutrino 还没同步出 best block）时返回错误：门控据此 fail-closed（宁可不提交）。
func (n *neutrinoClient) BtcBestHeight() (uint64, error) {
	best := n.getBestBlock()
	if best == nil || best.Height <= 0 {
		return 0, fmt.Errorf("local btc best block not available yet")
	}
	return uint64(best.Height), nil
}

// rgbxMinConfsQuery 执行器侧返回"rgbx 最小 BTC 确认数"的查询名
// （lightclient executor/query.go 的 Query_GetRgbxMinBtcConfirmations）。
const rgbxMinConfsQuery = "GetRgbxMinBtcConfirmations"

// errRgbxMinConfsQueryUnsupported 链上的 lightclient 执行器没有这个查询（旧节点）。
// 与 btc_header_sync.go 的 errBtcAnchorQueryUnsupported 同一套判断（chain33 的 Query 对未知的
// Query_ 方法返回 ErrActionNotSupport）。
var errRgbxMinConfsQueryUnsupported = errors.New("on-chain lightclient does not support the rgbx min-confirmations query")

// RgbxMinBtcConfirmations 向主链查询 rgbx 执行器生效的最小 BTC 确认数 N（B8）。
//
// N 的单一真相在链上（`[exec.sub.rgbx].minBtcConfirmations`），中继不镜像、不自己再配一份：
// 每次都问链上（一次本地 gRPC 只读查询，代价可忽略），链改了配置重启后中继无需任何改动即跟随。
//
// 查询加超时；失败时返回错误，调用方 fail-closed（算不出 N 就不提交，绝不用猜测值去凑门控）。
func (n *neutrinoClient) RgbxMinBtcConfirmations() (uint64, error) {
	if n.mainChainGrpc == nil {
		return 0, fmt.Errorf("main chain grpc client not initialized")
	}
	ctx, cancel := context.WithTimeout(n.ctx, mainChainQueryTimeout)
	defer cancel()
	reply, err := n.mainChainGrpc.QueryChain(ctx, &types.ChainExecutor{
		Driver:   ltypes.LightclientX,
		FuncName: rgbxMinConfsQuery,
		Param:    types.Encode(&types.ReqNil{}),
	})
	if err != nil {
		if strings.Contains(err.Error(), types.ErrActionNotSupport.Error()) {
			return 0, fmt.Errorf("%w: %v", errRgbxMinConfsQueryUnsupported, err)
		}
		return 0, fmt.Errorf("query rgbx min btc confirmations: %w", err)
	}
	data := &types.Int64{}
	if err := types.Decode(reply.GetMsg(), data); err != nil {
		return 0, fmt.Errorf("decode rgbx min btc confirmations: %w", err)
	}
	if data.GetData() <= 0 {
		return 0, fmt.Errorf("invalid rgbx min btc confirmations: %d", data.GetData())
	}
	return uint64(data.GetData()), nil
}

// BuildSpvProof 构造 RGB 充值付款交易的存在性证明（SPV，对 lightclient 头）。
// 优先用 BTC 全节点 RPC（GetRawTransactionVerbose 定位区块），否则回退到钱包 pending 缓存。
func (n *neutrinoClient) BuildSpvProof(txid string) (*rgb20.SpvProof, error) {
	if txid == "" {
		return nil, fmt.Errorf("empty txid")
	}
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return nil, fmt.Errorf("invalid txid: %w", err)
	}
	// 1) 优先：全节点 RPC 定位交易所在区块。
	if n.bw != nil && n.bw.rpcClient != nil {
		if spv, err := n.buildSpvFromRPC(hash); err == nil {
			return spv, nil
		}
	}
	// 2) 回退：钱包 pending 缓存（充值交易若被跟踪）。
	if n.bw != nil {
		if pending := n.bw.pendingTxByHash(*hash); pending != nil && pending.tx != nil {
			return n.buildSpvFromPending(pending)
		}
	}
	return nil, fmt.Errorf("build spv proof: rgb deposit tx %s not found (full-node RPC or pending cache required)", txid)
}

func (n *neutrinoClient) buildSpvFromRPC(txHash *chainhash.Hash) (*rgb20.SpvProof, error) {
	verboseTx, err := n.bw.rpcClient.GetRawTransactionVerbose(txHash)
	if err != nil {
		return nil, err
	}
	if verboseTx.BlockHash == "" {
		return nil, fmt.Errorf("tx not confirmed")
	}
	blockHash, err := chainhash.NewHashFromStr(verboseTx.BlockHash)
	if err != nil {
		return nil, err
	}
	block, err := n.bw.rpcClient.GetBlockVerbose(blockHash)
	if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(verboseTx.Hex)
	if err != nil {
		return nil, err
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	txData, err := btcproof.SerializeNoWitness(&tx)
	if err != nil {
		return nil, err
	}
	coinbaseTxData, err := n.bw.rawCoinbaseTx(*blockHash)
	if err != nil {
		return nil, fmt.Errorf("fetch coinbase tx: %w", err)
	}
	if err := validateCoinbaseForBlock(block.Tx, coinbaseTxData); err != nil {
		return nil, fmt.Errorf("invalid coinbase tx: %w", err)
	}
	txs, txIndex, err := buildTxHashesFromVerbose(block.Tx, txHash.String())
	if err != nil {
		return nil, err
	}
	coinbaseBranch := merkle.GetMerkleBranch(txs, 0)
	spv := buildBtcSpv(txHash.String(), verboseTx.BlockHash, verboseTx.Time, uint64(block.Height), append([][]byte(nil), txs...), txIndex)
	return &rgb20.SpvProof{
		TxData:              txData,
		BlockHash:           verboseTx.BlockHash,
		BlockHeight:         uint64(block.Height),
		TxIndex:             txIndex,
		MerkleProof:         spv.BranchProof,
		CoinbaseTxData:      coinbaseTxData,
		CoinbaseMerkleProof: coinbaseBranch,
	}, nil
}

func (n *neutrinoClient) buildSpvFromPending(pending *btcPendingTx) (*rgb20.SpvProof, error) {
	proof, err := n.bw.buildTxExistenceProofWithCoinbase(pending)
	if err != nil {
		return nil, err
	}
	spv := proof.spv
	buf := bytes.NewBuffer(make([]byte, 0, pending.tx.SerializeSizeStripped()))
	if err := pending.tx.SerializeNoWitness(buf); err != nil {
		return nil, err
	}
	return &rgb20.SpvProof{
		TxData:              buf.Bytes(),
		BlockHash:           pending.blockHash.String(),
		BlockHeight:         uint64(pending.blockHeight),
		TxIndex:             spv.GetTxIndex(),
		MerkleProof:         spv.GetBranchProof(),
		CoinbaseTxData:      proof.coinbaseTxData,
		CoinbaseMerkleProof: proof.coinbaseMerkleProof,
	}, nil
}

// VerifyDepositSpv 签名节点独立验证充值 SPV 证明（对 lightclient 头）。
// 与 rgbx 执行器 validateBtcTxProof 的校验口径一致，供签名节点在签 C 前确认付款交易上链。
// 另加 TxData 的规范性校验（A3）：与 rgbx 侧 parseBtcTxIDStrict/parseSpendingTxStrict 同一口径，
// 解析后 reader 必须被完整消费 —— 尾部带多余字节的"另一份编码"不得被签名节点放行。
func (n *neutrinoClient) VerifyDepositSpv(proof *rtypes.BtcTxProof) error {
	_, _, err := n.VerifyDepositSpvWithConfirmations(proof)
	return err
}

// VerifyDepositSpvWithConfirmations 同 VerifyDepositSpv，并返回付款交易的规范 txid（标准显示
// 顺序 hex，与侧车 outpoint 字符串里的 txid 一致）与该头在链上 canonical lightclient 视图下的
// 确认数（tipHeight - height + 1，由 GetBtcHeader 查询返回）。签名节点用它把 consignment 的
// 收款 seal 绑定到被证明的 BTC 交易并核对确认深度；validator 节点没有本地 neutrino 视图，
// 因此深度只能来自链上 canonical 头，不能用本地 best。
func (n *neutrinoClient) VerifyDepositSpvWithConfirmations(proof *rtypes.BtcTxProof) (string, uint64, error) {
	if proof == nil || len(proof.GetTxData()) == 0 {
		return "", 0, fmt.Errorf("empty spv proof")
	}
	btcTx, err := btcproof.ParseTxStrict(proof.GetTxData())
	if err != nil {
		// A3（纵深）：btcwire 的 DeserializeNoWitness 只按需读取、不校验 reader 耗尽。
		// 给一笔已上链的支付交易追加尾部字节后，txid、merkle 证明、金额全部不变，只有
		// 原始字节变了 —— 只做 txid 口径的 SPV 会放行这类"同一笔交易的另一份编码"。
		if errors.Is(err, btcproof.ErrTxTrailingBytes) {
			return "", 0, fmt.Errorf("non-canonical spv tx data: %w", err)
		}
		return "", 0, fmt.Errorf("decode spv tx: %w", err)
	}
	header, err := n.getLightBtcHeader(proof.GetBlockHeight())
	if err != nil {
		return "", 0, err
	}
	if header.GetHash() != proof.GetBlockHash() || header.GetHeight() != proof.GetBlockHeight() {
		return "", 0, fmt.Errorf("spv header mismatch: expect hash=%s height=%d", proof.GetBlockHash(), proof.GetBlockHeight())
	}
	headerMerkleRoot, err := chainhash.NewHashFromStr(header.GetMerkleRoot())
	if err != nil {
		return "", 0, fmt.Errorf("invalid header merkle root: %w", err)
	}
	if len(proof.GetCoinbaseTxData()) == 0 {
		return "", 0, fmt.Errorf("empty coinbase tx data")
	}
	coinbaseTx, err := btcproof.ParseCoinbaseStrict(proof.GetCoinbaseTxData())
	if err != nil {
		return "", 0, fmt.Errorf("decode coinbase tx: %w", err)
	}
	txID := btcTx.TxHash()
	coinbaseTxID := coinbaseTx.TxHash()
	if err := btcproof.VerifyMerkle(txID.CloneBytes(), proof.GetTxIndex(), proof.GetMerkleProof(),
		coinbaseTxID.CloneBytes(), proof.GetCoinbaseMerkleProof(), headerMerkleRoot.CloneBytes()); err != nil {
		if errors.Is(err, btcproof.ErrMerkleRootMismatch) {
			return "", 0, fmt.Errorf("spv merkle root mismatch: %w", err)
		}
		return "", 0, fmt.Errorf("invalid spv merkle proof: %w", err)
	}
	return txID.String(), header.GetConfirmations(), nil
}

// getLightBtcHeader 从 lightclient 合约查询指定高度 BTC 头。
func (n *neutrinoClient) getLightBtcHeader(height uint64) (*ltypes.BtcHeader, error) {
	reply, err := n.mainChainGrpc.QueryChain(n.ctx, &types.ChainExecutor{
		Driver:   ltypes.LightclientX,
		FuncName: "GetBtcHeader",
		Param:    types.Encode(&ltypes.ReqGetBtcHeader{Height: height}),
	})
	if err != nil {
		return nil, err
	}
	header := &ltypes.BtcHeader{}
	if err := types.Decode(reply.GetMsg(), header); err != nil {
		return nil, err
	}
	return header, nil
}

// SubmitDeposit 提交 rgbx Deposit 交易（RGB20 分支由合约验 thresholdSig 后铸造）。
func (n *neutrinoClient) SubmitDeposit(dep *rtypes.DepositAsset) error {
	_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, dep)
	return err
}

// SignDepositMessage 执行 rgb20-deposit TSS 签名轮次，返回阈值签名（DER）。
func (n *neutrinoClient) SignDepositMessage(payload *rgb20.DepositSignPayload) ([]byte, error) {
	return n.tss.processSignRgb20Deposit(payload)
}
