package neutrino

import (
	"bytes"
	"fmt"
	"sync"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/eth"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
)

const (
	// commitSignatureBytesV1 mirrors the allowance chain33's Transaction.GetRealFee adds when
	// Signature is nil (300 bytes). Keeping the same number preserves the exact v1 fee quote.
	commitSignatureBytesV1 = 300
)

// commitSigner pins the signing scheme independently of the BTC and RGBX protocols.
type commitSigner struct {
	commitAddr  string
	addressType int32
	cryptoID    int32
	sigBytes    int

	commitKey         crypto.PrivKey
	commitKeyMu       sync.RWMutex
	initWalletKeyOnce sync.Once

	walletSign func(*types.Transaction) error
}

func newCommitSigner(commitAddr string) (*commitSigner, error) {
	return configuredCommitSigner(commitAddr, secp256k1.Name, "")
}

func configuredCommitSigner(commitAddr, scheme, keyHex string) (*commitSigner, error) {
	if scheme == "" {
		scheme = secp256k1.Name
	}
	if commitAddr == "" {
		return nil, fmt.Errorf("commit address is empty")
	}
	addressType, err := address.GetAddressType(commitAddr)
	if err != nil {
		return nil, fmt.Errorf("commit address %q: %w", commitAddr, err)
	}
	driver, err := address.LoadDriver(addressType, -1)
	if err != nil {
		return nil, fmt.Errorf("commit address %q type %d: %w", commitAddr, addressType, err)
	}
	s := &commitSigner{commitAddr: commitAddr, addressType: addressType}
	switch {
	case scheme == secp256k1.Name && (driver.GetName() == btc.NormalName || driver.GetName() == btc.MultiSignName || driver.GetName() == eth.Name):
		s.cryptoID, s.sigBytes = secp256k1.ID, commitSignatureBytesV1
	case scheme == leansphincs.Name && addressType == pq.AddressID:
		s.cryptoID, s.sigBytes = leansphincs.ID, leansphincs.SigSize
		if _, _, ok := types.SignSizeHint("", s.account().SignID); !ok {
			return nil, fmt.Errorf("missing leansphincs driver")
		}
	default:
		return nil, fmt.Errorf("unsupported address driver %q for commitSignType %q", driver.GetName(), scheme)
	}
	if keyHex != "" {
		_, key, err := getPrivKey(scheme, keyHex)
		if err != nil {
			return nil, err
		}
		if err = s.account().ValidateKey(key); err != nil {
			return nil, err
		}
		s.setKey(key)
	}
	return s, nil
}

func (s *commitSigner) account() chain33tx.Account {
	return chain33tx.Account{SignID: types.EncodeSignID(s.cryptoID, s.addressType), Address: s.commitAddr}
}

// setKey stores the commit private key loaded from the CommitKey config. The async wallet
// export uses the same field and is serialized by the same mutex.
func (s *commitSigner) setKey(key crypto.PrivKey) {
	s.commitKeyMu.Lock()
	defer s.commitKeyMu.Unlock()
	s.commitKey = key
}

func (s *commitSigner) getKey() crypto.PrivKey {
	s.commitKeyMu.RLock()
	defer s.commitKeyMu.RUnlock()
	return s.commitKey
}

// PQ membership can be checked even while locked. Only the wallet may
// consume its signing budget; never export or cache a PQ wallet seed.
func (s *commitSigner) initWalletKey(n *neutrinoClient) error {
	if s.getKey() != nil {
		return nil
	}
	if s.cryptoID == leansphincs.ID {
		msg, err := n.chain33Api.ExecWalletFunc("wallet", "WalletGetAccountList", &types.ReqAccountList{WithoutBalance: true})
		if err != nil {
			return err
		}
		list, _ := msg.(*types.WalletAccounts)
		for _, w := range list.GetWallets() {
			if w.GetAcc().GetAddr() == s.commitAddr {
				s.walletSign = func(tx *types.Transaction) error { return s.signWithWallet(n, tx) }
				return nil
			}
		}
		return fmt.Errorf("pq-v2 commit account %q not found in wallet", s.commitAddr)
	}
	// Keep the legacy wallet export path for secp256k1 only.
	s.initWalletKeyOnce.Do(func() {
		s.commitKeyMu.Lock()
		go func() {
			defer s.commitKeyMu.Unlock()
			ticker := time.NewTicker(time.Second * 3)
			defer ticker.Stop()
			for {
				select {
				case <-n.ctx.Done():
					return
				case <-ticker.C:
					resp, err := n.chain33Api.ExecWalletFunc("wallet", "GetWalletStatus", &types.ReqNil{})
					if err != nil {
						log.Error("getKeyFromWallet", "GetWalletStatus err", err)
						continue
					}
					if !resp.(*types.WalletStatus).GetIsHasSeed() {
						log.Info("getKeyFromWallet, wait wallet save seed...")
						continue
					}
					if resp.(*types.WalletStatus).GetIsWalletLock() {
						log.Info("getKeyFromWallet, wait wallet unlock...")
						continue
					}
					resp, err = n.chain33Api.ExecWalletFunc("wallet", "DumpPrivkey", &types.ReqString{Data: s.commitAddr})
					if err != nil {
						log.Error("getKeyFromWallet", "addr", s.commitAddr, "dump priv key err", err)
						continue
					}
					_, key, err := getPrivKey(secp256k1.Name, resp.(*types.ReplyString).Data)
					if err != nil {
						log.Error("getKeyFromWallet", "addr", s.commitAddr, "getPrivKey err", err)
						continue
					}
					s.commitKey = key
					return
				}
			}
		}()
	})
	return nil
}

