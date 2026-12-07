package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/store"
)

func TestAlertDelivery_PersistsBackoffAndFencesOldResults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "alerts.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	rec := store.AlertRecord{AlertID: "a", Fingerprint: "NODE_FAILED:p", Type: "AGENT_FAILED", Severity: "CRITICAL", NodeID: "p", State: "FIRING", FirstAt: now, LastAt: now, PayloadJSON: "{}"}
	queue := func(notify bool) {
		t.Helper()
		if err := st.UpsertAlertAndQueue(ctx, rec, []string{"ding"}, notify, 10*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	list := func(at time.Time) []store.AlertDelivery {
		t.Helper()
		jobs, err := st.ListAlertDeliveries(ctx, at, 10)
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	queue(true)
	jobs := list(now)
	if len(jobs) != 1 {
		t.Fatalf("jobs=%+v", jobs)
	}
	old := jobs[0]
	applied, err := st.CompleteAlertDelivery(ctx, old, now, "timeout", now.Add(time.Minute))
	if err != nil || !applied {
		t.Fatalf("complete %v %v", applied, err)
	}
	rec.LastAt = now.Add(15 * time.Second)
	queue(true)
	if jobs := list(rec.LastAt); len(jobs) != 0 {
		t.Fatalf("scan reset backoff: %+v", jobs)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	jobs = list(now.Add(time.Minute))
	if len(jobs) != 1 || jobs[0].Attempts != 1 || jobs[0].Generation != old.Generation || !jobs[0].Record.LastAt.Equal(rec.LastAt) {
		t.Fatalf("restart jobs=%+v", jobs)
	}
	// Resolving without notification cancels the old task. A later FIRING
	// creates a new generation, even though fingerprint and channel are reused.
	rec.State = "RESOLVED"
	rec.LastAt = now.Add(2 * time.Minute)
	rec.ResolvedAt = rec.LastAt
	queue(false)
	rec.State = "FIRING"
	rec.LastAt = now.Add(3 * time.Minute)
	rec.ResolvedAt = time.Time{}
	queue(true)
	applied, err = st.CompleteAlertDelivery(ctx, old, rec.LastAt, "", time.Time{})
	if err != nil || applied {
		t.Fatalf("old delivery applied=%v err=%v", applied, err)
	}
	jobs = list(rec.LastAt)
	if len(jobs) != 1 || jobs[0].Generation == old.Generation {
		t.Fatalf("new generation=%+v", jobs)
	}
	current, err := st.GetAlert(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != "FIRING" || !current.NotifiedAt.IsZero() || current.LastError != "" {
		t.Fatalf("stale result changed inbox: %+v", current)
	}
}

func TestAlertDelivery_DeduplicatesEachChannelIndependently(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Millisecond)
	rec := store.AlertRecord{AlertID: "a", Fingerprint: "NODE_FAILED:p", Type: "AGENT_FAILED", Severity: "CRITICAL", NodeID: "p", State: "FIRING", FirstAt: now, LastAt: now, PayloadJSON: "{}"}
	if err := st.UpsertAlertAndQueue(ctx, rec, []string{"good", "bad"}, true, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListAlertDeliveries(ctx, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		result := ""
		if job.ChannelID == "bad" {
			result = "timeout"
		}
		if _, err := st.CompleteAlertDelivery(ctx, job, now, result, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	rec.LastAt = now.Add(time.Minute)
	if err := st.UpsertAlertAndQueue(ctx, rec, []string{"good", "bad"}, true, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	jobs, err = st.ListAlertDeliveries(ctx, rec.LastAt, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ChannelID != "bad" {
		t.Fatalf("one channel suppressed another: %+v", jobs)
	}
	current, err := st.GetAlert(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if current.LastError != "timeout" || current.NotifiedAt.IsZero() {
		t.Fatalf("aggregated delivery fields: %+v", current)
	}
	// Completing the retry only updates delivery fields, not newer payload/last_at.
	rec.PayloadJSON = `{"latest":true}`
	rec.LastAt = now.Add(2 * time.Minute)
	if err := st.UpsertAlertAndQueue(ctx, rec, []string{"good", "bad"}, true, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteAlertDelivery(ctx, jobs[0], rec.LastAt, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	current, err = st.GetAlert(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if current.PayloadJSON != rec.PayloadJSON || !current.LastAt.Equal(rec.LastAt) || current.LastError != "" {
		t.Fatalf("delivery overwrote observation: %+v", current)
	}
}
