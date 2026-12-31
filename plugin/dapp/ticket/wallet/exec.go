// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package wallet

import (
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
)

// On_CloseTickets close ticket
func (policy *ticketPolicy) On_CloseTickets(req *ty.TicketClose) (types.Message, error) {
	operater := policy.getWalletOperate()
	reply, err := policy.forceCloseTicket(operater.GetBlockHeight()+1, req.MinerAddress)
	if err != nil {
		bizlog.Error("onCloseTickets", "forceCloseTicket error", err.Error())
	} else {
		go func() {
			if len(reply.Hashes) > 0 {
				operater.WaitTxs(reply.Hashes)
				FlushTicket(policy.getAPI())
			}
		}()
	}
	return reply, err
}

// On_WalletGetTickets get ticket
func (policy *ticketPolicy) On_WalletGetTickets(req *types.ReqNil) (types.Message, error) {
	accounts, err := policy.openTickets()
	if err != nil {
		return nil, err
	}
	reply := &ty.ReplyWalletTickets{}
	for _, tickets := range accounts {
		reply.Tickets = append(reply.Tickets, tickets...)
	}
	return reply, nil
}

// On_WalletAutoMiner auto mine
func (policy *ticketPolicy) On_WalletAutoMiner(req *ty.MinerFlag) (types.Message, error) {
	policy.store.SetAutoMinerFlag(req.Flag)
	policy.setAutoMining(req.Flag)
	FlushTicket(policy.getAPI())
	return &types.Reply{IsOk: true}, nil
}
