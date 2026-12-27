package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// 本文件覆盖"放弃提现（Unlock）"的桥侧判定：什么条件下允许解锁、被签消息怎么从链上事实
// 重建、签名节点如何核对协调者的声称值，以及摘要口径能否被 btcec 验签（与链上验签同源）。

func testWithdrawPending() *rtypes.PendingTx {
	return &rtypes.PendingTx{
		ActionType:  rtypes.TyWithdrawAsset,
		TxHash:      bytes.Repeat([]byte{0x11}, 32),
		Amount:      12_345,
		FromAddress: "1OwnerAddress",
		AssetSymbol: "RGB20_USDT",
	}
}

func testWithdrawPayload() *rtypes.WithdrawAsset {
	return &rtypes.WithdrawAsset{
		Amount:          12_345,
		DestinationAddr: "rgb:invoice",
		AssetSymbol:     "rgb20_usdt", // 原始拼写：链上 Exec_Unlock 逐字比对
		FeeRate:         2,
	}
}

// Test_unlockEligible 触发判定的三条硬要求：
//   - 永久失败（unrecoverable）且没有付款签名 ⇒ 允许解锁；
//   - 瞬时失败 ⇒ 不进解锁（继续重试结算）；
//   - 已 sent / confirmed（付款签名已产出）⇒ 绝不解锁。
func Test_unlockEligible(t *testing.T) {
	permanent := errors.Join(errors.New("sidecar"),
		rgb20.NewUnrecoverableWithdrawError("asset-gone", errors.New("asset not issued")))
	transient := errors.New("sidecar unavailable")

	_, unrecoverable := rgb20.IsUnrecoverableWithdraw(permanent)
	require.True(t, unrecoverable, "permanent 错误必须被归类为不可恢复")
	_, unrecoverable = rgb20.IsUnrecoverableWithdraw(transient)
	require.False(t, unrecoverable, "瞬时错误不得被归类为不可恢复")

	cases := []struct {
		name          string
		err           error
		state         []byte
		signedRecord  bool
		wantUnlock    bool
		wantReasoning string
	}{
		{"permanent unsigned", permanent, nil, false, true, "no signature yet"},
		{"permanent unlock pending", permanent, withdrawStatusUnlockPending, false, true, "an unlock request is not a payment signature"},
		{"permanent unlock submitted", permanent, withdrawStatusUnlockSubmitted, false, true, "local unlock bookkeeping is not a payment signature"},
		{"permanent broadcasted", permanent, withdrawStatusSent, false, false, "payment signature exists"},
		{"permanent confirmed", permanent, withdrawStatusConfirmed, false, false, "payment settled"},
		{"permanent durable record", permanent, nil, true, false, "signed but not broadcast: durable record says a payment signature exists"},
		{"transient unsigned", transient, nil, false, false, "retry settlement"},
		{"transient broadcasted", transient, withdrawStatusSent, false, false, "retry settlement"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, unrecoverable := rgb20.IsUnrecoverableWithdraw(tc.err)
			require.Equal(t, tc.wantUnlock, unlockEligible(unrecoverable, tc.state, tc.signedRecord), tc.wantReasoning)
		})
	}
}

