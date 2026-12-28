package checks

import (
	"context"
	"fmt"
	"strings"
	"time"

	"sermo/internal/process"
)

// PrivateTmpFunc reports a service's systemd PrivateTmp mounts whose host
// directory was deleted.
type PrivateTmpFunc func() ([]process.LostPrivateTmp, error)

// PrivateTmpRestartHint is the only remedy: systemd builds a new namespace,
// and with it the private directories, when the unit starts again.
const PrivateTmpRestartHint = "systemd cannot run the unit's reload or stop commands until it restarts"

// privateTmpCheck reports the service's processes whose PrivateTmp directory
// was deleted on the host. Like stale_binary it reports state by default: OK
// means nothing was lost, so a rule fires on it with `failed:`.
type privateTmpCheck struct {
	base
	lost PrivateTmpFunc
}

func (c privateTmpCheck) Run(_ context.Context) Result {
	start := time.Now()
	lost, err := c.lost()
	if err != nil {
		// OK keeps the failed: of the generated rule quiet: a scan that read
		// nothing found no loss, and must not restart the service.
		res := c.unavailableResult("cannot inspect private /tmp: "+err.Error(), start)
		res.OK = true
		return res
	}
	message := "no private /tmp lost"
	data := map[string]any{DataKeyType: CheckTypePrivateTmp, DataKeyValue: float64(len(lost))}
	if len(lost) > 0 {
		pids := joinedPIDs(lost, func(l process.LostPrivateTmp) int { return l.PID })
		roots := sortedUnique(lost, func(l process.LostPrivateTmp) string { return l.Root })
		mountPoints := sortedUnique(lost, func(l process.LostPrivateTmp) string { return l.MountPoint })
		message = fmt.Sprintf("private %s of pid %s deleted on the host (%s); %s",
			strings.Join(mountPoints, ", "), pids, strings.Join(roots, ", "), PrivateTmpRestartHint)
		data[DataKeyPIDs] = pids
		data[DataKeyPath] = strings.Join(roots, ",")
	}
	res := c.result(len(lost) == 0, message, start)
	res.Data = data
	return res
}

// buildPrivateTmpCheck takes no entry fields: it inspects the service's own
// processes, like stale_binary.
func buildPrivateTmpCheck(b base, deps Deps) (Check, string) {
	if deps.PrivateTmp == nil {
		return nil, "private_tmp check needs process discovery, unavailable here"
	}
	return privateTmpCheck{base: b, lost: deps.PrivateTmp}, ""
}
