package cluster

import (
	"context"
	"math/rand/v2"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/memberlist"
)

// One worker attempts one IP at a time. In addition to this finite candidate
// bound, DNS has its own deadline and memberlist bounds TCP exchanges with its
// TCPTimeout. Shutdown therefore waits for at most the current exchange.
const maxRecoveryCandidates = 1024

type recoveryCandidate struct {
	summary  NodeSummary
	resolved string
	next     time.Time
	failures uint
	terminal bool
}

type meshRecovery struct {
	mesh *Mesh
	mu   sync.Mutex
	// Keys retain the original seed/contact address. Peer events refresh the
	// identity summary and resolved IP without replacing a hostname seed.
	candidates map[string]*recoveryCandidate
	stopOnce   sync.Once
	stopCh     chan struct{}
	done       chan struct{}
	stopped    atomic.Bool
	resolver   recoveryResolver
}

type recoveryResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

func newMeshRecovery(m *Mesh) *meshRecovery {
	return &meshRecovery{mesh: m, candidates: make(map[string]*recoveryCandidate), stopCh: make(chan struct{}), done: make(chan struct{}), resolver: net.DefaultResolver}
}

func (r *meshRecovery) stop() {
	r.stopOnce.Do(func() { r.stopped.Store(true); close(r.stopCh) })
	<-r.done
}

func (r *meshRecovery) rememberSeeds(seeds []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, address := range seeds {
		if address == "" || address == r.mesh.LocalAddr() || len(r.candidates) >= maxRecoveryCandidates {
			continue
		}
		if _, exists := r.candidates[address]; !exists {
			r.candidates[address] = &recoveryCandidate{summary: NodeSummary{GossipAddress: address}}
		}
	}
}

func (r *meshRecovery) rememberPeer(n *memberlist.Node, joined bool) {
	s := summaryFromNode(n)
	id, boot := splitMemberName(n.Name)
	s.GossipAddress = net.JoinHostPort(n.Addr.String(), strconv.Itoa(int(n.Port)))
	// A clone or mismatched advertised identity must never become a new
	// background connection target. Only actual memberlist endpoints are used.
	if id == "" || id == r.mesh.cfg.NodeID || id != s.NodeID || boot != s.BootID {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, candidate := range r.candidates {
			if candidate.summary.GossipAddress == s.GossipAddress || candidate.resolved == s.GossipAddress {
				candidate.terminal = true
			}
		}
		if _, exists := r.candidates[s.GossipAddress]; !exists && len(r.candidates) < maxRecoveryCandidates {
			r.candidates[s.GossipAddress] = &recoveryCandidate{summary: s, terminal: true}
		}
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, candidate := range r.candidates {
		if candidate.summary.GossipAddress == s.GossipAddress || candidate.resolved == s.GossipAddress {
			candidate.summary = s
			if joined && s.State == StateAlive {
				candidate.terminal = false
			} else {
				candidate.terminal = candidate.terminal || terminalRecoveryState(s.State)
			}
		}
	}
	if _, exists := r.candidates[s.GossipAddress]; !exists && len(r.candidates) < maxRecoveryCandidates {
		r.candidates[s.GossipAddress] = &recoveryCandidate{summary: s, terminal: terminalRecoveryState(s.State)}
	}
}

// Retain the decision independently of LEFT's short-lived visible tombstone,
// even if local admission temporarily suspends the recovery worker.
func (r *meshRecovery) observeTerminal(summary NodeSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, candidate := range r.candidates {
		if candidate.summary.NodeID == summary.NodeID {
			candidate.terminal = true
		}
	}
}

func terminalRecoveryState(state State) bool {
	return state == StateLeft || state == StateRemoved || state == StateRevoked
}

func (r *meshRecovery) interval() time.Duration {
	if r.mesh.cfg.TestFast {
		return 50 * time.Millisecond
	}
	return time.Second
}

func (r *meshRecovery) run() {
	defer close(r.done)
	ticker := time.NewTicker(r.interval())
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.tryOne()
		}
	}
}

