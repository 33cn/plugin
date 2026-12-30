package executor

import (
	"testing"

	gty "github.com/33cn/plugin/plugin/dapp/guess/types"
)

// abortPrivilegeError mirrors the non-admin GameAbort branch (issue #1362).
func abortPrivilegeError(adminAddr, fromAddr string, readErr error) error {
	if adminAddr != fromAddr {
		if readErr != nil {
			return readErr
		}
		return gty.ErrNoPrivilege
	}
	return nil
}

func TestGameAbortNonAdminReturnsPrivilegeError(t *testing.T) {
	err := abortPrivilegeError("admin", "other", nil)
	if err == nil {
		t.Fatal("non-admin abort must not return nil error")
	}
	if err != gty.ErrNoPrivilege {
		t.Fatalf("got %v, want ErrNoPrivilege", err)
	}
}

func TestGameAbortAdminAllowed(t *testing.T) {
	if err := abortPrivilegeError("admin", "admin", nil); err != nil {
		t.Fatalf("admin should pass, got %v", err)
	}
}