// Test_newUnlockAsset 消息必须逐字来自链上事实：symbol 用 Withdraw payload 的原始值，
// amount/owner 与 pending（= 锁定时写的台账）一致；任何不一致都 fail-closed。
func Test_newUnlockAsset(t *testing.T) {
	pending := testWithdrawPending()
	withdraw := testWithdrawPayload()

	msg, err := newUnlockAsset(pending, withdraw)
	require.NoError(t, err)
	require.Equal(t, pending.GetTxHash(), msg.GetBurnTxHash())
	require.Equal(t, withdraw.GetAssetSymbol(), msg.GetAssetSymbol(), "must use the withdraw payload spelling")
	require.NotEqual(t, pending.GetAssetSymbol(), msg.GetAssetSymbol(), "pending symbol is normalized and must not be used")
	require.Equal(t, pending.GetAmount(), msg.GetAmount())
	require.Equal(t, pending.GetFromAddress(), msg.GetOwner())
	require.Empty(t, msg.GetUnlockSig(), "the message being signed must not carry a signature")

	t.Run("amount mismatch", func(t *testing.T) {
		bad := testWithdrawPayload()
		bad.Amount = pending.GetAmount() - 1
		_, err := newUnlockAsset(pending, bad)
		require.ErrorContains(t, err, "amount mismatch")
	})
	t.Run("already confirmed", func(t *testing.T) {
		confirmed := testWithdrawPending()
		confirmed.Confirmed = true
		_, err := newUnlockAsset(confirmed, withdraw)
		require.ErrorContains(t, err, "already confirmed")
	})
	t.Run("not a withdraw action", func(t *testing.T) {
		other := testWithdrawPending()
		other.ActionType = rtypes.TyDepositAsset
		_, err := newUnlockAsset(other, withdraw)
		require.ErrorContains(t, err, "not a withdraw")
	})
	t.Run("empty owner", func(t *testing.T) {
		noOwner := testWithdrawPending()
		noOwner.FromAddress = ""
		_, err := newUnlockAsset(noOwner, withdraw)
		require.ErrorContains(t, err, "empty owner")
	})
	t.Run("empty burn hash", func(t *testing.T) {
		noHash := testWithdrawPending()
		noHash.TxHash = nil
		_, err := newUnlockAsset(noHash, withdraw)
		require.ErrorContains(t, err, "empty burn tx hash")
	})
	t.Run("empty asset symbol", func(t *testing.T) {
		noSymbol := testWithdrawPayload()
		noSymbol.AssetSymbol = ""
		_, err := newUnlockAsset(pending, noSymbol)
		require.ErrorContains(t, err, "empty asset symbol")
	})
	t.Run("nil inputs", func(t *testing.T) {
		_, err := newUnlockAsset(nil, withdraw)
		require.Error(t, err)
		_, err = newUnlockAsset(pending, nil)
		require.Error(t, err)
	})
}

// Test_verifyUnlockClaim 签名节点只签"链上事实"：协调者声称的 symbol/amount/owner 必须与
// 按 burnTxHash 查到的 pending + Withdraw payload 完全一致，否则拒签。
func Test_verifyUnlockClaim(t *testing.T) {
	pending := testWithdrawPending()
	withdraw := testWithdrawPayload()
	claim := &unlockSignPayload{
		BurnTxHash:  hex.EncodeToString(pending.GetTxHash()),
		AssetSymbol: withdraw.GetAssetSymbol(),
		Amount:      pending.GetAmount(),
		Owner:       pending.GetFromAddress(),
	}
	require.NoError(t, verifyUnlockClaim(claim, pending, withdraw))

	t.Run("symbol mismatch", func(t *testing.T) {
		bad := *claim
		bad.AssetSymbol = pending.GetAssetSymbol()
		require.ErrorContains(t, verifyUnlockClaim(&bad, pending, withdraw), "symbol mismatch")
	})
	t.Run("amount mismatch", func(t *testing.T) {
		bad := *claim
		bad.Amount++
		require.ErrorContains(t, verifyUnlockClaim(&bad, pending, withdraw), "amount mismatch")
	})
	t.Run("owner mismatch", func(t *testing.T) {
		bad := *claim
		bad.Owner = "someone-else"
		require.ErrorContains(t, verifyUnlockClaim(&bad, pending, withdraw), "owner mismatch")
	})
	t.Run("already confirmed", func(t *testing.T) {
		confirmed := testWithdrawPending()
		confirmed.Confirmed = true
		require.ErrorContains(t, verifyUnlockClaim(claim, confirmed, withdraw), "already confirmed")
	})
	t.Run("not a withdraw", func(t *testing.T) {
		other := testWithdrawPending()
		other.ActionType = rtypes.TyDepositAsset
		require.ErrorContains(t, verifyUnlockClaim(claim, other, withdraw), "not a withdraw")
	})
	t.Run("burn hash mismatch", func(t *testing.T) {
		bad := *claim
		bad.BurnTxHash = hex.EncodeToString(bytes.Repeat([]byte{0x22}, 32))
		require.ErrorContains(t, verifyUnlockClaim(&bad, pending, withdraw), "burn tx hash mismatch")
	})
	t.Run("incomplete claim", func(t *testing.T) {
		require.ErrorContains(t, verifyUnlockClaim(nil, pending, withdraw), "incomplete unlock claim")
		require.ErrorContains(t, verifyUnlockClaim(claim, nil, withdraw), "incomplete unlock claim")
		require.ErrorContains(t, verifyUnlockClaim(claim, pending, nil), "incomplete unlock claim")
	})
}

