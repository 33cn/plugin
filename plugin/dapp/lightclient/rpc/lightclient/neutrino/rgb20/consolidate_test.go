package rgb20

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// consolidationFixture 一笔形状合法的合并交易：两枚 RGB seal 输入（各带 witnessScript）+
// 一笔主池费输入，输出 = OP_RETURN + 共享 seal dust + 主池找零。
type consolidationFixture struct {
	psbt       []byte
	sealOuts   []string
	totalAsset int64
	poolScript []byte
	tssScript  []byte
}

func newConsolidationFixture(t *testing.T, bridge *fakeBridge, fee uint64) *consolidationFixture {
	t.Helper()
	userA := "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u"
	userB := "1NLHPEcbTWWxxU3dGUZBhayjrCHD3psX7k"
	sealA := bridge.registerRgbSealScript(userA)
	sealB := bridge.registerRgbSealScript(userB)
	wsA, err := rtypes.DeriveRgbSealWitnessScript(userA, testRgbSealTssPub)
	require.NoError(t, err)
	wsB, err := rtypes.DeriveRgbSealWitnessScript(userB, testRgbSealTssPub)
	require.NoError(t, err)
	tssScript := bridge.TSSPkScript()
	poolScript := bridge.RgbSealPoolPkScript()
	require.NotEmpty(t, poolScript)

	opA := wire.OutPoint{Hash: chainhashFromHex(t, "01"), Index: 0}
	opB := wire.OutPoint{Hash: chainhashFromHex(t, "02"), Index: 0}
	opFee := wire.OutPoint{Hash: chainhashFromHex(t, "03"), Index: 0}

	tx := wire.NewMsgTx(wire.TxVersion)
	for _, op := range []wire.OutPoint{opA, opB, opFee} {
		tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	}
	tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	tx.AddTxOut(wire.NewTxOut(546, poolScript))
	// 100_000 fee input + 2*546 seal dust - 546 pool output - fee = change.
	change := int64(100_000+2*546) - 546 - int64(fee)
	tx.AddTxOut(wire.NewTxOut(change, tssScript))

	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo = &wire.TxOut{Value: 546, PkScript: sealA}
	p.Inputs[0].WitnessScript = wsA
	p.Inputs[1].WitnessUtxo = &wire.TxOut{Value: 546, PkScript: sealB}
	p.Inputs[1].WitnessScript = wsB
	p.Inputs[2].WitnessUtxo = &wire.TxOut{Value: 100_000, PkScript: tssScript}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return &consolidationFixture{
		psbt:       buf.Bytes(),
		sealOuts:   []string{opA.String(), opB.String()},
		totalAsset: 3_000,
		poolScript: poolScript,
		tssScript:  tssScript,
	}
}

func chainhashFromHex(t *testing.T, hexByte string) chainhash.Hash {
	t.Helper()
	var h chainhash.Hash
	b, err := hex.DecodeString(hexByte)
	require.NoError(t, err)
	copy(h[:], b)
	return h
}

// consolidationValidation 构造侧车对一份合并非签 PSBT 的有效 RGB consignment 校验结果：
// 关闭声明的输入 seal、在 PSBT txid 的共享 seal 输出上打开合计金额的收款 seal。
func consolidationValidation(t *testing.T, psbtBytes []byte, sealOuts []string, amount int64,
	poolScript []byte) *pb.ConsignmentValidation {
	t.Helper()
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	require.NoError(t, err)
	anchor := p.UnsignedTx.TxHash().String()
	poolVout := -1
	for i, out := range p.UnsignedTx.TxOut {
		if bytes.Equal(out.PkScript, poolScript) {
			poolVout = i
			break
		}
	}
	require.GreaterOrEqual(t, poolVout, 0, "fixture must contain the shared seal output")
	outpoint := fmt.Sprintf("%s:%d", anchor, poolVout)
	return &pb.ConsignmentValidation{
		Valid:               true,
		Amount:              amount,
		AssetId:             mockSidecarAssetID,
		ClosedSeals:         append([]string(nil), sealOuts...),
		RecipientSeal:       outpoint,
		RecipientSealScript: append([]byte(nil), poolScript...),
		OpenedSeals: []*pb.OpenedSeal{
			{Outpoint: outpoint, Amount: amount, AssetId: mockSidecarAssetID},
		},
	}
}

