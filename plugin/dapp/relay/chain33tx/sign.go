// Package chain33tx signs single, native Chain33 transactions. It never signs
// bridge attestations or translates an account to an external-chain address.
package chain33tx

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
)

// Account pins both the algorithm and address before key import/restore. Only
// the historical secp256k1/BTC default may omit an expected address.
type Account struct {
	SignID  int32
	Address string
}

func NewAccount(scheme, expected string) (Account, error) {
	switch scheme {
	case "", secp256k1.Name:
		if expected != "" {
			if err := LegacyRecipient(expected); err != nil {
				return Account{}, err
			}
		}
		return Account{SignID: types.EncodeSignID(secp256k1.ID, btc.NormalAddressID), Address: expected}, nil
	case leansphincs.Name:
		if expected == "" {
			return Account{}, fmt.Errorf("leansphincs requires an explicit pq-v2 account")
		}
		id, err := address.GetAddressType(expected)
		if err != nil || id != pq.AddressID {
			return Account{}, fmt.Errorf("expected a pq-v2 account")
		}
		return Account{SignID: types.EncodeSignID(leansphincs.ID, pq.AddressID), Address: expected}, nil
	default:
		return Account{}, fmt.Errorf("unsupported Chain33 sign type %q", scheme)
	}
}

func (a Account) LoadKey(raw []byte) (crypto.PrivKey, error) {
	driver, err := crypto.Load(types.GetSignName("", int(a.SignID)), -1)
	if err != nil {
		return nil, err
	}
	key, err := driver.PrivKeyFromBytes(raw)
	if err != nil {
		return nil, err
	}
	if err = a.ValidateKey(key); err != nil {
		return nil, err
	}
	return key, nil
}

func (a Account) ValidateKey(key crypto.PrivKey) error {
	switch key.(type) {
	case leansphincs.PrivKeyLeansphincs:
		if a.SignID != types.EncodeSignID(leansphincs.ID, pq.AddressID) || a.Address == "" {
			return fmt.Errorf("PQ key requires explicit leansphincs/pq-v2 account")
		}
	case secp256k1.PrivKeySecp256k1:
		if types.ExtractCryptoID(a.SignID) != secp256k1.ID {
			return types.ErrSign
		}
	default:
		return fmt.Errorf("unsupported or missing Chain33 private key")
	}
	if err := types.CheckSignAddress(&types.Signature{Ty: a.SignID, Pubkey: key.PubKey().Bytes()}); err != nil {
		return err
	}
	derived := address.PubKeyToAddr(types.ExtractAddressID(a.SignID), key.PubKey().Bytes())
	if a.Address != "" && !bytes.Equal(address.FormatAddrKey(derived), address.FormatAddrKey(a.Address)) {
		return fmt.Errorf("Chain33 address %q is not derived from configured key", a.Address)
	}
	return nil
}

// Fees are retrieved from the target, not from an unrelated local wallet.
type Fees struct {
	ChainID   int32
	Rate, Max int64
}

func fees(id int32, minRate, proper, maxFee int64) (Fees, error) {
	if minRate <= 0 || proper <= 0 || maxFee < 0 {
		return Fees{}, fmt.Errorf("invalid Chain33 fee parameters")
	}
	return Fees{id, max(minRate, proper), maxFee}, nil
}

func GRPCFees(ctx context.Context, c types.Chain33Client) (Fees, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cfg, err := c.GetChainConfig(ctx, &types.ReqNil{})
	if err != nil {
		return Fees{}, err
	}
	p, err := c.GetProperFee(ctx, &types.ReqProperFee{})
	if err != nil {
		return Fees{}, err
	}
	return fees(cfg.GetChainID(), cfg.GetMinTxFeeRate(), p.GetProperFee(), cfg.GetMaxTxFee())
}

func JSONFees(url string) (Fees, error) {
	c, err := jsonclient.New("Chain33", url, true)
	if err != nil {
		return Fees{}, err
	}
	var cfg rpctypes.ChainConfigInfo
	if err = c.Call("Chain33.GetChainConfig", &types.ReqNil{}, &cfg); err != nil {
		return Fees{}, err
	}
	var p rpctypes.ReplyProperFee
	if err = c.Call("Chain33.GetProperFee", &types.ReqProperFee{}, &p); err != nil {
		return Fees{}, err
	}
	return fees(cfg.ChainID, cfg.MinTxFeeRate, p.ProperFee, cfg.MaxTxFee)
}

