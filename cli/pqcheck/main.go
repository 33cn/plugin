// Command pqcheck inspects a node config without opening a wallet or starting
// consensus. A clean report is not an activation recommendation.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	commonlog "github.com/33cn/chain33/common/log"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	_ "github.com/33cn/plugin/plugin"
	qb "github.com/33cn/plugin/plugin/consensus/qbft/types"
	tm "github.com/33cn/plugin/plugin/consensus/tendermint/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
)

type report struct {
	Title     string           `json:"title"`
	ChainID   int32            `json:"chainID"`
	Coin      string           `json:"coinExec"`
	Consensus string           `json:"consensus"`
	Committer string           `json:"committer,omitempty"`
	Miner     bool             `json:"minerStart"`
	Heights   map[string]int64 `json:"heights"`
	SignName  string           `json:"validatorSignName,omitempty"`
	Aggregate bool             `json:"aggregate"`
	SystemTx  string           `json:"systemTransaction"`
	Blockers  []string         `json:"blockers"`
	Manual    []string         `json:"manualChecks"`
}

func inspect(raw string) (r report, err error) {
	// Config parsing may panic with source lines that contain local secrets.
	defer func() {
		if recover() != nil {
			r = report{}
			err = errors.New("invalid node configuration: verify TOML, fork table, Quantum ordering and paired drivers")
		}
	}()
	cfg := types.NewChain33Config(raw)
	mod := cfg.GetModuleConfig()
	c := mod.Consensus
	r = report{
		Title: cfg.GetTitle(), ChainID: cfg.GetChainID(), Coin: cfg.GetCoinExec(),
		Consensus: c.Name, Committer: c.Committer, Miner: c.Minerstart,
		Heights: make(map[string]int64), Blockers: []string{},
		Manual: []string{"verify deployed key ownership, active dApps, fee limits and replay; this is not a launch approval"},
	}
	for _, k := range []string{types.ForkQuantumV1, types.ForkQuantumEnrollClose, types.ForkQuantumSunset, "pq.Enable", "token.ForkTokenBatchTransfer", "evm.ForkEVMPQVerify", "rollup.ForkRollupNativeTx", "rollup.ForkSecurityHardening", "ticket.ForkTicketVrf"} {
		if (k == "token.ForkTokenBatchTransfer" || k == "evm.ForkEVMPQVerify") && !cfg.HasFork(k) {
			continue // Optional dApps may not register these forks in this build.
		}
		h := cfg.GetFork(k)
		if h == types.MaxHeight {
			h = -1
		}
		r.Heights[k] = h
	}
	if mod.DisableForkCheck {
		r.Blockers = append(r.Blockers, "fork validation is disabled")
	}
	if r.Coin == "coinsx" && r.Heights[types.ForkQuantumV1] >= 0 {
		r.Blockers = append(r.Blockers, "coinsx: resolve migration and transfer-policy compatibility before V1")
	}
	sub := cfg.GetSubConfig().Consensus
	if c.Committer == "rollup" {
		pqEnabled := r.Heights[types.ForkQuantumV1] >= 0
		if mod.Address != nil {
			if h, ok := mod.Address.EnableHeight["pq"]; ok && h >= 0 && h < types.MaxHeight {
				pqEnabled = true
			}
		}
		if err = r.rollupChecks(sub["rollup"], pqEnabled); err != nil {
			return r, err
		}
	}
	if h := r.Heights["rollup.ForkRollupNativeTx"]; h >= 0 {
		if hardening := r.Heights["rollup.ForkSecurityHardening"]; hardening < 0 || h < hardening {
			r.Blockers = append(r.Blockers, "rollup: enable ForkSecurityHardening no later than ForkRollupNativeTx")
		}
	}
	err = r.consensusChecks(sub[c.Name])
	return r, err
}