func repeatedConsolidationValidation(v *pb.ConsignmentValidation, n int) []*pb.ConsignmentValidation {
	out := make([]*pb.ConsignmentValidation, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestValidateConsolidatePsbt_accepts_the_expected_shape(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	mock.ValidateResp = repeatedConsolidationValidation(
		consolidationValidation(t, f.psbt, f.sealOuts, f.totalAsset, f.poolScript), 1)

	err := adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        f.psbt,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	})
	require.NoError(t, err)
}

func TestValidateConsolidatePsbt_enforces_local_seal_asset_symbol(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	mock.ValidateResp = repeatedConsolidationValidation(
		consolidationValidation(t, f.psbt, f.sealOuts, f.totalAsset, f.poolScript), 2)
	base := ValidateConsolidateRequest{
		Psbt:        f.psbt,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	}

	t.Run("normalized symbol matches", func(t *testing.T) {
		req := base
		req.AssetSymbol = " rgb20_usdt "
		require.NoError(t, adapter.ValidateConsolidatePsbt(&req))
	})
	t.Run("other asset symbol is rejected", func(t *testing.T) {
		req := base
		req.AssetSymbol = "RGB20_OTHER"
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&req), "does not match the local seal asset")
	})
	t.Run("empty asset symbol is rejected", func(t *testing.T) {
		req := base
		req.AssetSymbol = ""
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&req), "asset symbol is required")
	})
	t.Run("unknown seal input is rejected", func(t *testing.T) {
		err := adapter.ValidateConsolidatePsbt(&base)
		require.NoError(t, err)
		adapter.seals = newSealIndex(newMemStore())
		require.NoError(t, adapter.seals.Add(&Seal{Outpoint: f.sealOuts[0], AssetSymbol: "RGB20_USDT", Amount: 1_500}))
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&base), "not in the local seal index")
	})
	t.Run("mixed seal assets are rejected", func(t *testing.T) {
		adapter.seals = newSealIndex(newMemStore())
		require.NoError(t, adapter.seals.Add(&Seal{Outpoint: f.sealOuts[0], AssetSymbol: "RGB20_USDT", Amount: 1_500}))
		require.NoError(t, adapter.seals.Add(&Seal{Outpoint: f.sealOuts[1], AssetSymbol: "RGB20_OTHER", Amount: 1_500}))
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&base), "different assets")
	})
	t.Run("seal without a local symbol is rejected", func(t *testing.T) {
		adapter.seals = newSealIndex(newMemStore())
		for _, op := range f.sealOuts {
			require.NoError(t, adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "  ", Amount: 1_500}))
		}
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&base), "no asset symbol")
	})
}

func TestValidateConsolidatePsbt_rejects_wrong_inputs(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	// BTC deposit scripts carry no RGB state: spending one as a seal is refused even if declared.
	btcDeposit := make([]byte, 34)
	btcDeposit[0], btcDeposit[1] = 0x00, 0x20
	bridge.registerDepositScript(btcDeposit, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u")

	// The fixture's inputs are fine; declaring a *different* seal set must be rejected.
	err := adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        f.psbt,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  []string{f.sealOuts[0]},
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	})
	require.ErrorContains(t, err, "do not match the declared set")

	// A PSBT input that is an unregistered script is not bridge-controlled.
	p, err := psbt.NewFromRawBytes(bytes.NewReader(f.psbt), false)
	require.NoError(t, err)
	p.Inputs[0].WitnessUtxo.PkScript = btcDeposit
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	err = adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        buf.Bytes(),
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	})
	require.Error(t, err)
}

func TestValidateConsolidatePsbt_rejects_a_non_pool_output(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}

	p, err := psbt.NewFromRawBytes(bytes.NewReader(f.psbt), false)
	require.NoError(t, err)
	p.UnsignedTx.TxOut[1].PkScript = []byte{0x51} // not the shared seal script
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	err = adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        buf.Bytes(),
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	})
	require.ErrorContains(t, err, "neither the shared seal script nor the main pool")
}

func TestValidateConsolidatePsbt_rejects_fee_above_the_cap(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}

	err := adapter.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        f.psbt,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  1, // 5000 sat is far above (size+3*108)*1
	})
	require.ErrorContains(t, err, "above governance cap")
}

