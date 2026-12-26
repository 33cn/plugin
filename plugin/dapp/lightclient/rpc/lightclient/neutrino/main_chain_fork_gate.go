package neutrino

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"google.golang.org/grpc"
)

const (
	// mainChainForkRgbx is the main-chain dapp fork key controlling the rgbx executor.
	// Configured as [fork.sub.rgbx] Enable.
	mainChainForkRgbx = "rgbx.Enable"
	// mainChainForkLightclient is the main-chain dapp fork key controlling the lightclient
	// executor. Configured as [fork.sub.lightclient] Enable.
	mainChainForkLightclient = "lightclient.Enable"

	// defaultMainChainForkGateTTL is how long a fork/height query result is cached. Bridge
	// loops tick every few seconds, so a short TTL avoids an RPC per loop tick without
	// making activation detection sluggish.
	defaultMainChainForkGateTTL = 2 * time.Second
	// mainChainForkQueryTimeout bounds one fork/height query.
	mainChainForkQueryTimeout = 5 * time.Second
	// mainChainForkLogInterval rate-limits the waiting/disabled log lines emitted by the gate.
	mainChainForkLogInterval = 10 * time.Second
)

// ErrWaitingForMainChainForkActivation is the sentinel returned when the main-chain fork
// required by a chain-submitting action is not active yet. It aliases the rgbx types sentinel
// so both packages share a single error identity.
var ErrWaitingForMainChainForkActivation = rtypes.ErrWaitingForMainChainForkActivation

// IsWaitingForMainChainForkActivation reports whether err is (or wraps) the waiting sentinel.
func IsWaitingForMainChainForkActivation(err error) bool {
	return errors.Is(err, ErrWaitingForMainChainForkActivation)
}

// mainChainForkQuery is the subset of types.Chain33Client used by the fork gate.
type mainChainForkQuery interface {
	GetLastHeader(ctx context.Context, in *types.ReqNil, opts ...grpc.CallOption) (*types.Header, error)
	GetFork(ctx context.Context, in *types.ReqKey, opts ...grpc.CallOption) (*types.Int64, error)
}

// forkActivationStatus is the result of one main-chain fork activation check.
type forkActivationStatus struct {
	Fork       string
	Active     bool
	Disabled   bool
	ForkHeight int64
	MainHeight int64
	Err        error
}

// waitingError returns nil when active, otherwise a wrapped waiting sentinel carrying the
// concrete reason (disabled / height not reached / query error) for logs and errors.Is.
func (s forkActivationStatus) waitingError() error {
	if s.Active {
		return nil
	}
	return fmt.Errorf("%w: fork=%s forkHeight=%d mainHeight=%d disabled=%v err=%v",
		ErrWaitingForMainChainForkActivation, s.Fork, s.ForkHeight, s.MainHeight, s.Disabled, s.Err)
}

type forkActivationCacheEntry struct {
	status    forkActivationStatus
	checkedAt time.Time
}

// mainChainForkGate queries main-chain height and dapp fork heights with a short TTL cache.
// It fails closed on every error and rate-limits its waiting/disabled log lines.
type mainChainForkGate struct {
	client      mainChainForkQuery
	ttl         time.Duration
	timeout     time.Duration
	logInterval time.Duration
	now         func() time.Time

	mu      sync.Mutex
	cache   map[string]*forkActivationCacheEntry
	logMu   sync.Mutex
	lastLog map[string]time.Time
}

func newMainChainForkGate(client mainChainForkQuery, ttl time.Duration) *mainChainForkGate {
	if ttl <= 0 {
		ttl = defaultMainChainForkGateTTL
	}
	return &mainChainForkGate{
		client:      client,
		ttl:         ttl,
		timeout:     mainChainForkQueryTimeout,
		logInterval: mainChainForkLogInterval,
		now:         time.Now,
		cache:       make(map[string]*forkActivationCacheEntry),
		lastLog:     make(map[string]time.Time),
	}
}

// check returns the cached status when fresh, otherwise queries the main chain and caches
// the result (including errors, so a failing main chain is retried after the TTL).
func (g *mainChainForkGate) check(ctx context.Context, fork string) forkActivationStatus {
	if g == nil {
		return forkActivationStatus{Fork: fork, ForkHeight: -1, MainHeight: -1,
			Err: errors.New("main-chain fork gate not configured")}
	}
	now := g.now()
	g.mu.Lock()
	entry := g.cache[fork]
	if entry != nil && now.Sub(entry.checkedAt) < g.ttl {
		status := entry.status
		g.mu.Unlock()
		return status
	}
	g.mu.Unlock()

	status := g.query(ctx, fork)
	g.mu.Lock()
	g.cache[fork] = &forkActivationCacheEntry{status: status, checkedAt: g.now()}
	g.mu.Unlock()
	g.logStatus(fork, status)
	return status
}

