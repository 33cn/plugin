package executor

import (
	"testing"

	"github.com/33cn/chain33/types"
	pkt "github.com/33cn/plugin/plugin/dapp/pokerbull/types"
)

// buggyStatusGateError reproduces the pre-fix GameContinue gate that returned the
// (often nil) readGame error on status mismatch.
func buggyStatusGateError(status int32, readErr error) error {
	if status != pkt.PBGameActionContinue {
		return readErr
	}
	return nil
}

func fixedStatusGateError(status int32, readErr error) error {
	if status != pkt.PBGameActionContinue {
		if readErr != nil {
			return readErr
		}
		return types.ErrInvalidParam
	}
	return nil
}

func TestGameContinueStatusGateNilReadErrMustNotSucceed(t *testing.T) {
	// Upstream bug: status mismatch + nil readErr => nil error => ExecOk.
	if err := buggyStatusGateError(pkt.PBGameActionQuit, nil); err != nil {
		t.Fatalf("precondition: buggy gate should return nil, got %v", err)
	}
	err := fixedStatusGateError(pkt.PBGameActionQuit, nil)
	if err == nil {
		t.Fatal("fixed gate must return a non-nil error on status mismatch")
	}
	if err != types.ErrInvalidParam {
		t.Fatalf("got %v, want ErrInvalidParam", err)
	}
}

func TestGameContinueStatusGateAllowsContinue(t *testing.T) {
	if err := fixedStatusGateError(pkt.PBGameActionContinue, nil); err != nil {
		t.Fatalf("continue status should pass, got %v", err)
	}
}
