package wallet

import (
	"errors"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
)

var errStopRenewal = errors.New("ticket: legacy renewal stopped; settle and migrate before ForkQuantumSunset")

func (policy *ticketPolicy) signingKey(addr string, height int64) (crypto.PrivKey, int32, error) {
	op := policy.getWalletOperate()
	ok, err := op.CheckWalletStatus()
	if !ok && err != types.ErrOnlyTicketUnLocked {
		if err == nil {
			err = types.ErrWalletIsLocked
		}
		return nil, 0, err
	}
	signID, err := ty.TicketSignID(addr)
	if err != nil {
		return nil, 0, err
	}
	id := types.ExtractAddressID(signID)
	if id == pq.AddressID && !ok {
		return nil, 0, types.ErrOnlyTicketUnLocked
	}
	if err := ty.CheckTicketSigner(policy.getAPI().GetConfig(), height, signID, false); err != nil {
		return nil, 0, err
	}
	priv, err := op.GetPrivKeyByAddr(addr)
	if err != nil {
		return nil, 0, err
	}
	// Both seeds have the same length. Never infer their type from bytes.
	switch priv.(type) {
	case leansphincs.PrivKeyLeansphincs:
		if id != pq.AddressID {
			return nil, 0, ty.ErrTicketIdentity
		}
	case secp256k1.PrivKeySecp256k1:
		if id == pq.AddressID || op.GetSignType() != types.SECP256K1 {
			return nil, 0, ty.ErrTicketIdentity
		}
	default:
		return nil, 0, types.ErrNotSupport
	}
	if address.PubKeyToAddr(id, priv.PubKey().Bytes()) != addr {
		return nil, 0, ty.ErrTicketIdentity
	}
	return priv, id, nil
}

// LegacyMiningKey is local only, not registered under On_* with ExecWallet.
// Obtain the key only for the winning ticket; recheck wallet lock and identity.
func (policy *ticketPolicy) LegacyMiningKey(addr string, height int64) (crypto.PrivKey, error) {
	signID, err := ty.TicketSignID(addr)
	if err != nil || types.ExtractCryptoID(signID) != types.SECP256K1 {
		return nil, ty.ErrTicketIdentity
	}
	priv, _, err := policy.signingKey(addr, height)
	return priv, err
}

// MiningAccounts must not be an On_* method: ticket reveals are not public
// before mining. Only the in-process consensus client consumes the snapshot.
func (policy *ticketPolicy) MiningAccounts() ([]*ty.TicketMiningAccount, error) {
	op := policy.getWalletOperate()
	if op == nil {
		return nil, types.ErrNotInited
	}
	accounts, err := policy.openTickets()
	if err != nil {
		return nil, err
	}
	height := op.GetBlockHeight() + 1
	var out []*ty.TicketMiningAccount
	var lastErr error
	for addr, tickets := range accounts {
		priv, _, err := policy.signingKey(addr, height)
		if err != nil {
			bizlog.Error("ticket miner unavailable", "addr", addr, "err", err)
			lastErr = err
			continue
		}
		signID, _ := ty.TicketSignID(addr)
		account := &ty.TicketMiningAccount{MinerAddress: addr, SignID: signID, Pubkey: priv.PubKey().Bytes()}
		for _, t := range tickets {
			hash, err := ty.MiningHash(t, priv)
			if err != nil || t.MinerAddress != addr {
				lastErr = ty.ErrTicketIdentity
				bizlog.Error("invalid mining ticket", "addr", addr, "id", t.GetTicketId(), "err", lastErr)
				continue
			}
			account.Tickets = append(account.Tickets, t)
			account.PrivHashes = append(account.PrivHashes, hash)
		}
		if len(account.Tickets) != 0 {
			out = append(out, account)
		}
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func (policy *ticketPolicy) openTickets() (map[string][]*ty.Ticket, error) {
	op := policy.getWalletOperate()
	if ok, err := op.CheckWalletStatus(); !ok && err != types.ErrOnlyTicketUnLocked {
		if err == nil {
			return nil, types.ErrWalletIsLocked
		}
		return nil, err
	}
	accounts, err := op.GetWalletAccounts()
	if err != nil {
		return nil, err
	}
	out := make(map[string][]*ty.Ticket)
	for _, acc := range accounts {
		tickets, err := policy.getTickets(acc.Addr, ty.TicketOpened)
		if err == types.ErrNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(tickets) != 0 {
			out[acc.Addr] = tickets
		}
	}
	if len(out) == 0 {
		return nil, ty.ErrNoTicket
	}
	return out, nil
}

// Check both ends of a delegation before moving any coins. A scheduled
// sunset without an operator-reviewed cutoff fails closed for new legacy tickets.
func (policy *ticketPolicy) checkRenewal(height int64, miner, owner string) error {
	cfg := policy.getAPI().GetConfig()
	minerID, err := ty.TicketSignID(miner)
	if err != nil {
		return err
	}
	if err = ty.CheckTicketSigner(cfg, height, minerID, true); err != nil {
		return err
	}
	ownerID, err := ty.TicketSignID(owner)
	if err != nil {
		return err
	}
	if err = ty.CheckTicketSigner(cfg, height, ownerID, false); err != nil {
		return err
	}
	if types.ExtractAddressID(minerID) == pq.AddressID && cfg.GetDappFork(ty.TicketX, "ForkTicketVrf") != types.MaxHeight {
		return ty.ErrPQTicketVRF
	}
	if types.ExtractAddressID(minerID) != pq.AddressID || types.ExtractAddressID(ownerID) != pq.AddressID {
		var cutoff int64
		if policy.cfg != nil {
			cutoff = policy.cfg.LegacyRenewalStopHeight
		}
		sunset := cfg.GetFork(types.ForkQuantumSunset)
		if (cutoff > 0 && height >= cutoff) || (sunset != types.MaxHeight && (cutoff <= 0 || cutoff >= sunset)) {
			return errStopRenewal
		}
	}
	return nil
}
