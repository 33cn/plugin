package types

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/system/address/eth"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
)

var (
	ErrTicketIdentity = errors.New("ticket: miner address, signer or ticket commitment mismatch")
	ErrPQTicketVRF    = errors.New("ticket: PQ miners unsupported with ForkTicketVrf; defer switch pending reviewed VRF protocol (#1392)")
)

// TicketMiningAccount is an in-process snapshot, not a wallet RPC message.
// PrivHashes are the reveals for Tickets in the same order (nil for old IDs).
type TicketMiningAccount struct {
	MinerAddress string
	SignID       int32
	Pubkey       []byte
	Tickets      []*Ticket
	PrivHashes   [][]byte
}

// TicketSignID returns the supported ticket wallet/CLI signing profile, not
// a consensus restriction on other historical transaction types.
func TicketSignID(addr string) (int32, error) {
	id, err := address.GetAddressType(addr)
	if err != nil {
		return 0, err
	}
	switch id {
	case btc.NormalAddressID, eth.ID:
		return types.EncodeSignID(types.SECP256K1, id), nil
	case pq.AddressID:
		return types.EncodeSignID(leansphincs.ID, id), nil
	default:
		return 0, types.ErrNotSupport
	}
}

// CheckTicketSigner checks local signing readiness at the candidate block height.
// A PQ return address can still bind and close on a legacy ECVRF chain.
func CheckTicketSigner(cfg *types.Chain33Config, height int64, signID int32, mining bool) error {
	id := types.ExtractAddressID(signID)
	if id == pq.AddressID {
		if signID != types.EncodeSignID(leansphincs.ID, pq.AddressID) {
			return ErrTicketIdentity
		}
		if mining && cfg.IsDappFork(height, TicketX, "ForkTicketVrf") {
			return ErrPQTicketVRF
		}
	} else {
		if (id != btc.NormalAddressID && id != eth.ID) || signID != types.EncodeSignID(types.SECP256K1, id) {
			return ErrTicketIdentity
		}
		if cfg.IsFork(height, types.ForkQuantumSunset) {
			return types.ErrQuantumSunset
		}
	}
	if _, err := address.LoadDriver(id, height); err != nil {
		return err
	}
	_, err := crypto.Load(types.GetSignName("", int(signID)), height)
	return err
}

// TicketPrivHash is the existing ForkTicketId preimage, shared by opening and mining.
func TicketPrivHash(priv crypto.PrivKey, index int, seed string) []byte {
	return common.Sha256([]byte(fmt.Sprintf("%x:%d:%s", priv.Bytes(), index, seed)))
}

// MiningHash derives the reveal in the wallet. A 3-part historical ID has no commitment.
func MiningHash(t *Ticket, priv crypto.PrivKey) ([]byte, error) {
	parts := strings.Split(t.GetTicketId(), ":")
	var reveal []byte
	if len(parts) == TicketOldParts+2 {
		index, err := strconv.Atoi(parts[2])
		if err != nil {
			return nil, ErrTicketIdentity
		}
		reveal = TicketPrivHash(priv, index, parts[4])
	}
	return reveal, CheckMiningHash(t, reveal)
}

// CheckMiningHash only filters local candidates; it does not change historical execution.
func CheckMiningHash(t *Ticket, reveal []byte) error {
	parts := strings.Split(t.GetTicketId(), ":")
	if (len(parts) != TicketOldParts && len(parts) != TicketOldParts+2) || t.GetStatus() != TicketOpened || parts[0] != t.GetMinerAddress() || parts[0] == "" {
		return ErrTicketIdentity
	}
	hash, err := common.FromHex(parts[1])
	if err != nil || len(hash) != 32 || common.ToHex(hash) != parts[1] {
		return ErrTicketIdentity
	}
	index, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || fmt.Sprintf("%010d", index) != parts[2] {
		return ErrTicketIdentity
	}
	if len(parts) == TicketOldParts {
		if len(reveal) != 0 {
			return ErrTicketIdentity
		}
		return nil
	}
	seed, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil || strconv.FormatInt(seed, 10) != parts[4] || len(reveal) != 32 || hex.EncodeToString(common.Sha256(reveal)) != parts[3] {
		return ErrTicketIdentity
	}
	return nil
}

// CloseTime mirrors TicketClose's time checks. The executor still checks authority and state.
func CloseTime(t *Ticket, p *TicketMinerParam) (int64, bool) {
	if t.GetStatus() != TicketOpened && t.GetStatus() != TicketMined {
		return 0, false
	}
	if t.IsGenesis {
		return 0, true
	}
	at := t.CreateTime + p.TicketWithdrawTime
	if t.Status == TicketMined && t.MinerTime+p.TicketMinerWaitTime > at {
		at = t.MinerTime + p.TicketMinerWaitTime
	}
	return at, true
}
