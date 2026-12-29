package types

import (
	"crypto/sha256"
	"encoding/binary"
)

// WithdrawConfirmSignDomain 是 RGB20 提现确认（Confirm.thresholdSig）的用途标签，
// 与 DepositSignDomain、UnlockSignDomain 对称。同一把 TSS 组公钥同时签充值、放弃提现与
// 提现确认；domain 前缀保证三类签名在任何字段调整后都不可互换。
const WithdrawConfirmSignDomain = "rgbx/withdraw/v1"

// WithdrawConfirmSignDigest computes the RGB20 withdrawal-confirm TSS signing digest:
//
//	C = sha256(WithdrawConfirmSignDomain || 0x00 ||
//	           uint32be(len(burnTxHash))        || burnTxHash      ||
//	           uint32be(len(btcTxid))           || btcTxid         ||
//	           uint32be(len(consignmentHash))   || consignmentHash)
//
// burnTxHash is the chain33 burn/withdraw transaction hash (32 bytes on chain).
// btcTxid is the 32-byte BTC payout transaction id in chainhash internal byte order
// (wire.MsgTx.TxHash().CloneBytes(), NOT the reversed display string).
// consignmentHash is empty (0 bytes) or sha256(consignment) (32 bytes).
//
// Length prefixes make field boundaries unambiguous and keep an empty consignmentHash
// distinct from any 32-byte value. Both the bridge signer and the on-chain verifier must
// call this function so the signed bytes are identical.
func WithdrawConfirmSignDigest(burnTxHash, btcTxid, consignmentHash []byte) []byte {
	h := sha256.New()
	h.Write([]byte(WithdrawConfirmSignDomain))
	h.Write([]byte{0})
	writeDigestField(h, burnTxHash)
	writeDigestField(h, btcTxid)
	writeDigestField(h, consignmentHash)
	return h.Sum(nil)
}

func writeDigestField(h interface{ Write([]byte) (int, error) }, field []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(field)))
	_, _ = h.Write(length[:])
	_, _ = h.Write(field)
}
