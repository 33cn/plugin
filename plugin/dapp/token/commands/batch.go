package commands

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/types"
	tokenty "github.com/33cn/plugin/plugin/dapp/token/types"
	"github.com/spf13/cobra"
)

// CreateTokenBatchTransferCmd accepts integer base units to avoid float rounding.
func CreateTokenBatchTransferCmd() *cobra.Command {
	var symbol string
	var outputs []string
	cmd := &cobra.Command{
		Use: "batch_transfer", Short: "Create an unsigned token batch; the signer must recalculate the fee", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			batch, err := parseBatch(symbol, outputs)
			if err != nil {
				return err
			}
			addr, _ := cmd.Flags().GetString("rpc_laddr")
			client, err := jsonclient.NewJSONClient(addr)
			if err != nil {
				return err
			}
			var raw string
			if err := client.Call("token.CreateRawTokenBatchTransferTx", batch, &raw); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), raw)
			return err
		},
	}
	cmd.Flags().StringVarP(&symbol, "symbol", "s", "", "token symbol")
	cmd.Flags().StringArrayVarP(&outputs, "output", "o", nil, "ADDRESS:AMOUNT in token base units (repeat in payment order)")
	cmd.MarkFlagRequired("symbol")
	cmd.MarkFlagRequired("output")
	return cmd
}

func parseBatch(symbol string, outputs []string) (*tokenty.TokenBatchTransfer, error) {
	if symbol == "" || len(outputs) == 0 || len(outputs) > tokenty.MaxBatchOutputs {
		return nil, types.ErrInvalidParam
	}
	req := &tokenty.TokenBatchTransfer{Symbol: symbol}
	for i, raw := range outputs {
		to, text, ok := strings.Cut(raw, ":")
		amount, err := strconv.ParseInt(text, 10, 64)
		if !ok || to == "" || err != nil || amount <= 0 {
			return nil, fmt.Errorf("output %d: expected ADDRESS:positive-base-units", i)
		}
		req.Outputs = append(req.Outputs, &tokenty.TokenBatchOutput{To: to, Amount: amount})
	}
	return req, nil
}

// QueryBatchOutputCmd finds a payment by hash and zero-based ordinal.
func QueryBatchOutputCmd() *cobra.Command {
	var hash string
	var index uint32
	cmd := &cobra.Command{Use: "query_batch_output", Short: "Query one batch payment", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			encoded, err := common.FromHex(hash)
			if err != nil || len(encoded) != common.Sha256Len || index >= tokenty.MaxBatchOutputs {
				return types.ErrInvalidParam
			}
			addr, _ := cmd.Flags().GetString("rpc_laddr")
			para, _ := cmd.Flags().GetString("paraName")
			req := &tokenty.ReqTokenBatchOutput{TxHash: encoded, Index: index}
			params := rpctypes.Query4Jrpc{Execer: getRealExecName(para, tokenty.TokenX), FuncName: "GetBatchOutput", Payload: types.MustPBToJSON(req)}
			client, err := jsonclient.NewJSONClient(addr)
			if err != nil {
				return err
			}
			var result tokenty.ReceiptTokenBatchOutput
			if err := client.Call("Chain33.Query", params, &result); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(types.MustPBToJSON(&result)))
			return err
		},
	}
	cmd.Flags().StringVarP(&hash, "hash", "t", "", "transaction hash")
	cmd.Flags().Uint32VarP(&index, "index", "i", 0, "zero-based output index")
	cmd.MarkFlagRequired("hash")
	return cmd
}