// consolidationAdapter 返回一个配置好费率/候选的适配器与假侧车/桥。
func consolidationAdapter(t *testing.T) (*Adapter, *MockSidecar, *fakeBridge, func()) {
	t.Helper()
	mock := NewMockSidecar()
	bridge := &fakeBridge{
		withdrawFeeRate:    2,
		withdrawMaxFeeRate: 50,
	}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	f := newConsolidationFixture(t, bridge, 5_000)
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}
	unusedOut := wire.OutPoint{Hash: chainhashFromHex(t, "05"), Index: 0}
	bridge.reserveConsolidationFn = func(feeRate int64, maxInputs uint32) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{
			{Outpoint: feeOut.String(), PkScript: bridge.TSSPkScript(), Amount: 100_000},
			{Outpoint: unusedOut.String(), PkScript: bridge.TSSPkScript(), Amount: 50_000},
		}, nil
	}
	// Mark the fee input that the (fake) sidecar says it used.
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{
		Psbt:             f.psbt,
		InputAmounts:     []int64{1_500, 1_500},
		InputSeals:       f.sealOuts,
		UsedFeeInputs:    []string{feeOut.String()},
		Consignment:      []byte("consignment"),
		Txid:             "aa",
		Fee:              5_000,
		SharedSealScript: f.poolScript,
		TotalAmount:      f.totalAsset,
	}
	mock.ValidateResp = repeatedConsolidationValidation(
		consolidationValidation(t, f.psbt, f.sealOuts, f.totalAsset, f.poolScript), 4)
	mock.FinalizeConsolidationResp = &pb.FinalizeConsolidationResponse{
		Txid:         "aa",
		SealOutpoint: "aa:1",
		RawTx:        []byte{0x01},
	}
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	return adapter, mock, bridge, cleanup
}

func TestConsolidate_full_flow_reserves_and_releases_candidates(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()

	res, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol:      "RGB20_USDT",
		MinSeals:         2,
		MaxInputs:        4,
		MinConfirmations: 0,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "aa", res.Txid)
	require.Equal(t, 2, res.InputCount)
	require.Equal(t, int64(3_000), res.TotalAmount)
	require.Equal(t, "aa:1", res.SealOutpoint)

	reqs := mock.consolidationRequests()
	require.Len(t, reqs, 1)
	require.Equal(t, uint32(4), reqs[0].GetMaxInputs())
	require.Len(t, reqs[0].GetFeeInputCandidates(), 2, "the bridge-supplied candidates are forwarded")

	require.Equal(t, 1, bridge.signConsolidateCalls)
	require.NotNil(t, bridge.consolidationSignReq)
	require.Equal(t, int64(2), bridge.consolidationSignReq.FeeRate)
	require.Equal(t, int64(3_000), bridge.consolidationSignReq.Amount)
	bridge.mu.Lock()
	feeSymbols := append([]string(nil), bridge.withdrawFeeSymbols...)
	maxSymbols := append([]string(nil), bridge.withdrawMaxFeeSymbols...)
	reserveSymbols := append([]string(nil), bridge.reserveConsolidationSymbols...)
	bridge.mu.Unlock()
	require.Contains(t, feeSymbols, "RGB20_USDT")
	require.Contains(t, maxSymbols, "RGB20_USDT")
	require.Contains(t, reserveSymbols, "RGB20_USDT")

	// The unused candidate is released; the used one stays leased for the broadcast.
	var released []string
	for _, set := range bridge.releaseCalls {
		for _, c := range set {
			released = append(released, c.Outpoint)
		}
	}
	require.Contains(t, released, wire.OutPoint{Hash: chainhashFromHex(t, "05"), Index: 0}.String())
	require.NotContains(t, released, wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String())

	require.Contains(t, bridge.rawBroadcasts, "aa")
	seal, ok := adapter.seals.Get("aa:1")
	require.True(t, ok, "the consolidated seal enters the local index")
	require.Equal(t, SealStatusPendingMint, seal.Status)
	require.Equal(t, int64(3_000), seal.Amount)
}

func TestConsolidate_below_threshold_is_a_no_op(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{} // empty psbt = no-op

	res, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 10, MaxInputs: 16,
	})
	require.NoError(t, err)
	require.Nil(t, res)
	require.Zero(t, bridge.signConsolidateCalls)
	// Every candidate is released (none was used).
	require.NotEmpty(t, bridge.releaseCalls)
	require.Len(t, bridge.releaseCalls[0], 2)
}

func TestConsolidate_build_failure_releases_every_candidate(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	mock.BuildConsolidationErr = errors.New("sidecar down")

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "BuildConsolidation")
	require.Zero(t, bridge.signConsolidateCalls)
	require.NotEmpty(t, bridge.releaseCalls)
	require.Len(t, bridge.releaseCalls[0], 2)
}

