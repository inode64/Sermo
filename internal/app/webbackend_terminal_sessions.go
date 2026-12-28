package app

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx"
	"sermo/internal/metrics"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/utmp"
	"sermo/internal/web"
)

type terminalSessionSource struct {
	check       string
	multiplexer string
	user        string
	binary      string
	socket      string
}

func (s terminalSessionSource) config() checks.TerminalSessionConfig {
	return checks.TerminalSessionConfig{Multiplexer: s.multiplexer, Binary: s.binary, User: s.user, Socket: s.socket}
}

const sessionMetricKeySeparator = "\x00"

func sessionMetricKey(parts ...string) string {
	return strings.Join(parts, sessionMetricKeySeparator)
}

func terminalSessionMetricKey(session web.TerminalSession) string {
	return sessionMetricKey(session.Multiplexer, session.Service, session.Check, session.Identity)
}

func terminalSessionSourceKey(service, check string) string {
	return sessionMetricKey("terminal-source", service, check)
}

func (b *WebBackend) terminalSourceClosedSince(service, check string, sampleAt time.Time) bool {
	if b == nil || b.inFlight == nil {
		return false
	}
	b.inFlight.mu.Lock()
	defer b.inFlight.mu.Unlock()
	closedAt, ok := b.inFlight.closedTerminalSources[terminalSessionSourceKey(service, check)]
	if !ok {
		return false
	}
	if sampleAt.After(closedAt) {
		delete(b.inFlight.closedTerminalSources, terminalSessionSourceKey(service, check))
		return false
	}
	return true
}

func (b *WebBackend) rememberClosedTerminalSource(service, check string) {
	if b == nil {
		return
	}
	b.inFlight.mu.Lock()
	defer b.inFlight.mu.Unlock()
	b.inFlight.closedTerminalSources[terminalSessionSourceKey(service, check)] = b.webNow()
}

func terminalSessionSources(tree map[string]any) []terminalSessionSource {
	entries, _ := tree[config.SectionChecks].(map[string]any)
	result := make([]terminalSessionSource, 0)
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry, _ := entries[name].(map[string]any)
		if cfgval.Disabled(entry) || cfgval.String(entry[checks.CheckKeyType]) != checks.CheckTypeTerminalSessions {
			continue
		}
		result = append(result, terminalSessionSource{
			check:       name,
			multiplexer: cfgval.String(entry[checks.CheckKeyMultiplexer]),
			user:        cfgval.String(entry[checks.CheckKeyUser]),
			binary:      cfgval.String(entry[checks.CheckKeyBinary]),
			socket:      cfgval.String(entry[checks.CheckKeySocket]),
		})
	}
	return result
}

// Sessions returns the dashboard-wide interactive-session inventory. SSH is
// sampled through the short-lived shared cache; tmux, screen and SMB are decoded
// only from daemon-published check snapshots, never by running their clients in
// an HTTP request.
func (b *WebBackend) Sessions(_ context.Context) web.SessionInventory {
	result := web.SessionInventory{}
	seenSSH := make(map[sshSessionIdentity]struct{})
	for _, service := range b.order {
		entry := b.entries[service]
		if entry == nil {
			continue
		}
		b.appendSSHSessions(&result, seenSSH, service, entry)
		b.appendTerminalSessions(&result, service, entry)
		b.appendSMBSessions(&result, service, entry)
	}
	b.appendDBQueries(&result)
	b.appendHostSMBSessions(&result)
	b.attachSessionMetrics(&result)
	slices.SortFunc(result.SSH, compareWebSSHSessions)
	slices.SortFunc(result.Terminal, compareWebTerminalSessions)
	return result
}

type sessionProcessSnapshot struct {
	byPID    map[int]process.Identity
	children map[int][]int
}

func newSessionProcessSnapshot(reader process.Reader) sessionProcessSnapshot {
	result := sessionProcessSnapshot{byPID: map[int]process.Identity{}, children: map[int][]int{}}
	if reader == nil {
		return result
	}
	snapshot, err := process.Snapshot(reader)
	if err != nil {
		return result
	}
	result.byPID = snapshot
	for pid, identity := range snapshot {
		result.children[identity.PPID] = append(result.children[identity.PPID], pid)
	}
	return result
}

