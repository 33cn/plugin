package ticket

import (
	"fmt"
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/eth"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/require"
)

type snapshotWallet struct {
	miningWallet
	accounts []*ty.TicketMiningAccount
	err      error
}

func (w *snapshotWallet) MiningAccounts() ([]*ty.TicketMiningAccount, error) {
	return w.accounts, w.err
}

func TestMiningIdentityAndSchedule(t *testing.T) {
	if !isolatedPQTest(t) {
		return
	}
	cfg := pqNodeConfig(t)
	forks, err := cfg.GetForks()
	require.NoError(t, err)
	cfg.GetModuleConfig().Address.EnableHeight[pq.Name] = 2
	address.Init(cfg.GetModuleConfig().Address)
	crypto.Init(cfg.GetModuleConfig().Crypto, nil)
	btcMiner, ethMiner, pqMiner := testIdentity(t, 0), testIdentity(t, eth.ID), testIdentity(t, pq.AddressID)
	snapshot := func(m testMiner) *ty.TicketMiningAccount {
		id := fmt.Sprintf("%s:%s:0000000000", m.addr, common.ToHex(common.Sha256([]byte("open"))))
		tk := &ty.Ticket{TicketId: id, MinerAddress: m.addr, ReturnAddress: m.addr, Status: ty.TicketOpened}
		var reveal []byte
		if m.signID == pqMiner.signID {
			reveal = ty.TicketPrivHash(m.key, 0, "1")
			tk.TicketId += fmt.Sprintf(":%x:1", common.Sha256(reveal))
		}
		return &ty.TicketMiningAccount{MinerAddress: m.addr, SignID: m.signID, Pubkey: m.key.PubKey().Bytes(), Tickets: []*ty.Ticket{tk}, PrivHashes: [][]byte{reveal}}
	}
	old, hexMiner, next := snapshot(btcMiner), snapshot(ethMiner), snapshot(pqMiner)
	client := newTestClient(t, cfg)
	w := &snapshotWallet{accounts: []*ty.TicketMiningAccount{old, hexMiner, next}}
	require.NoError(t, client.refreshTickets(w))
	require.EqualValues(t, 3, client.getTicketCount())
	legacy := client.ticketsMap[old.Tickets[0].TicketId]
	quantum := client.ticketsMap[next.Tickets[0].TicketId]
	require.NoError(t, client.eligible(legacy, cfg, 1))
	require.ErrorIs(t, client.eligible(legacy, cfg, 2), types.ErrQuantumSunset)
	require.ErrorIs(t, client.eligible(quantum, cfg, 1), address.ErrAddressDriverNotEnable)
	require.NoError(t, client.eligible(quantum, cfg, 2))
	require.NoError(t, ValidateMiningSchedule(cfg))
	forks[types.ForkQuantumSunset] = 1
	require.ErrorIs(t, ValidateMiningSchedule(cfg), address.ErrAddressDriverNotEnable)
	forks[types.ForkQuantumSunset] = 5
	forks["ticket.ForkTicketVrf"] = 3
	require.ErrorIs(t, ValidateMiningSchedule(cfg), ty.ErrPQTicketVRF)
	require.NoError(t, client.eligible(legacy, cfg, 3))
	require.ErrorIs(t, client.eligible(quantum, cfg, 3), ty.ErrPQTicketVRF)
	require.NoError(t, ty.CheckTicketSigner(cfg, 3, pqMiner.signID, false))
	forks[types.ForkQuantumSunset] = types.MaxHeight
	require.NoError(t, ValidateMiningSchedule(cfg))
	client.subcfg = &subConfig{LegacyMiningStopHeight: 2}
	require.ErrorIs(t, client.eligible(legacy, cfg, 2), ty.ErrNoTicket)
	quantum.ReturnAddress = btcMiner.addr
	require.ErrorIs(t, client.eligible(quantum, cfg, 2), ty.ErrNoTicket)
	quantum.ReturnAddress = pqMiner.addr
	require.NoError(t, client.eligible(quantum, cfg, 2))
	w.err = types.ErrWalletIsLocked
	require.NoError(t, client.refreshTickets(w))
	require.Zero(t, client.getTicketCount())
	w.err = nil
	w.accounts = []*ty.TicketMiningAccount{next}
	require.NoError(t, client.refreshTickets(w))
	require.EqualValues(t, 1, client.getTicketCount())
	rotated := snapshot(testIdentity(t, pq.AddressID))
	w.accounts = []*ty.TicketMiningAccount{rotated}
	for _, c := range []*Client{client, newTestClient(t, cfg)} {
		require.NoError(t, c.refreshTickets(w))
		require.Nil(t, c.ticketsMap[next.Tickets[0].TicketId])
		require.NotNil(t, c.ticketsMap[rotated.Tickets[0].TicketId])
	}
	next.SignID = btcMiner.signID
	_, err = loadIdentity(next)
	require.ErrorIs(t, err, ty.ErrTicketIdentity)
	next.SignID = pqMiner.signID
	next.Pubkey = rotated.Pubkey
	_, err = loadIdentity(next)
	require.ErrorIs(t, err, ty.ErrTicketIdentity)
	next.Pubkey = pqMiner.key.PubKey().Bytes()
	next.PrivHashes[0][0] ^= 1
	w.accounts = []*ty.TicketMiningAccount{next}
	require.ErrorIs(t, client.refreshTickets(w), ty.ErrTicketIdentity)
	require.Zero(t, client.getTicketCount())
	w.accounts = append(w.accounts, old)
	require.NoError(t, client.refreshTickets(w))
	require.EqualValues(t, 1, client.getTicketCount())
}

func TestTicketFeeBoundaries(t *testing.T) {
	if !isolatedPQTest(t) {
		return
	}
	cfg := pqNodeConfig(t)
	address.Init(cfg.GetModuleConfig().Address)
	crypto.Init(cfg.GetModuleConfig().Crypto, nil)
	m := testIdentity(t, pq.AddressID)
	require.Equal(t, types.EncodeSignID(262, 5), m.signID)
	const rate int64 = 12345
	for _, size := range []int{7999, 8000} {
		tx := &types.Transaction{Execer: []byte(ty.TicketX), Payload: make([]byte, 128), Fee: rate * 9, Signature: &types.Signature{Ty: m.signID, Pubkey: m.key.PubKey().Bytes(), Signature: make([]byte, leansphincs.SigSize)}}
		tx.Payload = make([]byte, len(tx.Payload)+size-types.Size(tx))
		tx.Signature = nil
		tx.Fee = 0
		require.ErrorIs(t, ty.QuoteTicketFee(tx, m.addr, rate, 7*rate), types.ErrTxFeeTooHigh)
		require.Zero(t, tx.Fee)
		require.NoError(t, ty.QuoteTicketFee(tx, m.addr, rate, 10*rate))
		require.Nil(t, tx.Signature)
		require.NoError(t, tx.SignTx(m.signID, m.key))
		require.True(t, tx.CheckSign(2))
		require.Equal(t, size, len(types.Encode(tx)))
		actual, err := tx.GetRealFee(rate)
		require.NoError(t, err)
		require.Equal(t, int64(size/1000+1)*rate, actual)
		require.GreaterOrEqual(t, tx.Fee, actual)
		require.ErrorIs(t, ty.QuoteTicketFee(tx, m.addr, rate, 0), types.ErrInvalidParam)
	}
}
