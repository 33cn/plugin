// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package signatory

import (
	"encoding/hex"
	"math"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	_ "github.com/33cn/chain33/system/address"
	_ "github.com/33cn/chain33/system/crypto/leansphincs"
	_ "github.com/33cn/chain33/system/crypto/secp256k1"
	cty "github.com/33cn/chain33/system/dapp/coins/types"
	"github.com/33cn/chain33/types"
	tokenty "github.com/33cn/plugin/plugin/dapp/token/types"
)

// Signatory 签名密钥
type Signatory struct {
	Privkey    string
	SignID     int32
	ChainID    int32
	MinFeeRate int64
	MaxTxFee   int64
}

const coinExec = "coins"
const coinPrecision = int64(1e8)

// Echo echo
func (*Signatory) Echo(in *string, out *interface{}) error {
	if in == nil {
		return types.ErrInvalidParam
	}
	*out = *in
	return nil
}

// TokenFinish token创建完成
type TokenFinish struct {
	OwnerAddr string `json:"ownerAddr"`
	Symbol    string `json:"symbol"`
}

// SignApprove 完成签名
func (signatory *Signatory) SignApprove(in *TokenFinish, out *interface{}) error {
	if in == nil {
		return types.ErrInvalidParam
	}
	if len(in.OwnerAddr) == 0 || len(in.Symbol) == 0 || len(in.Symbol) > tokenty.TokenSymbolLenLimit {
		return types.ErrInvalidParam
	}
	if err := address.CheckAddress(in.OwnerAddr, -1); err != nil {
		return err
	}
	v := &tokenty.TokenFinishCreate{Symbol: in.Symbol, Owner: in.OwnerAddr}
	finish := &tokenty.TokenAction{
		Ty:    tokenty.TokenActionFinishCreate,
		Value: &tokenty.TokenAction_TokenFinishCreate{TokenFinishCreate: v},
	}

	return signatory.sign(&types.Transaction{
		Execer: []byte(tokenty.TokenX), Payload: types.Encode(finish), To: address.ExecAddress(tokenty.TokenX),
	}, out)
}

// SignTransfer signs the original one-BTY fee subsidy, not an arbitrary raw tx.
func (s *Signatory) SignTransfer(in *string, out *interface{}) error {
	if in == nil || *in == "" {
		return types.ErrInvalidParam
	}
	if err := address.CheckAddress(*in, -1); err != nil {
		return err
	}
	transfer := &cty.CoinsAction{
		Ty: cty.CoinsActionTransfer,
		Value: &cty.CoinsAction_Transfer{Transfer: &types.AssetsTransfer{
			Amount: coinPrecision, To: *in, Note: []byte("transfer 1 bty by signatory-server"),
		}},
	}
	return s.sign(&types.Transaction{
		Execer: []byte(coinExec), Payload: types.Encode(transfer), To: *in,
	}, out)
}

// Validate checks the server-controlled signing policy before accepting requests.
func (s *Signatory) Validate() error {
	_, _, err := s.signingKey()
	return err
}

func (s *Signatory) signingKey() (int32, crypto.PrivKey, error) {
	id := s.SignID
	if id == 0 {
		id = types.SECP256K1 // legacy configuration, not a fallback for unknown types
	}
	if id != types.SECP256K1 && id != types.EncodeSignID(types.PQCryptoID, types.PQAddressID) {
		return 0, nil, types.ErrNotSupport
	}
	if s.MinFeeRate < 0 || s.MinFeeRate > math.MaxInt64/(types.MaxTxSize/1000+1) || s.MaxTxFee < 0 {
		return 0, nil, types.ErrInvalidParam
	}
	driver, err := crypto.Load(types.GetSignName("", int(id)), -1)
	if err != nil {
		return 0, nil, err
	}
	seed, err := common.FromHex(s.Privkey)
	if err != nil {
		return 0, nil, types.ErrInvalidParam
	}
	key, err := driver.PrivKeyFromBytes(seed)
	return id, key, err
}

func (s *Signatory) sign(tx *types.Transaction, out *interface{}) error {
	if out == nil {
		return types.ErrInvalidParam
	}
	if tx.GroupCount != 0 || len(tx.Header) != 0 || len(tx.Next) != 0 {
		return types.ErrNotSupport
	}
	id, key, err := s.signingKey()
	if err != nil {
		return err
	}
	rate := s.MinFeeRate
	if rate == 0 {
		rate = types.DefaultMinFee
	}
	tx.ChainID, tx.Nonce = s.ChainID, crypto.CRandInt63()
	tx.Signature = &types.Signature{Ty: id}
	tx.Fee, err = tx.GetRealFee(rate)
	if err != nil {
		return err
	}
	if s.MaxTxFee > 0 && tx.Fee > s.MaxTxFee {
		return types.ErrTxFeeTooHigh
	}
	if err := tx.SignTx(id, key); err != nil {
		return err
	}
	// The driver hint includes headroom. Never mutate a signed transaction or
	// spend a second PQ signature to trim that allowance.
	need, err := tx.GetRealFee(rate)
	if err != nil {
		return err
	}
	if tx.Fee < need {
		return types.ErrTxFeeTooLow
	}
	if !tx.CheckSign(-1) {
		return types.ErrSign
	}
	*out = hex.EncodeToString(types.Encode(tx))
	return nil
}