func TestConsolidate_refuses_fewer_than_two_inputs(t *testing.T) {
	adapter, _, _, cleanup := consolidationAdapter(t)
	defer cleanup()
	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 1,
	})
	require.ErrorContains(t, err, "at least 2")
}

// A finalized consolidation whose broadcast fails must be retried, not abandoned: the sidecar has
// already marked its input seals consumed.
func TestConsolidate_broadcast_failure_is_retried_from_the_outbox(t *testing.T) {
	adapter, _, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	bridge.setBroadcastErr(errors.New("btcd down"))
	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "broadcast consolidation")
	raw, err := adapter.store.Get(consolidationPendingBucket, []byte("aa"))
	require.NoError(t, err, "the finalized tx must be persisted before broadcast")
	require.Equal(t, []byte{0x01}, raw)

	bridge.setBroadcastErr(nil)
	adapter.flushPendingConsolidations()
	require.Contains(t, bridge.rawBroadcasts, "aa")
	_, err = adapter.store.Get(consolidationPendingBucket, []byte("aa"))
	require.Error(t, err, "a successful retry clears the outbox entry")
}

// TestConsolidate_ValidationFailureAbandonsBuiltPsbt covers S4: when a built consolidation
// fails validation before signing, the coordinator releases the sidecar's persisted seal
// reservation via AbandonConsolidation.
func TestConsolidate_ValidationFailureAbandonsBuiltPsbt(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(f.psbt), false)
	require.NoError(t, err)
	// Break an output so ValidateConsolidatePsbt rejects the build.
	p.UnsignedTx.TxOut[1].PkScript = []byte{0x51}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	badPsbt := buf.Bytes()
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{
		Psbt:        badPsbt,
		Consignment: []byte("consignment"),
		InputSeals:  f.sealOuts,
		TotalAmount: f.totalAsset,
		Txid:        "bad-txid",
	}
	mock.FinalizeConsolidationResp = &pb.FinalizeConsolidationResponse{
		Txid: "bad-txid", SealOutpoint: "bad-txid:1", RawTx: []byte{1},
	}

	_, err = adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 2,
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "validate consolidation")
	require.Equal(t, [][]byte{badPsbt}, mock.consolidationAbandonRequests(),
		"validation failure must abandon the built consolidation")
	require.Zero(t, bridge.signConsolidateCalls)
}

// TestConsolidate_builtRecordPersistedAndClearedOnSuccess: a successful consolidation leaves no
// built-but-unfinalized marker and no outbox record.
func TestConsolidate_builtRecordPersistedAndClearedOnSuccess(t *testing.T) {
	adapter, _, _, cleanup := consolidationAdapter(t)
	defer cleanup()

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err, "finalize success must clear the built marker")
	_, err = adapter.store.Get(consolidationPendingBucket, []byte("aa"))
	require.Error(t, err, "successful broadcast clears the outbox")
}

// TestConsolidate_ValidationFailureAbandonsBuiltPsbtAssertCleared verifies a failure path that
// successfully abandons also removes the persisted built record.
func TestConsolidate_ValidationFailureClearsBuiltRecord(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(f.psbt), false)
	require.NoError(t, err)
	p.UnsignedTx.TxOut[1].PkScript = []byte{0x51}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{
		Psbt:        buf.Bytes(),
		Consignment: []byte("consignment"),
		InputSeals:  f.sealOuts,
		TotalAmount: f.totalAsset,
		Txid:        "bad-txid",
	}
	_, err = adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 2,
	})
	require.Error(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("bad-txid"))
	require.Error(t, err, "successful abandon must clear the built record")
}

// TestConsolidate_recoversOrphanedBuiltConsolidation simulates a crash after build: the built
// PSBT marker survives, and the next Consolidate abandons it before doing anything else.
func TestConsolidate_recoversOrphanedBuiltConsolidation(t *testing.T) {
	adapter, mock, _, cleanup := consolidationAdapter(t)
	defer cleanup()
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{} // this round is a no-op
	require.NoError(t, adapter.store.Put(consolidationBuiltBucket, []byte("orphan-txid"), []byte("orphan-psbt")))

	res, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	require.Nil(t, res)
	require.Equal(t, [][]byte{[]byte("orphan-psbt")}, mock.consolidationAbandonRequests())
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("orphan-txid"))
	require.Error(t, err, "successful abandon deletes the orphan marker")
}

