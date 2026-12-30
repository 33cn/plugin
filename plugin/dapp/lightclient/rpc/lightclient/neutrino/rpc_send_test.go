package neutrino

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func Test_sendTx2MainChain_duplicateDepositProof(t *testing.T) {
	tests := []struct {
		name      string
		reply     *types.Reply
		grpcErr   error
		wantDup   bool
		wantError string
	}{
		{
			name:    "grpc status unknown desc",
			grpcErr: status.Error(codes.Unknown, "duplicate deposit proof"),
			wantDup: true,
		},
		{
			name:    "wrapped grpc status",
			grpcErr: fmt.Errorf("submit deposit: %w", status.Error(codes.Unknown, "duplicate deposit proof")),
			wantDup: true,
		},
		{
			name:      "wrapped sentinel is preserved",
			grpcErr:   fmt.Errorf("submit deposit: %w", rtypes.ErrDuplicateDepositProof),
			wantDup:   true,
			wantError: "submit deposit: duplicate deposit proof",
		},
		{
			name:    "reply not ok duplicate message",
			reply:   &types.Reply{IsOk: false, Msg: []byte("duplicate deposit proof")},
			wantDup: true,
		},
		{
			name:    "reply not ok other message",
			reply:   &types.Reply{IsOk: false, Msg: []byte("deposit script generation ambiguous")},
			wantDup: false,
		},
		{
			name:    "unrelated error",
			grpcErr: errors.New("connection refused"),
			wantDup: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chain := &typesmocks.Chain33Client{}
			chain.On("GetFork", mock.Anything, mock.Anything).Return(&types.Int64{Data: 0}, nil)
			chain.On("SendTransaction", mock.Anything, mock.Anything).Return(
				func(_ context.Context, _ *types.Transaction, _ ...grpc.CallOption) (*types.Reply, error) {
					return tc.reply, tc.grpcErr
				}, nil)
			n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
			err := n.sendTx2MainChain(&types.Transaction{Execer: []byte(rtypes.RgbxX)})
			if tc.wantDup {
				require.Error(t, err)
				require.True(t, errors.Is(err, rtypes.ErrDuplicateDepositProof), "err=%v", err)
				if tc.wantError != "" {
					require.Equal(t, tc.wantError, err.Error(), "wrapped sentinel context must be preserved")
				}
				return
			}
			if tc.grpcErr != nil {
				require.Error(t, err)
			} else {
				require.EqualError(t, err, string(tc.reply.GetMsg()))
			}
			require.False(t, errors.Is(err, rtypes.ErrDuplicateDepositProof), "err=%v", err)
		})
	}
}