func (s sessionProcessSnapshot) treePIDs(roots []int) []int {
	seen := make(map[int]bool)
	queue := slices.Clone(roots)
	result := make([]int, 0, len(roots))
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if pid <= 0 || seen[pid] {
			continue
		}
		if _, ok := s.byPID[pid]; !ok {
			continue
		}
		seen[pid] = true
		result = append(result, pid)
		queue = append(queue, s.children[pid]...)
	}
	slices.Sort(result)
	return result
}

func (b *WebBackend) attachSessionMetrics(inventory *web.SessionInventory) {
	if b == nil || inventory == nil {
		return
	}
	b.sessionMetricsMu.Lock()
	defer b.sessionMetricsMu.Unlock()
	count := len(inventory.SSH) + len(inventory.Terminal) + len(inventory.SMB)
	var snapshot sessionProcessSnapshot
	if count > 0 {
		snapshot = newSessionProcessSnapshot(b.terminalProcessReader)
	}
	active := make(map[string]struct{}, count)
	sample := func(key string, pids []int, usage *web.SessionUsage) {
		active[key] = struct{}{}
		if b.sessionMetricCollector != nil && len(pids) > 0 {
			*usage = sessionUsage(b.sessionMetricCollector.SampleService(key, pids))
		}
	}
	accessedAt := cachedTerminalAccess(b.terminalAccessedAt)
	for i := range inventory.SSH {
		session := &inventory.SSH[i]
		key := sshSessionMetricKey(*session)
		sample(key, snapshot.treePIDs([]int{session.PID}), &session.SessionUsage)
	}
	for i := range inventory.Terminal {
		session := &inventory.Terminal[i]
		key := terminalSessionMetricKey(*session)
		pids := snapshot.treePIDs(session.PIDs)
		sample(key, pids, &session.SessionUsage)
		attachTerminalSessionIdle(snapshot, session, pids, b.webNow(), accessedAt)
	}
	for i := range inventory.SMB {
		session := &inventory.SMB[i]
		id, ok := snapshot.byPID[session.PID]
		if !ok || session.StartTicks == 0 || !id.StartTicksOK || id.StartTicks != session.StartTicks {
			continue
		}
		key := sessionMetricKey(web.SessionKindSMB, session.Service, session.Check, session.Identity)
		sample(key, []int{session.PID}, &session.SessionUsage)
	}
	if b.sessionMetricCollector != nil {
		for key := range b.sessionMetricKeys {
			if _, ok := active[key]; !ok {
				b.sessionMetricCollector.ForgetService(key)
			}
		}
	}
	b.sessionMetricKeys = active
}

// Cache terminal lookups within one inventory, including unavailable devices.
func cachedTerminalAccess(read func(uint64) (time.Time, bool)) func(uint64) (time.Time, bool) {
	if read == nil {
		read = func(device uint64) (time.Time, bool) {
			return utmp.TerminalAccessedAt(utmp.DevRoot, device)
		}
	}
	type access struct {
		at time.Time
		ok bool
	}
	cache := make(map[uint64]access)
	return func(device uint64) (time.Time, bool) {
		if result, found := cache[device]; found {
			return result.at, result.ok
		}
		at, ok := read(device)
		cache[device] = access{at: at, ok: ok}
		return at, ok
	}
}

func sessionUsage(sample metrics.Snapshot) web.SessionUsage {
	result := web.SessionUsage{}
	mem := sample[metrics.MetricMemory]
	result.MemoryReady = mem.Ready
	if mem.Ready {
		result.RSS = int64(mem.Absolute)
	}
	cpu := sample[metrics.MetricCPU]
	result.CPUReady, result.CPU = cpu.Ready, cpu.Percent
	read, write := sample[metrics.MetricIORead], sample[metrics.MetricIOWrite]
	result.IOReady = read.Ready && write.Ready
	if result.IOReady {
		result.IORead, result.IOWrite = read.Absolute, write.Absolute
	}
	return result
}

