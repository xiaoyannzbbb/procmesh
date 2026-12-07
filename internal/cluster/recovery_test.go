package cluster

import (
	"context"
	"io"
	"log"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

type recoverySource string

func (s recoverySource) Snapshot() NodeSummary {
	return NodeSummary{NodeID: string(s), BootID: "boot-" + string(s), State: StateAlive, LastUpdatedUnixMs: time.Now().UnixMilli()}
}

func waitRecovery(t *testing.T, message string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(message)
}

func recoveryState(m *Mesh, nodeID string) State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.view[nodeID].State
}

// A seed contacted while its Agent is down must remain a recovery candidate.
func TestMesh_RecoveryRetriesInitiallyUnavailableSeed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	seed := listener.Addr().String()
	_ = listener.Close()
	a, err := Start(Config{Source: recoverySource("a"), TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Shutdown() })
	if _, err := a.Join([]string{seed}); err == nil {
		t.Fatal("Join to unavailable seed must fail")
	}
	b, err := Start(Config{Source: recoverySource("b"), BindPort: port, TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Shutdown() })
	waitRecovery(t, "initially unavailable seed was never retried", func() bool {
		return recoveryState(a, "b") == StateAlive && recoveryState(b, "a") == StateAlive
	})
}

func TestMesh_DefaultMetadataWindowToleratesThreeSecondDelay(t *testing.T) {
	m, err := Start(Config{Source: recoverySource("local"), TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	peer, err := Start(Config{Source: recoverySource("peer"), TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	if _, err := m.Join([]string{peer.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	m.MergeForTest(EncodeState(NodeSummary{NodeID: "peer", BootID: "boot-peer", State: StateAlive, LastUpdatedUnixMs: time.Now().Add(-3 * time.Second).UnixMilli()}))
	for _, member := range m.Members() {
		if member.NodeID == "peer" && member.State != StateAlive {
			t.Fatalf("three second metadata delay marked peer %s", member.State)
		}
	}
}

// Gate only the transport boundary: membership, probes, UDP gossip, TCP state
// exchange and failure detection still use real memberlist and localhost sockets.
type recoveryGate struct {
	memberlist.Transport
	blocked      atomic.Bool
	mu           sync.RWMutex
	blockedPeers map[string]bool
}

func (g *recoveryGate) blocks(address string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.blocked.Load() || g.blockedPeers[address]
}

func (g *recoveryGate) blockPeer(address string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blockedPeers[address] = true
}

func (g *recoveryGate) heal() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked.Store(false)
	clear(g.blockedPeers)
}

func (g *recoveryGate) WriteTo(packet []byte, address string) (time.Time, error) {
	if g.blocks(address) {
		return time.Now(), nil
	}
	return g.Transport.WriteTo(packet, address)
}

func (g *recoveryGate) DialTimeout(address string, timeout time.Duration) (net.Conn, error) {
	if g.blocks(address) {
		return nil, context.DeadlineExceeded
	}
	return g.Transport.DialTimeout(address, timeout)
}

func gatedRecoveryMesh(t *testing.T, id string) (*Mesh, *recoveryGate) {
	return gatedRecoveryMeshAllowed(t, id, nil)
}

func gatedRecoveryMeshAllowed(t *testing.T, id string, allowed func(NodeSummary) bool) (*Mesh, *recoveryGate) {
	return gatedRecoveryMeshSource(t, recoverySource(id), allowed)
}

func gatedRecoveryMeshSource(t *testing.T, source SummarySource, allowed func(NodeSummary) bool) (*Mesh, *recoveryGate) {
	t.Helper()
	transport, err := memberlist.NewNetTransport(&memberlist.NetTransportConfig{
		BindAddrs: []string{"127.0.0.1"}, Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	gate := &recoveryGate{Transport: transport, blockedPeers: make(map[string]bool)}
	m, err := Start(Config{Source: source, TestFast: true, Transport: gate, RecoveryAllowed: allowed})
	if err != nil {
		_ = gate.Shutdown()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	return m, gate
}

func publishRecoveryMetadata(t *testing.T, meshes ...*Mesh) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				for _, mesh := range meshes {
					mesh.Update()
				}
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

func TestMesh_RecoveryHealsPartitionBeyondDeadRetention(t *testing.T) {
	a, ga := gatedRecoveryMesh(t, "a")
	b, gb := gatedRecoveryMesh(t, "b")
	if _, err := b.Join([]string{a.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	publishRecoveryMetadata(t, a, b)
	waitRecovery(t, "initial join", func() bool { return recoveryState(a, "b") == StateAlive && recoveryState(b, "a") == StateAlive })
	ga.blocked.Store(true)
	gb.blocked.Store(true)
	waitRecovery(t, "both peers must fail during partition", func() bool { return recoveryState(a, "b") == StateFailed && recoveryState(b, "a") == StateFailed })
	time.Sleep(1600 * time.Millisecond)
	if a.list.NumMembers() != 1 || b.list.NumMembers() != 1 {
		t.Fatal("dead peers remain live in memberlist")
	}
	ga.heal()
	gb.heal()
	waitRecovery(t, "healed TCP/UDP transport did not restore both ALIVE peers", func() bool { return recoveryState(a, "b") == StateAlive && recoveryState(b, "a") == StateAlive })
}

// A healthy neighbour must not suppress recovery of another long-lost peer.
// B cannot initiate recovery, so A/C must retain and retry its learned address.
func TestMesh_RecoveryRestoresLostPeerWithHealthyNeighbour(t *testing.T) {
	a, ga := gatedRecoveryMesh(t, "a")
	b, gb := gatedRecoveryMeshAllowed(t, "b", func(NodeSummary) bool { return false })
	c, gc := gatedRecoveryMesh(t, "c")
	for _, mesh := range []*Mesh{b, c} {
		if _, err := mesh.Join([]string{a.LocalAddr()}); err != nil {
			t.Fatal(err)
		}
	}
	publishRecoveryMetadata(t, a, b, c)
	waitRecovery(t, "initial three node membership", func() bool {
		return recoveryState(a, "b") == StateAlive && recoveryState(c, "b") == StateAlive && recoveryState(b, "c") == StateAlive
	})
	ga.blockPeer(b.LocalAddr())
	gc.blockPeer(b.LocalAddr())
	gb.blocked.Store(true)
	waitRecovery(t, "isolated B must be FAILED while A/C remain live", func() bool {
		return recoveryState(a, "b") == StateFailed && recoveryState(c, "b") == StateFailed && a.list.NumMembers() == 2 && b.list.NumMembers() == 1
	})
	time.Sleep(1600 * time.Millisecond)
	ga.heal()
	gb.heal()
	gc.heal()
	waitRecovery(t, "healthy neighbour suppressed lost-peer recovery", func() bool {
		return recoveryState(a, "b") == StateAlive && recoveryState(c, "b") == StateAlive && recoveryState(b, "a") == StateAlive
	})
}

func TestMesh_RecoveryRespectsAdmissionGate(t *testing.T) {
	for _, deniedID := range []string{"a", "b"} {
		t.Run(deniedID, func(t *testing.T) {
			var permit atomic.Bool
			a, ga := gatedRecoveryMeshAllowed(t, "a", func(summary NodeSummary) bool { return summary.NodeID != deniedID || permit.Load() })
			b, gb := gatedRecoveryMeshAllowed(t, "b", func(NodeSummary) bool { return false })
			if _, err := a.Join([]string{b.LocalAddr()}); err != nil {
				t.Fatal(err)
			}
			ga.blocked.Store(true)
			gb.blocked.Store(true)
			waitRecovery(t, "both peers failed", func() bool { return recoveryState(a, "b") == StateFailed && recoveryState(b, "a") == StateFailed })
			time.Sleep(1600 * time.Millisecond)
			ga.heal()
			gb.heal()
			time.Sleep(300 * time.Millisecond)
			if recoveryState(a, "b") != StateFailed || recoveryState(b, "a") != StateFailed {
				t.Fatal("denied local admission reconnected")
			}
			permit.Store(true)
			waitRecovery(t, "allowing admission did not resume recovery", func() bool { return recoveryState(a, "b") == StateAlive && recoveryState(b, "a") == StateAlive })
		})
	}
}

func TestMesh_RecoveryDoesNotReviveTerminalPeer(t *testing.T) {
	for _, terminal := range []State{StateLeft, StateRemoved, StateRevoked} {
		t.Run(string(terminal), func(t *testing.T) {
			a, ga := gatedRecoveryMesh(t, "a")
			b, gb := gatedRecoveryMeshAllowed(t, "b", func(NodeSummary) bool { return false })
			if _, err := a.Join([]string{b.LocalAddr()}); err != nil {
				t.Fatal(err)
			}
			ga.blocked.Store(true)
			gb.blocked.Store(true)
			waitRecovery(t, "both peers failed", func() bool { return recoveryState(a, "b") == StateFailed && recoveryState(b, "a") == StateFailed })
			// Set the trusted local terminal view without exercising the separate
			// rules for accepting late remote metadata into a FAILED cache entry.
			a.mu.Lock()
			summary := a.view["b"]
			summary.State = terminal
			a.setViewLocked(StateFailed, summary)
			a.mu.Unlock()
			time.Sleep(1600 * time.Millisecond)
			_ = a.Members() // Also expires LEFT's user-visible tombstone.
			ga.heal()
			gb.heal()
			time.Sleep(400 * time.Millisecond)
			if recoveryState(b, "a") != StateFailed {
				t.Fatalf("terminal %s peer was reconnected", terminal)
			}
		})
	}
}

func TestMesh_RecoveryStopsOnLeaveAndShutdown(t *testing.T) {
	for _, action := range []string{"leave", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			a, ga := gatedRecoveryMesh(t, "a")
			b, _ := gatedRecoveryMeshAllowed(t, "b", func(NodeSummary) bool { return false })
			ga.blocked.Store(true)
			if _, err := a.Join([]string{b.LocalAddr()}); err == nil {
				t.Fatal("blocked initial Join succeeded")
			}
			var err error
			if action == "leave" {
				err = a.Leave(time.Second)
			} else {
				err = a.Shutdown()
			}
			if err != nil {
				t.Fatal(err)
			}
			ga.heal()
			time.Sleep(300 * time.Millisecond)
			if recoveryState(b, "a") == StateAlive {
				t.Fatalf("%s reconnected after stop", action)
			}
			if _, err := a.Join([]string{b.LocalAddr()}); err == nil {
				t.Fatalf("Join after %s must fail", action)
			}
		})
	}
}

func TestMesh_RecoveryDoesNotContactLocalClone(t *testing.T) {
	a, ga := gatedRecoveryMesh(t, "a")
	cloneSource := &countingSummarySource{summary: NodeSummary{NodeID: "a", BootID: "cloned-host", State: StateAlive}}
	clone, gc := gatedRecoveryMeshSource(t, cloneSource, func(NodeSummary) bool { return false })
	if _, err := a.Join([]string{clone.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	if len(a.DuplicateConflicts()) != 1 {
		t.Fatal("clone conflict was not detected")
	}
	ga.blocked.Store(true)
	gc.blocked.Store(true)
	waitRecovery(t, "clone must leave memberlist during partition", func() bool { return a.list.NumMembers() == 1 && clone.list.NumMembers() == 1 })
	time.Sleep(1600 * time.Millisecond)
	ga.heal()
	gc.heal()
	time.Sleep(400 * time.Millisecond)
	if a.list.NumMembers() != 1 || clone.list.NumMembers() != 1 {
		t.Fatal("background recovery reconnected a rejected local clone")
	}
}

func TestMesh_RecoveryAllowsExplicitRestartWithSameHostBootID(t *testing.T) {
	a, err := Start(Config{Source: recoverySource("a"), TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Shutdown() })
	b, err := Start(Config{Source: recoverySource("b"), TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Shutdown() })
	_, portText, _ := net.SplitHostPort(b.LocalAddr())
	port, _ := net.LookupPort("tcp", portText)
	if _, err := b.Join([]string{a.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	if err := b.Leave(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := b.Shutdown(); err != nil {
		t.Fatal(err)
	}
	waitRecovery(t, "departed member did not leave", func() bool { return a.list.NumMembers() == 1 })
	time.Sleep(1600 * time.Millisecond)
	_ = a.Members()
	restarted, err := Start(Config{Source: recoverySource("b"), BindPort: port, TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Shutdown() })
	if _, err := restarted.Join([]string{a.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	waitRecovery(t, "explicit startup Join with same host boot ID must work", func() bool { return recoveryState(a, "b") == StateAlive })
	if err := restarted.Shutdown(); err != nil {
		t.Fatal(err)
	}
	waitRecovery(t, "hard stopped restarted member did not fail", func() bool { return recoveryState(a, "b") == StateFailed })
	time.Sleep(1600 * time.Millisecond)
	again, err := Start(Config{Source: recoverySource("b"), BindPort: port, TestFast: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Shutdown() })
	waitRecovery(t, "successful native restart did not clear old LEFT recovery exclusion", func() bool { return recoveryState(a, "b") == StateAlive && recoveryState(again, "a") == StateAlive })
}

type waitingRecoveryTransport struct {
	memberlist.Transport
	waitNext atomic.Bool
	started  chan struct{}
	release  chan struct{}
}

func (tr *waitingRecoveryTransport) DialTimeout(address string, timeout time.Duration) (net.Conn, error) {
	if tr.waitNext.CompareAndSwap(true, false) {
		close(tr.started)
		select {
		case <-tr.release:
		case <-time.After(timeout):
		}
		return nil, context.DeadlineExceeded
	}
	return tr.Transport.DialTimeout(address, timeout)
}

func TestMesh_ShutdownWaitsForInflightRecovery(t *testing.T) {
	transport, err := memberlist.NewNetTransport(&memberlist.NetTransportConfig{BindAddrs: []string{"127.0.0.1"}, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &waitingRecoveryTransport{Transport: transport, started: make(chan struct{}), release: make(chan struct{})}
	m, err := Start(Config{Source: recoverySource("a"), TestFast: true, Transport: tr})
	if err != nil {
		_ = tr.Shutdown()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	// Port zero cannot host a listening seed; the first explicit Join fails.
	if _, err := m.Join([]string{"127.0.0.1:0"}); err == nil {
		t.Fatal("Join to unavailable seed succeeded")
	}
	tr.waitNext.Store(true)
	select {
	case <-tr.started:
	case <-time.After(time.Second):
		t.Fatal("recovery did not attempt the remembered seed")
	}
	finished := make(chan error, 1)
	go func() { finished <- m.Shutdown() }()
	select {
	case err := <-finished:
		t.Fatalf("Shutdown returned before its recovery worker completed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(tr.release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not finish after current recovery attempt ended")
	}
}

func TestMesh_RecoveryAdmissionChecksUseCachedLocalIdentity(t *testing.T) {
	source := &countingSummarySource{summary: NodeSummary{NodeID: "local", BootID: "host-boot", State: StateAlive}}
	checks := make(chan NodeSummary, 1)
	m, err := Start(Config{Source: source, TestFast: true, RecoveryAllowed: func(summary NodeSummary) bool {
		select {
		case checks <- summary:
		default:
		}
		return true
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	source.calls.Store(0)
	select {
	case identity := <-checks:
		if identity.NodeID != "local" || identity.BootID != "host-boot" || identity.GossipAddress != m.LocalAddr() {
			t.Fatalf("local recovery identity=%+v", identity)
		}
	case <-time.After(time.Second):
		t.Fatal("background recovery did not check local admission")
	}
	if calls := source.calls.Load(); calls != 0 {
		t.Fatalf("recovery admission rebuilt full workload Snapshot %d times", calls)
	}
}

type changingRecoveryResolver struct {
	address atomic.Value
	calls   atomic.Int64
}

func (r *changingRecoveryResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls.Add(1)
	return []netip.Addr{netip.MustParseAddr(r.address.Load().(string))}, nil
}

func TestMesh_RecoveryRetainsHostnameAfterPeerEventsAndDNSChange(t *testing.T) {
	oldPeer, err := Start(Config{Source: recoverySource("old-peer"), TestFast: true, RecoveryAllowed: func(NodeSummary) bool { return false }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldPeer.Shutdown() })
	_, portText, err := net.SplitHostPort(oldPeer.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := net.LookupPort("tcp", portText)
	if err != nil {
		t.Fatal(err)
	}
	newPeer, err := Start(Config{Source: recoverySource("new-peer"), BindAddr: "::1", BindPort: port, TestFast: true, RecoveryAllowed: func(NodeSummary) bool { return false }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newPeer.Shutdown() })
	var permit atomic.Bool
	a, err := Start(Config{Source: recoverySource("a"), TestFast: true, RecoveryAllowed: func(NodeSummary) bool { return permit.Load() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Shutdown() })
	resolver := &changingRecoveryResolver{}
	resolver.address.Store("127.0.0.1")
	a.recovery.mu.Lock()
	a.recovery.resolver = resolver
	a.recovery.mu.Unlock()
	a.recovery.rememberSeeds([]string{"seed.example.test:" + portText})
	permit.Store(true)
	waitRecovery(t, "hostname seed did not recover the original peer", func() bool {
		return recoveryState(a, "old-peer") == StateAlive && recoveryState(oldPeer, "a") == StateAlive
	})
	// A successful background Join emits peer callbacks which copy its actual
	// IP into the identity summary. DNS should only be consulted again once
	// that peer is lost, even when the hostname has already moved elsewhere.
	resolver.address.Store("::1")
	lookups := resolver.calls.Load()
	time.Sleep(200 * time.Millisecond)
	if resolver.calls.Load() != lookups {
		t.Fatal("healthy peer caused repeated seed DNS lookup")
	}
	if recoveryState(a, "new-peer") == StateAlive {
		t.Fatal("healthy seed peer was unnecessarily rejoined through changed DNS")
	}
	if err := oldPeer.Shutdown(); err != nil {
		t.Fatal(err)
	}
	waitRecovery(t, "hostname was discarded after peer callback; changed DNS target was never recovered", func() bool {
		return recoveryState(a, "new-peer") == StateAlive && recoveryState(newPeer, "a") == StateAlive
	})
	if resolver.calls.Load() <= lookups {
		t.Fatal("lost hostname seed was never resolved again")
	}
}
