package neutrino

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/queue"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var lightConfig = `

[rpc.sub.light]
clients=["neutrino"]
commitAddr="14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"

[rpc.sub.light.neutrino]
netName="regtest"
addPeers=["127.0.0.1:8333"]
btcBlockInterval=10
blockConfirmations=0
maxUtxoRescanTime=24

`

func Test_config(t *testing.T) {

	cfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(), lightConfig))
	light := &lightclient.Config{}
	types.MustDecode(cfg.GetSubConfig().RPC["light"], light)
	require.Equal(t, 1, len(light.EnableClients))
	require.Equal(t, "neutrino", light.EnableClients[0])

	sub, err := json.Marshal(light.Neutrino)
	require.NoError(t, err)
	subCfg := &config{}
	types.MustDecode(sub, subCfg)
	require.Equal(t, subCfg.NetName, "regtest")

	// test init neutrino config
	n := &neutrinoClient{}
	n.cfg = *subCfg
	q := queue.New("test")
	q.SetConfig(cfg)
	require.NoError(t, err)
	util.ResetDatadir(cfg.GetModuleConfig(), "$TEMP/")
	err = n.initNeutrinoConfig(cfg)
	if err != nil {
		t.Skipf("initNeutrinoConfig needs walletdb/bdb (environment): %v", err)
	}

	require.True(t, n.cfg.BlockCacheSize == defaultBlockCacheSize)
	require.True(t, n.cfg.MaxPeer == 8)
	require.True(t, n.cfg.BtcBlockInterval == 10)
	require.True(t, n.cfg.BlockConfirmations == 0)
	require.True(t, n.cfg.MaxUtxoRescanTime == int64(24*time.Hour/time.Second))
	dir := cfg.GetModuleConfig().BlockChain.DbPath + "/lightclient"
	require.Equal(t, dir, n.neutrinoCfg.DataDir)
	require.Equal(t, n.cfg.NetName, n.neutrinoCfg.ChainParams.Name)
}

func TestMainChainConfirmations(t *testing.T) {
	// 未配置时用默认值；配置后与本链 BTC 的确认数互不影响。
	require.Equal(t, uint32(defaultMainChainConfirmations), (config{}).mainChainConfirmations())
	require.Equal(t, uint32(2), (config{MainChainConfirmations: 2}).mainChainConfirmations())
	both := config{BlockConfirmations: 12, MainChainConfirmations: 2}
	require.Equal(t, uint32(2), both.mainChainConfirmations())
	require.Equal(t, uint32(12), both.BlockConfirmations)
}

// TestBtcRPCConfig tests the btcRPCConfig.toConnConfig method
func TestBtcRPCConfig(t *testing.T) {
	tests := []struct {
		name     string
		config   btcRPCConfig
		wantErr  bool
		wantMode string
	}{
		{
			name: "ws mode (default)",
			config: btcRPCConfig{
				Host:       "127.0.0.1:8332",
				User:       "testuser",
				Pass:       "testpass",
				Mode:       "",
				DisableTLS: true,
			},
			wantErr:  false,
			wantMode: "ws",
		},
		{
			name: "http mode",
			config: btcRPCConfig{
				Host:       "127.0.0.1:8332",
				User:       "testuser",
				Pass:       "testpass",
				Mode:       "http",
				DisableTLS: true,
			},
			wantErr:  false,
			wantMode: "http",
		},
		{
			name: "with TLS cert",
			config: btcRPCConfig{
				Host:       "127.0.0.1:8332",
				User:       "testuser",
				Pass:       "testpass",
				Mode:       "ws",
				DisableTLS: false,
				CertFile:   "/tmp/nonexistent_cert.pem",
			},
			wantErr: true, // file doesn't exist
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := tt.config.toConnConfig()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, conn)
			assert.Equal(t, tt.config.Host, conn.Host)
			assert.Equal(t, tt.config.User, conn.User)
			assert.Equal(t, tt.config.Pass, conn.Pass)
			assert.Equal(t, tt.wantMode, conn.Endpoint)
			if tt.wantMode == "http" {
				assert.True(t, conn.HTTPPostMode)
			}
		})
	}
}

// TestConfigGetChainParams tests the config.getChainParams method
func TestConfigGetChainParams(t *testing.T) {
	tests := []struct {
		netName  string
		wantName string
	}{
		{"mainnet", "mainnet"},
		{"testnet", "testnet3"},
		{"testnet4", "testnet4"},
		{"testnet3", "testnet3"},
		{"regtest", "regtest"},
		{"simnet", "simnet"},
		{"signet", "signet"},
		{"unknown", "mainnet"}, // default to mainnet
	}

	for _, tt := range tests {
		cfg := config{NetName: tt.netName}
		params := cfg.getChainParams()
		assert.Equal(t, tt.wantName, params.Name)
	}
}

// Test_openWalletDB verifies that openWalletDB correctly creates a new database
// when it doesn't exist and opens an existing one.
func Test_openWalletDB(t *testing.T) {
	tmpDir := t.TempDir()
	dbName := "test_neutrino.db"

	// Test 1: Create new database (doesn't exist yet)
	exist, db, err := openWalletDB(tmpDir, dbName)
	if err != nil {
		t.Skipf("walletdb.Create requires bdb driver (environment): %v", err)
	}
	require.NoError(t, err)
	assert.False(t, exist, "database should not exist before creation")
	assert.NotNil(t, db, "database handle should not be nil after creation")

	// Verify database file was created
	dbPath := filepath.Join(tmpDir, dbName)
	_, statErr := os.Stat(dbPath)
	assert.NoError(t, statErr, "database file should exist on disk")

	// Close the database before reopening
	db.Close()

	// Test 2: Open existing database
	exist2, db2, err2 := openWalletDB(tmpDir, dbName)
	require.NoError(t, err2)
	assert.True(t, exist2, "database should exist when reopening")
	assert.NotNil(t, db2, "database handle should not be nil when reopening")
	db2.Close()
}

// Test_btcHeaderStartHeight 头链 bootstrap 起点由生效锚点表（chaincfg 内置 + 可选部署期配置）
// 推出（= 最高锚点 + 1）。
func Test_btcHeaderStartHeight(t *testing.T) {
	// 有内置锚点的网络（值来自 btcd chaincfg，与执行器 btcCheckpointTable 同源 —— 升级 btcd 会让
	// 这两行变红，那是显式事件：锚点集合同时影响中继与执行器，两边必须同一个 build）。
	require.Equal(t, uint64(810001), btcHeaderStartHeight(ltypes.GetBtcChainParams("mainnet")))
	require.Equal(t, uint64(2344475), btcHeaderStartHeight(ltypes.GetBtcChainParams("testnet3")))
	// 没有内置锚点的网络：只能从创世之后第一个块起（chaincfg 对它们没有 checkpoint）。
	for _, netName := range []string{"regtest", "testnet4", "signet", "simnet"} {
		require.Equal(t, uint64(1), btcHeaderStartHeight(ltypes.GetBtcChainParams(netName)), netName)
	}
}

// TestBtcHeaderStartHeightWithConfiguredCheckpoint configured checkpoint becomes the relay bootstrap
// anchor: the header chain starts at configuredHeight+1 (on mainnet and on a net with no built-ins).
func TestBtcHeaderStartHeightWithConfiguredCheckpoint(t *testing.T) {
	const configuredHash = "0000000011111111111111111111111111111111111111111111111111111111"
	mainnetCfg := config{NetName: "mainnet"}
	sub := []byte(`{"btcCheckpointHeight":860000,"btcCheckpointHash":"` + strings.ToUpper(configuredHash) + `"}`)
	params, err := mainnetCfg.chainParamsWithSub(sub)
	require.NoError(t, err)
	require.Equal(t, uint64(860001), btcHeaderStartHeight(&params))
	require.Equal(t, configuredHash, params.Checkpoints[len(params.Checkpoints)-1].Hash.String())
	require.Len(t, params.Checkpoints, len(ltypes.GetBtcChainParams("mainnet").Checkpoints)+1)

	signetCfg := config{NetName: "signet"}
	signetSub := []byte(`{"btcCheckpointHeight":150000,"btcCheckpointHash":"` + configuredHash + `"}`)
	signetParams, err := signetCfg.chainParamsWithSub(signetSub)
	require.NoError(t, err)
	require.Equal(t, uint64(150001), btcHeaderStartHeight(&signetParams))
	require.Len(t, signetParams.Checkpoints, 1)
	// signet without a configured checkpoint keeps the default start height 1.
	require.Equal(t, uint64(1), btcHeaderStartHeight(ltypes.GetBtcChainParams("signet")))
}

// Test_legacyBtcHeaderStartHeightKeyIsIgnored 老 TOML 里留着的 btcHeaderStartHeight 键**无害**：
// 解析路径是 TOML → lightclient.Config.Neutrino → json → config（见 client.go 的 Init），
// 未知键被 json.Unmarshal 忽略 —— 解析照常成功，且它不再是 config 的字段，因而影响不到任何行为
// （起点只由内置锚点推出）。运维升级时不必先清理配置文件。
func Test_legacyBtcHeaderStartHeightKeyIsIgnored(t *testing.T) {
	legacy := `