func attachTerminalSessionIdle(snapshot sessionProcessSnapshot, session *web.TerminalSession, pids []int, now time.Time, accessedAt func(uint64) (time.Time, bool)) {
	if session.ActivityUnix > 0 {
		session.IdleSeconds = max(now.Unix()-session.ActivityUnix, 0)
		session.HasIdle = true
		return
	}
	var latest time.Time
	for _, pid := range pids {
		identity := snapshot.byPID[pid]
		if !identity.TTYOK || identity.TTY == 0 {
			continue
		}
		if at, ok := accessedAt(identity.TTY); ok && at.After(latest) {
			latest = at
		}
	}
	if !latest.IsZero() {
		session.IdleSeconds = max(int64(now.Sub(latest).Seconds()), 0)
		session.HasIdle = true
	}
}

func (b *WebBackend) appendTerminalSessions(result *web.SessionInventory, service string, entry *webEntry) {
	if len(entry.terminalSessions) == 0 {
		return
	}
	snapshots := b.snapshots.Get(service)
	for _, configured := range entry.terminalSessions {
		source := web.SessionSource{
			Kind: configured.multiplexer, Service: service, Check: configured.check,
			User: configured.user, State: web.SessionSourceCollecting,
		}
		if entry.disabled {
			source.State = web.SessionSourceUnavailable
			source.Message = "service disabled"
			result.Sources = append(result.Sources, source)
			continue
		}
		snapshot, ok := snapshots[configured.check]
		// Keep a source closed until a newer daemon sample arrives, even when the
		// old snapshot has aged out and would otherwise render as collecting.
		if b.terminalSourceClosedSince(service, configured.check, snapshot.At) {
			continue
		}
		if !ok || !serviceCheckSnapshotCurrentAt(entry, configured.check, snapshot, b.webNow()) {
			result.Sources = append(result.Sources, source)
			continue
		}
		if sampleError := cfgval.String(snapshot.Data[checks.DataKeySampleError]); sampleError != "" || snapshot.Unavailable || snapshot.Skipped {
			source.State = web.SessionSourceUnavailable
			source.Message = cmp.Or(sampleError, snapshot.Message)
			result.Sources = append(result.Sources, source)
			continue
		}
		if present, reported := snapshot.Data[checks.DataKeyPresent]; reported && !cfgval.Bool(present) {
			continue
		}
		source.State = web.SessionSourceAvailable
		sessions := checks.TerminalSessionsFromData(snapshot.Data)
		source.CanCloseEmpty = configured.multiplexer == checks.TerminalMultiplexerTmux && configured.socket != "" && len(sessions) == 0
		result.Sources = append(result.Sources, source)
		for _, session := range sessions {
			result.Terminal = append(result.Terminal, web.TerminalSession{
				Service: service, Check: configured.check, Multiplexer: session.Multiplexer,
				Name: session.Name, User: session.User, State: session.State, Windows: session.Windows,
				Identity: session.Identity, CanClose: session.Identity != "", PIDs: slices.Clone(session.PIDs),
				ActivityUnix: session.ActivityUnix, TTY: session.TTY,
			})
		}
	}
}

func terminalSessionSourcesByCheck(sources []terminalSessionSource) map[string]terminalSessionSource {
	byCheck := make(map[string]terminalSessionSource, len(sources))
	for _, source := range sources {
		byCheck[source.check] = source
	}
	return byCheck
}

func freshTerminalSessionCloser(runner execx.Runner, sources []terminalSessionSource) func(context.Context, operation.TerminalSessionTarget) error {
	byCheck := terminalSessionSourcesByCheck(sources)
	return func(ctx context.Context, target operation.TerminalSessionTarget) error {
		cfg, session, err := resolveTerminalSessionTarget(byCheck, target)
		if err != nil {
			return err
		}
		return checks.CloseTerminalSession(ctx, runner, cfg, session)
	}
}