// Test_isWithdrawAlreadyFinalError the chain reports "already terminal" through a gRPC string,
// so the coordinator must recognise the executor's fixed wording (and nothing else).
func Test_isWithdrawAlreadyFinalError(t *testing.T) {
	require.True(t, isWithdrawAlreadyFinalError(errors.New("withdraw already final")))
	require.True(t, isWithdrawAlreadyFinalError(errors.New("submit: withdraw already final")))
	require.False(t, isWithdrawAlreadyFinalError(nil))
	require.False(t, isWithdrawAlreadyFinalError(errors.New("withdraw already confirmed")))
}

// Test_unlockDigestVerifiable 摘要口径端到端：构造消息 → rtypes.UnlockSignDigest → btcec
// DER 签名 → 用组公钥验签。链上 verifyUnlockSig 用同一个摘要函数 + DER 解析，因此这条用例
// 证明"桥侧签的"与"链上验的"是同一份字节口径。
func Test_unlockDigestVerifiable(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	msg, err := newUnlockAsset(testWithdrawPending(), testWithdrawPayload())
	require.NoError(t, err)

	digest := rtypes.UnlockSignDigest(msg)
	sig := ecdsa.Sign(priv, digest)
	der := sig.Serialize()

	parsed, err := ecdsa.ParseDERSignature(der)
	require.NoError(t, err)
	require.True(t, parsed.Verify(digest, priv.PubKey()), "signature must verify with the group public key")

	// unlockSig 不参与摘要（否则无法验签）。
	signed := proto.Clone(msg).(*rtypes.UnlockAsset)
	signed.UnlockSig = der
	require.Equal(t, digest, rtypes.UnlockSignDigest(signed))

	// 摘要绑定四个字段：任何一个变化都必须改变摘要（签名不能被挪用到另一笔/另一金额/另一收款人）。
	other := proto.Clone(msg).(*rtypes.UnlockAsset)
	other.Amount++
	require.NotEqual(t, digest, rtypes.UnlockSignDigest(other))
	other = proto.Clone(msg).(*rtypes.UnlockAsset)
	other.Owner = "someone-else"
	require.NotEqual(t, digest, rtypes.UnlockSignDigest(other))
	other = proto.Clone(msg).(*rtypes.UnlockAsset)
	other.AssetSymbol = "OTHER"
	require.NotEqual(t, digest, rtypes.UnlockSignDigest(other))
	other = proto.Clone(msg).(*rtypes.UnlockAsset)
	other.BurnTxHash = bytes.Repeat([]byte{0x22}, 32)
	require.NotEqual(t, digest, rtypes.UnlockSignDigest(other))
}

// Test_unlockSessionName deterministic: every signer must derive the same CGGMP session name
// from the same signed content and the same round nonce, and a retry must change it.
func Test_unlockSessionName(t *testing.T) {
	msg, err := newUnlockAsset(testWithdrawPending(), testWithdrawPayload())
	require.NoError(t, err)
	require.Equal(t, unlockSessionName(msg, 7), unlockSessionName(msg, 7), "同内容同轮次必须同名")
	require.NotEqual(t, unlockSessionName(msg, 7), unlockSessionName(msg, 8), "重试（新轮次）必须换名")

	other := proto.Clone(msg).(*rtypes.UnlockAsset)
	other.Amount++
	require.NotEqual(t, unlockSessionName(msg, 7), unlockSessionName(other, 7))
}

// newUnlockSignTestChain answers the three chain queries handleUnlockSign performs: transaction
// detail (for the pending tx coordinates), GetPendingTx, and GetWithdrawFinalState.
func newUnlockSignTestChain(t *testing.T, pending *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset,
	finalState string, finalErr error) *typesmocks.Chain33Client {
	t.Helper()
	action := &rtypes.RgbxAction{
		Ty:    rtypes.TyWithdrawAsset,
		Value: &rtypes.RgbxAction_Withdraw{Withdraw: withdraw},
	}
	detail := &types.TransactionDetail{
		Tx:     &types.Transaction{Payload: types.Encode(action)},
		Height: 5,
		Index:  3,
	}
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryTransaction", mock.Anything, mock.Anything).Return(detail, nil)
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			switch in.GetFuncName() {
			case "GetPendingTx":
				return &types.Reply{IsOk: true, Msg: types.Encode(pending)}, nil
			case "GetWithdrawFinalState":
				if finalErr != nil {
					return nil, finalErr
				}
				return &types.Reply{IsOk: true, Msg: types.Encode(&types.ReplyString{Data: finalState})}, nil
			default:
				t.Fatalf("unexpected chain query %q", in.GetFuncName())
				return nil, nil
			}
		}, nil)
	return chain
}

