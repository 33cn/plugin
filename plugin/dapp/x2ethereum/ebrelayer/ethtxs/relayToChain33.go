package ethtxs

// ------------------------------------------------------------
//	Relay : Builds and encodes EthBridgeClaim Msgs with the
//  	specified variables, before presenting the unsigned
//      transaction to validators for optional signing.
//      Once signed, the data packets are sent as transactions
//      on the chain33 Bridge.
// ------------------------------------------------------------

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	chain33Crypto "github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	chain33Types "github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
	ebrelayerTypes "github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/types"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/types"
)

// Legacy entry points retain their sign type and cannot accept a PQ key.
func RelayLockToChain33(key chain33Crypto.PrivKey, claim *ebrelayerTypes.EthBridgeClaim, url string) (string, error) {
	return legacyRelay(key, claim, url, types.NameEth2Chain33Action)
}
func RelayBurnToChain33(key chain33Crypto.PrivKey, claim *ebrelayerTypes.EthBridgeClaim, url string) (string, error) {
	return legacyRelay(key, claim, url, types.NameWithdrawEthAction)
}
func legacyRelay(key chain33Crypto.PrivKey, claim *ebrelayerTypes.EthBridgeClaim, url, action string) (string, error) {
	a, err := chain33tx.NewAccount("", "")
	if err != nil {
		return "", err
	}
	tx, err := SignBridgeClaim(a, key, claim, url, action)
	if err != nil {
		return "", err
	}
	return SendBridgeClaim(url, tx)
}

// SignBridgeClaim is separate from broadcast so the daemon can durably
// record the exact transaction before any possibly ambiguous network send.
func SignBridgeClaim(a chain33tx.Account, key chain33Crypto.PrivKey, claim *ebrelayerTypes.EthBridgeClaim, url, action string) (*chain33Types.Transaction, error) {
	if claim == nil || (action != types.NameEth2Chain33Action && action != types.NameWithdrawEthAction) {
		return nil, chain33Types.ErrInvalidParam
	}
	if err := chain33tx.NativeRecipient(claim.Chain33Receiver); err != nil {
		return nil, err
	}
	if err := a.ValidateKey(key); err != nil {
		return nil, err
	}
	params := &types.Eth2Chain33{
		EthereumChainID:       claim.EthereumChainID,
		BridgeContractAddress: claim.BridgeBrankAddr,
		Nonce:                 claim.Nonce,
		IssuerDotSymbol:       claim.Symbol,
		TokenContractAddress:  claim.TokenAddr,
		EthereumSender:        claim.EthereumSender,
		Chain33Receiver:       claim.Chain33Receiver,
		Amount:                claim.Amount,
		ClaimType:             int64(claim.ClaimType),
		Decimals:              claim.Decimal,
	}

	pm := rpctypes.CreateTxIn{
		Execer:     X2Eth,
		ActionName: action,
		Payload:    chain33Types.MustPBToJSON(params),
	}
	c, err := jsonclient.New("Chain33", url, true)
	if err != nil {
		return nil, err
	}
	var res string
	if err = c.Call("Chain33.CreateTransaction", pm, &res); err != nil {
		return nil, err
	}
	raw, err := common.FromHex(res)
	if err != nil {
		return nil, err
	}
	tx := new(chain33Types.Transaction)
	if err = chain33Types.Decode(raw, tx); err != nil {
		return nil, err
	}
	var got types.X2EthereumAction
	if string(tx.Execer) != X2Eth || tx.To != address.ExecAddress(X2Eth) || tx.Expire != 0 || chain33Types.Decode(tx.Payload, &got) != nil || got.GetActionName() != action {
		return nil, fmt.Errorf("unexpected x2ethereum action")
	}
	value := got.GetEth2Chain33Lock()
	if action == types.NameWithdrawEthAction {
		value = got.GetEth2Chain33Burn()
	}
	if value == nil || !bytes.Equal(chain33Types.Encode(params), chain33Types.Encode(value)) {
		return nil, fmt.Errorf("x2ethereum claim changed by CreateTransaction")
	}
	fees, err := chain33tx.JSONFees(url)
	if err != nil {
		return nil, err
	}
	tx.Fee = 0 // native claim, not an EVM gas budget
	if err = fees.Sign(tx, a, key); err != nil {
		return nil, err
	}
	return tx, nil
}

func SendBridgeClaim(url string, tx *chain33Types.Transaction) (string, error) {
	c, err := jsonclient.New("Chain33", url, true)
	if err != nil {
		return "", err
	}
	req := rpctypes.RawParm{Token: "BTY", Data: common.ToHex(chain33Types.Encode(tx))}
	var hash string
	if err = c.Call("Chain33.SendTransaction", req, &hash); err != nil {
		return "", err
	}
	if !strings.EqualFold(hash, common.ToHex(tx.Hash())) {
		return "", fmt.Errorf("unexpected Chain33 submission hash %q", hash)
	}
	return hash, nil
}