[rpc.sub.light]
clients=["neutrino"]

[rpc.sub.light.neutrino]
netName="mainnet"
btcHeaderStartHeight=800000
maxUtxoRescanTime=24
`
	// 1) TOML 解析（未知键不报错）。
	cfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(), legacy))
	light := &lightclient.Config{}
	types.MustDecode(cfg.GetSubConfig().RPC["light"], light)

	// 2) 子配置解码（与运行时同一条路径）：老键被忽略，其余字段照常生效。
	sub, err := json.Marshal(light.Neutrino)
	require.NoError(t, err)
	require.Contains(t, string(sub), "btcHeaderStartHeight", "老键确实出现在待解码的 json 里（否则本用例没测到东西）")
	subCfg := &config{}
	types.MustDecode(sub, subCfg)
	require.Equal(t, "mainnet", subCfg.NetName)
	require.Equal(t, int64(24), subCfg.MaxUtxoRescanTime)

	// 3) 配置结构里已经没有该字段：老键无法再被解析成任何行为（重新加回字段会让这条变红）。
	back, err := json.Marshal(subCfg)
	require.NoError(t, err)
	require.NotContains(t, string(back), "btcHeaderStartHeight")

	// 4) 起点只由生效锚点表推出（此处没有 [exec.sub.lightclient] 配置），与老配置里写的 800000 无关。
	require.Equal(t, uint64(810001), btcHeaderStartHeight(ltypes.GetBtcChainParams(subCfg.NetName)))
}

// TestGetChainParamsWithConfig reads the checkpoint from the same node's
// [exec.sub.lightclient] sub-config (executor and relay share one section).
func TestGetChainParamsWithConfig(t *testing.T) {
	const hash = "0000000022222222222222222222222222222222222222222222222222222222"
	tomlCfg := `
