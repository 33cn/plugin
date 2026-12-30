package types

import (
	"crypto/sha256"

	"github.com/33cn/chain33/types"
	"google.golang.org/protobuf/proto"
)

// DepositSignDomain 是 RGB20 充值 TSS 签名的用途标签，与 UnlockSignDomain 对称。
// 同一把 TSS 组公钥同时签充值与放弃提现消息；把用途标签写进被签字节，两类签名在任何
// 字段调整后都不会互换（例如拿一笔充值签名去解锁）。
const DepositSignDomain = "rgbx/deposit/v1"

// DepositSignDigest computes the RGB20 deposit TSS signing digest:
//
//	C = sha256(DepositSignDomain || 0x00 || types.Encode(DepositAsset{thresholdSig: nil}))
//
// Both the bridge signer and the on-chain verifier must call this function (no duplicate
// encoding logic on either side).
func DepositSignDigest(dep *DepositAsset) []byte {
	if dep == nil {
		dep = &DepositAsset{}
	}
	payload := proto.Clone(dep).(*DepositAsset)
	payload.ThresholdSig = nil

	h := sha256.New()
	h.Write([]byte(DepositSignDomain))
	h.Write([]byte{0})
	h.Write(types.Encode(payload))
	return h.Sum(nil)
}
