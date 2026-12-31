package wallet

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type ticketWallet struct {
	walletOperateMock
	status error
	keys   map[string]crypto.PrivKey
	open   *ty.TicketOpen
}

func (w *ticketWallet) CheckWalletStatus() (bool, error) { return w.status == nil, w.status }
func (w *ticketWallet) GetWalletAccounts() ([]*types.WalletAccountStore, error) {
	var accounts []*types.WalletAccountStore
	for addr := range w.keys {
		accounts = append(accounts, &types.WalletAccountStore{Addr: addr})
	}
	return accounts, nil
}
func (w *ticketWallet) GetPrivKeyByAddr(addr string) (crypto.PrivKey, error) {
	return w.keys[addr], nil
}
func (w *ticketWallet) GetSignType() int              { return types.SECP256K1 }
func (w *ticketWallet) AddrInWallet(addr string) bool { return w.keys[addr] != nil }
func (w *ticketWallet) SendTransaction(payload types.Message, _ []byte, _ crypto.PrivKey, id int32, _ string) ([]byte, error) {
	if id != pq.AddressID {
		return nil, ty.ErrTicketIdentity
	}
	w.open = payload.(*ty.TicketAction).GetTopen()
	return []byte(sendhash), nil
}

func TestWalletMiningAccounts(t *testing.T) {
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	forks, err := cfg.GetForks()
	require.NoError(t, err)
	forks[types.ForkQuantumSunset] = 10
	forks["ticket.ForkTicketVrf"] = types.MaxHeight
	address.Init(&address.Config{DefaultDriver: "btc", EnableHeight: map[string]int64{pq.Name: 0}})
	crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}}, nil)
	api := new(mocks.QueueProtocolAPI)
	api.On("GetConfig", mock.Anything).Return(cfg, nil)
	policy := New().(*ticketPolicy)
	policy.cfg = &subConfig{}
	w := &ticketWallet{}
	w.api = api
	policy.walletOperate = w
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	miner := address.PubKeyToAddr(pq.AddressID, key.PubKey().Bytes())
	secp, err := crypto.Load("secp256k1", 0)
	require.NoError(t, err)
	old, err := secp.GenKey()
	require.NoError(t, err)
	legacy := address.PubKeyToAddr(0, old.PubKey().Bytes())
	w.keys = map[string]crypto.PrivKey{miner: key}
	require.ErrorIs(t, policy.checkRenewal(1, miner, legacy), errStopRenewal)
	require.ErrorIs(t, policy.checkRenewal(1, legacy, miner), errStopRenewal)
	_, _, err = policy.buyTicketOne(1, old, 0)
	require.ErrorIs(t, err, errStopRenewal)
	policy.cfg.LegacyRenewalStopHeight = 7
	require.NoError(t, policy.checkRenewal(6, miner, legacy))
	require.ErrorIs(t, policy.checkRenewal(7, miner, legacy), errStopRenewal)
	require.NoError(t, policy.checkRenewal(10, miner, miner))
	require.ErrorIs(t, policy.checkRenewal(10, legacy, miner), types.ErrQuantumSunset)
	forks["ticket.ForkTicketVrf"] = 9
	_, err = policy.openticket(miner, miner, key, pq.AddressID, 2)
	require.ErrorIs(t, err, ty.ErrPQTicketVRF)
	require.Nil(t, w.open)
	forks["ticket.ForkTicketVrf"] = types.MaxHeight
	_, err = policy.openticket(miner, miner, key, pq.AddressID, 2)
	require.NoError(t, err)
	require.Len(t, w.open.PubHashes, 2)
	reply := &ty.ReplyTicketList{}
	prefix := common.ToHex(common.Sha256([]byte("open")))
	for i, h := range w.open.PubHashes {
		id := fmt.Sprintf("%s:%s:%010d:%x:%d", miner, prefix, i, h, w.open.RandSeed)
		reply.Tickets = append(reply.Tickets, &ty.Ticket{MinerAddress: miner, ReturnAddress: miner, Status: ty.TicketOpened, TicketId: id})
	}
	api.On("Query", ty.TicketX, "TicketList", &ty.TicketList{Addr: miner, Status: ty.TicketOpened}).Return(reply, nil)
	snapshot, err := policy.MiningAccounts()
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	require.Equal(t, types.EncodeSignID(262, 5), snapshot[0].SignID)
	require.Equal(t, key.PubKey().Bytes(), snapshot[0].Pubkey)
	for i, h := range snapshot[0].PrivHashes {
		require.Equal(t, w.open.PubHashes[i], common.Sha256(h))
		require.False(t, bytes.Equal(key.Bytes(), h))
	}
	public, err := policy.On_WalletGetTickets(nil)
	require.NoError(t, err)
	require.Empty(t, public.(*ty.ReplyWalletTickets).Privkeys)
	_, err = policy.LegacyMiningKey(miner, 1)
	require.ErrorIs(t, err, ty.ErrTicketIdentity)
	w.status = types.ErrWalletIsLocked
	_, err = policy.MiningAccounts()
	require.ErrorIs(t, err, types.ErrWalletIsLocked)
	w.status = types.ErrOnlyTicketUnLocked
	_, err = policy.MiningAccounts()
	require.ErrorIs(t, err, types.ErrOnlyTicketUnLocked)
	w.keys[legacy] = old
	legacyKey, err := policy.LegacyMiningKey(legacy, 1)
	require.NoError(t, err)
	require.Equal(t, old, legacyKey)
	api.On("Query", ty.TicketX, "TicketList", &ty.TicketList{Addr: legacy, Status: ty.TicketOpened}).Return(&ty.ReplyTicketList{Tickets: []*ty.Ticket{{MinerAddress: legacy, Status: ty.TicketOpened, TicketId: legacy + ":" + prefix + ":0000000000"}}}, nil)
	snapshot, err = policy.MiningAccounts()
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	require.Equal(t, legacy, snapshot[0].MinerAddress)
	w.status = nil
	w.keys[legacy] = key
	snapshot, err = policy.MiningAccounts()
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	require.Equal(t, miner, snapshot[0].MinerAddress)
	w.keys[miner] = old
	_, err = policy.MiningAccounts()
	require.ErrorIs(t, err, ty.ErrTicketIdentity)
	receipt := &types.ReceiptData{Ty: types.ExecOk, Logs: []*types.ReceiptLog{{Ty: ty.TyLogCloseTicket, Log: types.Encode(&ty.ReceiptTicket{Addr: miner})}}}
	require.True(t, policy.checkNeedFlushTicket(&types.Transaction{}, receipt))
}
