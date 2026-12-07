package alert

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/control"
)

// A server that accepts TCP but stalls during either greeting or MAIL must not
// hold the delivery worker beyond its context budget.
func TestChannelSMTPContextBoundsGreetingAndCommands(t *testing.T) {
	for _, phase := range []string{"greeting", "mail"} {
		for _, cancellation := range []string{"deadline", "cancel"} {
			t.Run(phase+"/"+cancellation, func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				stalled := make(chan net.Conn, 1)
				serverDone := make(chan struct{})
				go func() {
					defer close(serverDone)
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
					if phase == "mail" {
						_, _ = conn.Write([]byte("220 mail.example ESMTP\r\n"))
						reader := bufio.NewReader(conn)
						for {
							line, err := reader.ReadString('\n')
							if err != nil {
								return
							}
							if strings.HasPrefix(line, "MAIL FROM:") {
								break
							}
							_, _ = conn.Write([]byte("250 mail.example\r\n"))
						}
					}
					stalled <- conn
					var b [1]byte
					_, _ = conn.Read(b[:])
				}()
				cfg := EmailConfig{SMTPHost: "127.0.0.1", SMTPPort: listener.Addr().(*net.TCPAddr).Port, From: "a@example", To: []string{"b@example"}}
				config, _ := json.Marshal(cfg)
				ctx, cancel := context.WithCancel(context.Background())
				if cancellation == "deadline" {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
				}
				defer cancel()
				done := make(chan error, 1)
				go func() {
					done <- (&ChannelSender{Attempts: 1}).Send(ctx, control.AlertChannel{Type: "EMAIL", Enabled: true, ConfigJSON: string(config)}, sampleAlert())
				}()
				var conn net.Conn
				select {
				case conn = <-stalled:
				case <-time.After(time.Second):
					t.Fatal("SMTP fixture did not reach stalled phase")
				}
				if cancellation == "cancel" {
					cancel()
				}
				select {
				case err := <-done:
					want := context.Canceled
					if cancellation == "deadline" {
						want = context.DeadlineExceeded
					}
					if !errors.Is(err, want) {
						t.Errorf("SMTP cancellation classification: got %v want %v", err, want)
					}
				case <-time.After(500 * time.Millisecond):
					t.Error("SMTP delivery exceeded its context budget")
					_ = conn.Close()
					<-done
				}
				select {
				case <-serverDone:
				case <-time.After(500 * time.Millisecond):
					t.Error("SMTP connection remained open after delivery cancellation")
					_ = conn.Close()
				}
			})
		}
	}
}

func TestChannelRetryStopsBeforeBackoffWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts, slept int
	sender := &ChannelSender{Sleep: func(time.Duration) { slept++ }}
	err := sender.withRetry(ctx, func() error {
		attempts++
		cancel()
		return errors.New("transport failed")
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 || slept != 0 {
		t.Fatalf("canceled delivery retried/backed off: err=%v attempts=%d sleeps=%d", err, attempts, slept)
	}
}
