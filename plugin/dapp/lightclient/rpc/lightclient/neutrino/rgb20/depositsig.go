package rgb20

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * 已签充值的落盘产物（签名落盘、重试优先重发）。
 *
 * 背景：submitDeposit 原本每次重试都走"组 DepositAsset → TSS 签 → 提交"整条链路。这带来两个问题：
 *
 *  1. 链上深度不够时（B8：链上要求 canonical tip >= H + N - 1，而中继上链的头链只到 best - B），
 *     首笔提交注定被拒，而每次 30s 重试都会**空跑一整轮 CGGMP 签名**；
 *  2. 签名产物只存在于内存里，进程重启即丢，哪怕是"签名成功、提交瞬间失败"这种最该直接续上的情况。
 *
 * 因此把签名轮次的产出落盘：**先落盘、再提交**；重试时若已有落盘产物就只重发，省掉一轮 CGGMP 签名。
 *
 * 注意这只是**性能缓存**，不是重试的唯一依据：产物丢了（落盘失败后重启、数据目录被清、从旧快照
 * 恢复）就再签一轮 —— 充值重签是逐字节幂等的（签的是 C = sha256("rgbx/deposit/v1" || 0x00 || Encode(DepositAsset{thresholdSig:nil}))，
 * 只有金额/地址/符号/sealScript + SPV 证明，没有 nonce、时间戳或 UTXO 选择），链上还按 txid 去重兜底。
 *
 * 粒度选"完整 DepositAsset"而不是只存 thresholdSig 字节：链上验签的消息是
 * C = sha256("rgbx/deposit/v1" || 0x00 || types.Encode(DepositAsset{thresholdSig:nil}))
 * （tss.computeRgb20DepositMsg / rgbx 执行器 computeDepositSignMessage 都调用 rtypes.DepositSignDigest）
 * —— 金额、目标地址、资产符号、SPV 证明都在这个编码里。
 * 重发时若重新构造 DepositAsset（例如重新取一次 SPV，merkle 分支/高度与签名时不同），签名就对不上了；
 * 存整份对象则"签的是什么就重发什么"，不存在这个风险。
 */

// depositSigBucket 已签充值产物的顶层 bucket：key = 充值身份组合键（见 depositArtifactKey），
// value = JSON(SignedDepositArtifact)。
//
// 一笔 BTC 付款交易可能承载多个 receive（不同用户 / 不同金额 / 不同收款输出，链上去重键是
// txid+depositAddress+amount），所以 key 不能只用 txid —— 否则同一 txid 的后一笔 receive 会复用
// 前一笔的签名产物，提交到别人的 DepositAsset（甚至被链上按 txid 去重当成已消费而丢钱）。
var depositSigBucket = []byte("rgb20-deposit-sig")

// depositArtifactKey 组合键：把区分一笔 receive/claim 的全部身份字段编码进 key。
// 字符串字段用长度前缀，避免分隔符出现在字段值里时出现歧义。
func depositArtifactKey(receiveID, txid, depositAddress, assetSymbol, requestID string, amount int64) string {
	var b strings.Builder
	write := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte('|')
	}
	write(receiveID)
	write(txid)
	write(depositAddress)
	write(assetSymbol)
	write(requestID)
	b.WriteString(strconv.FormatInt(amount, 10))
	return b.String()
}

// artifactKey 从落盘产物自身的字段算 key（Put/load 用）。
func artifactKey(art *SignedDepositArtifact) string {
	if art == nil || art.Deposit == nil {
		return ""
	}
	return depositArtifactKey(art.ReceiveID, art.Txid, art.Deposit.DepositAddress,
		art.Deposit.AssetSymbol, art.Deposit.RequestId, art.Deposit.Amount)
}

// receiveArtifactKey 从 receive 记录算 key（查询/清理用）。字段顺序与 artifactKey 一致。
func receiveArtifactKey(rec *ReceiveRecord) string {
	if rec == nil {
		return ""
	}
	return depositArtifactKey(rec.ReceiveID, rec.Txid, rec.Chain33Addr,
		rec.AssetSymbol, rec.RequestID, rec.Amount)
}