// TestConsolidate_recoveryRetriesAfterAbandonFailure: if AbandonConsolidation fails, the built
// record stays and a later round retries.
func TestConsolidate_recoveryRetriesAfterAbandonFailure(t *testing.T) {
	adapter, mock, _, cleanup := consolidationAdapter(t)
	defer cleanup()
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{}
	require.NoError(t, adapter.store.Put(consolidationBuiltBucket, []byte("retry-txid"), []byte("retry-psbt")))

	mock.AbandonErr = errors.New("sidecar unavailable")
	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("retry-txid"))
	require.NoError(t, err, "failed abandon keeps the built record for retry")
	require.Len(t, mock.consolidationAbandonRequests(), 1)

	mock.AbandonErr = nil
	_, err = adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("retry-txid"))
	require.Error(t, err, "second round abandons and clears the record")
	require.Len(t, mock.consolidationAbandonRequests(), 2)
}

// TestConsolidate_recoveryDoesNotDeletePendingOutbox: cleaning built orphans never removes a
// finalized outbox entry.
func TestConsolidate_recoveryDoesNotDeletePendingOutbox(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{}
	bridge.setBroadcastErr(errors.New("btcd down"))
	require.NoError(t, adapter.store.Put(consolidationBuiltBucket, []byte("orphan-txid"), []byte("orphan-psbt")))
	require.NoError(t, adapter.store.Put(consolidationPendingBucket, []byte("aa"), []byte{0x01}))

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("orphan-txid"))
	require.Error(t, err, "built orphan is abandoned and deleted")
	raw, err := adapter.store.Get(consolidationPendingBucket, []byte("aa"))
	require.NoError(t, err, "finalized outbox record must not be deleted by orphan recovery")
	require.Equal(t, []byte{0x01}, raw)
}

// failingBucketStore fails Put on one bucket to exercise the built-marker persist failure path.
type failingBucketStore struct {
	KVStore
	failBucket []byte
}

func (s *failingBucketStore) Put(bucket, key, value []byte) error {
	if bytes.Equal(bucket, s.failBucket) {
		return errors.New("disk full")
	}
	return s.KVStore.Put(bucket, key, value)
}

// TestConsolidate_recoveryReleasesFeeInputsWhenAbandonReleased: when orphan recovery abandons a
// built consolidation (released=true), the main-pool fee input leased at build time must be
// released too (only the seal inputs were released by the sidecar).
func TestConsolidate_recoveryReleasesFeeInputsWhenAbandonReleased(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{} // this round is a no-op
	require.NoError(t, adapter.store.Put(consolidationBuiltBucket, []byte("orphan-txid"), f.psbt))

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	released := bridge.releasedOutpoints()
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "03"), Index: 0}.String()
	require.Contains(t, released, feeOut, "the abandoned consolidation's main-pool fee input must be released")
	require.NotContains(t, released, f.sealOuts[0], "seal inputs are not fee-input leases")
	require.NotContains(t, released, f.sealOuts[1], "seal inputs are not fee-input leases")
	var fee *FeeInputCandidate
	for _, call := range bridge.releaseCalls {
		for _, c := range call {
			if c.Outpoint == feeOut {
				fee = c
			}
		}
	}
	require.NotNil(t, fee)
	require.Equal(t, int64(100_000), fee.Amount)
	require.Equal(t, f.tssScript, fee.PkScript)
}

// TestConsolidate_recoveryDoesNotReleaseFeeInputsWhenAlreadyFinalized: released=false means the
// consolidation was already finalized; its outbox entry may still broadcast, so the fee inputs
// must remain leased.
func TestConsolidate_recoveryDoesNotReleaseFeeInputsWhenAlreadyFinalized(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{}
	mock.AbandonReleases = []bool{false}
	require.NoError(t, adapter.store.Put(consolidationBuiltBucket, []byte("orphan-txid"), f.psbt))

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "03"), Index: 0}.String()
	require.NotContains(t, bridge.releasedOutpoints(), feeOut,
		"fee inputs of an already finalized consolidation must not be released")
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("orphan-txid"))
	require.Error(t, err, "successful abandon deletes the orphan marker")
}

// TestConsolidate_builtPersistFailureAbandonsBeforeSigning: failing to persist the built marker
// must immediately abandon the sidecar reservation, release candidates, and never sign.
func TestConsolidate_builtPersistFailureAbandonsBeforeSigning(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	adapter.store = &failingBucketStore{KVStore: adapter.store, failBucket: consolidationBuiltBucket}

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "persist built consolidation")
	require.Zero(t, bridge.signConsolidateCalls, "must not proceed to signing when persistence fails")
	require.Len(t, mock.consolidationAbandonRequests(), 1, "built reservation must be abandoned immediately")
	require.NotEmpty(t, bridge.releaseCalls, "reserved candidates must be released")
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err)
}