[fork.sub.lightclient]
Enable=-1

[exec.sub.lightclient]
btcNetName="mainnet"
btcCheckpointHeight=900000
btcCheckpointHash="` + strings.ToUpper(hash) + `"
`
	chainCfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(), tomlCfg))
	cfg := config{NetName: "mainnet"}
	params, err := cfg.getChainParamsWithConfig(chainCfg)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, len(ltypes.GetBtcChainParams("mainnet").Checkpoints)+1)
	last := params.Checkpoints[len(params.Checkpoints)-1]
	require.EqualValues(t, 900000, last.Height)
	require.Equal(t, hash, last.Hash.String(), "hash is normalized to lowercase")

	// Without the section the relay keeps the built-in checkpoints (default behavior).
	plainCfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(), "[rpc.sub.light]\nclients=[\"neutrino\"]\n"))
	params, err = cfg.getChainParamsWithConfig(plainCfg)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, len(ltypes.GetBtcChainParams("mainnet").Checkpoints))

	// Signet/testnet4 have no built-in checkpoints: a configured checkpoint is allowed and becomes
	// the bootstrap anchor.
	signetSub := []byte(`{"btcCheckpointHeight":200000,"btcCheckpointHash":"` + hash + `"}`)
	signetParams, err := (config{NetName: "signet"}).chainParamsWithSub(signetSub)
	require.NoError(t, err)
	require.Len(t, signetParams.Checkpoints, 1)
	require.EqualValues(t, 200000, signetParams.Checkpoints[0].Height)
}

// TestGetChainParamsWithConfigRejectsInvalid fails startup closed on malformed or too-low checkpoints.
func TestGetChainParamsWithConfigRejectsInvalid(t *testing.T) {
	const hash = "0000000033333333333333333333333333333333333333333333333333333333"
	cfg := config{NetName: "mainnet"}
	cases := []struct {
		name string
		sub  string
	}{
		{"height only", `{"btcCheckpointHeight":900000}`},
		{"hash only", `{"btcCheckpointHash":"` + hash + `"}`},
		{"negative height", `{"btcCheckpointHeight":-1,"btcCheckpointHash":"` + hash + `"}`},
		{"bad hex", `{"btcCheckpointHeight":900000,"btcCheckpointHash":"zz` + hash[2:] + `"}`},
		{"short hash", `{"btcCheckpointHeight":900000,"btcCheckpointHash":"abcd"}`},
		{"not above built-in", `{"btcCheckpointHeight":810000,"btcCheckpointHash":"` + hash + `"}`},
		{"below built-in", `{"btcCheckpointHeight":800000,"btcCheckpointHash":"` + hash + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cfg.chainParamsWithSub([]byte(tc.sub))
			require.Error(t, err)
		})
	}
}

