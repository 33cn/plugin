package executor

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

func newWitnessAddrAndPubForNet(t *testing.T, params *chaincfg.Params) (string, []byte, []byte) {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub), params)
	require.NoError(t, err)
	pk, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	return addr.String(), pk, pub
}

func Test_btcNetNameForAddress(t *testing.T) {
	mainAddr, _, _ := newWitnessAddrAndPubForNet(t, &chaincfg.MainNetParams)
	testAddr, _, _ := newWitnessAddrAndPubForNet(t, &chaincfg.TestNet3Params)
	regAddr, _, _ := newWitnessAddrAndPubForNet(t, &chaincfg.RegressionNetParams)
	signetAddr, _, _ := newWitnessAddrAndPubForNet(t, &chaincfg.SigNetParams)
	test4Addr, _, _ := newWitnessAddrAndPubForNet(t, &chaincfg.TestNet4Params)

	for _, tc := range []struct {
		name string
		addr string
		want string
	}{
		{"mainnet", mainAddr, btcNetNameMainnet},
		{"testnet3", testAddr, btcNetNameTestnet},
		{"regtest", regAddr, btcNetNameRegtest},
		{"signet shares tb and maps to canonical testnet3", signetAddr, btcNetNameTestnet},
		{"testnet4 shares tb and maps to canonical testnet3", test4Addr, btcNetNameTestnet},
		{"uppercase bech32", strings.ToUpper(testAddr), btcNetNameTestnet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := btcNetNameForAddress(tc.addr)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	for _, bad := range []string{
		"",
		"not-an-address",
		"ltc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh", // unknown HRP
		"sb1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080",  // simnet HRP is unsupported
	} {
		_, err := btcNetNameForAddress(bad)
		require.ErrorIs(t, err, ErrInvalidDkgAddress, "addr=%s", bad)
	}
}

func Test_tbNetworksEncodeIdenticallyUnderCanonicalTestnet3(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	hash160 := btcutil.Hash160(priv.PubKey().SerializeCompressed())
	scriptHash := sha256.Sum256([]byte("witness-script"))

	type encoded struct {
		params    *chaincfg.Params
		p2wpkh    string
		p2wsh     string
		p2wpkhPk  []byte
		p2wshPk   []byte
		rawP2wpkh []byte
	}
	encode := func(params *chaincfg.Params) encoded {
		wpkh, err := btcutil.NewAddressWitnessPubKeyHash(hash160, params)
		require.NoError(t, err)
		wsh, err := btcutil.NewAddressWitnessScriptHash(scriptHash[:], params)
		require.NoError(t, err)
		wpkhPk, err := txscript.PayToAddrScript(wpkh)
		require.NoError(t, err)
		wshPk, err := txscript.PayToAddrScript(wsh)
		require.NoError(t, err)
		return encoded{params: params, p2wpkh: wpkh.String(), p2wsh: wsh.String(), p2wpkhPk: wpkhPk, p2wshPk: wshPk}
	}

	base := encode(&chaincfg.TestNet3Params)
	require.Equal(t, "tb", base.params.Bech32HRPSegwit)
	for _, other := range []encoded{
		encode(&chaincfg.TestNet4Params),
		encode(&chaincfg.SigNetParams),
	} {
		require.Equal(t, base.p2wpkh, other.p2wpkh)
		require.Equal(t, base.p2wsh, other.p2wsh)
		require.Equal(t, base.p2wpkhPk, other.p2wpkhPk)
		require.Equal(t, base.p2wshPk, other.p2wshPk)
		netName, err := btcNetNameForAddress(other.p2wpkh)
		require.NoError(t, err)
		require.Equal(t, btcNetNameTestnet, netName)
		decoded, err := decodeBtcAddressScriptForNet(other.p2wpkh, netName)
		require.NoError(t, err)
		require.Equal(t, base.p2wpkhPk, decoded)
	}
}

func Test_CommitDKG_pinsBtcNetNameWithoutLightclientState(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)

	guardianAddr, guardianPriv := util.Genaddress()
	setGuardianStatusForTest(t, state, guardianAddr)

	// No lightclient BTC headers and no pinned net name exist on this fresh chain.
	_, err := r.getBtcNetName()
	require.ErrorIs(t, err, ErrBtcNetNameNotPinned)

	dkgAddr, pkScript, pub := newTestnetWitnessAddrAndPub(t)
	commit := &rtypes.CommitDKG{
		AssetSymbol: "btc", DkgAddress: dkgAddr, PkScript: pkScript, Pubkey: pub,
		Precision: rtypes.BTCChainPrecision,
	}
	require.NoError(t, r.checkCommitDKG("commit-tx", guardianAddr, commit))

	tx := &types.Transaction{Payload: []byte("commit")}
	tx.Sign(types.SECP256K1, guardianPriv)
	receipt, err := r.Exec_CommitDKG(commit, tx, 0)
	require.NoError(t, err)

	var pinnedKV *types.KeyValue
	for _, kv := range receipt.GetKV() {
		if bytes.Equal(kv.GetKey(), formatBtcNetNameKey()) {
			pinnedKV = kv
		}
	}
	require.NotNil(t, pinnedKV, "Exec_CommitDKG must pin the BTC network name")
	pinned := &types.ReplyString{}
	require.NoError(t, types.Decode(pinnedKV.GetValue(), pinned))
	require.Equal(t, btcNetNameTestnet, pinned.GetData())

	applyStateKV(t, state, receipt.GetKV())
	netName, err := r.getBtcNetName()
	require.NoError(t, err)
	require.Equal(t, btcNetNameTestnet, netName)

	// Deposit-script derivation and address decoding now use the pinned network.
	depositItem, err := r.deriveDepositScriptItem(guardianAddr)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(depositItem.GetAddress(), "tb1"), "addr=%s", depositItem.GetAddress())
	_, err = r.decodeBtcAddressScript(depositItem.GetAddress())
	require.NoError(t, err)

	// A different network is rejected by both CheckTx and Exec once the network is pinned.
	mainAddr, mainPk, mainPub := newWitnessAddrAndPubForNet(t, &chaincfg.MainNetParams)
	mainCommit := &rtypes.CommitDKG{
		AssetSymbol: "btc2", DkgAddress: mainAddr, PkScript: mainPk, Pubkey: mainPub,
		Precision: rtypes.BTCChainPrecision,
	}
	require.ErrorIs(t, r.checkCommitDKG("commit-main-tx", guardianAddr, mainCommit), ErrBtcNetNameMismatch)
	tx2 := &types.Transaction{Payload: []byte("commit-main")}
	tx2.Sign(types.SECP256K1, guardianPriv)
	_, err = r.Exec_CommitDKG(mainCommit, tx2, 0)
	require.ErrorIs(t, err, ErrBtcNetNameMismatch)
}

