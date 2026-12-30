package neutrino

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rgb20pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/stretchr/testify/require"
)

const rgbSealTestAssetID = "rgb:asset-RGB20_USDT"

// newRgbSealTestAdapter starts an in-memory fake sidecar and connects a real rgb20 adapter
// (registering the RGB20_USDT contract).
func newRgbSealTestAdapter(t *testing.T, mock *rgb20.MockSidecar) *rgb20.Adapter {
	t.Helper()
	mock.Assets = append(mock.Assets, &rgb20pb.AssetInfo{
		AssetId:     rgbSealTestAssetID,
		AssetSymbol: "USDT",
		Schema:      "InflatableFungibleAsset",
		Precision:   6,
	})
	sock, cleanup := rgb20.StartTestSidecar(t, mock)
	adapter, err := rgb20.NewAdapter(rgb20.Config{
		SidecarAddr: sock,
		Contracts: []rgb20.Contract{{
			Symbol: "RGB20_USDT", AssetID: rgbSealTestAssetID, MinDeposit: 100, MinWithdraw: 100,
		}},
		ChangeAddress:            "bcrt1qxxxx",
		HeaderRelayConfirmations: 6,
	}, rgb20.NewMemStore())
	require.NoError(t, err)
	t.Cleanup(func() {
		adapter.Stop()
		cleanup()
	})
	require.NoError(t, adapter.Connect(context.Background()))
	return adapter
}

func newRgbSealTestWallet(t *testing.T, adapter *rgb20.Adapter) *btcWallet {
	t.Helper()
	pub, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	b, _, _ := newTestWallet(t, pub.PubKey(), config{})
	b.tssPkScript = bumpTestPoolScript()
	b.client.rgb20 = adapter
	return b
}

// TestBuildWithdrawTx_RefreshSealIndexFailsClosedBeforeSelecting verifies that when the
// sidecar ListSeals fails, both the first withdrawal and a fee-bump rebuild refuse before
// selecting main-pool fee inputs or building a transaction (fail-closed).
func TestBuildWithdrawTx_RefreshSealIndexFailsClosedBeforeSelecting(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	mock.ListSealsErr = errors.New("seal view unavailable")
	adapter := newRgbSealTestAdapter(t, mock)

	for _, bump := range []bool{false, true} {
		name := "first withdraw"
		if bump {
			name = "bump rebuild"
		}
		t.Run(name, func(t *testing.T) {
			b := newRgbSealTestWallet(t, adapter)
			selected := false
			b.selectInputsFn = func(target, feeRate btcutil.Amount, sticky *UTXO) ([]*UTXO, btcutil.Amount, error) {
				selected = true
				return nil, 0, errors.New("must not select inputs")
			}
			req := &withdrawRequest{
				chain33WithdrawHash: bumpTestBurnHash(),
				amount:              100_000,
				feeRate:             1,
				toAddress:           bumpTestAddress,
			}
			if bump {
				req.stickyUTXO = bumpTestUTXO(1, 80_000)
				req.bump = &withdrawBumpContext{requestedFeeRate: 2, appliedFeeRate: 1}
			}
			_, _, _, err := b.buildWithdrawTx(req)
			require.Error(t, err)
			require.Contains(t, err.Error(), "refresh rgb seal index")
			require.Contains(t, err.Error(), "seal view unavailable")
			require.False(t, selected, "refresh failure must reject before selecting main-pool fee inputs")
		})
	}
}