// Inspect only the public fields. The remote chain may have a different
// schedule; this check must never infer its readiness from the local config.
func (r *report) rollupChecks(sub []byte, pqEnabled bool) error {
	var opt struct {
		FullDataCommit  bool
		FullDataVersion uint32
		SubmitSignType  string
		SubmitPQUsed    *uint64
	}
	if json.Unmarshal(sub, &opt) != nil {
		return errors.New("invalid rollup sub-configuration")
	}
	switch {
	case opt.FullDataVersion > rtypes.NativeTxVersion || (!opt.FullDataCommit && opt.FullDataVersion != 0):
		r.Blockers = append(r.Blockers, "rollup: unknown full-data version or nonzero version in header mode")
	case opt.FullDataCommit && opt.FullDataVersion == 0 && pqEnabled:
		r.Blockers = append(r.Blockers, "rollup: BLS-only full data cannot carry PQ transactions")
	case opt.FullDataVersion == rtypes.NativeTxVersion:
		r.Manual = append(r.Manual, "rollup: check matching ChainID, ForkRollupNativeTx, ForkSecurityHardening and fragment progress on the destination chain")
	}
	if opt.SubmitSignType == leansphincs.Name && (opt.SubmitPQUsed == nil || *opt.SubmitPQUsed >= leansphincs.MaxSignatures) {
		r.Blockers = append(r.Blockers, "rollup: PQ submitter needs a known signing count below the key limit")
	}
	r.Manual = append(r.Manual, "rollup: verify submitter separately; BLS checkpoints cannot switch at destination Sunset")
	return nil
}

func (r *report) consensusChecks(sub []byte) error {
	var opt struct {
		SignName              string
		UseAggregateSignature bool
		AuthAccount           string
		BLS                   struct {
			BLSSign      bool
			ProofVersion string
		}
	}
	if len(sub) > 0 && json.Unmarshal(sub, &opt) != nil {
		return errors.New("invalid consensus sub-configuration")
	}
	sunset := r.Heights[types.ForkQuantumSunset] >= 0
	pending := func(note string) {
		if sunset {
			r.Blockers = append(r.Blockers, note)
		} else {
			r.Manual = append(r.Manual, note)
		}
	}
	switch r.Consensus {
	case "qbft", "tendermint":
		r.SignName = opt.SignName
		if r.SignName == "" {
			r.SignName = "ed25519"
		}
		r.Aggregate = opt.UseAggregateSignature
		r.SystemTx = r.SignName
		signMap := qb.SignMap
		if r.Consensus == "tendermint" {
			r.SystemTx = "secp256k1"
			signMap = tm.SignMap
		}
		ty, ok := signMap[r.SignName]
		if !ok {
			return errors.New("unsupported validator signName")
		}
		if r.Aggregate {
			driver, err := crypto.Load(types.GetSignName("", ty), -1)
			if err != nil {
				return errors.New("validator driver not registered")
			}
			if _, err = crypto.ToAggregate(driver); err != nil {
				r.Blockers = append(r.Blockers, "validator driver cannot aggregate")
			}
		}
		if r.ChainID != 0 {
			r.Blockers = append(r.Blockers, "BlockInfo sets ChainID=0; check strict ChainID activation")
		}
		pending("BlockInfo transaction uses legacy signature; votes and validator key rotation require separate approval")
	case "dpos":
		r.SignName = "secp256k1"
		r.SystemTx = "secp256k1"
		pending("DPoS transactions, candidate registration and VRF have no approved transition")
	case "ticket":
		r.SystemTx = "ticket miner key"
		if h, ok := r.Heights["ticket.ForkTicketVrf"]; ok && h >= 0 {
			pending("ticket: ForkTicketVrf is scheduled; no approved PQ miner VRF transition")
		} else {
			pending("ticket: verify compatible inventory, miner keys and continuous production without VRF")
		}
	case "para":
		r.Aggregate = opt.BLS.BLSSign
		if opt.BLS.ProofVersion != "" && opt.BLS.ProofVersion != "bls-v0" {
			r.Blockers = append(r.Blockers, "para: unsupported proof version")
		}
		if r.Aggregate && address.MustLoadDriver(types.PQAddressID).ValidateAddr(opt.AuthAccount) == nil {
			r.Blockers = append(r.Blockers, "para: bls-v0 requires a legacy validator account")
		}
		r.SystemTx = "local Miner / remote Commit (check both chains)"
		pending("para: verify both fork schedules, submitter and validator set; internal proofs are independent")
	case "solo":
		r.SystemTx = "no validator transaction in solo"
	default:
		r.SystemTx = "unverified"
		pending("unverified consensus; inspect system transactions and independent proofs")
	}
	return nil
}

func main() {
	config := flag.String("config", "", "node TOML (required)")
	fork := flag.String("fork", "", "separate fork table, only if absent in node TOML")
	flag.Parse()
	if *config == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	commonlog.SetLogLevel("error")
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return string(b)
	}
	raw := read(*config)
	if *fork != "" {
		raw += "\n" + read(*fork)
	}
	r, err := inspect(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err = json.NewEncoder(os.Stdout).Encode(r); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(r.Blockers) > 0 {
		os.Exit(1)
	}
}
