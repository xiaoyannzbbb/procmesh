package agent

import (
	"context"
	"time"
)

// startGossipPublisher keeps metadata publication independent of process
// reconciliation and maintenance. Each publication completes before the next
// starts. The returned stop function waits for any in-flight publication so
// callers can shut down the mesh and store afterwards.
func startGossipPublisher(ctx context.Context, publish func()) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				publish()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