// TestBuildWithdrawTx_RefreshRegistersFreshSealBeforeSelecting verifies that a seal known to
// the sidecar but not yet registered locally is registered into the local exclusion set before
// fee-input selection; first withdrawals and fee-bump rebuilds share the same selection entry
// and both must refresh first.
func TestBuildWithdrawTx_RefreshRegistersFreshSealBeforeSelecting(t *testing.T) {
	const freshSeal = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc:0"

	for _, bump := range []bool{false, true} {
		name := "first withdraw"
		if bump {
			name = "bump rebuild"
		}
		t.Run(name, func(t *testing.T) {
			mock := rgb20.NewMockSidecar()
			mock.AddSeal(&rgb20pb.SealInfo{
				Outpoint:    freshSeal,
				AssetId:     rgbSealTestAssetID,
				AssetSymbol: "USDT",
				Amount:      1,
				BtcValue:    5_000,
				Status:      rgb20.SealStatusMinted,
			})
			adapter := newRgbSealTestAdapter(t, mock)
			require.False(t, adapter.IsSealOutpoint(freshSeal), "fixture: local seal index starts empty")

			b := newRgbSealTestWallet(t, adapter)
			selected := false
			sticky := bumpTestUTXO(7, 80_000)
			b.selectInputsFn = func(target, feeRate btcutil.Amount, gotSticky *UTXO) ([]*UTXO, btcutil.Amount, error) {
				require.True(t, adapter.IsSealOutpoint(freshSeal),
					"sidecar-known seal must be registered before fee-input selection")
				selected = true
				extra := bumpTestUTXO(8, 100_000)
				if bump {
					return []*UTXO{extra, sticky}, extra.Amount + sticky.Amount, nil
				}
				return []*UTXO{extra}, extra.Amount, nil
			}
			req := &withdrawRequest{
				chain33WithdrawHash: bumpTestBurnHash(),
				amount:              100_000,
				feeRate:             1,
				toAddress:           bumpTestAddress,
			}
			if bump {
				req.stickyUTXO = sticky
				req.bump = &withdrawBumpContext{requestedFeeRate: 2, appliedFeeRate: 1}
			}
			tx, _, locked, err := b.buildWithdrawTx(req)
			require.NoError(t, err)
			require.True(t, selected)
			require.NotEmpty(t, locked)
			require.NotNil(t, tx)
			require.True(t, adapter.IsSealOutpoint(freshSeal))
		})
	}
}

// TestSelectWithdrawInputs_ExcludesSidecarKnownSealFromWallet uses a real wallet UTXO set to
// verify that a sidecar-known but locally unregistered seal (sharing the TSS script with plain
// main-pool UTXOs) never enters BTC withdrawal inputs.
func TestSelectWithdrawInputs_ExcludesSidecarKnownSealFromWallet(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	adapter := newRgbSealTestAdapter(t, mock)
	b := newRgbSealTestWallet(t, adapter)
	poolScript := bumpTestPoolScript()
	b.tssPkScript = poolScript

	sealOutpoint := addWalletCreditUTXO(t, b, poolScript, 50_000, 0x11)
	normalOutpoint := addWalletCreditUTXO(t, b, poolScript, 100_000, 0x12)
	mock.AddSeal(&rgb20pb.SealInfo{
		Outpoint:    sealOutpoint.String(),
		AssetId:     rgbSealTestAssetID,
		AssetSymbol: "USDT",
		Amount:      1,
		BtcValue:    50_000,
		Status:      rgb20.SealStatusMinted,
	})
	require.False(t, adapter.IsSealOutpoint(sealOutpoint.String()), "fixture: seal not yet in local index")

	// The two UTXOs total 150k, but the seal must be excluded: a 120k target can only fail.
	_, _, err := b.selectWithdrawInputs(120_000, 0, nil, nil)
	require.Error(t, err, "the sidecar-known seal must not be selectable as BTC withdrawal input")
	require.True(t, adapter.IsSealOutpoint(sealOutpoint.String()),
		"the BTC withdrawal path must register the sidecar-known seal before selection")

	// Only the non-seal 100k UTXO is selectable.
	selected, _, err := b.selectWithdrawInputs(40_000, 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, normalOutpoint, selected[0].OutPoint)
	require.NotEqual(t, sealOutpoint, selected[0].OutPoint)
}

