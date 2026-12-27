package types

import (
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/common/db"
	chain33types "github.com/33cn/chain33/types"
)

// DefaultGuardianParachainTitle is the default parachain title whose paracross dynamic node
// group is treated as the bridge guardian set.
const DefaultGuardianParachainTitle = "user.p.rgbxguardians."

// GuardianNodesKeyPrefix is paracross's consensus-state key prefix for the dynamic node
// membership table. It matches plugin/dapp/paracross/executor/kv.go (paraConfigNodes and
// calcParaNodeGroupAddrsKey), which para node join/quit + voting maintain.
const GuardianNodesKeyPrefix = "mavl-paracross-nodes-title-"

var (
	// ErrGuardianNodeGroupNotFound means the dynamic membership key is absent from state.
	ErrGuardianNodeGroupNotFound = errors.New("guardian node group not found")
	// ErrGuardianNodeGroupEmpty means the membership record exists but yields no guardian
	// address (nil array, blank entries only, etc.).
	ErrGuardianNodeGroupEmpty = errors.New("guardian node group is empty")
	// ErrGuardianNodeGroupDecode means the membership record could not be decoded as a
	// chain33 ConfigItem.
	ErrGuardianNodeGroupDecode = errors.New("guardian node group decode failed")
)

// GuardianNodeGroupKey returns the consensus-state key for the dynamic guardian membership
// table of title.
func GuardianNodeGroupKey(title string) []byte {
	return []byte(GuardianNodesKeyPrefix + title)
}

// GetGuardianNodeAddrs reads the guardian address list from the paracross dynamic node
// membership table in the executing state. It trims entries, drops blanks and duplicates, and
// fails closed (distinguishable errors) when the key is missing, undecodable or empty.
func GetGuardianNodeAddrs(state db.KV, title string) ([]string, error) {
	if state == nil {
		return nil, fmt.Errorf("%w: state db unavailable", ErrGuardianNodeGroupNotFound)
	}
	key := GuardianNodeGroupKey(title)
	raw, err := state.Get(key)
	if err != nil {
		if errors.Is(err, chain33types.ErrNotFound) {
			return nil, fmt.Errorf("%w: key %s", ErrGuardianNodeGroupNotFound, string(key))
		}
		return nil, fmt.Errorf("get guardian node group key %s: %w", string(key), err)
	}
	var item chain33types.ConfigItem
	if err := chain33types.Decode(raw, &item); err != nil {
		return nil, fmt.Errorf("%w: key %s: %v", ErrGuardianNodeGroupDecode, string(key), err)
	}
	arr := item.GetArr()
	if arr == nil {
		return nil, fmt.Errorf("%w: key %s", ErrGuardianNodeGroupEmpty, string(key))
	}
	seen := make(map[string]struct{}, len(arr.GetValue()))
	addrs := make([]string, 0, len(arr.GetValue()))
	for _, v := range arr.GetValue() {
		addr := strings.TrimSpace(v)
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: key %s", ErrGuardianNodeGroupEmpty, string(key))
	}
	return addrs, nil
}

// FormatGuardianNodeAddrs joins normalized guardian addresses into the comma-separated form
// used by existing callers.
func FormatGuardianNodeAddrs(addrs []string) string {
	return strings.Join(addrs, ",")
}

// GetGuardianNodeAddrsString reads the guardian list and returns it comma-separated.
func GetGuardianNodeAddrsString(state db.KV, title string) (string, error) {
	addrs, err := GetGuardianNodeAddrs(state, title)
	if err != nil {
		return "", err
	}
	return FormatGuardianNodeAddrs(addrs), nil
}

// IsGuardianAddress reports whether addr is one of the comma-separated guardian node
// addresses. Compare whole addresses: a raw substring match would let a shorter address
// match inside a longer one.
func IsGuardianAddress(guardianAddrs, addr string) bool {
	if addr == "" {
		return false
	}
	for _, item := range strings.Split(guardianAddrs, ",") {
		if strings.TrimSpace(item) == addr {
			return true
		}
	}
	return false
}
