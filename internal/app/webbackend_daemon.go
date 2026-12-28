package app

import (
	"cmp"
	"context"
	"time"

	"sermo/internal/config"
	"sermo/internal/servicemgr"
	"sermo/internal/units"
	"sermo/internal/utmp"
	"sermo/internal/web"
)

// DaemonInfo returns the daemon's effective configuration and host identity.
func (b *WebBackend) DaemonInfo(_ context.Context) web.DaemonInfo {
	info := web.DaemonInfo{ActiveUsers: loggedInUsers(utmp.DistinctUserCount())}
	if sample, err := b.sshSessions(b.allSSHSessionFilters()); err == nil && len(sample.Issues) == 0 {
		info.Sessions = &web.SessionSummary{Console: sample.Console, SSH: len(sample.SSH)}
	}

	// Short host identity — same source as ${hostname} and the login page.
	info.Hostname = config.ShortHostname()
	info.OS = osPrettyName()
	info.HostType = b.hostType
	if up, ok := hostUptime(); ok {
		info.HostUptimeSeconds = int64(up.Seconds())
		info.HostUptime = units.HumanizeDuration(up.Round(time.Second))
	}

	if b.cfg != nil {
		g := b.cfg.Global
		info.ConfigPath = g.Path
		info.RuntimeDir = g.RuntimeDir()
		info.StateDir = g.StateDir()

		// Engine block (effective values with documented fallbacks)
		info.Interval = units.HumanizeDuration(config.EngineInterval(b.cfg))
		info.MaxParallelChecks = EngineMaxParallelChecks(b.cfg)
		info.DefaultTimeout = units.HumanizeDuration(EngineCheckTimeout(b.cfg))
		info.OperationTimeout = units.HumanizeDuration(EngineOperationTimeout(b.cfg))
		info.StartupDelay = units.HumanizeDuration(config.EngineDuration(b.cfg, config.EngineKeyStartupDelay, 0))

		info.Backend = cmp.Or(config.EngineString(b.cfg, config.EngineKeyBackend), string(servicemgr.BackendAuto))
	}

	return info
}

// loggedInUsers leaves the count out when utmp could not be read: a 0 would say
// that nobody is logged in.
func loggedInUsers(count int, err error) *int {
	if err != nil {
		return nil
	}
	return &count
}

// DaemonMetrics returns current and historical resource usage for the running
// sermod process.
func (b *WebBackend) DaemonMetrics(_ context.Context, since time.Duration) web.DaemonMetrics {
	if b.daemonMetrics == nil {
		return web.DaemonMetrics{Since: since.String()}
	}
	return b.daemonMetrics.Series(since)
}
