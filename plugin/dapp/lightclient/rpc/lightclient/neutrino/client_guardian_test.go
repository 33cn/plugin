package neutrino

import (
	"context"
	"errors"
	"testing"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func newGuardianTitleClient(t *testing.T, reply *types.Reply, queryErr error) *neutrinoClient {
	t.Helper()
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, _ *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			return reply, queryErr
		}, nil)
	return &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, chainTitle: "user.p.rgbx."}
}

func TestCheckBridgeGuardianTitleVerifiesReplyAndDecode(t *testing.T) {
	matching := &types.Reply{IsOk: true, Msg: types.Encode(&types.ReplyString{Data: "user.p.rgbx."})}

	t.Run("matching title passes", func(t *testing.T) {
		n := newGuardianTitleClient(t, matching, nil)
		n.chainTitle = " user.p.rgbx. "
		require.NoError(t, n.checkBridgeGuardianTitle())
	})

	t.Run("mismatch is permanent", func(t *testing.T) {
		n := newGuardianTitleClient(t, matching, nil)
		n.chainTitle = "local"
		err := n.checkBridgeGuardianTitle()
		require.Error(t, err)
		require.True(t, isBridgeGuardianTitleMismatch(err))
		require.Contains(t, err.Error(), "guardianParachainTitle")
	})

	t.Run("rpc timeout is transient", func(t *testing.T) {
		n := newGuardianTitleClient(t, nil, errors.New("rpc unavailable"))
		err := n.checkBridgeGuardianTitle()
		require.Error(t, err)
		require.False(t, isBridgeGuardianTitleMismatch(err))
	})

	t.Run("reply not ok is not treated as a title verdict", func(t *testing.T) {
		// Even if Msg happened to decode to a matching title, a failed reply must not pass.
		n := newGuardianTitleClient(t, &types.Reply{IsOk: false, Msg: matching.Msg}, nil)
		err := n.checkBridgeGuardianTitle()
		require.Error(t, err)
		require.False(t, isBridgeGuardianTitleMismatch(err))
	})

	t.Run("undecodable payload is transient", func(t *testing.T) {
		n := newGuardianTitleClient(t, &types.Reply{IsOk: true, Msg: []byte{0x0a, 0x05, 0x01}}, nil)
		err := n.checkBridgeGuardianTitle()
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode")
		require.False(t, isBridgeGuardianTitleMismatch(err))
	})
}