func Test_CommitDKG_rejectsUnknownHrp(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)
	guardianAddr, guardianPriv := util.Genaddress()
	setGuardianStatusForTest(t, state, guardianAddr)

	unknown := &rtypes.CommitDKG{
		AssetSymbol: "btc",
		DkgAddress:  "ltc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh",
		PkScript:    []byte{0x00, 0x14, 1, 2, 3},
		Pubkey:      newP2WSHDepositFixture(t, frozenVectorA).tssPub,
		Precision:   rtypes.BTCChainPrecision,
	}
	require.ErrorIs(t, r.checkCommitDKG("tx", guardianAddr, unknown), ErrInvalidDkgAddress)
	tx := &types.Transaction{Payload: []byte("unknown-hrp")}
	tx.Sign(types.SECP256K1, guardianPriv)
	_, err := r.Exec_CommitDKG(unknown, tx, 0)
	require.ErrorIs(t, err, ErrInvalidDkgAddress)
	_, ok, perr := readPinnedBtcNetName(state)
	require.NoError(t, perr)
	require.False(t, ok, "rejected commit must not pin a network name")
}

func Test_validateDkgKeyMaterial_requiresPinnedForRotation(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)

	addr, pk, pub := newTestnetWitnessAddrAndPub(t)
	// Rotation (allowFirstPin=false) fails closed without a pinned network.
	require.ErrorIs(t, r.validateDkgKeyMaterial("tx", "btc", addr, pk, pub, false), ErrBtcNetNameNotPinned)
	// First-pin path accepts the derived testnet3 network and matches its address script.
	require.NoError(t, r.validateDkgKeyMaterial("tx", "btc", addr, pk, pub, true))
}

func Test_ThresholdRotation_rejectsCrossNetworkAddress(t *testing.T) {
	f := newRotationFixture(t)
	// The fixture pins testnet3; a mainnet rotation address is rejected.
	mainAddr, mainPk, mainPub := newWitnessAddrAndPubForNet(t, &chaincfg.MainNetParams)
	apply := &rtypes.ThresholdRotationApply{
		AssetSymbol:      rtypes.BTCSymbol,
		Generation:       1,
		TssAddress:       mainAddr,
		PkScript:         mainPk,
		Pubkey:           mainPub,
		ActivationHeight: 100 + thresholdRotationTimelockBlocks + 10,
	}
	_, err := f.r.validateRotationApplyState("tx", apply)
	require.ErrorIs(t, err, ErrBtcNetNameMismatch)
}