// TestSelectWithdrawInputs_RefreshHappensUnderSelectMu verifies the seal refresh runs inside
// the selectMu critical section: while another path holds selectMu, no ListSeals call may
// happen; a seal added to the sidecar during that lock wait must be registered and excluded
// once the lock is released. With a refresh outside selectMu (the old ordering), ListSeals
// would fire before the lock was released and the seal would be selected as fee input.
func TestSelectWithdrawInputs_RefreshHappensUnderSelectMu(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	adapter := newRgbSealTestAdapter(t, mock)
	b := newRgbSealTestWallet(t, adapter)
	poolScript := bumpTestPoolScript()
	b.tssPkScript = poolScript

	sealOutpoint := addWalletCreditUTXO(t, b, poolScript, 50_000, 0x11)
	normalOutpoint := addWalletCreditUTXO(t, b, poolScript, 40_000, 0x12)
	listSealsCalls := make(chan struct{}, 8)
	mock.OnListSeals = func() {
		select {
		case listSealsCalls <- struct{}{}:
		default:
		}
	}

	b.selectMu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, _, err := b.selectWithdrawInputs(60_000, 0, nil, nil)
		done <- err
	}()
	<-started
	select {
	case <-listSealsCalls:
		b.selectMu.Unlock()
		t.Fatal("ListSeals must not run before selectMu is acquired")
	case <-time.After(500 * time.Millisecond):
	}

	mock.AddSeal(&rgb20pb.SealInfo{
		Outpoint:    sealOutpoint.String(),
		AssetId:     rgbSealTestAssetID,
		AssetSymbol: "USDT",
		Amount:      1,
		BtcValue:    50_000,
		Status:      rgb20.SealStatusMinted,
	})
	require.False(t, adapter.IsSealOutpoint(sealOutpoint.String()), "fixture: seal not yet registered locally")
	b.selectMu.Unlock()

	err := <-done
	require.Error(t, err, "the 40k plain UTXO alone cannot cover the 60k target")
	require.ErrorContains(t, err, "insufficient funds")
	require.True(t, adapter.IsSealOutpoint(sealOutpoint.String()),
		"the seal added during the lock wait must be registered before selection")
	select {
	case <-listSealsCalls:
	case <-time.After(2 * time.Second):
		t.Fatal("expected the refresh to call ListSeals after acquiring selectMu")
	}
	// The normal UTXO remains selectable after excluding the seal.
	selected, _, err := b.selectWithdrawInputs(30_000, 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, normalOutpoint, selected[0].OutPoint)
}

// TestReserveMainPoolUTXOs_ExcludesSidecarKnownSeal verifies the RGB20 fee-candidate
// reservation path refreshes the seal index under selectMu and excludes a sidecar-known seal
// that is not yet registered locally.
func TestReserveMainPoolUTXOs_ExcludesSidecarKnownSeal(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	adapter := newRgbSealTestAdapter(t, mock)
	b := newRgbSealTestWallet(t, adapter)
	poolScript := bumpTestPoolScript()
	b.tssPkScript = poolScript

	sealOutpoint := addWalletCreditUTXO(t, b, poolScript, 50_000, 0x21)
	normalOutpoint := addWalletCreditUTXO(t, b, poolScript, 40_000, 0x22)
	mock.AddSeal(&rgb20pb.SealInfo{
		Outpoint:    sealOutpoint.String(),
		AssetId:     rgbSealTestAssetID,
		AssetSymbol: "USDT",
		Amount:      1,
		BtcValue:    50_000,
		Status:      rgb20.SealStatusMinted,
	})
	require.False(t, adapter.IsSealOutpoint(sealOutpoint.String()), "fixture: seal not yet registered locally")

	_, err := b.reserveMainPoolUTXOs(60_000, 4)
	require.ErrorContains(t, err, "insufficient main-pool BTC")
	require.True(t, adapter.IsSealOutpoint(sealOutpoint.String()),
		"reserveMainPoolUTXOs must register the sidecar-known seal before selecting candidates")

	selected, err := b.reserveMainPoolUTXOs(30_000, 4)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, normalOutpoint, selected[0].OutPoint)
}

