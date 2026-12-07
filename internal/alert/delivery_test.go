package alert_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/alert"
	"github.com/xiaoyannzbbb/procmesh/internal/cluster"
	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
)

type deadlineSender struct{}

func (deadlineSender) Send(ctx context.Context, _ control.AlertChannel, _ store.AlertRecord) error {
	<-ctx.Done()
	return ctx.Err()
}

type deliveryFunc func(context.Context, control.AlertChannel, store.AlertRecord) error

func (f deliveryFunc) Send(ctx context.Context, ch control.AlertChannel, rec store.AlertRecord) error {
	return f(ctx, ch, rec)
}

func deliveryEngine(t *testing.T, sender alert.Sender) (*alert.Engine, *store.Store, time.Time) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	eng := &alert.Engine{Store: st, NewID: func() string { return "a" }, Sender: sender, Now: func() time.Time { return now }, DeliveryTimeout: 30 * time.Millisecond,
		Channels: func() []control.AlertChannel {
			return []control.AlertChannel{{ChannelID: "ding", Type: "DINGTALK", Enabled: true}}
		}}
	return eng, st, now
}

func TestEngine_DeadlineResultPersistsAndRepeatedScanPreservesBackoff(t *testing.T) {
	eng, st, now := deliveryEngine(t, deadlineSender{})
	ev := alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if err := eng.DeliverPending(context.Background()); err != nil {
		t.Fatalf("send deadline must not cancel result write: %v", err)
	}
	rec, err := st.GetAlert(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if rec.LastError != context.DeadlineExceeded.Error() {
		t.Fatalf("last_error=%q", rec.LastError)
	}
	ev.At = now.Add(time.Second)
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListAlertDeliveries(context.Background(), ev.At, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("repeated observation reset retry: %+v", jobs)
	}
	jobs, err = st.ListAlertDeliveries(context.Background(), now.Add(15*time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Attempts != 1 {
		t.Fatalf("retry=%+v", jobs)
	}
}

func TestEngine_RestartDeliversPendingRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	eng := &alert.Engine{Store: st, NewID: func() string { return "a" }, Channels: func() []control.AlertChannel {
		return []control.AlertChannel{{ChannelID: "ding", Type: "DINGTALK", Enabled: true}}
	}}
	eng.Policy = func() control.AlertPolicy { return control.DefaultAlertPolicy() }
	ev := alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	ev.Firing = false
	ev.At = now.Add(time.Second)
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng.Store = st
	eng.Now = func() time.Time { return ev.At }
	var delivered string
	eng.Sender = deliveryFunc(func(_ context.Context, _ control.AlertChannel, rec store.AlertRecord) error {
		delivered = rec.State
		return nil
	})
	if err := eng.DeliverPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if delivered != "RESOLVED" {
		t.Fatalf("delivered obsolete state %q", delivered)
	}
}

func TestEngine_InflightResultCannotOverwriteRecovery(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	eng, st, now := deliveryEngine(t, deliveryFunc(func(_ context.Context, _ control.AlertChannel, rec store.AlertRecord) error {
		if rec.State == "FIRING" {
			close(started)
			<-release
		}
		return nil
	}))
	ev := alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- eng.DeliverPending(context.Background()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("send not started")
	}
	ev.Firing = false
	ev.At = now.Add(time.Second)
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetAlert(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != "RESOLVED" || !rec.NotifiedAt.IsZero() {
		t.Fatalf("old result overwrote recovery: %+v", rec)
	}
}

func TestEngine_SlowChannelDoesNotBlockOtherChannel(t *testing.T) {
	slowStarted := make(chan struct{})
	goodSent := make(chan struct{})
	release := make(chan struct{})
	eng, _, now := deliveryEngine(t, deliveryFunc(func(ctx context.Context, ch control.AlertChannel, _ store.AlertRecord) error {
		if ch.ChannelID == "a-slow" {
			close(slowStarted)
			select {
			case <-release:
				return errors.New("unreachable")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		close(goodSent)
		return nil
	}))
	eng.DeliveryTimeout = time.Second
	eng.Channels = func() []control.AlertChannel {
		return []control.AlertChannel{{ChannelID: "a-slow", Type: "DINGTALK", Enabled: true}, {ChannelID: "b-good", Type: "WEBHOOK", Enabled: true}}
	}
	if _, err := eng.Observe(context.Background(), alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- eng.DeliverPending(context.Background()) }()
	select {
	case <-slowStarted:
	case <-time.After(time.Second):
		t.Fatal("slow send missing")
	}
	select {
	case <-goodSent:
	case <-time.After(200 * time.Millisecond):
		t.Error("healthy channel blocked by slow channel")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEngine_DisabledChannelIsNotSent(t *testing.T) {
	eng, st, now := deliveryEngine(t, deliveryFunc(func(context.Context, control.AlertChannel, store.AlertRecord) error {
		t.Error("disabled channel sent")
		return nil
	}))
	if _, err := eng.Observe(context.Background(), alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}); err != nil {
		t.Fatal(err)
	}
	eng.Channels = func() []control.AlertChannel { return nil }
	if err := eng.DeliverPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListAlertDeliveries(context.Background(), now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("disabled job retained: %+v", jobs)
	}
}

func TestEngine_RepeatedRecoveryDoesNotCancelPendingNotification(t *testing.T) {
	eng, st, now := deliveryEngine(t, deadlineSender{})
	ev := alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	ev.Firing = false
	ev.At = now.Add(time.Second)
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	ev.At = now.Add(2 * time.Second)
	if _, err := eng.Observe(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListAlertDeliveries(context.Background(), ev.At, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Record.State != "RESOLVED" {
		t.Fatalf("pending recovery canceled: %+v", jobs)
	}
}

func TestEngine_PreviousLeaderCannotSendQueuedClusterAlert(t *testing.T) {
	eng, _, now := deliveryEngine(t, deliveryFunc(func(context.Context, control.AlertChannel, store.AlertRecord) error {
		t.Error("previous leader sent a queued alert")
		return nil
	}))
	if _, err := eng.Observe(context.Background(), alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}); err != nil {
		t.Fatal(err)
	}
	eng.CanSend = func(store.AlertRecord) bool { return false }
	if err := eng.DeliverPending(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestEngine_QueuedDeliveryReadsCurrentChannelConfiguration(t *testing.T) {
	for _, disable := range []bool{true, false} {
		t.Run(fmt.Sprintf("disable=%v", disable), func(t *testing.T) {
			started := make(chan struct{}, 4)
			release := make(chan struct{})
			target := make(chan string, 1)
			eng, _, now := deliveryEngine(t, deliveryFunc(func(ctx context.Context, ch control.AlertChannel, _ store.AlertRecord) error {
				if ch.ChannelID == "z-target" {
					target <- ch.ConfigJSON
					return nil
				}
				started <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
			eng.DeliveryTimeout = 3 * time.Second
			var mu sync.Mutex
			channels := []control.AlertChannel{}
			for _, id := range []string{"a", "b", "c", "d", "z-target"} {
				channels = append(channels, control.AlertChannel{ChannelID: id, Type: "WEBHOOK", Enabled: true, ConfigJSON: `{"url":"https://old.example"}`})
			}
			eng.Channels = func() []control.AlertChannel {
				mu.Lock()
				defer mu.Unlock()
				return append([]control.AlertChannel(nil), channels...)
			}
			if _, err := eng.Observe(context.Background(), alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- eng.DeliverPending(context.Background()) }()
			for range 4 {
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("workers not occupied")
				}
			}
			mu.Lock()
			channels[4].Enabled = !disable
			channels[4].ConfigJSON = `{"url":"https://new.example"}`
			mu.Unlock()
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-target:
				if disable {
					t.Fatalf("queued notification used disabled channel")
				}
				if got != `{"url":"https://new.example"}` {
					t.Fatalf("queued notification used stale configuration: %s", got)
				}
			default:
				if !disable {
					t.Fatal("updated channel did not send")
				}
			}
		})
	}
}

func TestEngine_NotificationRunnerStopsAndRetainsCanceledWork(t *testing.T) {
	started := make(chan struct{})
	eng, st, now := deliveryEngine(t, deliveryFunc(func(ctx context.Context, _ control.AlertChannel, _ store.AlertRecord) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}))
	if _, err := eng.Observe(context.Background(), alert.Event{Type: alert.TypeAgentFailed, NodeID: "p", At: now, Firing: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); eng.RunNotifications(ctx, func(err error) { t.Errorf("runner: %v", err) }) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("runner did not resume pending work")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("runner did not stop")
	}
	jobs, err := st.ListAlertDeliveries(context.Background(), now.Add(time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("shutdown lost pending notification: %+v", jobs)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestScanner_SlowNotificationDoesNotBlockInbox(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var id int
	eng := &alert.Engine{
		Store: st, NewID: func() string { id++; return fmt.Sprintf("a%d", id) },
		Sender: deadlineSender{},
		Channels: func() []control.AlertChannel {
			return []control.AlertChannel{{ChannelID: "ding", Type: "DINGTALK", Enabled: true}}
		},
	}
	scanner := &alert.Scanner{Engine: eng, NodeID: "local"}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = scanner.ScanCluster(ctx, alert.ClusterView{
		ClusterID: "c", Leader: true, HasQuorum: true,
		Members: []cluster.NodeSummary{{NodeID: "p1", State: cluster.StateFailed}, {NodeID: "p2", State: cluster.StateFailed}},
	})
	if err != nil {
		t.Fatalf("notification must not consume scan deadline: %v", err)
	}
	for _, peer := range []string{"p1", "p2"} {
		if _, err := st.GetAlertByFingerprint(context.Background(), alert.Fingerprint(alert.TypeAgentFailed, peer, "", "c")); err != nil {
			t.Fatalf("missing inbox row for %s: %v", peer, err)
		}
	}
}