func newUnlockSignNotify(t *testing.T, pending *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset) *ltypes.TssSignNotify {
	t.Helper()
	payload, err := json.Marshal(&unlockSignPayload{
		BurnTxHash:  hex.EncodeToString(pending.GetTxHash()),
		AssetSymbol: withdraw.GetAssetSymbol(),
		Amount:      withdraw.GetAmount(),
		Owner:       pending.GetFromAddress(),
	})
	require.NoError(t, err)
	return &ltypes.TssSignNotify{
		TxType:  transactionTypeRgbxUnlock,
		Payload: payload,
		Signers: []string{"signer-1"},
	}
}

// Test_handleUnlockSign_refusesFinalBurn F1: an already settled/released burn must never be
// signed again based on a stale LocalDB pending record, and a failed final-state query fails closed.
func Test_handleUnlockSign_refusesFinalBurn(t *testing.T) {
	pending := testWithdrawPending()
	withdraw := testWithdrawPayload()
	notify := newUnlockSignNotify(t, pending, withdraw)

	for _, tc := range []struct {
		name       string
		finalState string
		finalErr   error
		wantErr    string
	}{
		{name: "settled", finalState: withdrawFinalSettled, wantErr: "already final on chain: settled"},
		{name: "released", finalState: withdrawFinalReleased, wantErr: "already final on chain: released"},
		{name: "query error fails closed", finalErr: errors.New("rpc down"), wantErr: "read withdraw final state: rpc down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newUnlockSignTestChain(t, pending, withdraw, tc.finalState, tc.finalErr)
			client := &neutrinoClient{
				ctx:            context.Background(),
				mainChainGrpc:  chain,
				signedPayments: &memSignedPaymentStore{},
			}
			tss := &tssService{client: client}
			err := tss.handleUnlockSign(notify)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// Test_handleUnlockSign_passesFinalGateWhenOpen proves the final-state gate is not blocking an
// open burn: handleUnlockSign proceeds past it and reaches the next validation (session nonce).
func Test_handleUnlockSign_passesFinalGateWhenOpen(t *testing.T) {
	pending := testWithdrawPending()
	withdraw := testWithdrawPayload()
	chain := newUnlockSignTestChain(t, pending, withdraw, "", nil)
	client := &neutrinoClient{
		ctx:            context.Background(),
		mainChainGrpc:  chain,
		signedPayments: &memSignedPaymentStore{},
	}
	tss := &tssService{client: client}
	err := tss.handleUnlockSign(newUnlockSignNotify(t, pending, withdraw))
	require.ErrorContains(t, err, "no session nonce")
	require.NotContains(t, err.Error(), "final")
}

// Test_ensureUnlockNotFinal covers the guard directly for open / settled / released / error.
func Test_ensureUnlockNotFinal(t *testing.T) {
	burn := bytes.Repeat([]byte{0x11}, 32)
	openChain := newUnlockSignTestChain(t, testWithdrawPending(), testWithdrawPayload(), "", nil)
	require.NoError(t, ensureUnlockNotFinal(&neutrinoClient{ctx: context.Background(), mainChainGrpc: openChain}, burn))

	for _, state := range []string{withdrawFinalSettled, withdrawFinalReleased} {
		chain := newUnlockSignTestChain(t, testWithdrawPending(), testWithdrawPayload(), state, nil)
		err := ensureUnlockNotFinal(&neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}, burn)
		require.ErrorContains(t, err, "already final on chain: "+state)
	}
	errChain := newUnlockSignTestChain(t, testWithdrawPending(), testWithdrawPayload(), "", errors.New("rpc down"))
	err := ensureUnlockNotFinal(&neutrinoClient{ctx: context.Background(), mainChainGrpc: errChain}, burn)
	require.ErrorContains(t, err, "read withdraw final state")

	require.ErrorContains(t, ensureUnlockNotFinal(nil, burn), "no chain33 bridge")
}

// Test_tryUnlockWithdraw_refusesFinalBurn covers the coordinator path: the final-state gate runs
// before any CGGMP round or submission and fails closed on query errors. An open burn proceeds
// past the gate to the next step (signer selection).
func Test_tryUnlockWithdraw_refusesFinalBurn(t *testing.T) {
	pending := testWithdrawPending()
	withdraw := testWithdrawPayload()

	for _, tc := range []struct {
		name       string
		finalState string
		finalErr   error
		wantErr    string
	}{
		{name: "settled", finalState: withdrawFinalSettled, wantErr: "already final on chain: settled"},
		{name: "released", finalState: withdrawFinalReleased, wantErr: "already final on chain: released"},
		{name: "query error fails closed", finalErr: errors.New("rpc down"), wantErr: "read withdraw final state: rpc down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newUnlockSignTestChain(t, pending, withdraw, tc.finalState, tc.finalErr)
			n := &neutrinoClient{
				ctx:               context.Background(),
				mainChainGrpc:     chain,
				mainChainForkGate: newTestActiveForkGate(),
				signedPayments:    &memSignedPaymentStore{},
			}
			n.tss = &tssService{client: n}
			err := n.tryUnlockWithdraw(pending)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("open burn passes final gate", func(t *testing.T) {
		chain := newUnlockSignTestChain(t, pending, withdraw, "", nil)
		n := &neutrinoClient{
			ctx:               context.Background(),
			mainChainGrpc:     chain,
			mainChainForkGate: newTestActiveForkGate(),
			signedPayments:    &memSignedPaymentStore{},
		}
		// Non-empty materialsByGen with no DKG material makes signer selection return empty
		// immediately instead of polling; reaching it proves the final-state gate passed.
		n.tss = &tssService{client: n, materialsByGen: map[uint64]*generationKeyMaterial{0: {}}}
		err := n.tryUnlockWithdraw(pending)
		require.ErrorContains(t, err, "no tss signers available")
		require.NotContains(t, err.Error(), "final")
	})
}

// Test_handleUnrecoverableRgb20Withdraw_requestsUnlockAndRecordsState covers the bridge-side
// mismatch/unrecoverable -> unlock request path: a payout mismatch is retryable (not
// unrecoverable), while a permanent error with no payment signature records the unlock-pending
// state (which is not a payment signature, so the unlock retry remains eligible).
func Test_handleUnrecoverableRgb20Withdraw_requestsUnlockAndRecordsState(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "unlock_state.db")
	if err != nil {
		t.Skipf("openWalletDB requires bdb driver (environment): %v", err)
	}
	defer db.Close()
	n := &neutrinoClient{neutrinoCfg: neutrino.Config{Database: db}}

	// Payout mismatch is deliberately NOT unrecoverable: it retries and is resolved by manual
	// Abandon/Unlock or by fixing the fee configuration.
	mismatch := &rgb20.WithdrawPayoutMismatchError{Payout: 900, Expected: 950, Pending: 1000, Fee: 50}
	_, unrecoverable := rgb20.IsUnrecoverableWithdraw(mismatch)
	require.False(t, unrecoverable, "payout mismatch must stay retryable")

	// A permanent sidecar error with no signature triggers an automatic unlock request.
	pending := testWithdrawPending()
	cause := rgb20.NewUnrecoverableWithdrawError("asset-contract-mismatch", errors.New("contract mismatch"))
	class, unrecoverable := rgb20.IsUnrecoverableWithdraw(cause)
	require.True(t, unrecoverable)
	require.Equal(t, "asset-contract-mismatch", class)

	continueSettle := n.handleUnrecoverableRgb20Withdraw(pending, class, cause)
	require.False(t, continueSettle)
	require.Equal(t, withdrawStatusUnlockPending, n.getWithdrawState(pending.GetTxHash()))
	require.True(t, unlockEligible(true, n.getWithdrawState(pending.GetTxHash()), n.hasSignedPayment(pending.GetTxHash())),
		"unlock-pending is a local request state, not a payment signature")
}
