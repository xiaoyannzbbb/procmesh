package process_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiaoyannzbbb/procmesh/internal/process"
	"github.com/xiaoyannzbbb/procmesh/internal/shim"
)

func leaveStoppedSocket(t *testing.T, socket string) {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcile_StoppedInstanceDoesNotWaitForDeadSocket(t *testing.T) {
	for _, staleSocket := range []bool{false, true} {
		name := "missing_socket"
		if staleSocket {
			name = "refused_socket"
		}
		t.Run(name, func(t *testing.T) {
			m, st, layout := newTestManager(t)
			ctx := context.Background()
			if _, err := m.ApplySpec(ctx, process.ProcessSpec{
				ProcessID: "stopped", Name: "stopped", Command: "/bin/true", Instances: 1,
			}, 0, "create-stopped", "test", ""); err != nil {
				t.Fatal(err)
			}
			id := process.MakeInstanceID("stopped", 0)
			if staleSocket {
				leaveStoppedSocket(t, layout.ShimSocket(id))
			}
			// Include an unrelated running instance so a stalled stopped instance
			// cannot silently prevent the rest of the reconcile pass.
			live := startSleep(t, m, st, process.ProcessSpec{
				ProcessID: "live", Name: "live", Command: "/bin/sleep", Args: []string{"60"}, Instances: 1,
			})
			for range 2 {
				pass, cancel := context.WithTimeout(ctx, time.Second)
				err := m.Reconcile(pass)
				deadlineErr := pass.Err()
				cancel()
				if err != nil || deadlineErr != nil {
					t.Fatalf("stopped instance consumed the reconcile deadline: err=%v context=%v", err, deadlineErr)
				}
			}
			got, err := st.GetInstance(ctx, id)
			if err != nil || got.Desired != process.DesiredStopped || got.Observed != process.ObservedStopped || got.PID != 0 || got.ShimPID != 0 {
				t.Fatalf("stopped instance changed: %+v, err=%v", got, err)
			}
			gotLive, err := st.GetInstance(ctx, live.InstanceID)
			if err != nil || gotLive.PID != live.PID || gotLive.Observed != process.ObservedRunning {
				t.Fatalf("unrelated running instance changed: %+v, err=%v", gotLive, err)
			}
			if staleSocket {
				if _, err := os.Stat(layout.ShimSocket(id)); err != nil {
					t.Fatalf("reconcile must leave the stale socket in place: %v", err)
				}
			}
		})
	}
}

func TestReconcile_StoppedInstanceStillFindsLiveShim(t *testing.T) {
	m, st, layout := newTestManager(t)
	inst := startSleep(t, m, st, process.ProcessSpec{
		ProcessID: "live", Name: "live", Command: "/bin/sleep", Args: []string{"60"}, Instances: 1,
	})
	ctx := context.Background()
	inst.Desired = process.DesiredStopped
	inst.Observed = process.ObservedStopped
	inst.PID = 0
	inst.ShimPID = 0
	if err := st.PutInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	// The socket itself must be checked even when the durable PID fields and
	// runtime file do not reveal the still-running child.
	runtimeFile := filepath.Join(layout.RuntimeDir, strings.ReplaceAll(inst.InstanceID, ":", "_")+".json")
	if err := os.Remove(runtimeFile); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	c, status, err := shim.Reconnect(ctx, layout.ShimSocket(inst.InstanceID))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if status.GetAlive() {
		t.Fatal("a live child behind a STOPPED row must still be stopped")
	}
}

func TestReconcile_StoppedRowWithLivePIDAndDeadShimStaysUnknown(t *testing.T) {
	m, st, layout := newTestManager(t)
	ctx := context.Background()
	if _, err := m.ApplySpec(ctx, process.ProcessSpec{
		ProcessID: "orphan", Name: "orphan", Command: "/bin/true", Instances: 1,
	}, 0, "create-orphan", "test", ""); err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	id := process.MakeInstanceID("orphan", 0)
	inst, err := st.GetInstance(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	inst.PID = child.Process.Pid
	inst.BootID = mustBoot(t, st)
	if err := st.PutInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	leaveStoppedSocket(t, layout.ShimSocket(id))
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetInstance(ctx, id)
	if err != nil || got.Observed != process.ObservedUnknown || got.PID != child.Process.Pid {
		t.Fatalf("live orphan must remain UNKNOWN: %+v, err=%v", got, err)
	}
	if !pidAlive(child.Process.Pid) {
		t.Fatal("reconcile killed the orphan child")
	}
}

func TestReconcile_StoppedInstanceChecksRuntimeEvidence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		boot       string
		invalid    bool
		wantVerify bool
	}{
		{name: "current_boot_child", wantVerify: true},
		{name: "unknown_boot_child", boot: "unknown", wantVerify: true},
		{name: "old_boot_reused_pid", boot: "old-boot"},
		{name: "unreadable_runtime", invalid: true, wantVerify: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, layout := newTestManager(t)
			ctx := context.Background()
			if _, err := m.ApplySpec(ctx, process.ProcessSpec{
				ProcessID: "stopped", Name: "stopped", Command: "/bin/true", Instances: 1,
			}, 0, "create", "test", ""); err != nil {
				t.Fatal(err)
			}
			boot := tc.boot
			if boot == "" {
				boot = mustBoot(t, st)
			} else if boot == "unknown" {
				boot = ""
			}
			data, err := json.Marshal(map[string]any{"pid": os.Getpid(), "boot_id": boot})
			if err != nil {
				t.Fatal(err)
			}
			if tc.invalid {
				data = []byte("invalid runtime")
			}
			id := process.MakeInstanceID("stopped", 0)
			runtimeFile := filepath.Join(layout.RuntimeDir, strings.ReplaceAll(id, ":", "_")+".json")
			if err := os.WriteFile(runtimeFile, data, 0o600); err != nil {
				t.Fatal(err)
			}
			// The row has no boot ID, so existing recovery does not act on this
			// synthetic PID. We only assert that ambiguous evidence is checked.
			if err := m.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			verified := !process.LastShimCheckForTest(m, id).IsZero()
			if verified != tc.wantVerify {
				t.Fatalf("normal recovery used=%v, want %v", verified, tc.wantVerify)
			}
			// The synthetic runtime points to this test process; remove it before
			// the existing test cleanup enumerates runtime PIDs.
			if err := os.Remove(runtimeFile); err != nil {
				t.Fatal(err)
			}
		})
	}
}