// TestValidateConsolidatePsbt_rejects_userDepositScriptOutputs pins the "bridge payment must not
// land on a user P2WSH deposit script" invariant for consolidation: neither the shared-seal
// output nor the BTC change output may pay a registered user deposit script.
func TestValidateConsolidatePsbt_rejects_userDepositScriptOutputs(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	userDeposit := make([]byte, 34)
	userDeposit[0], userDeposit[1] = 0x00, 0x20
	bridge.registerDepositScript(userDeposit, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u")

	baseReq := ValidateConsolidateRequest{
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	}
	for _, outIdx := range []int{1, 2} { // 1 = shared-seal output, 2 = change
		t.Run("output", func(t *testing.T) {
			p, err := psbt.NewFromRawBytes(bytes.NewReader(f.psbt), false)
			require.NoError(t, err)
			p.UnsignedTx.TxOut[outIdx].PkScript = userDeposit
			var buf bytes.Buffer
			require.NoError(t, p.Serialize(&buf))
			req := baseReq
			req.Psbt = buf.Bytes()
			err = adapter.ValidateConsolidatePsbt(&req)
			require.ErrorContains(t, err, "neither the shared seal script nor the main pool")
		})
	}
}

// finalizedPSBTForTest marks every input of psbtBytes as finalized and returns the signed PSBT
// bytes, its txid and the raw network transaction extracted from it.
func finalizedPSBTForTest(t *testing.T, psbtBytes []byte) (signedPSBT []byte, txid string, rawTx []byte) {
	t.Helper()
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	require.NoError(t, err)
	for i := range p.Inputs {
		var w bytes.Buffer
		require.NoError(t, psbt.WriteTxWitness(&w, wire.TxWitness{[]byte{0x51}}))
		p.Inputs[i].FinalScriptWitness = w.Bytes()
		p.Inputs[i].FinalScriptSig = nil
		p.Inputs[i].PartialSigs = nil
	}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	tx, err := psbt.Extract(p)
	require.NoError(t, err)
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	return buf.Bytes(), tx.TxHash().String(), raw.Bytes()
}

// TestConsolidate_outboxWriteFailureRecoversFinalizedTx: FinalizeConsolidation has already
// consumed the input seals. If the outbox write fails, the signed built marker must let the next
// tick recover and broadcast the finalized transaction (never silently lose it and never abandon
// it), and the fee input must remain leased because the finalized tx spends it.
func TestConsolidate_outboxWriteFailureRecoversFinalizedTx(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	signedPSBT, txid, rawTx := finalizedPSBTForTest(t, f.psbt)
	bridge.signedPSBT = signedPSBT
	mock.FinalizeConsolidationResp = &pb.FinalizeConsolidationResponse{
		Txid: txid, SealOutpoint: txid + ":1", RawTx: rawTx,
	}
	failing := &failingBucketStore{KVStore: adapter.store, failBucket: consolidationPendingBucket}
	adapter.store = failing

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "persist consolidation broadcast outbox")
	marker, err := adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.NoError(t, err, "the signed built marker must remain after an outbox write failure")
	require.Equal(t, signedPSBT, marker, "the marker was upgraded to the signed PSBT before finalize")
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String()
	require.NotContains(t, bridge.releasedOutpoints(), feeOut,
		"the finalized tx spends its fee input; recovery still needs that lease")
	require.Empty(t, mock.consolidationAbandonRequests(),
		"a finalized consolidation must never be abandoned")

	// Next tick: the sidecar reports the consolidation already finalized (released=false).
	// Recovery extracts the raw tx from the marker, moves it into the outbox, and the flush
	// broadcasts it.
	failing.failBucket = nil
	mock.AbandonReleases = []bool{false}
	mock.BuildConsolidationResp = &pb.BuildConsolidationResponse{} // no new build this round
	bridge.mu.Lock()
	bridge.reserveConsolidationFn = nil // this round is recovery only; do not lease new fee inputs
	bridge.mu.Unlock()
	_, err = adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.NoError(t, err)
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err, "recovered marker is cleared after moving the tx to the outbox")
	require.Contains(t, bridge.rawBroadcasts, txid, "the recovered finalized tx must be broadcast")
	_, err = adapter.store.Get(consolidationPendingBucket, []byte(txid))
	require.Error(t, err, "successful broadcast clears the recovered outbox entry")
	require.NotContains(t, bridge.releasedOutpoints(), feeOut,
		"recoverOrphanedConsolidations must not release a finalized consolidation's fee input")
}

