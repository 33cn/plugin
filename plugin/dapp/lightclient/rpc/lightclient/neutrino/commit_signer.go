package neutrino

import (
	"bytes"
	"fmt"
	"sync"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/eth"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
)

const (
	// commitSignatureBytesV1 mirrors the allowance chain33's Transaction.GetRealFee adds when
	// Signature is nil (300 bytes). Keeping the same number preserves the exact v1 fee quote.
	commitSignatureBytesV1 = 300
)

// commitSigner owns the three things that must move together when the commit scheme changes:
// which address/crypto pair signs, how many signature bytes the fee quote must reserve, and how
// the transaction is signed. The current implementation is the frozen v1: secp256k1 + the
// existing EncodeSignID(address type). A future scheme must add a new constructor path here,
// not infer the scheme from the address string or silently fall back to secp256k1.
type commitSigner struct {
	commitAddr  string
	addressType int32
	cryptoID    int32
	sigBytes    int

	commitKey         crypto.PrivKey
	commitKeyMu       sync.RWMutex
	initWalletKeyOnce sync.Once

	validateOnce sync.Once
	validateErr  error
}

// newCommitSigner validates the configured commit address at startup. It fails closed for
// address drivers this build cannot sign (for example a future post-quantum address), instead
// of letting submitMainChainTx build a transaction that every node will reject.
func newCommitSigner(commitAddr string) (*commitSigner, error) {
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
	switch driver.GetName() {
	case btc.NormalName, btc.MultiSignName, eth.Name:
		// v1: all three addresses are derived from a secp256k1 public key.
	default:
		return nil, fmt.Errorf("commit address %q uses unsupported address driver %q; this build only signs secp256k1 commit transactions", commitAddr, driver.GetName())
	}
	return &commitSigner{
		commitAddr:  commitAddr,
		addressType: addressType,
		cryptoID:    secp256k1.ID,
		sigBytes:    commitSignatureBytesV1,
	}, nil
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

// initWalletKey waits for the chain33 wallet to unlock, exports the commit address key and
// stores it. It holds the write lock across the wait so callers block until the key is ready,
// matching the previous initCommitKey behavior. The wallet I/O lives here so the signer owns
// the whole commit-key lifecycle; the client only supplies the running node handle.
func (s *commitSigner) initWalletKey(n *neutrinoClient) {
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
}

// EstimatedSignatureBytes is the size reserved in the fee quote before signing. It is exposed
// for tests so the size -> fee mapping can be pinned without constructing a PQ signer.
func (s *commitSigner) EstimatedSignatureBytes() int {
	return s.sigBytes
}

// EstimateFee reproduces Transaction.GetRealFee for an unsigned transaction, using the
// scheme's signature budget instead of the hard-coded 300 bytes. For v1 both are 300, so the
// quoted fee is byte-for-byte the same as before this seam was introduced.
func (s *commitSigner) EstimateFee(tx *types.Transaction, minFee int64) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("estimate commit fee: nil transaction")
	}
	sigBytes := 0
	if tx.Signature == nil {
		sigBytes = s.sigBytes
	}
	return feeForSize(types.Size(tx), sigBytes, minFee)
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

// Sign signs with the v1 scheme. The key/address pair is validated once, so a misconfigured
// commit address cannot produce a transaction whose From() is a different account.
func (s *commitSigner) Sign(tx *types.Transaction) error {
	if tx == nil {
		return fmt.Errorf("sign commit transaction: nil transaction")
	}
	key := s.getKey()
	if key == nil {
		return fmt.Errorf("sign commit transaction: commit key is not available")
	}
	if err := s.validateKey(key); err != nil {
		return err
	}
	tx.Sign(types.EncodeSignID(s.cryptoID, s.addressType), key)
	return nil
}

func (s *commitSigner) validateKey(key crypto.PrivKey) error {
	s.validateOnce.Do(func() {
		derived := address.PubKeyToAddr(s.addressType, key.PubKey().Bytes())
		if !bytes.Equal(address.FormatAddrKey(derived), address.FormatAddrKey(s.commitAddr)) {
			s.validateErr = fmt.Errorf("commit address %q is not derived from the configured secp256k1 key (derived %q)", s.commitAddr, derived)
		}
	})
	return s.validateErr
}
