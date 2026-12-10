package process

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"
)

func TestPIDFDSignalChecksIdentity(t *testing.T) {
	target := Process{PID: 100, StartTicks: 42, UID: 110, Exe: testExe, ExeOK: true, Cgroup: "0::/service"}
	valid := Identity{PID: 100, StartTicks: 42, StartTicksOK: true, UID: 110, Exe: testExe, ExeOK: true, Cgroup: "0::/service"}
	tests := []struct {
		name        string
		change      func(*Identity)
		unavailable bool
		openErr     error
		sendErr     error
		cancel      bool
		wantSend    bool
		wantErr     bool
	}{
		{name: "matching generation", wantSend: true},
		{name: "changed cgroup", change: func(id *Identity) { id.Cgroup = "0::/other" }, wantErr: true},
		{name: "recycled pid", change: func(id *Identity) { id.StartTicks++ }, wantErr: true},
		{name: "changed exe", change: func(id *Identity) { id.Exe = "/other" }, wantErr: true},
		{name: "changed user", change: func(id *Identity) { id.UID++ }, wantErr: true},
		{name: "unresolved exe", change: func(id *Identity) { id.ExeOK = false }, wantErr: true},
		{name: "unknown generation", change: func(id *Identity) { id.StartTicksOK = false }, wantErr: true},
		{name: "unreadable identity", unavailable: true, wantErr: true},
		{name: "unsupported pidfd", openErr: syscall.ENOSYS, wantErr: true},
		{name: "exited after verification", sendErr: syscall.ESRCH, wantSend: true, wantErr: true},
		{name: "cancel during verification", cancel: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opened, closed := false, false
			var sent []syscall.Signal
			sender := pidfdSignaler{
				open: func(pid, flags int) (int, error) {
					if pid != target.PID || flags != 0 {
						t.Fatalf("open(%d, %d)", pid, flags)
					}
					opened = tc.openErr == nil
					return 7, tc.openErr
				},
				identity: func(int) (Identity, bool) {
					if !opened {
						t.Fatal("identity read before binding pidfd")
					}
					id := valid
					if tc.change != nil {
						tc.change(&id)
					}
					if tc.cancel {
						cancel()
					}
					return id, !tc.unavailable
				},
				close: func(fd int) error {
					if fd != 7 {
						t.Fatalf("close(%d)", fd)
					}
					closed = true
					return nil
				},
				send: func(fd int, sig syscall.Signal) error {
					// TestPIDFDSignalResumesAfterTerm covers the SIGCONT that
					// follows a delivered SIGTERM.
					if sig == syscall.SIGCONT {
						return nil
					}
					if fd != 7 || sig != syscall.SIGTERM {
						t.Fatalf("send(%d, %v)", fd, sig)
					}
					sent = append(sent, sig)
					return tc.sendErr
				},
			}
			err := sender.signal(ctx, target, syscall.SIGTERM)
			if (err != nil) != tc.wantErr || (len(sent) == 1) != tc.wantSend || closed != opened {
				t.Fatalf("err=%v sent=%v closed=%v opened=%v", err, sent, closed, opened)
			}
			for _, want := range []error{tc.openErr, tc.sendErr} {
				if want != nil && !errors.Is(err, want) {
					t.Fatalf("error %v does not preserve %v", err, want)
				}
			}
		})
	}
}

// A stopped process keeps SIGTERM pending until it runs again, so SIGTERM is
// followed by SIGCONT on the same pidfd; no other signal is.
func TestPIDFDSignalResumesAfterTerm(t *testing.T) {
	target := Process{PID: 100, StartTicks: 42, UID: 110, Exe: testExe, ExeOK: true}
	id := Identity{PID: 100, StartTicks: 42, StartTicksOK: true, UID: 110, Exe: testExe, ExeOK: true}
	tests := []struct {
		name    string
		sig     syscall.Signal
		termErr error
		contErr error
		want    []syscall.Signal
		wantErr bool
	}{
		{name: "term then cont", sig: syscall.SIGTERM, want: []syscall.Signal{syscall.SIGTERM, syscall.SIGCONT}},
		{name: "exited before cont", sig: syscall.SIGTERM, contErr: syscall.ESRCH, want: []syscall.Signal{syscall.SIGTERM, syscall.SIGCONT}},
		{name: "failed term sends no cont", sig: syscall.SIGTERM, termErr: syscall.EPERM, want: []syscall.Signal{syscall.SIGTERM}, wantErr: true},
		{name: "kill alone", sig: syscall.SIGKILL, want: []syscall.Signal{syscall.SIGKILL}},
		{name: "hup alone", sig: syscall.SIGHUP, want: []syscall.Signal{syscall.SIGHUP}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sent []syscall.Signal
			sender := pidfdSignaler{
				open:     func(int, int) (int, error) { return 7, nil },
				close:    func(int) error { return nil },
				identity: func(int) (Identity, bool) { return id, true },
				send: func(fd int, sig syscall.Signal) error {
					if fd != 7 {
						t.Fatalf("send(%d, %v) on another pidfd", fd, sig)
					}
					sent = append(sent, sig)
					if sig == syscall.SIGCONT {
						return tc.contErr
					}
					return tc.termErr
				},
			}
			err := sender.signal(context.Background(), target, tc.sig)
			if (err != nil) != tc.wantErr || !slices.Equal(sent, tc.want) {
				t.Fatalf("err=%v sent=%v, want err=%v sent=%v", err, sent, tc.wantErr, tc.want)
			}
		})
	}
}

func TestPIDFDSignalRefusesIncompleteTarget(t *testing.T) {
	sender := pidfdSignaler{open: func(int, int) (int, error) {
		t.Fatal("opened pidfd for incomplete identity")
		return 0, nil
	}}
	if err := sender.signal(context.Background(), Process{PID: 100}, syscall.SIGTERM); err == nil {
		t.Fatal("accepted unknown generation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sender.signal(ctx, Process{PID: 100}, syscall.SIGTERM); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled signal: %v", err)
	}
}