// Quote keeps the legacy 300-byte allowance. Never silently apply it to PQ.
func Quote(tx *types.Transaction, signID int32, rate int64) (int64, error) {
	if tx == nil || rate <= 0 || rate > math.MaxInt64/(types.MaxTxSize/1000+1) {
		return 0, types.ErrInvalidParam
	}
	if tx.Signature != nil {
		return tx.GetRealFee(rate)
	}
	if types.ExtractCryptoID(signID) == secp256k1.ID {
		return tx.GetRealFee(rate)
	}
	if signID != types.EncodeSignID(leansphincs.ID, pq.AddressID) {
		return 0, types.ErrSign
	}
	if _, _, ok := types.SignSizeHint(string(tx.Execer), signID); !ok {
		return 0, fmt.Errorf("missing leansphincs signature size hint")
	}
	tmp := types.CloneTx(tx)
	defer types.FreeTx(tmp)
	tmp.Signature = &types.Signature{Ty: signID}
	return tmp.GetRealFee(rate)
}

// Prepare preserves a caller's higher fee (e.g. the EVM execution budget).
func (f Fees) Prepare(tx *types.Transaction, signID int32) error {
	if tx == nil || tx.Signature != nil || tx.GroupCount != 0 || len(tx.Header) != 0 || len(tx.Next) != 0 || tx.Fee < 0 {
		return fmt.Errorf("expected a single unsigned Chain33 transaction")
	}
	if tx.ChainID != f.ChainID {
		return types.ErrTxChainID
	}
	fee, err := Quote(tx, signID, f.Rate)
	if err != nil {
		return err
	}
	fee = max(tx.Fee, fee)
	if f.Max > 0 && fee > f.Max {
		return types.ErrTxFeeTooHigh
	}
	tx.Fee = fee
	return nil
}

// Verify uses the final encoding; -1 checks the cryptography independently
// of this process's local driver heights. Admission is on the target chain.
func (f Fees) Verify(tx *types.Transaction, a Account) error {
	if tx == nil || tx.Signature == nil || tx.Signature.Ty != a.SignID || !tx.CheckSign(-1) {
		return types.ErrSign
	}
	if tx.ChainID != f.ChainID {
		return types.ErrTxChainID
	}
	if a.Address != "" && !bytes.Equal(address.FormatAddrKey(tx.From()), address.FormatAddrKey(a.Address)) {
		return types.ErrSign
	}
	fee, err := Quote(tx, a.SignID, f.Rate)
	if err != nil {
		return err
	}
	if tx.Fee < fee {
		return types.ErrTxFeeTooLow
	}
	if f.Max > 0 && tx.Fee > f.Max {
		return types.ErrTxFeeTooHigh
	}
	return nil
}

func (f Fees) Sign(tx *types.Transaction, a Account, key crypto.PrivKey) error {
	if err := a.ValidateKey(key); err != nil {
		return err
	}
	if err := f.Prepare(tx, a.SignID); err != nil {
		return err
	}
	if err := tx.SignTx(a.SignID, key); err != nil {
		return err
	}
	return f.Verify(tx, a)
}

// SignLegacyEVM is only for the deployed Oracle/validator paths which bind
// the outer account to the legacy ECDSA identity. Quote once before signing;
// multi-node broadcast must reuse that exact transaction.
func SignLegacyEVM(tx *types.Transaction, key crypto.PrivKey, urls ...string) error {
	a := Account{SignID: types.SECP256K1}
	if err := a.ValidateKey(key); err != nil {
		return fmt.Errorf("legacy EVM bridge requires secp256k1: %w", err)
	}
	if len(urls) == 0 {
		return fmt.Errorf("no Chain33 fee endpoint")
	}
	var last error
	for _, url := range urls {
		f, err := JSONFees(url)
		if err != nil {
			last = err
			continue
		}
		return f.Sign(tx, a, key)
	}
	return last
}