// SignedDepositArtifact 一次充值签名轮次的落盘产物（可重发的完整提交对象）。
type SignedDepositArtifact struct {
	Txid      string `json:"txid"`      // 付款交易 txid（身份字段之一，冗余存一份便于排查）
	ReceiveID string `json:"receiveId"` // 桥侧 receive id
	Height    uint64 `json:"height"`    // 付款交易所在 BTC 高度（深度门控与观测用）
	SessionID string `json:"sessionId"` // 产生签名的 TSS session id（排查用）
	SignedAt  int64  `json:"signedAt"`  // 签名时间（unix 秒，排查用）
	// Deposit 签名后的完整充值对象：thresholdSig 已填，TxProof 与签名时的完全一致。
	Deposit *rtypes.DepositAsset `json:"deposit"`

	// durable 是否已落盘（纯运行时状态，不序列化）。false = 只在内存里（落盘失败），
	// 调用方必须在提交前先把落盘重试成功（见 submitDeposit）。
	durable bool
}

// DepositSignatureStore 已签充值产物存储（内存缓存 + KVStore 持久化，与 SealIndex/ReceiveStore 同构）。
type DepositSignatureStore struct {
	mu      sync.RWMutex
	store   KVStore
	metrics *bridgeMetricCounters
	// cache artifact key -> artifact
	cache map[string]*SignedDepositArtifact
}

func newDepositSignatureStore(store KVStore, metrics ...*bridgeMetricCounters) *DepositSignatureStore {
	var m *bridgeMetricCounters
	if len(metrics) > 0 {
		m = metrics[0]
	}
	s := &DepositSignatureStore{store: store, cache: make(map[string]*SignedDepositArtifact), metrics: m}
	s.load()
	return s
}

func (s *DepositSignatureStore) load() {
	type badEntry struct {
		key    []byte
		raw    []byte
		reason string
	}
	type loadedEntry struct {
		key    []byte
		raw    []byte
		art    *SignedDepositArtifact
		newKey string
	}
	var bad []badEntry
	var entries []loadedEntry
	_ = s.store.ForEach(depositSigBucket, func(k, v []byte) error {
		art := &SignedDepositArtifact{}
		if err := unmarshalJSON(v, art); err != nil || art.Deposit == nil {
			reason := "invalid artifact"
			if err != nil {
				reason = "decode: " + err.Error()
			}
			log.Error("deposit sig load: bad artifact; quarantining", "key", string(k), "err", err)
			// Collect first: ForEach holds the store's read lock, so mutation must happen after it.
			bad = append(bad, badEntry{
				key:    append([]byte(nil), k...),
				raw:    append([]byte(nil), v...),
				reason: reason,
			})
			return nil
		}
		if art.Txid == "" {
			// Legacy entries were keyed by bare txid; recover it from the key.
			art.Txid = string(k)
		}
		if art.ReceiveID == "" {
			// A legacy entry without ReceiveID cannot be safely attributed when several receives
			// share one txid; quarantine it (the receive path will re-sign idempotently).
			log.Error("deposit sig load: artifact has no receive id; quarantining", "key", string(k))
			bad = append(bad, badEntry{
				key:    append([]byte(nil), k...),
				raw:    append([]byte(nil), v...),
				reason: "missing receive id",
			})
			return nil
		}
		entries = append(entries, loadedEntry{
			key:    append([]byte(nil), k...),
			raw:    append([]byte(nil), v...),
			art:    art,
			newKey: artifactKey(art),
		})
		return nil
	})
	for _, b := range bad {
		if qerr := quarantineRecord(s.store, depositSigBucket, b.key, b.raw, b.reason); qerr != nil {
			log.Error("deposit sig quarantine failed", "key", string(b.key), "err", qerr)
			continue
		}
		if s.metrics != nil {
			s.metrics.inc(metricRecordQuarantined)
		}
	}
	// First load entries already stored under the composite key so legacy migration below can
	// detect duplicates deterministically.
	for _, e := range entries {
		if e.newKey != string(e.key) {
			continue
		}
		e.art.durable = true
		s.cache[e.newKey] = e.art
	}
	for _, e := range entries {
		if e.newKey == string(e.key) {
			continue
		}
		// Legacy entry keyed by bare txid: migrate to the composite key so later lookups/deletes
		// address it correctly. If the composite entry already exists, drop the legacy key.
		if _, exists := s.cache[e.newKey]; exists {
			if derr := s.store.Delete(depositSigBucket, e.key); derr != nil {
				log.Error("deposit sig load: drop duplicate legacy artifact", "key", string(e.key), "err", derr)
			}
			continue
		}
		perr := s.store.Put(depositSigBucket, []byte(e.newKey), e.raw)
		if perr != nil {
			log.Error("deposit sig load: migrate legacy artifact", "key", string(e.key), "err", perr)
		} else if derr := s.store.Delete(depositSigBucket, e.key); derr != nil {
			log.Error("deposit sig load: delete migrated legacy artifact", "key", string(e.key), "err", derr)
		}
		e.art.durable = perr == nil
		s.cache[e.newKey] = e.art
	}
}

