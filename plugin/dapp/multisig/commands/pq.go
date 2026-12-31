package commands

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	_ "github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/types"
	mty "github.com/33cn/plugin/plugin/dapp/multisig/types"
	"github.com/spf13/cobra"
)

// An address alone is not proof that the corresponding signing key is usable.
// Count only current PQ owners whose operators explicitly confirmed availability.
type weightReport struct {
	Account        string `json:"account"`
	Required       uint64 `json:"required"`
	Available      uint64 `json:"available"`
	MeetsThreshold bool   `json:"meetsThreshold"`
}

func pqWeight(acc *mty.MultiSig, available []string) (weightReport, error) {
	var report weightReport
	if acc.GetRequiredWeight() == 0 || acc.GetMultiSigAddr() == "" {
		return report, types.ErrInvalidParam
	}
	pq, err := address.LoadDriver(types.PQAddressID, -1)
	if err != nil {
		return report, err
	}
	report.Account = acc.MultiSigAddr
	report.Required = acc.RequiredWeight
	weights := make(map[string]uint64)
	for _, owner := range acc.Owners {
		if owner.GetWeight() == 0 || weights[owner.GetOwnerAddr()] != 0 {
			return weightReport{}, types.ErrInvalidParam
		}
		weights[owner.OwnerAddr] = owner.Weight
	}
	for _, addr := range available {
		w, ok := weights[addr]
		if !ok || pq.ValidateAddr(addr) != nil {
			return weightReport{}, fmt.Errorf("not a unique current pq-v2 owner: %s", addr)
		}
		if math.MaxUint64-report.Available < w {
			return weightReport{}, mty.ErrInvalidWeight
		}
		report.Available += w
		delete(weights, addr)
	}
	report.MeetsThreshold = report.Available >= report.Required
	return report, nil
}

func pqWeightCmd() *cobra.Command {
	var addr string
	var available []string
	cmd := &cobra.Command{
		Use:   "pq-weight",
		Short: "Check current multisig weight of operator-confirmed PQ owners (read only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rpc, _ := cmd.Flags().GetString("rpc_laddr")
			para, _ := cmd.Flags().GetString("paraName")
			query := rpctypes.Query4Jrpc{
				Execer:   types.GetExecName(mty.MultiSigX, para),
				FuncName: "MultiSigAccountInfo",
				Payload:  types.MustPBToJSON(&mty.ReqMultiSigAccInfo{MultiSigAccAddr: addr}),
			}
			var account mty.MultiSig
			if _, err := jsonclient.NewRPCCtx(rpc, "Chain33.Query", query, &account).RunResult(); err != nil {
				return err
			}
			if account.MultiSigAddr != addr {
				return types.ErrInvalidAddress
			}
			result, err := pqWeight(&account, available)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVarP(&addr, "addr", "a", "", "multisig account")
	cmd.Flags().StringSliceVar(&available, "available", nil, "pq-v2 owners verified able to sign, comma separated")
	_ = cmd.MarkFlagRequired("addr")
	return cmd
}