func (r *meshRecovery) tryOne() {
	m := r.mesh
	if r.stopped.Load() || m.leaving.Load() {
		return
	}
	local := NodeSummary{NodeID: m.cfg.NodeID, BootID: m.localBoot, GossipAddress: m.LocalAddr(), State: StateAlive}
	if allowed := m.cfg.RecoveryAllowed; allowed != nil && !allowed(local) {
		return
	}
	// Members() contains only alive/suspect nodes. In particular, FAILED peers
	// remain candidates even when the copied ProcMesh view still retains them.
	live := make(map[string]bool)
	for _, node := range m.list.Members() {
		live[node.Name] = true
	}
	m.mu.RLock()
	states := make(map[string]State, len(m.view))
	for id, summary := range m.view {
		states[id] = summary.State
	}
	m.mu.RUnlock()
	now := time.Now()
	r.mu.Lock()
	// memberlist returns pointers to mutable Node objects. Only Name is stable;
	// use addresses copied by event callbacks under memberlist's lock instead
	// of reading Addr/Port while an UpdateNode overwrites them.
	for _, candidate := range r.candidates {
		if live[candidate.summary.NodeID+"#"+candidate.summary.BootID] {
			live[candidate.summary.GossipAddress] = true
		}
	}
	var selected *recoveryCandidate
	var selectedKey string
	keys := make([]string, 0, len(r.candidates))
	for key := range r.candidates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		candidate := r.candidates[key]
		summary := candidate.summary
		if terminalRecoveryState(states[summary.NodeID]) {
			candidate.terminal = true
		}
		if live[summary.NodeID+"#"+summary.BootID] || live[summary.GossipAddress] || live[candidate.resolved] {
			candidate.failures = 0
			candidate.next = time.Time{}
			continue
		}
		if candidate.terminal || candidate.next.After(now) {
			continue
		}
		if selected == nil || candidate.next.Before(selected.next) {
			selected, selectedKey = candidate, key
		}
	}
	if selected == nil {
		r.mu.Unlock()
		return
	}
	summary := selected.summary
	// Schedule before releasing the lock, so rejected identities cannot starve
	// another candidate. Backoff is per candidate, including unknown failed seeds.
	failures := selected.failures
	selected.failures++
	delay := r.interval() * time.Duration(1<<min(selected.failures, 6))
	if max := 30 * time.Second; delay > max {
		delay = max
	}
	delay += time.Duration(rand.Int64N(int64(delay/4) + 1))
	selected.next = now.Add(delay)
	resolver := r.resolver
	r.mu.Unlock()
	if allowed := m.cfg.RecoveryAllowed; allowed != nil && !allowed(summary) {
		return
	}
	address, err := resolveRecoveryAddress(resolver, selectedKey, failures)
	if err != nil {
		return
	}
	r.mu.Lock()
	selected.resolved = address
	// DNS aliases may point at an already known terminal or live peer.
	blocked := false
	for _, candidate := range r.candidates {
		if candidate.summary.GossipAddress == address {
			blocked = blocked || candidate.terminal || terminalRecoveryState(states[candidate.summary.NodeID])
			if candidate.summary.NodeID != "" {
				summary = candidate.summary
			}
		}
	}
	r.mu.Unlock()
	if blocked || address == m.LocalAddr() || live[address] || r.stopped.Load() || m.leaving.Load() {
		return
	}
	if allowed := m.cfg.RecoveryAllowed; allowed != nil && (!allowed(local) || !allowed(summary)) {
		return
	}
	_, err = m.list.Join([]string{address})
	if m.cfg.Logger != nil {
		if err == nil {
			m.cfg.Logger.Info("gossip recovery contact restored", "observer_node_id", m.cfg.NodeID, "node_id", summary.NodeID)
		} else if failures == 0 {
			m.cfg.Logger.Warn("gossip recovery contact failed", "observer_node_id", m.cfg.NodeID, "node_id", summary.NodeID)
		}
	}
	if err == nil {
		r.mu.Lock()
		if candidate := r.candidates[selectedKey]; candidate != nil {
			candidate.failures = 0
		}
		r.mu.Unlock()
	}
}

func resolveRecoveryAddress(resolver recoveryResolver, address string, attempt uint) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", err
	}
	if net.ParseIP(host) != nil {
		return address, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", &net.DNSError{Err: "no addresses", Name: host}
	}
	return net.JoinHostPort(ips[int(attempt%uint(len(ips)))].String(), port), nil
}