func (g *mainChainForkGate) query(ctx context.Context, fork string) forkActivationStatus {
	status := forkActivationStatus{Fork: fork, ForkHeight: -1, MainHeight: -1}
	if g.client == nil {
		status.Err = errors.New("main-chain grpc client not configured")
		return status
	}
	if ctx == nil {
		ctx = context.Background()
	}
	qctx := ctx
	var cancel context.CancelFunc
	if g.timeout > 0 {
		qctx, cancel = context.WithTimeout(ctx, g.timeout)
		defer cancel()
	}

	reply, err := g.client.GetFork(qctx, &types.ReqKey{Key: []byte(fork)})
	if err != nil {
		status.Err = fmt.Errorf("query main-chain fork %s: %w", fork, err)
		return status
	}
	if reply == nil {
		status.Err = fmt.Errorf("query main-chain fork %s: empty reply", fork)
		return status
	}
	status.ForkHeight = reply.GetData()
	// types.MaxHeight (and a raw -1 before config load) mean the executor is explicitly
	// disabled; chain33 config load converts toml Enable=-1 to MaxHeight. Note chain33's
	// GetFork returns MaxHeight only for an UNREGISTERED key: rgbx.Enable / lightclient.Enable
	// are registered by the plugin init with compiled default 0, so omitting the key from toml
	// leaves it at 0 (enabled from height 0), not disabled. Production deployments that need a
	// future activation height or a disabled executor must set
	// [fork.sub.rgbx]/[fork.sub.lightclient] Enable=<height|-1> explicitly.
	if status.ForkHeight == types.MaxHeight || status.ForkHeight < 0 {
		status.Disabled = true
		return status
	}
	// A fork configured at height 0 is active for every chain height, including 0.
	if status.ForkHeight == 0 {
		status.Active = true
		return status
	}

	header, err := g.client.GetLastHeader(qctx, &types.ReqNil{})
	if err != nil {
		status.Err = fmt.Errorf("query main-chain height for fork %s: %w", fork, err)
		return status
	}
	if header == nil {
		status.Err = fmt.Errorf("query main-chain height for fork %s: empty reply", fork)
		return status
	}
	status.MainHeight = header.GetHeight()
	status.Active = status.MainHeight >= status.ForkHeight
	return status
}

func (g *mainChainForkGate) logStatus(fork string, status forkActivationStatus) {
	if status.Active || g.logInterval <= 0 {
		return
	}
	now := g.now()
	g.logMu.Lock()
	if last, ok := g.lastLog[fork]; ok && now.Sub(last) < g.logInterval {
		g.logMu.Unlock()
		return
	}
	g.lastLog[fork] = now
	g.logMu.Unlock()

	switch {
	case status.Disabled:
		log.Warn("main-chain executor fork is disabled (Enable=-1 -> types.MaxHeight; chain33 also reports "+
			"MaxHeight for an unregistered key); bridge transactions for this fork will wait and are not submitted",
			"fork", status.Fork, "forkHeight", status.ForkHeight)
	case status.Err != nil:
		log.Warn("cannot query main-chain fork activation status; failing closed and waiting before submitting",
			"fork", status.Fork, "err", status.Err)
	default:
		log.Info("waiting for main-chain fork activation before submitting bridge transactions",
			"fork", status.Fork, "forkHeight", status.ForkHeight, "mainHeight", status.MainHeight)
	}
}

// mainChainForkGateFor returns the client's configured gate, or an ephemeral gate bound to
// mainChainGrpc when the client was constructed outside Init (tests).
func (n *neutrinoClient) mainChainForkGateFor() *mainChainForkGate {
	if n == nil {
		return nil
	}
	if n.mainChainForkGate != nil {
		return n.mainChainForkGate
	}
	return newMainChainForkGate(n.mainChainGrpc, defaultMainChainForkGateTTL)
}

func (n *neutrinoClient) mainChainForkStatus(fork string) forkActivationStatus {
	gate := n.mainChainForkGateFor()
	if gate == nil {
		return forkActivationStatus{Fork: fork, ForkHeight: -1, MainHeight: -1,
			Err: errors.New("main-chain fork gate not configured")}
	}
	var ctx context.Context
	if n != nil {
		ctx = n.ctx
	}
	return gate.check(ctx, fork)
}

// requireMainChainForkActiveForFork returns nil while the fork is active, otherwise the
// wrapped waiting sentinel. It never touches reservations or error counters.
func (n *neutrinoClient) requireMainChainForkActiveForFork(fork string) error {
	return n.mainChainForkStatus(fork).waitingError()
}

// requireMainChainForkActiveForExec maps the executor name to its main-chain fork key and
// requires that fork to be active. Unknown executors fail closed.
func (n *neutrinoClient) requireMainChainForkActiveForExec(exec string) error {
	switch exec {
	case ltypes.LightclientX:
		return n.requireMainChainForkActiveForFork(mainChainForkLightclient)
	case rtypes.RgbxX:
		return n.requireMainChainForkActiveForFork(mainChainForkRgbx)
	default:
		return fmt.Errorf("%w: unknown executor %q has no main-chain fork mapping",
			ErrWaitingForMainChainForkActivation, exec)
	}
}

// RgbxForkActivationError reports whether the main-chain rgbx executor fork is active.
// It is used by the rgb20 adapter (via an optional interface) to avoid building/signing
// deposits and withdrawals before activation without importing this package.
func (n *neutrinoClient) RgbxForkActivationError() error {
	return n.requireMainChainForkActiveForFork(mainChainForkRgbx)
}
