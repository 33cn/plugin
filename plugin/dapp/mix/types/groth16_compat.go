package types

import (
	"bytes"
	"encoding/binary"

	"github.com/consensys/gnark-crypto/ecc/bn254"
	groth16bn254 "github.com/consensys/gnark/backend/groth16/bn254"
	"github.com/pkg/errors"
)

// ReadVerifyingKeyCompatible 兼容读取 groth16 VK 字节：
//
//   - 新格式（gnark v0.9.0）：bellman 主部分（[α]1,[β]1,[β]2,[γ]2,[δ]1,[δ]2,uint32(len(Kvk)),[Kvk]1）
//   - PublicAndCommitmentCommitted + CommitmentKey
//   - 旧格式（gnark v0.5.2）：仅 bellman 主部分，与 v0.9.0 的主部分逐字节相同（旧格式是新格式的前缀）
//
// 实现策略：先尝试 v0.9.0 的标准 ReadFrom（新格式），读旧格式会在解析完主部分后
// 因缺少 PublicAndCommitmentCommitted 而返回 EOF/错误，此时回退到旧格式手动解析
// （主部分 + 空 commitment）。
//
// 返回的 VK 已通过 Precompute 计算好 e、-[δ]2、-[γ]2，可直接用于 groth16.Verify。
// mix/zksync 电路不使用 gnark commitment，故旧格式 VK 的 CommitmentKey 保持零值、
// PublicAndCommitmentCommitted 为空，Verify 中空 commitment 路径可正常通过。
func ReadVerifyingKeyCompatible(buf []byte) (*groth16bn254.VerifyingKey, error) {
	// 先尝试新格式（v0.9.0），新格式必须走标准 ReadFrom，保证行为不变
	vk := &groth16bn254.VerifyingKey{}
	if _, err := vk.ReadFrom(bytes.NewReader(buf)); err == nil {
		return vk, nil
	}

	// 旧格式（v0.5.2）：仅 bellman 主部分，无 PublicAndCommitmentCommitted / CommitmentKey
	vkOld := &groth16bn254.VerifyingKey{}
	dec := bn254.NewDecoder(bytes.NewReader(buf))
	// [α]1,[β]1,[β]2,[γ]2,[δ]1,[δ]2
	if err := dec.Decode(&vkOld.G1.Alpha); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G1.Alpha")
	}
	if err := dec.Decode(&vkOld.G1.Beta); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G1.Beta")
	}
	if err := dec.Decode(&vkOld.G2.Beta); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G2.Beta")
	}
	if err := dec.Decode(&vkOld.G2.Gamma); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G2.Gamma")
	}
	if err := dec.Decode(&vkOld.G1.Delta); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G1.Delta")
	}
	if err := dec.Decode(&vkOld.G2.Delta); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G2.Delta")
	}
	// uint32(len(Kvk)),[Kvk]1
	if err := dec.Decode(&vkOld.G1.K); err != nil {
		return nil, errors.Wrapf(err, "decode old vk G1.K")
	}
	// 旧格式到 bellman 主部分即结束，必须完整消费
	if dec.BytesRead() != int64(len(buf)) {
		return nil, errors.Errorf("old vk trailing bytes: read=%d len=%d", dec.BytesRead(), len(buf))
	}
	// 重新计算 e、-[δ]2、-[γ]2（groth16.Verify 依赖，正常 ReadFrom 会做同样的事）
	if err := vkOld.Precompute(); err != nil {
		return nil, errors.Wrapf(err, "precompute old vk")
	}
	return vkOld, nil
}

// checkProofCommitmentsLen 校验新格式 proof 中 Commitments 的声明元素数不超过缓冲区容量。
// 旧格式（Ar|Bs|Krs，无 Commitments 字段）及无法解析前缀的输入返回 nil，由原有回退逻辑处理。
func checkProofCommitmentsLen(buf []byte) error {
	dec := bn254.NewDecoder(bytes.NewReader(buf))
	var ar bn254.G1Affine
	var bs bn254.G2Affine
	var krs bn254.G1Affine
	if err := dec.Decode(&ar); err != nil {
		return nil
	}
	if err := dec.Decode(&bs); err != nil {
		return nil
	}
	if err := dec.Decode(&krs); err != nil {
		return nil
	}
	pos := int(dec.BytesRead())
	// 旧格式到 Ar|Bs|Krs 即结束；其余不足 4 字节的输入同样不会触发向量分配
	if pos >= len(buf) || len(buf)-pos < 4 {
		return nil
	}
	n := binary.BigEndian.Uint32(buf[pos : pos+4])
	// 每个 Commitment 至少占 32 字节（压缩 G1 点），按剩余长度上限校验声明值
	if uint64(n) > uint64(len(buf)-pos-4)/32 {
		return errors.Errorf("proof commitments length mismatch n=%d bufLen=%d", n, len(buf))
	}
	return nil
}

// ReadProofCompatible 兼容读取 groth16 Proof 字节：
//
//   - 新格式（gnark v0.9.0）：Ar|Bs|Krs + Commitments + CommitmentPok
//   - 旧格式（gnark v0.5.2）：Ar|Bs|Krs，与 v0.9.0 的前三部分相同（旧格式是新格式的前缀）
//
// 先尝试 v0.9.0 的标准 ReadFrom（新格式），旧格式会因缺少 Commitments 字段而 EOF/失败，
// 此时回退到旧格式手动解析（前三部分，Commitments 为空、CommitmentPok 为零点）。
// mix/zksync 电路不使用 gnark commitment，空 commitment 的 proof 可被 groth16.Verify 正常验证。
func ReadProofCompatible(buf []byte) (*groth16bn254.Proof, error) {
	// 新格式的 Commitments 计数在 Ar|Bs|Krs 之后；gnark v0.9.x 解码器会按该计数直接
	// make 切片，畸形输入可触发巨量内存分配（gnark-crypto GHSA-fj2x-735w-74vq 等未修复告警）。
	// 先校验计数不超过缓冲区可容纳的元素数，再交给标准 ReadFrom。
	if err := checkProofCommitmentsLen(buf); err != nil {
		return nil, err
	}
	// 先尝试新格式（v0.9.0）
	proof := &groth16bn254.Proof{}
	if _, err := proof.ReadFrom(bytes.NewReader(buf)); err == nil {
		return proof, nil
	}

	// 旧格式（v0.5.2）：Ar|Bs|Krs
	proofOld := &groth16bn254.Proof{}
	dec := bn254.NewDecoder(bytes.NewReader(buf))
	if err := dec.Decode(&proofOld.Ar); err != nil {
		return nil, errors.Wrapf(err, "decode old proof Ar")
	}
	if err := dec.Decode(&proofOld.Bs); err != nil {
		return nil, errors.Wrapf(err, "decode old proof Bs")
	}
	if err := dec.Decode(&proofOld.Krs); err != nil {
		return nil, errors.Wrapf(err, "decode old proof Krs")
	}
	// 旧格式到 Ar|Bs|Krs 即结束，必须完整消费
	if dec.BytesRead() != int64(len(buf)) {
		return nil, errors.Errorf("old proof trailing bytes: read=%d len=%d", dec.BytesRead(), len(buf))
	}
	return proofOld, nil
}