// TestConsolidate_finalizeErrorWithAbandonNotReleasedRecoversSignedMarker: FinalizeConsolidation
// failed at the RPC boundary, but AbandonConsolidation reports released=false (the sidecar pending
// entry is gone, i.e. it finalized before the response was lost). The signed marker must be
// recovered into the broadcast outbox, the marker deleted only after the outbox write, and the
// fee-input lease kept because the finalized tx spends it.
func TestConsolidate_finalizeErrorWithAbandonNotReleasedRecoversSignedMarker(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	signedPSBT, txid, rawTx := finalizedPSBTForTest(t, f.psbt)
	bridge.signedPSBT = signedPSBT
	mock.FinalizeConsolidationErr = errors.New("rpc timeout after finalize")
	mock.AbandonReleases = []bool{false}

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "FinalizeConsolidation")
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err, "the signed marker is cleared only after the outbox write succeeds")
	raw, err := adapter.store.Get(consolidationPendingBucket, []byte(txid))
	require.NoError(t, err, "the finalized tx must be recovered into the outbox")
	require.Equal(t, rawTx, raw)
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String()
	require.NotContains(t, bridge.releasedOutpoints(), feeOut,
		"the finalized tx spends its fee input; the lease must be kept")
	abandonReqs := mock.consolidationAbandonRequests()
	require.Len(t, abandonReqs, 1)
	require.Equal(t, signedPSBT, abandonReqs[0], "abandon probes the sidecar with the signed marker")
}

// TestConsolidate_emptyRawTxAfterFinalizeRecoversSignedMarker: a successful Finalize RPC that
// returns no RawTx has still consumed the sidecar's seals (released=false). Treat it as finalized
// and recover the transaction from the signed marker instead of abandoning/deleting it.
func TestConsolidate_emptyRawTxAfterFinalizeRecoversSignedMarker(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	signedPSBT, txid, rawTx := finalizedPSBTForTest(t, f.psbt)
	bridge.signedPSBT = signedPSBT
	mock.FinalizeConsolidationResp = &pb.FinalizeConsolidationResponse{
		Txid: txid, SealOutpoint: txid + ":1", RawTx: nil,
	}
	mock.AbandonReleases = []bool{false}

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "empty consolidation tx")
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err)
	raw, err := adapter.store.Get(consolidationPendingBucket, []byte(txid))
	require.NoError(t, err)
	require.Equal(t, rawTx, raw)
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String()
	require.NotContains(t, bridge.releasedOutpoints(), feeOut,
		"the finalized tx spends its fee input; the lease must be kept")
}

// TestConsolidate_finalizeErrorAbandonReleasedDeletesMarker: when Finalize fails before the
// sidecar finalized anything, AbandonConsolidation returns released=true and the built marker is
// cleared and the fee-input candidates are released as before.
func TestConsolidate_finalizeErrorAbandonReleasedDeletesMarker(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	signedPSBT, _, _ := finalizedPSBTForTest(t, f.psbt)
	bridge.signedPSBT = signedPSBT
	mock.FinalizeConsolidationErr = errors.New("rejected before finalize")

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "FinalizeConsolidation")
	_, err = adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.Error(t, err, "a released abandon clears the built marker")
	_, err = adapter.store.Get(consolidationPendingBucket, []byte(signedPSBTTxid(t, signedPSBT)))
	require.Error(t, err, "nothing must be outboxed after a released abandon")
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String()
	require.Contains(t, bridge.releasedOutpoints(), feeOut)
}

