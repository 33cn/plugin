// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package commands

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/33cn/chain33/common"

	cmdtypes "github.com/33cn/chain33/system/dapp/commands/types"
	"github.com/pkg/errors"

	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/types"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/spf13/cobra"
)

// TicketCmd ticket command type
func TicketCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ticket",
		Short: "Ticket management",
		Args:  cobra.MinimumNArgs(1),
	}
	cmd.AddCommand(
		AutoMineCmd(),
		BindMinerCmd(),
		CountTicketCmd(),
		CloseTicketCmd(),
		GetColdAddrByMinerCmd(),
		listTicketCmd(),
		CreateCloseTicketCmd(),
	)

	return cmd
}

// AutoMineCmd  set auto mining
func AutoMineCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auto_mine",
		Short: "Set auto mine on/off",
		Run:   autoMine,
	}
	addAutoMineFlags(cmd)
	return cmd
}

func addAutoMineFlags(cmd *cobra.Command) {
	cmd.Flags().Int32P("flag", "f", 0, `auto mine(0: off, 1: on)`)
	cmd.MarkFlagRequired("flag")
}

func autoMine(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	flag, _ := cmd.Flags().GetInt32("flag")
	if flag != 0 && flag != 1 {
		err := cmd.UsageFunc()(cmd)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		return
	}
	params := struct {
		Flag int32
	}{
		Flag: flag,
	}
	var res rpctypes.Reply
	ctx := jsonclient.NewRPCCtx(rpcLaddr, "ticket.SetAutoMining", params, &res)
	ctx.Run()
}

// BindMinerCmd bind miner
func BindMinerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bind",
		Short: "Bind private key to miner address",
		Run:   bindMiner,
	}
	addBindMinerFlags(cmd)
	return cmd
}

func addBindMinerFlags(cmd *cobra.Command) {
	cmd.Flags().StringP("bind_addr", "b", "", "miner address")
	cmd.MarkFlagRequired("bind_addr")

	cmd.Flags().StringP("origin_addr", "o", "", "origin address")
	cmd.MarkFlagRequired("origin_addr")
}

func bindMiner(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	paraName, _ := cmd.Flags().GetString("paraName")

	cfg, err := cmdtypes.GetChainConfig(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, errors.Wrapf(err, "GetChainConfig"))
		return
	}
	bindAddr, _ := cmd.Flags().GetString("bind_addr")
	originAddr, _ := cmd.Flags().GetString("origin_addr")
	originAddr, bindAddr = normalized(originAddr), normalized(bindAddr)
	if bindAddr != "" {
		if _, err := ty.TicketSignID(bindAddr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}
	}
	ta := &ty.TicketAction{}
	tBind := &ty.TicketBind{
		MinerAddress:  bindAddr,
		ReturnAddress: originAddr,
	}
	ta.Value = &ty.TicketAction_Tbind{Tbind: tBind}
	ta.Ty = ty.TicketActionBind

	rawTx := &types.Transaction{Payload: types.Encode(ta)}
	tx, err := formatUnsigned(cfg, paraName, originAddr, rawTx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	txHex := types.Encode(tx)
	fmt.Println(hex.EncodeToString(txHex))
}

// CountTicketCmd get ticket count
func CountTicketCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "count",
		Short: "Get ticket count",
		Run:   countTicket,
	}
	return cmd
}

func countTicket(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	var res int64
	ctx := jsonclient.NewRPCCtx(rpcLaddr, "ticket.GetTicketCount", nil, &res)
	ctx.Run()
}

// listTicketCmd get ticket count
func listTicketCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Get ticket id list",
		Run:   listTicket,
	}
	cmd.Flags().StringP("miner_acct", "m", "", "miner address (optional)")
	cmd.Flags().Int32P("status", "s", 1, "ticket status (default 1:opened tickets)")
	cmd.Flags().StringP("return_addr", "r", "", "return address")
	return cmd
}

