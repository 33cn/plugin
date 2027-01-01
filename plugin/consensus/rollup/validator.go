package rollup

import (
	"bytes"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/crypto/bls"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
)

type validator struct {
	lock             sync.RWMutex
	enable           bool
	commitRoundIndex int32
	blsKey           crypto.PrivKey
	submitter
	validators map[string]int
	valPubHash []byte
	blsDriver  crypto.Crypto
	status     *rtypes.RollupStatus
	exit       chan struct{}
	exitOnce   sync.Once
}

// The submitter pays the outer network fee. It is not a validator credential.
type submitter struct {
	key        crypto.PrivKey
	signID     int32
	commitAddr string
	pqUsed     uint64 // owned by handleCommit; includes failed submissions/retries
}

func loadKey(name, encoded string) (crypto.PrivKey, error) {
	driver, err := crypto.Load(name, -1)
	if err != nil {
		return nil, err
	}
	raw, err := common.FromHex(encoded)
	if err != nil || len(raw) != 32 || bytes.Equal(raw, make([]byte, 32)) {
		return nil, errors.New("rollup: invalid key encoding")
	}
	key, err := driver.PrivKeyFromBytes(raw)
	if err != nil || !bytes.Equal(key.Bytes(), raw) {
		return nil, errors.New("rollup: invalid key for selected driver")
	}
	return key, nil
}

func newSubmitter(cfg Config, auth crypto.PrivKey) (submitter, error) {
	var sub submitter
	addrID, cryptoID := cfg.AddressID, int32(secp256k1.ID)
	if cfg.SubmitSignType == "" {
		if cfg.SubmitKey != "" || cfg.SubmitAccount != "" || cfg.SubmitPQUsed != nil {
			return sub, errors.New("rollup: set submitSignType explicitly")
		}
		sub.key = auth
	} else {
		switch cfg.SubmitSignType {
		case leansphincs.Name:
			if cfg.SubmitPQUsed == nil || *cfg.SubmitPQUsed >= leansphincs.MaxSignatures {
				return sub, errors.New("rollup: supply a known submitPQUsed bound or rotate to a fresh PQ key")
			}
			if addrID != 0 && addrID != types.PQAddressID {
				return sub, errors.New("rollup: leansphincs requires pq-v2 addressID 5")
			}
			sub.pqUsed = *cfg.SubmitPQUsed
			addrID, cryptoID = types.PQAddressID, types.PQCryptoID
		case secp256k1.Name:
			if cfg.SubmitAccount != "" {
				id, err := address.GetAddressType(cfg.SubmitAccount)
				if err != nil || (addrID != 0 && id != addrID) {
					return sub, errors.New("rollup: submitAccount address type mismatch")
				}
				addrID = id
			}
			if cfg.SubmitPQUsed != nil {
				return sub, types.ErrInvalidParam
			}
		default:
			return sub, errors.New("rollup: submitSignType must be secp256k1 or leansphincs")
		}
		var err error
		sub.key, err = loadKey(cfg.SubmitSignType, cfg.SubmitKey)
		if err != nil {
			return sub, err
		}
		if bytes.Equal(auth.Bytes(), sub.key.Bytes()) {
			return sub, errors.New("rollup: use an independent submit key, not the validator seed")
		}
	}
	if !address.IsValidAddressID(addrID) {
		return sub, types.ErrInvalidParam
	}
	sub.signID = types.EncodeSignID(cryptoID, addrID)
	pub := sub.key.PubKey().Bytes()
	if err := types.CheckSignAddress(&types.Signature{Ty: sub.signID, Pubkey: pub}); err != nil {
		return sub, err
	}
	sub.commitAddr = address.PubKeyToAddr(addrID, pub)
	if cfg.SubmitAccount != "" && cfg.SubmitAccount != sub.commitAddr {
		return sub, errors.New("rollup: submitAccount does not match selected key and sign type")
	}
	return sub, nil
}

func (v *validator) init(cfg Config, valPubs *rtypes.ValidatorPubs, status *rtypes.RollupStatus) error {
	auth, err := loadKey(secp256k1.Name, cfg.AuthKey)
	if err != nil {
		return err
	}
	if cfg.AuthAccount != "" {
		id, err := address.GetAddressType(cfg.AuthAccount)
		if err != nil || id == types.PQAddressID || !address.CanPubKeyToAddr(id) || address.PubKeyToAddr(id, auth.PubKey().Bytes()) != cfg.AuthAccount {
			return errors.New("rollup: authAccount must match the legacy validator seed")
		}
		if cfg.SubmitSignType == "" {
			cfg.AddressID = id
		}
	}
	v.submitter, err = newSubmitter(cfg, auth)
	if err != nil {
		return err
	}
	v.exit = make(chan struct{})
	v.blsDriver, v.blsKey = bls.MustPrivKeyFromBytes(auth.Bytes())
	v.updateValidators(valPubs)
	v.updateRollupStatus(status)
	return nil
}

