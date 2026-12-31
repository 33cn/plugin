package main

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	dpos "github.com/33cn/plugin/plugin/consensus/dpos/types"
	"github.com/33cn/plugin/plugin/consensus/tendermint"
	privacy "github.com/33cn/plugin/plugin/dapp/privacy/types"
	vt "github.com/33cn/plugin/plugin/dapp/valnode/types"
	"github.com/stretchr/testify/require"
)

func TestReadiness(t *testing.T) {
	for _, chain := range []string{"qbft", "tendermint", "dpos", "ticket", "para", "unknown"} {
		for _, opt := range []string{`{}`, `{"signName":"bls","useAggregateSignature":true,"bls":{"blsSign":true},"privKey":"do-not-emit"}`} {
			r := report{Consensus: chain, Heights: map[string]int64{types.ForkQuantumSunset: 100}}
			require.NoError(t, r.consensusChecks([]byte(opt)))
			require.NotEmpty(t, r.Blockers)
			if chain == "qbft" || chain == "tendermint" || chain == "para" {
				require.Equal(t, opt != "{}", r.Aggregate)
			}
			if chain == "tendermint" {
				require.Equal(t, "secp256k1", r.SystemTx)
			}
			b, err := json.Marshal(r)
			require.NoError(t, err)
			require.NotContains(t, string(b), "do-not-emit")
		}
	}
	r := report{Consensus: "qbft", Heights: map[string]int64{types.ForkQuantumSunset: -1}}
	require.NoError(t, r.consensusChecks([]byte(`{"useAggregateSignature":true}`)))
	require.Contains(t, r.Blockers, "validator driver cannot aggregate")
}

func TestTemplates(t *testing.T) {
	qb, err := inspect(types.ReadFile("../../plugin/consensus/qbft/chain33.qbft.toml"))
	require.NoError(t, err)
	require.Empty(t, qb.Blockers)
	require.Equal(t, "bls", qb.SignName)
	require.True(t, qb.Aggregate)

	raw := types.ReadFile("../../chain33.toml") + "\n" + types.ReadFile("../../chain33.fork.toml")
	r, err := inspect(raw)
	require.NoError(t, err)
	require.Empty(t, r.Blockers)
	require.Equal(t, "ticket", r.Consensus)
	raw = strings.NewReplacer("ForkQuantumV1=-1", "ForkQuantumV1=20", "ForkQuantumSunset=-1", "ForkQuantumSunset=40").Replace(raw)
	r, err = inspect("CoinExec=\"coinsx\"\n" + raw)
	require.NoError(t, err)
	require.Len(t, r.Blockers, 2)
	_, err = inspect("privateKey = 'do-not-emit")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "do-not-emit")
}

func TestLegacySystemTransactions(t *testing.T) {
	other := types.NewChain33Config(types.GetDefaultCfgstring())
	other.SetFork(types.ForkTxChainIDStrict, 0)
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "ChainID=33", "ChainID=0", 1))
	cfg.SetFork(types.ForkQuantumSunset, 100)
	cfg.SetFork(types.ForkTxChainIDStrict, 0)
	_, key := util.Genaddress()
	tm := tendermint.CreateBlockInfoTx(hex.EncodeToString(key.Bytes()), &vt.State{}, &vt.TendermintBlock{})
	dp := &types.Transaction{Execer: []byte("dposvote"), To: address.ExecAddress("dposvote"), Fee: 1e6, ChainID: cfg.GetChainID()}
	(&dpos.PrivValidatorImp{PrivKey: key}).SignTx(dp)
	for _, tx := range []*types.Transaction{tm, dp} {
		require.Equal(t, int32(types.SECP256K1), tx.Signature.Ty)
		require.Equal(t, address.ExecAddress(string(tx.Execer)), tx.To)
		require.Equal(t, address.PubKeyToAddr(address.DefaultID, key.PubKey().Bytes()), tx.From())
		require.EqualValues(t, 1e6, tx.Fee)
		require.Equal(t, cfg.GetChainID(), tx.ChainID)
		require.True(t, tx.CheckSign(99))
		require.NoError(t, tx.Check(cfg, 99, 100000, 1e7))
		require.ErrorIs(t, tx.Check(cfg, 99, 2e6, 0), types.ErrTxFeeTooLow)
		require.ErrorIs(t, tx.Check(cfg, 100, 0, 0), types.ErrQuantumSunset)
		require.ErrorIs(t, tx.Check(cfg, 101, 100000, 0), types.ErrQuantumSunset)
		require.ErrorIs(t, tx.Check(other, 99, 0, 0), types.ErrTxChainID)
	}
}

// Admission only: this does not claim an unverified payload is a valid spend.
func TestPrivacySunsetAdmission(t *testing.T) {
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	cfg.SetFork(types.ForkQuantumSunset, 20)
	for _, id := range []int32{privacy.OnetimeED25519, privacy.RingBaseonED25519} {
		tx := &types.Transaction{Execer: []byte(privacy.PrivacyX), ChainID: cfg.GetChainID(), Signature: &types.Signature{Ty: id}}
		require.NoError(t, tx.Check(cfg, 19, 0, 0))
		require.ErrorIs(t, tx.Check(cfg, 20, 0, 0), types.ErrQuantumSunset)
	}
}

func TestProofReadiness(t *testing.T) {
	addr := address.MustLoadDriver(types.PQAddressID).PubKeyToAddr([]byte("operator"))
	r := report{Consensus: "para", Heights: map[string]int64{types.ForkQuantumSunset: -1}}
	require.NoError(t, r.consensusChecks([]byte(`{"authAccount":"`+addr+`","bls":{"blsSign":true,"proofVersion":"bls-v0"}}`)))
	require.Len(t, r.Blockers, 1)
	r.Blockers = nil
	require.NoError(t, r.consensusChecks([]byte(`{"bls":{"proofVersion":"unknown"}}`)))
	require.Len(t, r.Blockers, 1)
	for _, tc := range []struct {
		raw         string
		pq, blocked bool
	}{
		{`{"fullDataCommit":true}`, false, false},
		{`{"fullDataCommit":true}`, true, true},
		{`{"fullDataCommit":true,"fullDataVersion":1}`, true, false},
		{`{"fullDataVersion":1}`, false, true},
		{`{"fullDataCommit":true,"fullDataVersion":2}`, true, true},
		{`{"submitSignType":"leansphincs","submitKey":"never-emit"}`, true, true},
		{`{"submitSignType":"leansphincs","submitPQUsed":0}`, true, false},
	} {
		var res report
		require.NoError(t, res.rollupChecks([]byte(tc.raw), tc.pq))
		require.Equal(t, tc.blocked, len(res.Blockers) > 0, tc.raw)
		data, err := json.Marshal(res)
		require.NoError(t, err)
		require.NotContains(t, string(data), "never-emit")
	}
}
