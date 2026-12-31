package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	drivers "github.com/33cn/chain33/system/dapp"
	pq "github.com/33cn/chain33/system/dapp/pq/executor"
	"github.com/33cn/chain33/types"
	"github.com/stretchr/testify/require"
)

// Driver registration and the executor allow-list are process-global. Exercise
// each template as the first (and only) configuration of a fresh node.
func TestQuantumTemplates(t *testing.T) {
	const key = "PLUGIN_TEST_QUANTUM_CONFIG"
	cases := []struct {
		name, v1, close, sunset string
		driverHeight            int64
		wantErr                 string
	}{
		{"disabled", "-1", "-1", "-1", -1, ""},
		{"v1", "20", "-1", "-1", 20, ""},
		{"staged", "20", "30", "40", 20, ""},
		{"early", "20", "40", "40", 5, ""},
		{"order", "20", "41", "40", -1, "must not be greater"},
		{"no-v1", "-1", "-1", "40", -1, "require ForkQuantumV1"},
		{"unpaired", "-1", "-1", "-1", -1, "is disabled"},
	}
	for _, chain := range []string{"main", "para"} {
		for _, tc := range cases {
			name := chain + "/" + tc.name
			if os.Getenv(key) == "" {
				t.Run(name, func(t *testing.T) {
					cmd := exec.Command(os.Args[0], "-test.run=^TestQuantumTemplates$")
					cmd.Env = append(os.Environ(), key+"="+name)
					out, err := cmd.CombinedOutput()
					require.NoError(t, err, "%s", out)
				})
				continue
			}
			if os.Getenv(key) != name {
				continue
			}
			raw := types.ReadFile("../../chain33.para.toml")
			if chain == "main" {
				raw = types.ReadFile("../../chain33.toml") + "\n" + types.ReadFile("../../chain33.fork.toml")
			}
			for k, v := range map[string]string{types.ForkQuantumV1: tc.v1, types.ForkQuantumEnrollClose: tc.close, types.ForkQuantumSunset: tc.sunset} {
				require.Contains(t, raw, "\n"+k+"=-1\n")
				raw = strings.Replace(raw, "\n"+k+"=-1\n", "\n"+k+"="+v+"\n", 1)
			}
			if tc.name == "early" || tc.name == "unpaired" {
				raw = strings.Replace(raw, "[crypto]\n", "[crypto]\nenableTypes=[\"secp256k1\",\"leansphincs\"]\n[crypto.enableHeight]\nleansphincs=5\n", 1)
				if tc.name == "early" {
					raw = strings.Replace(raw, "[address]\n", "[address]\nenableHeight.pq=5\n", 1)
				}
			}
			if tc.wantErr != "" {
				if tc.name != "order" {
					raw = "DisableForkCheck=true\n" + raw
				}
				defer func() { p := recover(); require.NotNil(t, p); require.Contains(t, fmt.Sprint(p), tc.wantErr) }()
			}
			cfg := types.NewChain33Config(raw)
			require.Empty(t, tc.wantErr)
			require.False(t, cfg.GetModuleConfig().DisableForkCheck)
			for _, k := range []string{"token.ForkTokenBatchTransfer", "evm.ForkEVMPQVerify", "rollup.ForkRollupNativeTx"} {
				if cfg.HasFork(k) {
					require.Equal(t, int64(types.MaxHeight), cfg.GetFork(k), k)
				}
			}
			pq.Init("pq", cfg, nil)
			execName := cfg.ExecName("pq")
			require.Equal(t, chain == "para", strings.HasPrefix(execName, "user.p."))
			_, err := drivers.LoadDriver(execName, 19)
			require.ErrorIs(t, err, types.ErrUnknowDriver)
			_, err = drivers.LoadDriver(execName, 20)
			if tc.driverHeight < 0 {
				require.ErrorIs(t, err, types.ErrUnknowDriver)
				for _, k := range []string{types.ForkQuantumV1, types.ForkQuantumEnrollClose, types.ForkQuantumSunset, "pq.Enable"} {
					require.Equal(t, int64(types.MaxHeight), cfg.GetFork(k), k)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(20), cfg.GetDappFork("pq", "Enable"))
			require.Equal(t, tc.driverHeight, cfg.GetModuleConfig().Crypto.EnableHeight["leansphincs"])
			require.Equal(t, tc.driverHeight, cfg.GetModuleConfig().Address.EnableHeight["pq"])
			return
		}
	}
}