func (v *validator) isMyCommitTurn(maxCommitInterval int64) (int64, bool) {

	v.lock.RLock()
	defer v.lock.RUnlock()

	if !v.enable || len(v.validators) == 0 {
		return -1, false
	}
	nextCommitRound := v.status.GetCommitRound() + 1
	roundIdx := int32(nextCommitRound % int64(len(v.validators)))

	if v.commitRoundIndex == roundIdx {
		return nextCommitRound, true
	}

	// 首次提交不检查超时
	if nextCommitRound <= 1 {
		return -1, false
	}

	waitTime := types.Now().Unix() - v.status.Timestamp
	// 预计超时情况, 触发由上一个提交者代理提交
	if waitTime >= maxCommitInterval+120 && v.status.CommitAddr == v.commitAddr {
		return nextCommitRound, true
	}

	// 超时情况, 任意其他节点代理提交
	if waitTime >= maxCommitInterval+300 {
		return nextCommitRound, true
	}

	return -1, false
}

func (v *validator) updateRollupStatus(status *rtypes.RollupStatus) {

	v.lock.Lock()
	defer v.lock.Unlock()

	v.status = status
}

func (v *validator) getValidatorCount() int {
	v.lock.RLock()
	defer v.lock.RUnlock()
	return len(v.validators)
}

func (v *validator) updateValidators(valPubs *rtypes.ValidatorPubs) {
	v.lock.Lock()
	defer v.lock.Unlock()

	hash := common.Sha256(types.Encode(valPubs))
	// 数据没有变更, 直接返回
	if bytes.Equal(v.valPubHash, hash) {
		return
	}
	// 更新验证节点
	v.valPubHash = hash
	v.validators = make(map[string]int, len(valPubs.GetBlsPubs()))

	for _, pub := range valPubs.GetBlsPubs() {
		pub = rtypes.FormatHexPubKey(pub)
		if _, seen := v.validators[pub]; !seen {
			v.validators[pub] = len(v.validators)
		}
	}

	blsPub := hex.EncodeToString(v.blsKey.PubKey().Bytes())
	idx, ok := v.validators[blsPub]
	v.enable = ok
	v.commitRoundIndex = int32(idx)
	rlog.Info("updateValidators", "blsPub", blsPub, "isValidator", ok, "idx", idx)
	if !v.enable {
		v.exitOnce.Do(func() { close(v.exit) })
	}
}

func (v *validator) validateSignMsg(sign *rtypes.ValidatorSignMsg) bool {

	if len(sign.GetMsgHash()) != 32 || sign.CommitRound <= 0 || len(sign.PubKey) != bls.BLSPublicKeyLength || len(sign.Signature) != bls.BLSSignatureLength {
		return false
	}
	v.lock.RLock()
	defer v.lock.RUnlock()
	pub := hex.EncodeToString(sign.PubKey)

	_, ok := v.validators[pub]
	if !ok {
		rlog.Error("validateSignMsg invalid node", "round", sign.CommitRound, "pub", pub)
		return false
	}

	if err := v.blsDriver.Validate(sign.MsgHash, sign.PubKey, sign.Signature); err != nil {
		rlog.Error("validateSignMsg invalid sign",
			"round", sign.CommitRound, "pub", pub, "err", err)
		return false
	}
	return true
}

func (v *validator) sign(round int64, batch *rtypes.BlockBatch) *rtypes.ValidatorSignMsg {

	msg := common.Sha256(types.Encode(batch))
	sign := &rtypes.ValidatorSignMsg{}
	sign.Signature = v.blsKey.Sign(msg).Bytes()
	sign.PubKey = v.blsKey.PubKey().Bytes()
	sign.CommitRound = round
	sign.MsgHash = msg

	return sign
}

type aggreSignFunc = func(set *validatorSignMsgSet) (pubs [][]byte, aggreSign []byte)

func (v *validator) aggregateSign(set *validatorSignMsgSet) (pubs [][]byte, aggreSign []byte) {

	if set == nil || set.self == nil {
		return nil, nil
	}
	v.lock.RLock()
	defer v.lock.RUnlock()
	if !v.enable || !bytes.Equal(set.self.PubKey, v.blsKey.PubKey().Bytes()) {
		return nil, nil
	}
	threshold := len(v.validators)*2/3 + 1
	if threshold > maxProofKeys {
		return nil, nil
	}
	seen := make(map[string]bool, threshold)
	var signs []crypto.Signature
	// Incoming signatures were checked on receipt. Recheck membership against
	// one current snapshot and never count the local signature twice.
	add := func(msg *rtypes.ValidatorSignMsg) bool {
		if msg == nil || msg.CommitRound != set.self.CommitRound || !bytes.Equal(msg.MsgHash, set.self.MsgHash) ||
			len(msg.Signature) != bls.BLSSignatureLength || len(msg.PubKey) != bls.BLSPublicKeyLength {
			return false
		}
		pub := hex.EncodeToString(msg.PubKey)
		if _, ok := v.validators[pub]; !ok || seen[pub] {
			return false
		}
		sig, err := v.blsDriver.SignatureFromBytes(msg.Signature)
		if err != nil {
			return false
		}
		seen[pub] = true
		pubs = append(pubs, msg.PubKey)
		signs = append(signs, sig)
		return true
	}
	if !add(set.self) {
		return nil, nil
	}
	others := set.others[:0]
	for _, msg := range set.others {
		if add(msg) {
			others = append(others, msg)
		}
	}
	set.others = others
	if len(signs) < threshold {
		return nil, nil
	}
	agg, err := v.blsDriver.(crypto.AggregateCrypto).Aggregate(signs[:threshold])
	if err != nil {
		return nil, nil
	}
	return pubs[:threshold], agg.Bytes()
}