func listTicket(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	minerAddr, _ := cmd.Flags().GetString("miner_acct")
	status, _ := cmd.Flags().GetInt32("status")
	returnAddr, _ := cmd.Flags().GetString("return_addr")
	if minerAddr != "" {
		var params rpctypes.Query4Jrpc

		params.Execer = ty.TicketX
		params.FuncName = "TicketList"
		req := ty.TicketList{Addr: minerAddr, Status: status}
		params.Payload = types.MustPBToJSON(&req)
		if returnAddr == "" {
			var res ty.ReplyTicketList
			ctx := jsonclient.NewRPCCtx(rpcLaddr, "Chain33.Query", params, &res)
			ctx.Run()
			return
		}

		var res ty.ReplyTicketList
		rpc, err := jsonclient.NewJSONClient(rpcLaddr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}
		err = rpc.Call("Chain33.Query", params, &res)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}

		returnTickets := make([]*ty.Ticket, 0)
		for _, v := range res.Tickets {
			if v.ReturnAddress == returnAddr {
				returnTickets = append(returnTickets, v)
			}
		}
		res.Tickets = returnTickets
		data, err := json.MarshalIndent(res, "", "    ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return
		}

		fmt.Println(string(data))
		return
	}

	var res []ty.Ticket
	rpc, err := jsonclient.NewJSONClient(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	err = rpc.Call("ticket.GetTicketList", nil, &res)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	if returnAddr != "" {
		returnTickets := make([]ty.Ticket, 0)
		for _, v := range res {
			if v.ReturnAddress == returnAddr {
				returnTickets = append(returnTickets, v)
			}
		}
		res = returnTickets
	}

	data, err := json.MarshalIndent(res, "", "    ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	fmt.Println(string(data))
}

// CloseTicketCmd close all accessible tickets
func CloseTicketCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "close",
		Short: "Close tickets",
		Run:   closeTicket,
	}
	addCloseBindAddr(cmd)
	return cmd
}

func addCloseBindAddr(cmd *cobra.Command) {
	cmd.Flags().StringP("miner_addr", "m", "", "miner address (optional)")
}

func closeTicket(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	bindAddr, _ := cmd.Flags().GetString("miner_addr")
	status, err := getWalletStatus(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}

	isAutoMining := status.(rpctypes.WalletStatus).IsAutoMining
	if isAutoMining {
		fmt.Fprintln(os.Stderr, types.ErrMinerNotClosed)
		return
	}

	tClose := &ty.TicketClose{
		MinerAddress: bindAddr,
	}

	var res rpctypes.ReplyHashes
	rpc, err := jsonclient.NewJSONClient(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	err = rpc.Call("ticket.CloseTickets", tClose, &res)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	if len(res.Hashes) == 0 {
		fmt.Println("no ticket to be close or close fail,to check log")
		return
	}

	data, err := json.MarshalIndent(res, "", "    ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}

	fmt.Println(string(data))
}

func getWalletStatus(rpcAddr string) (interface{}, error) {
	rpc, err := jsonclient.NewJSONClient(rpcAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil, err
	}
	var res rpctypes.WalletStatus
	err = rpc.Call("Chain33.GetWalletStatus", nil, &res)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil, err
	}

	return res, nil
}

// GetColdAddrByMinerCmd get cold address by miner
func GetColdAddrByMinerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cold",
		Short: "Get cold wallet address of miner",
		Run:   coldAddressOfMiner,
	}
	addColdAddressOfMinerFlags(cmd)
	return cmd
}

func addColdAddressOfMinerFlags(cmd *cobra.Command) {
	cmd.Flags().StringP("miner", "m", "", "miner address")
	cmd.MarkFlagRequired("miner")
}

func coldAddressOfMiner(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	addr, _ := cmd.Flags().GetString("miner")
	reqaddr := &types.ReqString{
		Data: addr,
	}
	var params rpctypes.Query4Jrpc
	params.Execer = "ticket"
	params.FuncName = "MinerSourceList"
	params.Payload = types.MustPBToJSON(reqaddr)

	var res types.ReplyStrings
	ctx := jsonclient.NewRPCCtx(rpcLaddr, "Chain33.Query", params, &res)
	ctx.Run()
}

// CreateCloseTicketCmd creates an unsigned close or lists migration deadlines.
func CreateCloseTicketCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create_close",
		Short: "Create Close tickets transaction",
		Run:   createCloseTicket,
	}
	addCreateCloseTicket(cmd)
	return cmd
}

func addCreateCloseTicket(cmd *cobra.Command) {
	cmd.Flags().StringP("miner_addr", "m", "", "miner address")
	cmd.MarkFlagRequired("miner_addr")
	cmd.Flags().StringP("return_addr", "r", "", "return address filter (optional)")
	cmd.Flags().String("sign_addr", "", "fee quote for this authorized signer (default miner_addr)")
	cmd.Flags().Bool("plan", false, "list all matching tickets and earliest close times instead of creating a transaction")
	cmd.Flags().Int32P("status", "s", 1, "ticket status (default 1:opened tickets 2: mined tickets)")
	cmd.Flags().Int64P("withdraw_time", "w", 172800, "ticketWithdrawTime")
	cmd.Flags().Int64P("miner_wait_time", "i", 7200, "ticketMinerWaitTime")

}

