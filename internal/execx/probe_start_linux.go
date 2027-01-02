package execx

import (
	"fmt"
	"os/exec"
	"runtime"

	"golang.org/x/sys/unix"
)

// startProbe starts cmd with SIGHUP blocked. A probe carries the name of the
// program it asks about, so a reload sent to the daemon by name reaches it too:
// the udev rule of irqbalance runs `killall -HUP irqbalance` on every device
// event, and a device that keeps reconnecting would end every probe.
//
// Only probes start this way. The mask survives exec, so a daemon started like
// this would never see its own reload signal.
//
// The child inherits the mask of the thread that forks it, which is why the
// goroutine holds its thread until the mask is restored.
func startProbe(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var hangup, previous unix.Sigset_t
	hangup.Val[0] = 1 << (uint(unix.SIGHUP) - 1)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &hangup, &previous); err != nil {
		return fmt.Errorf("block SIGHUP: %w", err)
	}
	// It cannot fail: previous is the mask the kernel just returned.
	defer func() { _ = unix.PthreadSigmask(unix.SIG_SETMASK, &previous, nil) }()
	//nolint:wrapcheck // runPrepared names the command in the error it returns.
	return cmd.Start()
}