// TestConsolidate_finalizeRecoveryKeepsMarkerWhenOutboxWriteFails: if the recovery outbox write
// fails, the signed marker stays for a later attempt and the fee-input lease stays held.
func TestConsolidate_finalizeRecoveryKeepsMarkerWhenOutboxWriteFails(t *testing.T) {
	adapter, mock, bridge, cleanup := consolidationAdapter(t)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	signedPSBT, _, _ := finalizedPSBTForTest(t, f.psbt)
	bridge.signedPSBT = signedPSBT
	mock.FinalizeConsolidationErr = errors.New("rpc timeout after finalize")
	mock.AbandonReleases = []bool{false}
	adapter.store = &failingBucketStore{KVStore: adapter.store, failBucket: consolidationPendingBucket}

	_, err := adapter.Consolidate(context.Background(), &ConsolidateRequest{
		AssetSymbol: "RGB20_USDT", MinSeals: 2, MaxInputs: 4,
	})
	require.ErrorContains(t, err, "persist consolidation broadcast outbox")
	marker, err := adapter.store.Get(consolidationBuiltBucket, []byte("aa"))
	require.NoError(t, err, "the signed marker must stay when the recovery outbox write fails")
	require.Equal(t, signedPSBT, marker)
	feeOut := wire.OutPoint{Hash: chainhashFromHex(t, "04"), Index: 0}.String()
	require.NotContains(t, bridge.releasedOutpoints(), feeOut)
}

// signedPSBTTxid extracts the txid of a signed PSBT for test assertions.
func signedPSBTTxid(t *testing.T, psbtBytes []byte) string {
	t.Helper()
	txid, _, ok := finalizedConsolidationFromMarker(psbtBytes)
	require.True(t, ok)
	return txid
}

// TestValidateConsolidatePsbt_requires_a_bound_rgb_consignment pins I3: PSBT structure/fees alone
// are not enough; a consolidation PSBT must carry a valid RGB consignment that closes exactly the
// PSBT seal inputs and opens the total amount on the shared seal script anchored at this txid.
func TestValidateConsolidatePsbt_requires_a_bound_rgb_consignment(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()
	f := newConsolidationFixture(t, bridge, 5_000)
	for _, op := range f.sealOuts {
		_ = adapter.seals.Add(&Seal{Outpoint: op, AssetSymbol: "RGB20_USDT", Amount: 1_500})
	}
	baseReq := ValidateConsolidateRequest{
		Psbt:        f.psbt,
		Consignment: []byte("consignment"),
		AssetSymbol: "RGB20_USDT",
		InputSeals:  f.sealOuts,
		Amount:      f.totalAsset,
		FeeRate:     2,
		MaxFeeRate:  50,
	}
	validResp := func() *pb.ConsignmentValidation {
		return consolidationValidation(t, f.psbt, f.sealOuts, f.totalAsset, f.poolScript)
	}

	t.Run("missing consignment fails closed", func(t *testing.T) {
		req := baseReq
		req.Consignment = nil
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&req),
			"consolidation validation requires the RGB consignment")
		require.Empty(t, mock.validateRequests(), "no sidecar call without a consignment")
	})

	t.Run("valid consignment sends the exact binding expectations to the sidecar", func(t *testing.T) {
		mock.ValidateResp = []*pb.ConsignmentValidation{validResp()}
		require.NoError(t, adapter.ValidateConsolidatePsbt(&baseReq))
		reqs := mock.validateRequests()
		require.Len(t, reqs, 1)
		require.Equal(t, baseReq.Consignment, reqs[0].GetConsignment())
		require.Equal(t, f.totalAsset, reqs[0].GetExpectedAmount())
		require.Equal(t, f.poolScript, reqs[0].GetExpectedRecipientSeal())
		require.Equal(t, f.sealOuts, reqs[0].GetExpectedClosedSeals())
	})

	t.Run("sidecar-invalid consignment is rejected", func(t *testing.T) {
		mock.ValidateResp = []*pb.ConsignmentValidation{
			{Valid: false, ErrorMessage: "tampered RGB transition"},
		}
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&baseReq),
			"consolidation consignment invalid: tampered RGB transition")
	})

	t.Run("consignment anchored at another tx is rejected", func(t *testing.T) {
		resp := validResp()
		resp.RecipientSeal = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff:1"
		mock.ValidateResp = []*pb.ConsignmentValidation{resp}
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&baseReq),
			"does not match the psbt output")
	})

	t.Run("consignment for another contract is rejected", func(t *testing.T) {
		resp := validResp()
		resp.AssetId = "rgb:other-contract"
		mock.ValidateResp = []*pb.ConsignmentValidation{resp}
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&baseReq),
			"does not match asset")
	})

	t.Run("consignment that leaves an input seal unclosed is rejected", func(t *testing.T) {
		resp := validResp()
		resp.ClosedSeals = resp.ClosedSeals[:1]
		mock.ValidateResp = []*pb.ConsignmentValidation{resp}
		require.ErrorContains(t, adapter.ValidateConsolidatePsbt(&baseReq),
			"is not closed by the consignment")
	})
}