func TestValidateRgb20Config(t *testing.T) {
	// Defaults: insecure gateway HTTP and non-loopback sidecar TCP are rejected at startup.
	c := config{Rgb20: rgb20Config{TransportGateway: "http://gw:8080/0.2/json-rpc", SidecarAddr: "rgb-sidecar:50061"}}
	err := c.validateRgb20Config()
	require.Error(t, err)
	require.Contains(t, err.Error(), "allowInsecureGatewayHTTP")

	// Enabling gateway HTTP exposes the next failure: the sidecar TCP address.
	c.Rgb20.AllowInsecureGatewayHTTP = true
	err = c.validateRgb20Config()
	require.Error(t, err)
	require.Contains(t, err.Error(), "allowInsecureSidecarTCP")

	// Both explicit opt-ins pass.
	c.Rgb20.AllowInsecureSidecarTCP = true
	require.NoError(t, c.validateRgb20Config())

	// Secure schemes, unix socket and loopback pass with defaults.
	c = config{Rgb20: rgb20Config{
		TransportGateway: "https://gw.example.com/0.2/json-rpc",
		SidecarAddr:      "127.0.0.1:50061",
	}}
	require.NoError(t, c.validateRgb20Config())
	c = config{Rgb20: rgb20Config{
		TransportGateway: "rpcs://gw.example.com/0.2/json-rpc",
		SidecarAddr:      "/run/rgb-sidecar.sock",
	}}
	require.NoError(t, c.validateRgb20Config())

	c = config{Rgb20: rgb20Config{
		SidecarAddr:        "/run/rgb-sidecar.sock",
		ConsignmentPublish: consignmentPublishConfig{URL: "http://consignment.internal/ingest"},
	}}
	err = c.validateRgb20Config()
	require.Error(t, err)
	require.Contains(t, err.Error(), "consignmentPublish.url")
	c.Rgb20.AllowInsecureGatewayHTTP = true
	require.NoError(t, c.validateRgb20Config())

	c = config{Rgb20: rgb20Config{
		SidecarAddr:                 "/run/rgb-sidecar.sock",
		WithdrawDeliveryMaxAttempts: -1,
	}}
	require.Error(t, c.validateRgb20Config())
}

// TestRgb20ConfigSkippedWhenDisabled BTC-only configs must not validate stale RGB20 gateway
// settings; the same settings must still be rejected once RGB20 is enabled.
func TestRgb20ConfigSkippedWhenDisabled(t *testing.T) {
	disabled := config{Rgb20: rgb20Config{
		TransportGateway:            "http://gateway.example",
		SidecarAddr:                 "",
		WithdrawDeliveryMaxAttempts: -1,
	}}
	require.NoError(t, disabled.validateRgb20Config())
	n := &neutrinoClient{cfg: disabled}
	require.NoError(t, n.initRgb20Adapter())

	enabled := config{Rgb20: rgb20Config{
		TransportGateway: "http://gateway.example",
		SidecarAddr:      "/run/rgb-sidecar.sock",
	}}
	err := enabled.validateRgb20Config()
	require.Error(t, err)
	require.Contains(t, err.Error(), "allowInsecureGatewayHTTP")

	enabled.Rgb20.AllowInsecureGatewayHTTP = true
	require.NoError(t, enabled.validateRgb20Config())
}

func TestValidateBridgeGuardianTitle(t *testing.T) {
	require.NoError(t, validateBridgeGuardianTitle("user.p.rgbx.", "user.p.rgbx."))
	require.NoError(t, validateBridgeGuardianTitle(" user.p.rgbx. ", "user.p.rgbx."))
	err := validateBridgeGuardianTitle("local", "user.p.rgbx.")
	require.Error(t, err)
	require.Contains(t, err.Error(), "guardianParachainTitle")
}
