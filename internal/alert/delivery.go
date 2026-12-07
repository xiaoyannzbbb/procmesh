package alert

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/control"
	"github.com/xiaoyannzbbb/procmesh/internal/store"
)

const (
	defaultDeliveryTimeout = 5 * time.Second
	deliverySaveTimeout    = 2 * time.Second
	deliveryConcurrency    = 4
)

func (e *Engine) wakeChan() chan struct{} {
	e.wakeOnce.Do(func() { e.wake = make(chan struct{}, 1) })
	return e.wake
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// RunNotifications resumes persisted notifications independently of scans.
// There must be one runner per Engine; it stops before the Store is closed.
func (e *Engine) RunNotifications(ctx context.Context, onError func(error)) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if err := e.DeliverPending(ctx); err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-e.wakeChan():
		}
	}
}

// DeliverPending processes a bounded batch. Channel failures are persisted and
// retried later; only local storage failures are returned to the runner.
func (e *Engine) DeliverPending(ctx context.Context) error {
	e.deliveryMu.Lock()
	defer e.deliveryMu.Unlock()
	if e.Sender == nil {
		return nil
	}
	jobs, err := e.Store.ListAlertDeliveries(ctx, e.now(), 32)
	if err != nil {
		return err
	}
	work := make(chan store.AlertDelivery, len(jobs))
	for _, job := range jobs {
		work <- job
	}
	close(work)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for range min(deliveryConcurrency, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range work {
				if ctx.Err() != nil {
					return
				}
				var err error
				if e.CanSend != nil && !e.CanSend(job.Record) {
					err = e.Store.CancelAlertDelivery(ctx, job)
				} else {
					err = e.deliver(ctx, job)
				}
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (e *Engine) deliveryChannel(id string) (control.AlertChannel, bool) {
	for _, ch := range e.channels() {
		if ch.ChannelID == id && ch.Enabled && ch.Type != "WEB" {
			return ch, true
		}
	}
	return control.AlertChannel{}, false
}

func (e *Engine) deliver(ctx context.Context, job store.AlertDelivery) error {
	current, err := e.Store.AlertDeliveryCurrent(ctx, job)
	if err != nil || !current {
		return err
	}
	// Jobs may wait behind slow sends or an eligibility check. Read channel
	// credentials/enablement only when this notification is ready to send.
	ch, enabled := e.deliveryChannel(job.ChannelID)
	if !enabled {
		return e.Store.CancelAlertDelivery(ctx, job)
	}
	timeout := e.DeliveryTimeout
	if timeout <= 0 {
		timeout = defaultDeliveryTimeout
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	sendErr := SanitizeDeliveryError(ch, e.Sender.Send(sendCtx, ch, job.Record))
	cancel()
	now := e.now()
	message := ""
	if sendErr != nil {
		message = sendErr.Error()
	}
	// Send cancellation must not cancel saving its outcome, and saving itself
	// must not keep shutdown waiting indefinitely.
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), deliverySaveTimeout)
	_, err = e.Store.CompleteAlertDelivery(saveCtx, job, now, message, now.Add(deliveryBackoff(job.Attempts)))
	saveCancel()
	if ctx.Err() == nil {
		result := "ok"
		if sendErr != nil {
			result = "error"
			if e.OnSendError != nil {
				e.OnSendError(ch, sendErr)
			}
		}
		if e.Audit != nil {
			e.Audit("alert.send", result, ch.ChannelID)
		}
	}
	return err
}

func deliveryBackoff(attempts int) time.Duration {
	delay := 15 * time.Second
	for i := 0; i < attempts && delay < 10*time.Minute; i++ {
		delay *= 2
	}
	return min(delay, 10*time.Minute)
}
