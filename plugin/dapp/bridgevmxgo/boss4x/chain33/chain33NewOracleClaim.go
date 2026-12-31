package chain33

import (
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"time"

	"github.com/33cn/chain33/common"
	chain33Common "github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	chain33Crypto "github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/bridgevmxgo/contracts/generated"
	"github.com/33cn/plugin/plugin/dapp/cross2eth/ebrelayer/relayer/events"
	"github.com/33cn/plugin/plugin/dapp/cross2eth/ebrelayer/utils"
	evmAbi "github.com/33cn/plugin/plugin/dapp/evm/executor/abi"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
	btcec_secp256k1 "github.com/btcsuite/btcd/btcec/v2"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/golang/protobuf/proto"
	"github.com/spf13/cobra"
)

func NewOracleClaimCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "burn_xgo",
		Short: "burn xgo to chain33 evm",
		RunE:  NewOracleClaim,
	}
	addNewOracleClaimFlags(cmd)
	return cmd
}

func addNewOracleClaimFlags(cmd *cobra.Command) {
	cmd.Flags().String("sign-type", secp256k1.Name, "deployed Oracle only supports secp256k1")
	cmd.Flags().StringP("relayerkey", "k", "", "relayer key")
	_ = cmd.MarkFlagRequired("relayerkey")
	cmd.Flags().StringP("token", "t", "", "bridge token address")
	_ = cmd.MarkFlagRequired("token")
	cmd.Flags().StringP("receiver", "r", "", "receiver address")
	_ = cmd.MarkFlagRequired("receiver")
	cmd.Flags().StringP("amount", "m", "", "amount")
	_ = cmd.MarkFlagRequired("amount")
	cmd.Flags().StringP("symbol", "s", "", "symbol")
	_ = cmd.MarkFlagRequired("symbol")
	cmd.Flags().StringP("fromAddr", "f", "", "fromAddr")
	_ = cmd.MarkFlagRequired("fromAddr")
	cmd.Flags().StringP("oracleAddr", "o", "", "oracleAddr")
	_ = cmd.MarkFlagRequired("oracleAddr")
	cmd.Flags().Int64P("nonce", "n", 0, "nonce")
	_ = cmd.MarkFlagRequired("nonce")
}

func NewOracleClaim(cmd *cobra.Command, args []string) error {
	rpcLaddr, _ := cmd.Flags().GetString("rpc_laddr")
	paraName, _ := cmd.Flags().GetString("paraName")
	chainID, _ := cmd.Flags().GetInt32("chainID")
	symbol, _ := cmd.Flags().GetString("symbol")
	tokenAddr, _ := cmd.Flags().GetString("token")
	amount, _ := cmd.Flags().GetString("amount")
	receiver, _ := cmd.Flags().GetString("receiver")
	nonce, _ := cmd.Flags().GetInt64("nonce")
	fromAddr, _ := cmd.Flags().GetString("fromAddr")
	oracleAddr, _ := cmd.Flags().GetString("oracleAddr")
	privateKeyStr, _ := cmd.Flags().GetString("relayerkey")

	scheme, _ := cmd.Flags().GetString("sign-type")
	if scheme != secp256k1.Name {
		return fmt.Errorf("deployed Oracle requires secp256k1; pause before switching signers")
	}
	for _, addr := range []string{receiver, fromAddr, oracleAddr, tokenAddr} {
		if err := chain33tx.LegacyRecipient(addr); err != nil {
			return err
		}
	}
	var driver secp256k1.Driver
	privateKeySli, err := chain33Common.FromHex(privateKeyStr)
	if nil != err {
		return err
	}
	privateKey, err := driver.PrivKeyFromBytes(privateKeySli)
	if nil != err {
		return err
	}

	temp, _ := btcec_secp256k1.PrivKeyFromBytes(privateKey.Bytes())
	privatekey4chain33Ecdsa := temp.ToECDSA()

	nonceBytes := big.NewInt(nonce).Bytes()
	bigAmount := big.NewInt(0)
	bigAmount.SetString(amount, 10)
	amountBytes := bigAmount.Bytes()
	claimID := crypto.Keccak256Hash(nonceBytes, []byte(fromAddr), []byte(receiver), []byte(symbol), amountBytes)

	signature, err := utils.SignClaim4Evm(claimID, privatekey4chain33Ecdsa)
	if nil != err {
		return err
	}

	parameter := fmt.Sprintf("newOracleClaim(%d, %s, %s, %s, %s, %s, %s, %s)",
		1,
		fromAddr,
		receiver,
		tokenAddr,
		symbol,
		amount,
		claimID.String(),
		common.ToHex(signature))

	note := fmt.Sprintf("relay with type:%s, chain33-receiver:%s, ethereum-sender:%s, symbol:%s, amout:%s",
		events.ClaimType(1).String(), receiver, fromAddr, symbol, amount)
	_, packData, err := evmAbi.Pack(parameter, generated.OracleABI, false)
	if nil != err {
		return err
	}

	action := evmtypes.EVMContractAction{Amount: 0, GasLimit: 0, GasPrice: 0, Note: note, Para: packData, ContractAddr: oracleAddr}

	feeInt64 := int64(1 * 1e6)
	wholeEvm := getExecerName(paraName)
	toAddr := address.ExecAddress(wholeEvm)
	//name表示发给哪个执行器
	data, err := createEvmTx(privateKey, &action, wholeEvm, toAddr, feeInt64, chainID, rpcLaddr)
	if err != nil {
		return err
	}
	params := rpctypes.RawParm{
		Token: "BTY",
		Data:  data,
	}
	var txhash string
	ctx := jsonclient.NewRPCCtx(rpcLaddr, "Chain33.SendTransaction", params, &txhash)
	_, err = ctx.RunResult()
	if err != nil {
		return err
	}
	fmt.Println(txhash)
	return nil
}

func getExecerName(name string) string {
	var ret string
	names := strings.Split(name, ".")
	for _, v := range names {
		if v != "" {
			ret = ret + v + "."
		}
	}
	ret += "evm"
	return ret
}

func createEvmTx(privateKey chain33Crypto.PrivKey, action proto.Message, execer, to string, fee int64, chainID int32, rpcURL string) (string, error) {
	tx := &types.Transaction{Execer: []byte(execer), Payload: types.Encode(action), Fee: fee, To: to, ChainID: chainID}

	random := rand.New(rand.NewSource(time.Now().UnixNano()))
	tx.Nonce = random.Int63()

	if err := chain33tx.SignLegacyEVM(tx, privateKey, rpcURL); err != nil {
		return "", err
	}
	return common.ToHex(types.Encode(tx)), nil
}
