package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/paths"
	"github.com/xiaoyannzbbb/procmesh/internal/process"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
)

type gossipMetadataEvents struct {
	nodeID  string
	updates chan int64
}

func TestGossipPublisher_StopWaitsForSerialPublication(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	stop := startGossipPublisher(context.Background(), func() {
		calls.Add(1)
		entered <- struct{}{}
		<-release
	})
	var releaseOnce sync.Once
	defer func() { releaseOnce.Do(func() { close(release) }); stop() }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("publisher did not run")
	}
	// Leave one publication running across another tick: no second worker may
	// overlap it, and shutdown must wait until it releases the mesh.
	select {
	case <-entered:
		t.Fatal("metadata publications overlapped")
	case <-time.After(1100 * time.Millisecond):
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("shutdown returned while publication was still using the mesh")
	case <-time.After(100 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("publisher did not stop after publication completed")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("queued tick published during shutdown: calls=%d", got)
	}
}

func TestGossipPublisher_ParentCancellationStopsBeforeFirstTick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	stop := startGossipPublisher(ctx, func() { calls.Add(1) })
	cancel()
	stop()
	if got := calls.Load(); got != 0 {
		t.Fatalf("canceled publisher still ran: calls=%d", got)
	}
}

func TestGossipPublisher_FailedObservationRetainsWorkloadVerification(t *testing.T) {
	var failed atomic.Bool
	var now atomic.Int64
	now.Store(time.Now().UnixMilli())
	source := &liveSource{
		nodeID: "owner", bootID: "boot", workloadEpoch: "epoch",
		now: func() time.Time { return time.UnixMilli(now.Load()) },
		readWorkload: func(context.Context) ([]cluster.ProcessSummary, error) {
			if failed.Load() {
				return nil, errors.New("store unavailable")
			}
			return []cluster.ProcessSummary{{ProcessID: "worker", Observed: "RUNNING"}}, nil
		},
	}
	snapshots := make(chan cluster.NodeSummary, 2)
	stop := startGossipPublisher(context.Background(), func() { snapshots <- source.Snapshot() })
	defer stop()
	next := func() cluster.NodeSummary {
		select {
		case snapshot := <-snapshots:
			return snapshot
		case <-time.After(3 * time.Second):
			t.Fatal("metadata publication stopped")
			return cluster.NodeSummary{}
		}
	}
	first := next()
	failed.Store(true)
	now.Add(time.Minute.Milliseconds())
	second := next()
	if second.LastUpdatedUnixMs <= first.LastUpdatedUnixMs {
		t.Fatal("node metadata did not advance")
	}
	if second.WorkloadVersion != first.WorkloadVersion || second.WorkloadObservationSeq != first.WorkloadObservationSeq ||
		second.WorkloadLastVerifiedUnixMs != first.WorkloadLastVerifiedUnixMs ||
		len(second.Processes) != 1 || second.Processes[0].FreshnessUnixMs != first.Processes[0].FreshnessUnixMs {
		t.Fatalf("failed observation refreshed or erased the workload: first=%+v second=%+v", first, second)
	}
}

func (h *gossipMetadataEvents) Enabled(context.Context, slog.Level) bool { return true }

func (h *gossipMetadataEvents) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "gossip metadata received" {
		return nil
	}
	var source, nodeID string
	var updated int64
	record.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "source":
			source = attr.Value.String()
		case "node_id":
			nodeID = attr.Value.String()
		case "last_updated_unix_ms":
			updated = attr.Value.Int64()
		}
		return true
	})
	if nodeID == h.nodeID && source == "node_meta" {
		select {
		case h.updates <- updated:
		default:
		}
	}
	return nil
}

// Only per-record metadata fields matter to this test observer.
func (h *gossipMetadataEvents) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *gossipMetadataEvents) WithGroup(string) slog.Handler      { return h }

type gossipObserverSource struct{}

func (gossipObserverSource) Snapshot() cluster.NodeSummary {
	return cluster.NodeSummary{NodeID: "observer", BootID: "observer-boot", State: cluster.StateAlive, LastUpdatedUnixMs: time.Now().UnixMilli()}
}

func TestRun_GossipPublishesWhileReconcileHealthProbeBlocks(t *testing.T) {
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(probeStarted) })
		select {
		case <-releaseProbe:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer probe.Close()
	defer releaseOnce.Do(func() { close(releaseProbe) })
	root, err := os.MkdirTemp("", "pm-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	defer cleanupDataDir(root)
	layout := paths.New(root)
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(layout.Store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.GetOrCreateNodeID(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.SetBootID(ctx, paths.CurrentBootID()); err != nil {
		t.Fatal(err)
	}
	spec := process.ProcessSpec{
		ProcessID: "blocked", Name: "blocked", Command: "/bin/sleep", Args: []string{"60"}, Instances: 1, Autostart: true,
		Health: process.HealthCheckSpec{Type: "http", URL: probe.URL, Interval: time.Minute, Timeout: 30 * time.Second},
	}
	if _, err := st.PutSpec(ctx, spec, 0, "test", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.PutInstance(ctx, process.Instance{
		InstanceID: process.MakeInstanceID(spec.ProcessID, 0), ProcessID: spec.ProcessID,
		Desired: process.DesiredRunning, Observed: process.ObservedStopped, Health: process.HealthUnknown,
		BootID: paths.CurrentBootID(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	runtimeReady := make(chan *rpcRuntime, 1)
	listening := make(chan struct{}, 1)
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(runCtx, Options{
			DataDir: root, Listen: "127.0.0.1:0", GossipListen: "127.0.0.1:0",
			RPCListen: "127.0.0.1:0", ControlListen: "127.0.0.1:0", ShimBin: testShimBin,
			OnListen: func(string) { listening <- struct{}{} },
			triggers: &runTriggers{runtimeReady: func(rt *rpcRuntime) { runtimeReady <- rt }},
		})
	}()
	defer func() {
		releaseOnce.Do(func() { close(releaseProbe) })
		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Errorf("Run shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop")
		}
	}()
	select {
	case <-listening:
	case <-time.After(8 * time.Second):
		t.Fatal("Agent did not start")
	}
	rt := <-runtimeReady
	events := &gossipMetadataEvents{nodeID: rt.nodeID, updates: make(chan int64, 64)}
	observer, err := cluster.Start(cluster.Config{
		NodeID: "observer", BindAddr: "127.0.0.1", BindPort: 0, Source: gossipObserverSource{},
		Logger: slog.New(events),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Shutdown()
	if _, err := observer.Join([]string{rt.mesh.LocalAddr()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not enter the blocking health probe")
	}
	// Push/pull can refresh a summary separately from UpdateNode. Count only
	// NodeMeta events so anti-entropy cannot mask a blocked publisher.
	after := time.Now().UnixMilli()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	for count := 0; count < 2; {
		select {
		case updated := <-events.updates:
			if updated > after {
				after = updated
				count++
			}
		case <-deadline.C:
			t.Fatal("Gossip publication stopped while the health probe was blocked")
		}
	}
	for _, member := range observer.Members() {
		if member.NodeID == rt.nodeID {
			if member.State != cluster.StateAlive || member.WorkloadFreshness != "LIVE" {
				t.Fatalf("blocked health probe made the owner stale: %+v", member)
			}
			return
		}
	}
	t.Fatal("observer lost the owner")
}