func createCloseTicket(cmd *cobra.Command, args []string) {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	returnAddr, _ := cmd.Flags().GetString("return_addr")
	minerAddr, _ := cmd.Flags().GetString("miner_addr")
	withdrawTime, _ := cmd.Flags().GetInt64("withdraw_time")
	minerWaitTime, _ := cmd.Flags().GetInt64("miner_wait_time")
	status, _ := cmd.Flags().GetInt32("status")

	paraName, _ := cmd.Flags().GetString("paraName")
	signer, _ := cmd.Flags().GetString("sign_addr")
	plan, _ := cmd.Flags().GetBool("plan")
	minerAddr, returnAddr, signer = normalized(minerAddr), normalized(returnAddr), normalized(signer)
	if signer == "" {
		signer = minerAddr
	}
	if withdrawTime < 0 || minerWaitTime < 0 {
		fmt.Fprintln(os.Stderr, types.ErrInvalidParam)
		return
	}
	cfg, err := cmdtypes.GetChainConfig(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	if cfg.IsPara && paraName == "" {
		paraName = cfg.Title
	}
	now := time.Now().Unix()

	if status != ty.TicketOpened && status != ty.TicketMined {
		fmt.Fprintln(os.Stderr, errors.New("status must be set 1 (TicketOpened) or 2 (TicketMined)"))
		return
	}

	var params rpctypes.Query4Jrpc

	params.Execer = paraName + ty.TicketX
	params.FuncName = "TicketList"
	req := ty.TicketList{Addr: minerAddr, Status: status}
	params.Payload = types.MustPBToJSON(&req)

	var res ty.ReplyTicketList
	rpc, err := jsonclient.NewJSONClient(rpcLaddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	err = rpc.Call("Chain33.Query", params, &res)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}

	p := &ty.TicketMinerParam{TicketWithdrawTime: withdrawTime, TicketMinerWaitTime: minerWaitTime}
	var ids []string
	for _, v := range res.Tickets {
		if v.GetMinerAddress() != minerAddr || v.Status != status || (returnAddr != "" && returnAddr != v.ReturnAddress) {
			continue
		}
		at, ok := ty.CloseTime(v, p)
		if !ok {
			continue
		}
		if plan {
			fmt.Printf("id=%s miner=%s return=%s status=%d price=%d reward=%d earliestCloseUnix=%d mature=%t\n", v.TicketId, v.MinerAddress, v.ReturnAddress, v.Status, v.Price, v.MinerValue, at, now >= at)
			continue
		}
		if signer != v.MinerAddress && signer != v.ReturnAddress {
			fmt.Fprintln(os.Stderr, "sign_addr must be the miner or return address for every selected ticket; use --return_addr to filter")
			return
		}
		if now >= at {
			ids = append(ids, v.TicketId)
		}
		if len(ids) == 200 {
			break
		}
	}
	if plan {
		return
	}
	if len(ids) == 0 {
		fmt.Fprintln(os.Stderr, "no mature tickets to close")
		return
	}
	action := &ty.TicketAction{Ty: ty.TicketActionClose, Value: &ty.TicketAction_Tclose{Tclose: &ty.TicketClose{TicketId: ids}}}
	tx, err := formatUnsigned(cfg, paraName, signer, &types.Transaction{Payload: types.Encode(action), Expire: now + 300})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	fmt.Println(hex.EncodeToString(types.Encode(tx)))
}

func normalized(addr string) string {
	if common.IsHex(addr) {
		return strings.ToLower(addr)
	}
	return addr
}

func formatUnsigned(cfg *rpctypes.ChainConfigInfo, paraName, signer string, raw *types.Transaction) (*types.Transaction, error) {
	if cfg.IsPara && paraName == "" {
		paraName = cfg.Title
	}
	tx, err := types.FormatTxExt(cfg.ChainID, cfg.IsPara || paraName != "", cfg.MinTxFeeRate, paraName+ty.TicketX, raw)
	if err != nil {
		return nil, err
	}
	if err = ty.QuoteTicketFee(tx, signer, cfg.MinTxFeeRate, cfg.MaxTxFee); err != nil {
		return nil, err
	}
	return tx, nil
}
