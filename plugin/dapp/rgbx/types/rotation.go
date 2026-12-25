package types

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/33cn/chain33/types"
)

// ThresholdRotationApplyID returns the deterministic identifier of a threshold rotation payload:
// the lowercase hex sha256 of its protobuf encoding. Every guardian submits the identical
// payload, so they all write into one confirmation record, and the approval transaction
// references this id. The executor and the CLI both use this function.
func ThresholdRotationApplyID(apply *ThresholdRotationApply) string {
	sum := sha256.Sum256(types.Encode(apply))
	return hex.EncodeToString(sum[:])
}