// Get 取该 key 对应的已签产物；没有则返回 (nil, nil)。
func (s *DepositSignatureStore) Get(key string) (*SignedDepositArtifact, error) {
	if key == "" {
		return nil, fmt.Errorf("empty artifact key")
	}
	s.mu.RLock()
	art := s.cache[key]
	s.mu.RUnlock()
	return art, nil
}

// Put 写入产物：先放内存缓存，再尽力落盘。
//
// 落盘失败时**缓存里仍然有这份产物**（返回错误给调用方）：签名已经产出，不能因为一次写盘失败就
// 丢掉它；调用方下次调用 Put 即可重试落盘。契约：调用方在产物 durable 之前**不得提交**
// （见 submitDeposit 的"先落盘、再提交"）—— 进程若在落盘成功前重启，产物随之丢失，下一轮重签一份
// 完全相同的对象即可（重签幂等，只是白花一轮 CGGMP 签名）。
func (s *DepositSignatureStore) Put(art *SignedDepositArtifact) error {
	if art == nil || art.Txid == "" || art.ReceiveID == "" || art.Deposit == nil {
		return fmt.Errorf("invalid signed deposit artifact")
	}
	if art.SignedAt == 0 {
		art.SignedAt = time.Now().Unix()
	}
	key := artifactKey(art)
	s.mu.Lock()
	s.cache[key] = art
	s.mu.Unlock()
	return s.persist(key, art)
}

// persist 把产物写进 KVStore（已落盘则直接返回）。
func (s *DepositSignatureStore) persist(key string, art *SignedDepositArtifact) error {
	if art.durable {
		return nil
	}
	if err := s.store.Put(depositSigBucket, []byte(key), mustJSON(art)); err != nil {
		return err
	}
	art.durable = true
	return nil
}

// Delete 删除产物（铸造成功后清理，避免只增不删）。
func (s *DepositSignatureStore) Delete(key string) error {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
	return s.store.Delete(depositSigBucket, []byte(key))
}

// signedDepositMatchesReceive 复核一份已签产物确实属于当前 receive（查表后在复用前再过一遍，
// 防止 key 碰撞 / 人工修复的条目 / 同 txid 别的 receive 的产物被误用）。SealScript 只在 receive
// 已记录 invoice 脚本时核对（未记录时该字段要等侧车校验后才可知，见 resolveDepositSealScript）。
func signedDepositMatchesReceive(rec *ReceiveRecord, art *SignedDepositArtifact) bool {
	if rec == nil || art == nil || art.Deposit == nil {
		return false
	}
	d := art.Deposit
	if art.ReceiveID != rec.ReceiveID || art.Txid != rec.Txid {
		return false
	}
	if d.DepositAddress != rec.Chain33Addr || d.AssetSymbol != rec.AssetSymbol ||
		d.Amount != rec.Amount || d.RequestId != rec.RequestID {
		return false
	}
	if len(rec.RgbSealScript) > 0 && !bytes.Equal(d.SealScript, rec.RgbSealScript) {
		return false
	}
	return true
}

// Len 当前条目数（测试/观测用）。
func (s *DepositSignatureStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.cache)
}

// --- 充值重试路径的日志限流 ---

// depositNoteOnce 同一个 key 只允许报一次（30s 轮询会把同一个状态反复带回来，避免刷屏）。
// key 形如 "depth:<txid>" / "missing-sig:<txid>"：同一个 txid 的不同问题各自报一次。
type depositNoteOnce struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newDepositNoteOnce() *depositNoteOnce {
	return &depositNoteOnce{seen: make(map[string]bool)}
}

func (o *depositNoteOnce) allow(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen[key] {
		return false
	}
	o.seen[key] = true
	return true
}