// TestLeaseMainPoolOutpoints_RejectsSidecarKnownSeal verifies the sticky fee-input replay path
// refreshes the seal index under selectMu: leasing a sidecar-known seal outpoint is rejected
// and the seal is marked as registered.
func TestLeaseMainPoolOutpoints_RejectsSidecarKnownSeal(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	adapter := newRgbSealTestAdapter(t, mock)
	b := newRgbSealTestWallet(t, adapter)
	poolScript := bumpTestPoolScript()
	b.tssPkScript = poolScript

	sealOutpoint := addWalletCreditUTXO(t, b, poolScript, 50_000, 0x31)
	normalOutpoint := addWalletCreditUTXO(t, b, poolScript, 40_000, 0x32)
	mock.AddSeal(&rgb20pb.SealInfo{
		Outpoint:    sealOutpoint.String(),
		AssetId:     rgbSealTestAssetID,
		AssetSymbol: "USDT",
		Amount:      1,
		BtcValue:    50_000,
		Status:      rgb20.SealStatusMinted,
	})
	require.False(t, adapter.IsSealOutpoint(sealOutpoint.String()), "fixture: seal not yet registered locally")

	_, err := b.leaseMainPoolOutpoints([]string{sealOutpoint.String()})
	require.ErrorContains(t, err, "no longer an unspent main-pool utxo")
	require.True(t, adapter.IsSealOutpoint(sealOutpoint.String()),
		"leaseMainPoolOutpoints must register the sidecar-known seal before checking outpoints")

	selected, err := b.leaseMainPoolOutpoints([]string{normalOutpoint.String()})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, normalOutpoint, selected[0].OutPoint)
}

// TestBuildWithdrawReplacementTx_RejectsSealSticky verifies that sticky inputs bypass
// listUnspent's seal filter and are appended directly as transaction inputs; after the
// refresh, a sticky input that is a registered seal must be rejected before selection/building.
func TestBuildWithdrawReplacementTx_RejectsSealSticky(t *testing.T) {
	mock := rgb20.NewMockSidecar()
	adapter := newRgbSealTestAdapter(t, mock)
	sealOutpoint := wire.OutPoint{Hash: chainhash.Hash{0x99}, Index: 1}
	mock.AddSeal(&rgb20pb.SealInfo{
		Outpoint: sealOutpoint.String(), AssetId: rgbSealTestAssetID, AssetSymbol: "USDT",
		Amount: 1, Status: rgb20.SealStatusMinted,
	})
	b := newRgbSealTestWallet(t, adapter)
	selected := false
	b.selectInputsFn = func(target, feeRate btcutil.Amount, sticky *UTXO) ([]*UTXO, btcutil.Amount, error) {
		selected = true
		return nil, 0, errors.New("must not select inputs")
	}
	sticky := &UTXO{OutPoint: sealOutpoint, Amount: 80_000, PkScript: bumpTestPoolScript()}
	_, _, _, err := b.buildWithdrawTx(&withdrawRequest{
		chain33WithdrawHash: bumpTestBurnHash(),
		amount:              100_000,
		feeRate:             1,
		toAddress:           bumpTestAddress,
		stickyUTXO:          sticky,
		bump:                &withdrawBumpContext{requestedFeeRate: 2, appliedFeeRate: 1},
	})
	require.ErrorContains(t, err, "registered rgb seal")
	require.False(t, selected, "a seal sticky input must be rejected before selection")
}

// TestSelectWithdrawInputs_Rgb20NilSkipsSealRefresh verifies selection behavior is unchanged
// when rgb20 is not configured (phase1 BTC-only): no sidecar is required and no refresh side
// effect is triggered.
func TestSelectWithdrawInputs_Rgb20NilSkipsSealRefresh(t *testing.T) {
	f := newFakeSelectionWallet(100_000)
	w := &btcWallet{client: &neutrinoClient{}}
	f.install(w)

	selected, total, err := w.selectWithdrawInputs(50_000, 0, nil, nil)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, btcutil.Amount(100_000), total)
	require.Equal(t, 1, f.leaseCount())
}

// addWalletCreditUTXO inserts an unspent output into the wallet wtxmgr and returns its outpoint.
func addWalletCreditUTXO(t *testing.T, b *btcWallet, pkScript []byte, value int64, nonce byte) wire.OutPoint {
	t.Helper()
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{nonce}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(value, append([]byte(nil), pkScript...)))
	rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, time.Now())
	require.NoError(t, err)
	require.NoError(t, walletdb.Update(b.db, func(wtx walletdb.ReadWriteTx) error {
		ns := wtx.ReadWriteBucket(wtxmgrNamespaceKey)
		if err := b.TxStore.InsertTx(ns, rec, nil); err != nil {
			return err
		}
		return b.TxStore.AddCredit(ns, rec, nil, 0, false)
	}))
	return wire.OutPoint{Hash: tx.TxHash(), Index: 0}
}