func freshTerminalSessionVerifier(sampler checks.TerminalResidualSamplerFunc, sources []terminalSessionSource) func(context.Context, operation.TerminalSessionTarget) (process.Process, error) {
	byCheck := terminalSessionSourcesByCheck(sources)
	return func(ctx context.Context, target operation.TerminalSessionTarget) (process.Process, error) {
		cfg, session, err := resolveTerminalSessionTarget(byCheck, target)
		if err != nil {
			return process.Process{}, err
		}
		cfg.ResidualProcesses = sampler
		return checks.VerifyResidualTerminalSession(ctx, cfg, session)
	}
}

func resolveTerminalSessionTarget(byCheck map[string]terminalSessionSource, target operation.TerminalSessionTarget) (checks.TerminalSessionConfig, checks.TerminalSession, error) {
	source, ok := byCheck[target.Check]
	if !ok || source.multiplexer != target.Multiplexer || source.user != target.User {
		return checks.TerminalSessionConfig{}, checks.TerminalSession{}, errors.New("terminal session source changed; refresh and try again")
	}
	return source.config(), checks.TerminalSession{
		Multiplexer: target.Multiplexer, Name: target.Name, User: target.User, Identity: target.Identity,
	}, nil
}

func freshEmptyTerminalSessionCloser(runner execx.Runner, sources []terminalSessionSource) func(context.Context, operation.TerminalSessionSourceTarget) error {
	byCheck := terminalSessionSourcesByCheck(sources)
	return func(ctx context.Context, target operation.TerminalSessionSourceTarget) error {
		source, ok := byCheck[target.Check]
		if !ok {
			return errors.New("terminal session source changed; refresh and try again")
		}
		return checks.CloseEmptyTmuxServer(ctx, runner, source.config())
	}
}

// CloseTerminalSession closes one freshly revalidated tmux or screen session
// through the service operation engine using its client or residual process evidence.
func (b *WebBackend) CloseTerminalSession(ctx context.Context, name string, session web.TerminalSession) web.ActionResult {
	e, message := b.operationEntry(name)
	if e == nil {
		return b.operateError(name, "close terminal session", message)
	}
	r := e.engine.CloseTerminalSession(ctx, operation.TerminalSessionTarget{
		Check: session.Check, Multiplexer: session.Multiplexer, Name: session.Name, User: session.User, Identity: session.Identity,
	})
	return webActionResultFrom(r)
}

// CloseEmptyTerminalSession closes one configured empty tmux server through
// the service operation engine. It never accepts a socket path from the caller.
func (b *WebBackend) CloseEmptyTerminalSession(ctx context.Context, name, check string) web.ActionResult {
	e, message := b.operationEntry(name)
	if e == nil {
		return b.operateError(name, "close empty terminal session", message)
	}
	r := e.engine.CloseEmptyTerminalSession(ctx, operation.TerminalSessionSourceTarget{Check: check})
	if r.OK() {
		b.rememberClosedTerminalSource(name, check)
	}
	return webActionResultFrom(r)
}

func compareWebSSHSessions(a, b web.SSHSession) int {
	if byService := strings.Compare(a.Service, b.Service); byService != 0 {
		return byService
	}
	if byUser := strings.Compare(a.User, b.User); byUser != 0 {
		return byUser
	}
	if byTerminal := strings.Compare(a.Terminal, b.Terminal); byTerminal != 0 {
		return byTerminal
	}
	return a.PID - b.PID
}

func compareWebTerminalSessions(a, b web.TerminalSession) int {
	if byMultiplexer := strings.Compare(a.Multiplexer, b.Multiplexer); byMultiplexer != 0 {
		return byMultiplexer
	}
	if byService := strings.Compare(a.Service, b.Service); byService != 0 {
		return byService
	}
	if byUser := strings.Compare(a.User, b.User); byUser != 0 {
		return byUser
	}
	return strings.Compare(a.Name, b.Name)
}
