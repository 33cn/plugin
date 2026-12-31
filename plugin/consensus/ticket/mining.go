package ticket

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	wcom "github.com/33cn/chain33/wallet/common"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
)

// The in-process ticket policy is registered by the core wallet. Do not put
// keys or unpublished ticket reveals on the generic ExecWallet RPC surface.
type miningWallet interface {
	MiningAccounts() ([]*ty.TicketMiningAccount, error)
	LegacyMiningKey(string, int64) (crypto.PrivKey, error)
}

func localMiningWallet() (miningWallet, error) {
	w, ok := wcom.PolicyContainer[ty.TicketX].(miningWallet)
	if !ok {
		return nil, types.ErrNotInited
	}
	return w, nil
}

type minerIdentity struct {
	addr   string
	signID int32
	pubkey []byte
}

func (m *minerIdentity) isPQ() bool { return types.ExtractAddressID(m.signID) == pq.AddressID }

type candidate struct {
	*ty.Ticket
	*minerIdentity
	reveal []byte
}

func loadIdentity(a *ty.TicketMiningAccount) (*minerIdentity, error) {
	if a == nil {
		return nil, ty.ErrTicketIdentity
	}
	signID, err := ty.TicketSignID(a.MinerAddress)
	if err != nil || signID != a.SignID || len(a.Tickets) != len(a.PrivHashes) {
		return nil, ty.ErrTicketIdentity
	}
	driver, err := crypto.Load(types.GetSignName("", int(signID)), -1)
	if err != nil {
		return nil, err
	}
	id := types.ExtractAddressID(signID)
	pub, err := driver.PubKeyFromBytes(a.Pubkey)
	if err != nil || address.PubKeyToAddr(id, pub.Bytes()) != a.MinerAddress {
		return nil, ty.ErrTicketIdentity
	}
	return &minerIdentity{addr: a.MinerAddress, signID: signID, pubkey: pub.Bytes()}, nil
}

func (client *Client) flushTicket() error {
	client.refreshMu.Lock()
	defer client.refreshMu.Unlock()
	wallet, err := localMiningWallet()
	if err != nil {
		client.setTickets(nil)
		return err
	}
	return client.refreshTickets(wallet)
}

func (client *Client) refreshTickets(wallet miningWallet) error {
	// Replace a snapshot atomically. Never keep using stale tickets on error.
	var next map[string]*candidate
	defer func() { client.setTickets(next) }()
	accounts, err := wallet.MiningAccounts()
	if err == types.ErrWalletIsLocked || err == ty.ErrNoTicket {
		return nil
	}
	if err != nil {
		tlog.Error("flushTicket", "err", err)
		return err
	}
	next = make(map[string]*candidate)
	for _, a := range accounts {
		m, err := loadIdentity(a)
		if err != nil {
			tlog.Error("invalid miner identity", "err", err)
			continue
		}
		if m.isPQ() && client.GetAPI().GetConfig().GetDappFork(ty.TicketX, "ForkTicketVrf") != types.MaxHeight {
			tlog.Warn("PQ mining unsupported from ForkTicketVrf", "addr", m.addr, "err", ty.ErrPQTicketVRF)
		}
		for i, ticket := range a.Tickets {
			hash := a.PrivHashes[i]
			if ticket.GetMinerAddress() != m.addr || ty.CheckMiningHash(ticket, hash) != nil {
				tlog.Error("invalid mining ticket", "id", ticket.GetTicketId(), "err", ty.ErrTicketIdentity)
				continue
			}
			next[ticket.TicketId] = &candidate{ticket, m, hash}
		}
	}
	if len(next) == 0 && len(accounts) != 0 {
		return ty.ErrTicketIdentity
	}
	return nil
}

func (client *Client) setTickets(next map[string]*candidate) {
	client.ticketmu.Lock()
	defer client.ticketmu.Unlock()
	client.ticketsMap = next
}

// ValidateMiningSchedule is a deployment check, not an extra historical
// validation rule. Do not start a planned sunset with no supported producer.
func ValidateMiningSchedule(cfg *types.Chain33Config) error {
	sunset := cfg.GetFork(types.ForkQuantumSunset)
	if sunset == types.MaxHeight {
		return nil
	}
	if cfg.GetDappFork(ty.TicketX, "ForkTicketVrf") != types.MaxHeight {
		return ty.ErrPQTicketVRF
	}
	if err := ty.CheckTicketSigner(cfg, sunset, types.EncodeSignID(leansphincs.ID, pq.AddressID), true); err != nil {
		return fmt.Errorf("ticket: PQ signer unavailable at ForkQuantumSunset %d: %w", sunset, err)
	}
	return nil
}

func (client *Client) eligible(c *candidate, cfg *types.Chain33Config, height int64) error {
	if err := ty.CheckTicketSigner(cfg, height, c.signID, true); err != nil {
		return err
	}
	if client.subcfg != nil && client.subcfg.LegacyMiningStopHeight > 0 && height >= client.subcfg.LegacyMiningStopHeight {
		if !c.isPQ() || address.CheckAddress(c.ReturnAddress, height) != nil {
			return ty.ErrNoTicket
		}
		id, err := address.GetAddressType(c.ReturnAddress)
		if err != nil || id != pq.AddressID {
			return ty.ErrNoTicket
		}
	}
	return nil
}

func (client *Client) createMinerTx(action *ty.TicketAction, c *candidate, height int64, legacy crypto.PrivKey) (*types.Transaction, error) {
	cfg := client.GetAPI().GetConfig()
	tx, err := types.CreateFormatTx(cfg, cfg.ExecName(ty.TicketX), types.Encode(action))
	if err != nil {
		return nil, err
	}
	rate, maxFee := cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(height)
	if err := ty.QuoteTicketFee(tx, c.addr, rate, maxFee); err != nil {
		return nil, err
	}
	if !c.isPQ() {
		if legacy == nil {
			return nil, ty.ErrTicketIdentity
		}
		if err = tx.SignTx(c.signID, legacy); err != nil {
			return nil, err
		}
	} else {
		msg, err := client.GetAPI().ExecWalletFunc("wallet", "SignRawTx", &types.ReqSignRawTx{
			Addr: c.addr, AddressID: types.ExtractAddressID(c.signID), TxHex: hex.EncodeToString(types.Encode(tx)), Expire: "0",
		})
		if err != nil {
			return nil, err
		}
		reply, ok := msg.(*types.ReplySignRawTx)
		if !ok {
			return nil, types.ErrSign
		}
		encoded, err := common.FromHex(reply.GetTxHex())
		if err != nil {
			return nil, err
		}
		signed := &types.Transaction{}
		if err = types.Decode(encoded, signed); err != nil {
			return nil, err
		}
		// Only allow the core wallet to raise the fee and add a signature.
		if signed.Fee < tx.Fee {
			return nil, types.ErrTxFeeTooLow
		}
		tx.Fee, tx.Signature = signed.Fee, signed.Signature
		if !bytes.Equal(types.Encode(tx), types.Encode(signed)) {
			return nil, types.ErrSign
		}
	}
	if tx.GetSignature().GetTy() != c.signID || !bytes.Equal(tx.Signature.Pubkey, c.pubkey) || !tx.CheckSign(height) || tx.From() != c.addr {
		return nil, types.ErrSign
	}
	if maxFee > 0 && tx.Fee > maxFee {
		return nil, types.ErrTxFeeTooHigh
	}
	if err := tx.Check(cfg, height, rate, maxFee); err != nil {
		return nil, err
	}
	return tx, nil
}