func (s *commitSigner) signWithWallet(n *neutrinoClient, tx *types.Transaction) error {
	// SignRawTx rewrites expiry from a duration. Don't change an absolute expiry.
	if tx.Expire != 0 {
		return fmt.Errorf("PQ wallet commit requires zero expiry")
	}
	reply, err := n.chain33Api.ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{Addr: s.commitAddr, AddressID: s.addressType, Expire: "0", Fee: tx.Fee, TxHex: common.ToHex(types.Encode(tx))})
	if err != nil {
		return err
	}
	signed, _ := reply.(*types.ReplySignRawTx)
	raw, err := common.FromHex(signed.GetTxHex())
	if err != nil {
		return err
	}
	var out types.Transaction
	if err = types.Decode(raw, &out); err != nil {
		return err
	}
	// The core wallet may raise Fee. All other signed fields must be identical.
	sig := out.Signature
	out.Signature = nil
	expected := types.CloneTx(tx)
	defer types.FreeTx(expected)
	expected.Fee = out.Fee
	if out.Fee < tx.Fee || !bytes.Equal(types.Encode(expected), types.Encode(&out)) || sig.GetTy() != s.account().SignID {
		return types.ErrSign
	}
	out.Signature = sig
	if !out.CheckSign(-1) || out.From() != s.commitAddr {
		return types.ErrSign
	}
	tx.Signature = sig
	tx.Fee = out.Fee
	return nil
}

func (s *commitSigner) EstimatedSignatureBytes() int { return s.sigBytes }

func (s *commitSigner) EstimateFee(tx *types.Transaction, minFee int64) (int64, error) {
	return chain33tx.Quote(tx, s.account().SignID, minFee)
}

// feeForSize is pure so tests can pin both the v1 quote and a synthetic post-quantum-size
// signature (7,740 bytes -> 9 fee segments) without a live signer.
func feeForSize(txSize, sigBytes int, minFee int64) (int64, error) {
	if sigBytes > 0 {
		txSize += sigBytes
	}
	if txSize > types.MaxTxSize {
		return 0, types.ErrTxMsgSizeTooBig
	}
	return int64(txSize/1000+1) * minFee, nil
}

// Sign rechecks the current key on every call, including after rotation.
func (s *commitSigner) Sign(tx *types.Transaction) error {
	if tx == nil || tx.Signature != nil || tx.GroupCount != 0 || len(tx.Header) != 0 || len(tx.Next) != 0 {
		return types.ErrInvalidParam
	}
	if s.walletSign != nil {
		return s.walletSign(tx)
	}
	key := s.getKey()
	if err := s.account().ValidateKey(key); err != nil {
		return err
	}
	return tx.SignTx(s.account().SignID, key)
}

func (n *neutrinoClient) signCommitTx(tx *types.Transaction) error {
	s := n.commitSigner
	if s.cryptoID == leansphincs.ID {
		if err := n.requireMainChainForkActiveForFork(types.ForkQuantumV1); err != nil {
			return err
		}
	} else {
		// A disabled sunset is normal, not an unavailable executor. Don't cache
		// this check across the boundary or wait for a disabled fork to activate.
		status := n.mainChainForkGateFor().query(n.ctx, types.ForkQuantumSunset)
		if status.Err != nil {
			return status.waitingError()
		}
		if status.Active {
			return types.ErrQuantumSunset
		}
	}
	fees, err := chain33tx.GRPCFees(n.ctx, n.mainChainGrpc)
	if err != nil {
		return err
	}
	// As in v1 replace the unsigned CreateTransaction quote, not an EVM gas budget.
	tx.Fee, err = s.EstimateFee(tx, fees.Rate)
	if err != nil {
		return err
	}
	if tx.ChainID != fees.ChainID {
		return types.ErrTxChainID
	}
	if fees.Max > 0 && tx.Fee > fees.Max {
		return types.ErrTxFeeTooHigh
	}
	if err = s.Sign(tx); err != nil {
		return err
	}
	return fees.Verify(tx, s.account())
}
