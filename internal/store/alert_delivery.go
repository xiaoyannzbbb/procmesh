package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AlertDelivery contains a snapshot of a notification, never channel credentials.
// Generation fences in-flight results after a state change or cancellation.
type AlertDelivery struct {
	Fingerprint string
	ChannelID   string
	Generation  string
	Record      AlertRecord
	Attempts    int
}

// UpsertAlertAndQueue atomically updates the Inbox and queues notifications.
// Repeated observations preserve pending retries and each channel's dedup window.
func (s *Store) UpsertAlertAndQueue(ctx context.Context, rec AlertRecord, channels []string, notify bool, dedup time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin alert observation: %w", err)
	}
	defer tx.Rollback()
	if err := upsertAlert(ctx, tx, rec, true); err != nil {
		return err
	}
	// Remove disabled channels and cancel stale FIRING work on silent recovery.
	query := `DELETE FROM alert_deliveries WHERE fingerprint = ?`
	args := []any{rec.Fingerprint}
	if notify && len(channels) > 0 {
		query += ` AND channel_id NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(channels)), ",") + `)`
		for _, id := range channels {
			args = append(args, id)
		}
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("cancel alert deliveries: %w", err)
	}
	if notify {
		// Delivery state belongs to the outbox, not the serialized observation.
		snapshot := rec
		snapshot.NotifiedAt = time.Time{}
		snapshot.LastError = ""
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return fmt.Errorf("encode alert delivery: %w", err)
		}
		for _, id := range channels {
			_, err := tx.ExecContext(ctx, `INSERT INTO alert_deliveries
				(fingerprint, channel_id, generation, state, record_json, due_unix_ms)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(fingerprint, channel_id) DO UPDATE SET
				generation=excluded.generation, state=excluded.state, record_json=excluded.record_json,
				due_unix_ms=excluded.due_unix_ms, attempts=0, delivered_unix_ms=0, last_error=''
				WHERE alert_deliveries.state != excluded.state OR
				(excluded.state != 'RESOLVED' AND alert_deliveries.delivered_unix_ms > 0 AND alert_deliveries.delivered_unix_ms + ? <= excluded.due_unix_ms)`,
				rec.Fingerprint, id, rand.Text(), rec.State, string(raw), rec.LastAt.UnixMilli(), dedup.Milliseconds())
			if err != nil {
				return fmt.Errorf("queue alert delivery: %w", err)
			}
			// Refresh a retry's display data without changing its generation,
			// attempts or deadline. Repeated scans must not starve retries.
			if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET record_json=?
				WHERE fingerprint=? AND channel_id=? AND state=? AND delivered_unix_ms=0`,
				string(raw), rec.Fingerprint, id, rec.State); err != nil {
				return fmt.Errorf("refresh alert delivery: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit alert observation: %w", err)
	}
	return nil
}

func (s *Store) ListAlertDeliveries(ctx context.Context, now time.Time, limit int) ([]AlertDelivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 32
	}
	rows, err := s.db.QueryContext(ctx, `SELECT fingerprint, channel_id, generation, record_json, attempts
		FROM alert_deliveries WHERE delivered_unix_ms=0 AND due_unix_ms<=?
		ORDER BY due_unix_ms, fingerprint, channel_id LIMIT ?`, now.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("list alert deliveries: %w", err)
	}
	defer rows.Close()
	var out []AlertDelivery
	for rows.Next() {
		var job AlertDelivery
		var raw string
		if err := rows.Scan(&job.Fingerprint, &job.ChannelID, &job.Generation, &raw, &job.Attempts); err != nil {
			return nil, fmt.Errorf("scan alert delivery: %w", err)
		}
		if err := json.Unmarshal([]byte(raw), &job.Record); err != nil {
			return nil, fmt.Errorf("decode alert delivery: %w", err)
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// CompleteAlertDelivery only changes delivery fields, never observation state,
// payload, or LastAt. A stale result returns false without changing anything.
func (s *Store) CompleteAlertDelivery(ctx context.Context, job AlertDelivery, now time.Time, sendError string, retryAt time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin alert delivery result: %w", err)
	}
	defer tx.Rollback()
	delivered := int64(0)
	if sendError == "" {
		delivered = now.UnixMilli()
	}
	result, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET attempts=attempts+1, due_unix_ms=?, delivered_unix_ms=?, last_error=?
		WHERE fingerprint=? AND channel_id=? AND generation=? AND delivered_unix_ms=0`, retryAt.UnixMilli(), delivered, sendError, job.Fingerprint, job.ChannelID, job.Generation)
	if err != nil {
		return false, fmt.Errorf("save alert delivery result: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count alert delivery result: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE alerts SET
		notified_at=CASE WHEN ? THEN ? ELSE notified_at END,
		last_error=COALESCE((SELECT last_error FROM alert_deliveries WHERE fingerprint=? AND delivered_unix_ms=0 AND last_error!='' ORDER BY channel_id LIMIT 1),'')
		WHERE fingerprint=? AND state=?`, sendError == "", formatTime(now), job.Fingerprint, job.Fingerprint, job.Record.State)
	if err != nil {
		return false, fmt.Errorf("save alert delivery summary: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit alert delivery result: %w", err)
	}
	return true, nil
}

func (s *Store) CancelAlertDelivery(ctx context.Context, job AlertDelivery) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM alert_deliveries WHERE fingerprint=? AND channel_id=? AND generation=?`, job.Fingerprint, job.ChannelID, job.Generation)
	if err != nil {
		return fmt.Errorf("cancel alert delivery: %w", err)
	}
	return nil
}

func (s *Store) AlertDeliveryCurrent(ctx context.Context, job AlertDelivery) (bool, error) {
	var current bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM alert_deliveries WHERE fingerprint=? AND channel_id=? AND generation=? AND delivered_unix_ms=0)`, job.Fingerprint, job.ChannelID, job.Generation).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check alert delivery: %w", err)
	}
	return current, nil
}
