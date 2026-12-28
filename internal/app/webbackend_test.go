package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/appinspect"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/emission"
	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/metrics"
	"sermo/internal/notify"
	"sermo/internal/operation"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
	"sermo/internal/severity"
	"sermo/internal/state"
	"sermo/internal/volume"
	web "sermo/internal/web"
)

type fakeSLAReader struct {
	service map[string][]state.SLAValue
	// series is keyed by service for the service-level series and by
	// service\x00check for one check's, the same convention check uses.
	series map[string][]state.SLAPoint
}

func TestNewWebBackendInitializesSharedTerminalReaderAtStartup(t *testing.T) {
	collector := metrics.New(fakeSwapReader{total: 2048, used: 512})
	b, warnings := NewWebBackend(t.Context(), &config.Config{}, Deps{Collector: collector, SystemFreshness: time.Second})
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	if b.terminalProcessReader == nil || b.sshSessionSampler == nil || b.sessionMetricCollector == nil {
		t.Fatalf("terminal startup deps = reader:%v ssh:%v metrics:%v", b.terminalProcessReader, b.sshSessionSampler, b.sessionMetricCollector)
	}
}

func mustWebIdentityFilter(t *testing.T, exe, user string) process.IdentityFilter {
	t.Helper()
	filter, err := process.NewIdentityFilter(exe, user, "")
	if err != nil {
		t.Fatal(err)
	}
	return filter
}

func (f fakeSLAReader) SLAReport(service string, _ time.Time) ([]state.SLAValue, error) {
	return f.service[service], nil
}

func (f fakeSLAReader) SLASeries(service string, _, _ time.Time) ([]state.SLAPoint, error) {
	return f.series[service], nil
}

func (f fakeSLAReader) CheckSLASeries(service, check string, _, _ time.Time) ([]state.SLAPoint, error) {
	return f.series[service+"\x00"+check], nil
}

func TestWebBackendEventsNilLog(t *testing.T) {
	b := &WebBackend{
		entries: map[string]*webEntry{"web": {}},
	}
	if got := b.Events(context.Background(), 10); got != nil {
		t.Fatalf("Events with nil log = %v, want nil", got)
	}
	events, ok := b.ServiceEvents(context.Background(), "web", 10)
	if !ok {
		t.Fatal("ServiceEvents should find configured service")
	}
	if events != nil {
		t.Fatalf("ServiceEvents with nil log = %v, want nil", events)
	}
	if _, ok := b.ServiceEvents(context.Background(), "missing", 10); ok {
		t.Fatal("unknown service must not be found")
	}
}

func TestWebBackendEventPageFiltersAndContinuesByID(t *testing.T) {
	events := NewEventLog(10)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	events.now = func() time.Time { return now.Add(-2 * time.Hour) }
	events.Add(Event{Service: "web", Kind: eventKindError, Status: eventStatusFailed, Message: "old failed"})
	events.now = func() time.Time { return now.Add(-30 * time.Minute) }
	events.Add(Event{Service: "db", Kind: eventKindError, Status: eventStatusFailed, Message: "db failed"})
	events.Add(Event{Service: "web", Kind: eventKindError, Status: eventStatusFailed, Message: "web failed"})
	events.Add(Event{Service: "web", Kind: eventKindAction, Status: eventStatusOK, Message: "new ok"})

	b := &WebBackend{events: events, now: func() time.Time { return now }}
	first := b.EventPage(context.Background(), web.EventQuery{Limit: 1, Since: time.Hour, Service: "web", OnlyErrors: true})
	if len(first.Events) != 1 || first.Events[0].Message != "web failed" || first.Events[0].ID <= 0 {
		t.Fatalf("first page = %+v, want web failure with stable ID", first)
	}
	if !first.HasMore || first.NextBeforeID != first.Events[0].ID {
		t.Fatalf("first cursor = %+v, want continuation after returned event", first)
	}
	second := b.EventPage(context.Background(), web.EventQuery{
		BeforeID: first.NextBeforeID, Limit: 10, Since: time.Hour, Service: "web", OnlyErrors: true,
	})
	if len(second.Events) != 0 || second.HasMore || second.NextBeforeID != 0 {
		t.Fatalf("second page = %+v, want exhausted filtered feed", second)
	}
}

// The feed is newest first, so the first event older than the since cutoff
// ends the page: nothing further back can match, and scanning on would only
// hand out empty continuation pages.
func TestWebBackendEventPageStopsAtSinceCutoff(t *testing.T) {
	events := NewEventLog(webEventPageMaxScan + 10)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	events.now = func() time.Time { return now.Add(-2 * time.Hour) }
	for range webEventPageMaxScan + 5 {
		events.Add(Event{Service: "db", Kind: eventKindAction, Status: eventStatusOK})
	}
	events.now = func() time.Time { return now.Add(-time.Minute) }
	events.Add(Event{Service: "web", Kind: eventKindAction, Status: eventStatusOK, Message: "recent"})

	b := &WebBackend{events: events, now: func() time.Time { return now }}
	page := b.EventPage(context.Background(), web.EventQuery{Limit: 10, Since: time.Hour})
	if len(page.Events) != 1 || page.Events[0].Message != "recent" || page.HasMore || page.NextBeforeID != 0 {
		t.Fatalf("since page = %+v, want the one recent event and no continuation", page)
	}
}

func TestWebBackendEventPageStopsAtBoundedScan(t *testing.T) {
	events := NewEventLog(webEventPageMaxScan + 1)
	events.now = func() time.Time { return time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC) }
	for range webEventPageMaxScan + 1 {
		events.Add(Event{Service: "db", Kind: eventKindAction, Status: eventStatusOK})
	}

	page := (&WebBackend{events: events}).EventPage(context.Background(), web.EventQuery{Limit: 1, Service: "web"})
	if len(page.Events) != 0 || !page.HasMore || page.NextBeforeID <= 0 {
		t.Fatalf("bounded scan page = %+v, want an empty resumable page", page)
	}
}

func TestWebBackendDetailRanFlag(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"fast": {Check: "fast", OK: true, Message: "ok"},
		"slow": {Check: "slow", OK: true, Message: "cached"},
	}, map[string]bool{"fast": true}, map[string]string{"fast": "tcp", "slow": "http"})

	b := webBackendWithEntry(snaps, []string{"fast", "slow"}, map[string]string{"fast": "tcp", "slow": "http"})

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	byName := map[string]bool{}
	for _, c := range detail.Checks {
		byName[c.Name] = c.Ran
	}
	if !byName["fast"] {
		t.Fatal("fast check should show ran=true in web detail")
	}
	if byName["slow"] {
		t.Fatal("interval-cached slow check should show ran=false in web detail")
	}
}

func TestWebBackendShowsAttributedSSHSessionsAndHeaderSummary(t *testing.T) {
	calls := 0
	b := &WebBackend{
		order: []string{"ssh"},
		entries: map[string]*webEntry{
			"ssh": {
				displayName:       "SSH",
				noResidentProcess: true,
				sshSessionFilters: []process.IdentityFilter{mustWebIdentityFilter(t, "/usr/sbin/sshd", "root")},
				status:            func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
			},
		},
		snapshots: NewSnapshots(),
		sshSessionSampler: func(config checks.SSHSessionConfig) (checks.SSHSessionSample, error) {
			calls++
			if got := len(config.SSHDFilters); got != 1 || config.SSHDFilters[0].Exe != "/usr/sbin/sshd" || config.SSHDFilters[0].User != "root" {
				t.Fatalf("SSHDFilters = %+v", config.SSHDFilters)
			}
			return checks.SSHSessionSample{
				Console: 2,
				SSH:     []checks.SSHSession{{Exe: "/usr/lib/sshd-session", ExeOK: true, User: "root", Terminal: "pts/11", PID: 96, StartTicks: 1234, Idle: 2 * time.Minute}},
			}, nil
		},
	}

	inventory := b.Sessions(context.Background())
	if len(inventory.SSH) != 1 || len(inventory.Sources) != 1 || inventory.Sources[0].State != web.SessionSourceAvailable {
		t.Fatalf("session inventory = %+v", inventory)
	}
	session := inventory.SSH[0]
	if session.Service != "ssh" || session.User != "root" || session.Terminal != "pts/11" || session.PID != 96 || !session.CanClose || session.IdleSeconds != 120 {
		t.Fatalf("SSH session = %+v", session)
	}
	info := b.DaemonInfo(context.Background())
	if info.Sessions == nil || info.Sessions.Console != 2 || info.Sessions.SSH != 1 {
		t.Fatalf("session summary = %+v", info.Sessions)
	}
	if calls != 1 {
		t.Fatalf("session sampler calls = %d, want one cached sample", calls)
	}
}

func TestDaemonInfoOmitsAnUnreadUserCount(t *testing.T) {
	for want, readErr := range map[bool]error{true: nil, false: errors.New("open /run/utmp: no such file or directory")} {
		body, err := json.Marshal(web.DaemonInfo{ActiveUsers: loggedInUsers(0, readErr)})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `"active_users":0`); got != want {
			t.Errorf("read error %v: 0 users reported = %v, want %v", readErr, got, want)
		}
	}
}

func TestSSHSessionsDeduplicatesFilters(t *testing.T) {
	filter := mustWebIdentityFilter(t, "/usr/sbin/sshd", "root")
	calls := 0
	b := &WebBackend{
		sshSessionSampler: func(config checks.SSHSessionConfig) (checks.SSHSessionSample, error) {
			calls++
			if len(config.SSHDFilters) != 1 || config.SSHDFilters[0].Exe != filter.Exe || config.SSHDFilters[0].User != filter.User {
				t.Fatalf("SSHDFilters = %+v, want one unique sshd/root identity", config.SSHDFilters)
			}
			return checks.SSHSessionSample{}, nil
		},
	}
	if _, err := b.sshSessions([]process.IdentityFilter{filter, filter}); err != nil {
		t.Fatalf("sshSessions: %v", err)
	}
	if calls != 1 {
		t.Fatalf("sampler calls = %d, want 1", calls)
	}
}

func TestSSHSessionFiltersUseResolvedAppsMetadata(t *testing.T) {
	selectors := []process.Selector{
		{Exe: "/usr/sbin/sshd", User: "root"},
		{Exe: "/usr/bin/tmux", User: "root", Delegated: true},
		{Exe: "/usr/sbin/sshd"},
	}
	filters := sshSessionFilters([]string{"ssh"}, selectors)
	if len(filters) != 1 || filters[0].Exe != "/usr/sbin/sshd" || filters[0].User != "root" {
		t.Fatalf("filters = %+v, want exact sshd/root identity", filters)
	}
	if filters := sshSessionFilters(nil, selectors); len(filters) != 0 {
		t.Fatalf("filters without linked ssh app = %+v, want none", filters)
	}
}

func TestManagedSSHSessionCloserMatchesBackendCapability(t *testing.T) {
	target := operation.SessionTarget{PID: 95, StartTicks: 1200, Terminal: "pts/0"}
	called := false
	injected := func(_ context.Context, got operation.SessionTarget) error {
		called = true
		if got != target {
			t.Fatalf("target = %+v, want %+v", got, target)
		}
		return nil
	}
	deps := Deps{ManagedSSHSessionCloser: injected}
	if closer := managedSSHSessionCloser(deps, servicemgr.BackendOpenRC); closer != nil {
		t.Fatal("OpenRC managed SSH session closer is available, want nil")
	}
	closer := managedSSHSessionCloser(deps, servicemgr.BackendSystemd)
	if closer == nil {
		t.Fatal("systemd managed SSH session closer is nil")
	}
	if err := closer(t.Context(), target); err != nil {
		t.Fatalf("close managed SSH session: %v", err)
	}
	if !called {
		t.Fatal("injected managed SSH session closer was not called")
	}
	if closer := managedSSHSessionCloser(Deps{}, servicemgr.BackendSystemd); closer == nil {
		t.Fatal("default systemd managed SSH session closer is nil")
	}
}

func TestWebBackendKeepsVerifiedSSHSessionsWithPartialSource(t *testing.T) {
	b := &WebBackend{
		order: []string{"ssh"},
		entries: map[string]*webEntry{"ssh": {
			sshSessionFilters: []process.IdentityFilter{mustWebIdentityFilter(t, "/usr/sbin/sshd", "root")},
			engine: operation.Engine{ManagedSessionCloser: func(context.Context, operation.SessionTarget) error {
				return nil
			}},
		}},
		sshSessionSampler: func(checks.SSHSessionConfig) (checks.SSHSessionSample, error) {
			return checks.SSHSessionSample{
				SSH:    []checks.SSHSession{{Exe: "/usr/lib/sshd-session", ExeOK: true, User: "root", Terminal: "pts/1", PID: 96, StartTicks: 1234}},
				Issues: []checks.SSHSessionIssue{{User: "root", Terminal: "pts/0", Message: "executable /usr/lib/sshd-session was replaced", PID: 95, StartTicks: 1200, Remote: true}},
			}, nil
		},
	}

	inventory := b.Sessions(context.Background())
	if len(inventory.SSH) != 1 || len(inventory.Sources) != 1 {
		t.Fatalf("inventory = %+v", inventory)
	}
	if source := inventory.Sources[0]; source.State != web.SessionSourcePartial || len(source.Issues) != 1 || source.Issues[0].Terminal != "pts/0" || source.Issues[0].PID != 95 || !source.Issues[0].CanClose || !source.Issues[0].ManagedByLogind {
		t.Fatalf("source = %+v, want partial source with pts/0 issue", source)
	}
	if info := b.DaemonInfo(context.Background()); info.Sessions != nil {
		t.Fatalf("partial session summary = %+v, want omitted", info.Sessions)
	}
	b.entries["ssh"].engine.ManagedSessionCloser = nil
	inventory = b.Sessions(context.Background())
	issue := inventory.Sources[0].Issues[0]
	if issue.CanClose || issue.ManagedByLogind {
		t.Fatalf("issue without managed closer = %+v, want no close capability", issue)
	}
}

func TestWebBackendShowsTerminalSessionsFromPublishedCheckData(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"tmux-sessions": {
			Check: "tmux-sessions",
			OK:    true,
			Data: map[string]any{checks.DataKeyTerminalSessions: []checks.TerminalSession{
				{Multiplexer: checks.TerminalMultiplexerTmux, Name: "ops", User: "deploy", State: checks.TerminalSessionStateAttached, Windows: 2, ActivityUnix: 100, Identity: "$7:90", PIDs: []int{201}},
			}},
		},
		"screen-sessions": {
			Check: "screen-sessions",
			OK:    true,
			Data: map[string]any{checks.DataKeyTerminalSessions: []checks.TerminalSession{
				{Multiplexer: checks.TerminalMultiplexerScreen, Name: "120.backup", User: "backup", State: checks.TerminalSessionStateDetached, Identity: "120:1200", PIDs: []int{120}},
			}},
		},
	}, map[string]bool{"tmux-sessions": true, "screen-sessions": true}, map[string]string{
		"tmux-sessions": checks.CheckTypeTerminalSessions, "screen-sessions": checks.CheckTypeTerminalSessions,
	})
	b := webBackendWithEntry(snaps, []string{"screen-sessions", "tmux-sessions"}, map[string]string{
		"screen-sessions": checks.CheckTypeTerminalSessions, "tmux-sessions": checks.CheckTypeTerminalSessions,
	})
	b.entries["web"].terminalSessions = []terminalSessionSource{
		{check: "screen-sessions", multiplexer: checks.TerminalMultiplexerScreen, user: "backup"},
		{check: "tmux-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "deploy"},
	}
	b.now = func() time.Time { return time.Unix(160, 0) }
	inventory := b.Sessions(context.Background())
	if len(inventory.Sources) != 2 || len(inventory.Terminal) != 2 {
		t.Fatalf("session inventory = %+v", inventory)
	}
	if inventory.Terminal[0].Multiplexer != checks.TerminalMultiplexerScreen || inventory.Terminal[0].Name != "120.backup" || inventory.Terminal[1].Windows != 2 || !slices.Equal(inventory.Terminal[0].PIDs, []int{120}) || !slices.Equal(inventory.Terminal[1].PIDs, []int{201}) {
		t.Fatalf("terminal sessions = %+v, want sorted published sessions", inventory.Terminal)
	}
	if !inventory.Terminal[0].CanClose || !inventory.Terminal[1].CanClose || !inventory.Terminal[1].HasIdle || inventory.Terminal[1].IdleSeconds != 60 {
		t.Fatalf("terminal session actions/idle = %+v", inventory.Terminal)
	}
}

func TestWebBackendTerminalSessionSourcesExposeCollectingAndUnavailable(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"screen-sessions": {Check: "screen-sessions", OK: false, Data: map[string]any{checks.DataKeySampleError: "socket denied"}},
		"gated-sessions":  {Check: "gated-sessions", Skipped: true, Message: "waiting for state"},
	}, map[string]bool{"screen-sessions": true, "gated-sessions": true}, map[string]string{
		"screen-sessions": checks.CheckTypeTerminalSessions, "gated-sessions": checks.CheckTypeTerminalSessions,
	})
	b := webBackendWithEntry(snaps, []string{"screen-sessions", "tmux-sessions", "gated-sessions"}, map[string]string{
		"screen-sessions": checks.CheckTypeTerminalSessions, "tmux-sessions": checks.CheckTypeTerminalSessions,
		"gated-sessions": checks.CheckTypeTerminalSessions,
	})
	b.entries["web"].terminalSessions = []terminalSessionSource{
		{check: "screen-sessions", multiplexer: checks.TerminalMultiplexerScreen, user: "root"},
		{check: "tmux-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "root"},
		{check: "gated-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "root", socket: "/run/web/tmux"},
	}

	inventory := b.Sessions(context.Background())
	if got := inventory.Sources[0]; got.State != web.SessionSourceUnavailable || got.Message != "socket denied" {
		t.Fatalf("screen source = %+v", got)
	}
	if got := inventory.Sources[1]; got.State != web.SessionSourceCollecting || got.Message != "" {
		t.Fatalf("tmux source = %+v", got)
	}
	// Never listed is not the same as listed and empty, which offers a close.
	if got := inventory.Sources[2]; got.State != web.SessionSourceUnavailable || got.Message != "waiting for state" || got.CanCloseEmpty {
		t.Fatalf("gated source = %+v", got)
	}
}

func TestWebBackendOmitsAbsentTerminalSessionSource(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"tmux-sessions": {
			Check: "tmux-sessions",
			OK:    true,
			Data:  map[string]any{checks.DataKeyPresent: false},
		},
	}, map[string]bool{"tmux-sessions": true}, map[string]string{"tmux-sessions": checks.CheckTypeTerminalSessions})
	b := webBackendWithEntry(snaps, []string{"tmux-sessions"}, map[string]string{"tmux-sessions": checks.CheckTypeTerminalSessions})
	b.entries["web"].terminalSessions = []terminalSessionSource{{
		check: "tmux-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "deploy", socket: "/tmp/tmux-1000/default",
	}}

	inventory := b.Sessions(context.Background())
	if len(inventory.Sources) != 0 || len(inventory.Terminal) != 0 {
		t.Fatalf("session inventory = %+v, want no absent terminal source", inventory)
	}
}

func TestWebBackendMarksOnlyEmptyTmuxSocketsClosable(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"tmux-sessions":   {Check: "tmux-sessions", OK: true, Data: map[string]any{checks.DataKeyPresent: true}},
		"screen-sessions": {Check: "screen-sessions", OK: true, Data: map[string]any{checks.DataKeyPresent: true}},
	}, map[string]bool{"tmux-sessions": true, "screen-sessions": true}, map[string]string{
		"tmux-sessions": checks.CheckTypeTerminalSessions, "screen-sessions": checks.CheckTypeTerminalSessions,
	})
	b := webBackendWithEntry(snaps, []string{"screen-sessions", "tmux-sessions"}, map[string]string{
		"screen-sessions": checks.CheckTypeTerminalSessions, "tmux-sessions": checks.CheckTypeTerminalSessions,
	})
	b.entries["web"].terminalSessions = []terminalSessionSource{
		{check: "screen-sessions", multiplexer: checks.TerminalMultiplexerScreen, user: "deploy"},
		{check: "tmux-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "deploy", socket: "/tmp/tmux-1000/default"},
	}

	inventory := b.Sessions(context.Background())
	if len(inventory.Sources) != 2 {
		t.Fatalf("sources = %+v", inventory.Sources)
	}
	if inventory.Sources[0].CanCloseEmpty || !inventory.Sources[1].CanCloseEmpty {
		t.Fatalf("source close capabilities = %+v", inventory.Sources)
	}
}

// A disabled check publishes no sample, so its source would stay collecting.
func TestWebBackendOmitsDisabledTerminalSource(t *testing.T) {
	terminal := func(enabled bool) map[string]any {
		return map[string]any{
			checks.CheckKeyType: checks.CheckTypeTerminalSessions, checks.CheckKeyMultiplexer: checks.TerminalMultiplexerTmux,
			checks.CheckKeyUser: "deploy", config.EntryKeyEnabled: enabled,
		}
	}
	b := webBackendWithEntry(NewSnapshots(), []string{"active"}, map[string]string{"active": checks.CheckTypeTerminalSessions})
	b.entries["web"].terminalSessions = terminalSessionSources(map[string]any{
		config.SectionChecks: map[string]any{"active": terminal(true), "retired": terminal(false)},
	})

	sources := b.Sessions(t.Context()).Sources
	if len(sources) != 1 || sources[0].Check != "active" {
		t.Fatalf("sources = %+v, want only the active check", sources)
	}
}

func TestWebBackendHidesClosedTerminalSourceUntilNextSample(t *testing.T) {
	closedAt := time.Unix(200, 0)
	sampleAt := time.Unix(100, 0)
	snaps := NewSnapshots()
	snaps.now = func() time.Time { return sampleAt }
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"tmux-sessions": {Check: "tmux-sessions", OK: true, Data: map[string]any{checks.DataKeyPresent: true}},
	}, map[string]bool{"tmux-sessions": true}, map[string]string{"tmux-sessions": checks.CheckTypeTerminalSessions})
	b := webBackendWithEntry(snaps, []string{"tmux-sessions"}, map[string]string{"tmux-sessions": checks.CheckTypeTerminalSessions})
	b.now = func() time.Time { return closedAt }
	b.entries["web"].terminalSessions = []terminalSessionSource{{
		check: "tmux-sessions", multiplexer: checks.TerminalMultiplexerTmux, user: "deploy", socket: "/tmp/tmux-1000/default",
	}}
	b.inFlight = newWebInFlight()
	b.rememberClosedTerminalSource("web", "tmux-sessions")

	if inventory := b.Sessions(context.Background()); len(inventory.Sources) != 0 {
		t.Fatalf("stale session inventory = %+v, want closed source omitted", inventory)
	}

	sampleAt = closedAt.Add(time.Second)
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"tmux-sessions": {Check: "tmux-sessions", OK: true, Data: map[string]any{checks.DataKeyPresent: true}},
	}, map[string]bool{"tmux-sessions": true}, map[string]string{"tmux-sessions": checks.CheckTypeTerminalSessions})
	if inventory := b.Sessions(context.Background()); len(inventory.Sources) != 1 {
		t.Fatalf("fresh session inventory = %+v, want recreated source", inventory)
	}
}

func TestSessionUsageUsesServiceReadingSemantics(t *testing.T) {
	sample := metrics.Snapshot{
		metrics.MetricMemory:  {Absolute: 4096, Ready: true},
		metrics.MetricCPU:     {Percent: 12.5, Ready: true},
		metrics.MetricIORead:  {Absolute: 1000, Ready: true},
		metrics.MetricIOWrite: {Absolute: 250, Ready: true},
	}
	usage := sessionUsage(sample)
	if !usage.MemoryReady || usage.RSS != 4096 || !usage.CPUReady || usage.CPU != 12.5 || !usage.IOReady || usage.IORead != 1000 || usage.IOWrite != 250 {
		t.Fatalf("session usage = %+v", usage)
	}
}

func TestSessionMetricsWithoutProcessSessionsSkipsProcAndForgetsRates(t *testing.T) {
	for _, tt := range []struct {
		name      string
		inventory web.SessionInventory
	}{
		{name: "empty"},
		{name: "database only", inventory: web.SessionInventory{Database: []web.DBQuerySession{{ID: 7, Engine: checks.SQLEngineMariaDB}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			reader := &liveCPUReader{cpu: map[int]uint64{1: 100}, ioRead: map[int]uint64{1: 100}, hz: 100, ncpu: 1}
			collector := metrics.New(reader)
			now := time.Unix(100, 0)
			collector.Now = func() time.Time { return now }
			const vanished = "vanished-session"
			collector.SampleService(vanished, []int{1})
			b := &WebBackend{
				terminalProcessReader:  countingProcReader{calls: &calls},
				sessionMetricCollector: collector,
				sessionMetricKeys:      map[string]struct{}{vanished: {}},
			}
			b.attachSessionMetrics(&tt.inventory)
			if calls != 0 || len(b.sessionMetricKeys) != 0 {
				t.Fatalf("process reads = %d, tracked sessions = %v", calls, b.sessionMetricKeys)
			}
			now = now.Add(time.Second)
			reader.cpu[1], reader.ioRead[1] = 200, 200
			sample := collector.SampleService(vanished, []int{1})
			if sample[metrics.MetricCPU].Ready || sample[metrics.MetricIORead].Ready {
				t.Fatalf("a disappeared session retained rate baselines: %+v", sample)
			}
		})
	}
}

func TestSessionMetricsPreserveTreeAndWorkerScopes(t *testing.T) {
	now := time.Unix(100, 0)
	reader := mapProcReader{
		100: {PID: 100, StartTicks: 1000, StartTicksOK: true},
		101: {PID: 101, PPID: 100, StartTicks: 1010, StartTicksOK: true},
	}
	metricReader := &liveCPUReader{cpu: map[int]uint64{100: 100, 101: 100}, rss: map[int]uint64{100: 4096, 101: 8192}, hz: 100, ncpu: 1}
	collector := metrics.New(metricReader)
	collector.Now = func() time.Time { return now }
	b := &WebBackend{terminalProcessReader: reader, sessionMetricCollector: collector, now: func() time.Time { return now }}
	inventory := web.SessionInventory{
		SSH:      []web.SSHSession{{Service: "ssh", PID: 100, StartTicks: 1000}},
		Terminal: []web.TerminalSession{{Service: "terminal", Multiplexer: checks.TerminalMultiplexerTmux, Check: "sessions", Identity: "terminal", PIDs: []int{100}}},
		SMB:      []web.SMBSession{{Service: "smb", Check: "sessions", PID: 100, StartTicks: 1000, Identity: "smb"}},
	}
	b.attachSessionMetrics(&inventory)
	if inventory.SSH[0].CPUReady || inventory.Terminal[0].CPUReady || inventory.SMB[0].CPUReady || len(b.sessionMetricKeys) != 3 {
		t.Fatalf("first sample=%+v keys=%v", inventory, b.sessionMetricKeys)
	}
	now = now.Add(time.Second)
	metricReader.cpu[100] += 25
	metricReader.cpu[101] += 50
	b.attachSessionMetrics(&inventory)
	for _, usage := range []web.SessionUsage{inventory.SSH[0].SessionUsage, inventory.Terminal[0].SessionUsage} {
		if !usage.CPUReady || usage.CPU != 75 || !usage.MemoryReady || usage.RSS != 12288 {
			t.Fatalf("tree usage=%+v", usage)
		}
	}
	if usage := inventory.SMB[0].SessionUsage; !usage.CPUReady || usage.CPU != 25 || !usage.MemoryReady || usage.RSS != 4096 {
		t.Fatalf("worker usage=%+v", usage)
	}
}

func TestTerminalSessionMetricKeyKeepsComponentsDistinct(t *testing.T) {
	left := terminalSessionMetricKey(web.TerminalSession{
		Multiplexer: web.SessionKindTmux, Service: "shells:root", Check: "sessions", Identity: "$7:90",
	})
	right := terminalSessionMetricKey(web.TerminalSession{
		Multiplexer: web.SessionKindTmux, Service: "shells", Check: "root:sessions", Identity: "$7:90",
	})
	if left == right {
		t.Fatalf("different terminal sessions share metric key %q", left)
	}
}

// A condition check reports OK when its threshold is crossed, so the detail
// view must expose availability, not the raw comparison: an under-threshold
// sensor is healthy and has to read ok, not fail.
func TestWebBackendDetailConditionCheckReportsAvailability(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"lag-quiet":  {Check: "lag-quiet", OK: false, Condition: true, Message: "16 MiB (limit 1024 MiB)"},
		"lag-firing": {Check: "lag-firing", OK: true, Condition: true, Message: "2048 MiB (limit 1024 MiB)"},
		"port-up":    {Check: "port-up", OK: true, Message: "connected"},
		"port-down":  {Check: "port-down", OK: false, Message: "refused"},
	}, map[string]bool{"lag-quiet": true, "lag-firing": true, "port-up": true, "port-down": true},
		map[string]string{"lag-quiet": "sql", "lag-firing": "sql", "port-up": "tcp", "port-down": "tcp"})

	names := []string{"lag-quiet", "lag-firing", "port-up", "port-down"}
	types := map[string]string{"lag-quiet": "sql", "lag-firing": "sql", "port-up": "tcp", "port-down": "tcp"}
	b := webBackendWithEntry(snaps, names, types)

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	got := map[string]bool{}
	for _, c := range detail.Checks {
		got[c.Name] = c.OK
	}
	want := map[string]bool{
		"lag-quiet":  true,  // under threshold: healthy
		"lag-firing": false, // threshold crossed: alerting
		"port-up":    true,  // health check keeps its polarity
		"port-down":  false,
	}
	for name, expected := range want {
		if got[name] != expected {
			t.Errorf("detail check %q ok = %v, want %v", name, got[name], expected)
		}
	}
}

func TestWebBackendDetailCheckReadings(t *testing.T) {
	snap := NewSnapshots()
	snap.publishWithCheckTypes("web", map[string]checks.Result{
		"tls": {
			Check: "tls", OK: true, Message: "valid",
			Data: map[string]any{
				"source": "/etc/ssl/cert.pem", "days_left": 45, "not_after": "2026-08-01T00:00:00Z",
				"issuer": "Test CA",
			},
		},
		"fw": {
			Check: "fw", OK: true, Message: "ok",
			Data: map[string]any{"backend": "nftables", "rules": uint64(10), "min_rules": 1},
		},
	}, map[string]bool{"tls": true, "fw": true}, map[string]string{"tls": "cert", "fw": "firewall_rules"})
	b := webBackendWithEntry(snap, []string{"tls", "fw"}, map[string]string{"tls": "cert", "fw": "firewall_rules"})
	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	byName := map[string]web.Check{}
	for _, ch := range detail.Checks {
		byName[ch.Name] = ch
	}
	if got := readingByField(byName["tls"].Readings, "days_left").Value; got != "45" {
		t.Fatalf("tls readings = %+v", byName["tls"].Readings)
	}
	if got := readingByField(byName["fw"].Readings, "rules").Value; got != "10" {
		t.Fatalf("fw readings = %+v", byName["fw"].Readings)
	}
}

func TestWebBackendDetailGraphMetricCarriesOnlyFreshCurrentValue(t *testing.T) {
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		sampleAt  time.Time
		wantValue bool
	}{
		{name: "fresh zero", sampleAt: now, wantValue: true},
		{name: "stale", sampleAt: now.Add(-3 * time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snaps := NewSnapshots()
			snaps.now = func() time.Time { return tc.sampleAt }
			snaps.publishWithCheckTypes("web", map[string]checks.Result{
				"queue": {Check: "queue", OK: true, Data: map[string]any{checks.DataKeyValue: 0.0}},
			}, map[string]bool{"queue": true}, map[string]string{"queue": checks.CheckTypeCommand})
			b := webBackendWithEntry(snaps, []string{"queue"}, map[string]string{"queue": checks.CheckTypeCommand})
			b.now = func() time.Time { return now }
			b.entries["web"].interval = time.Minute
			b.entries["web"].checkIntervals = map[string]time.Duration{"queue": time.Minute}
			b.entries["web"].checkGraphs = map[string][]checks.GraphMetric{
				"queue": checks.ResolvedGraphMetrics(checks.CheckTypeCommand, "messages", map[string]any{}),
			}

			detail, ok := b.Detail(context.Background(), "web")
			if !ok || len(detail.Checks) != 1 || len(detail.Checks[0].Metrics) != 1 {
				t.Fatalf("detail metrics = %+v, ok=%v", detail.Checks, ok)
			}
			metric := detail.Checks[0].Metrics[0]
			if metric.Label != "Value" {
				t.Fatalf("metric label = %q, want Value", metric.Label)
			}
			if tc.wantValue {
				if metric.Value == nil || *metric.Value != 0 {
					t.Fatalf("fresh zero metric value = %v, want pointer to 0", metric.Value)
				}
			} else if metric.Value != nil {
				t.Fatalf("stale metric value = %v, want omitted", *metric.Value)
			}
		})
	}
}

// TestWebBackendSeriesScopesToServiceOrCheck pins the one path both SLA scopes
// share. A check's availability is no longer embedded in the detail payload; it
// is read from the same series endpoint the service timeline uses, so the two
// cannot drift apart in how they report unobserved time.
func TestWebBackendSeriesScopesToServiceOrCheck(t *testing.T) {
	servicePoint := state.SLAPoint{Start: t0, Up: 9, Total: 10}
	checkPoint := state.SLAPoint{Start: t0, Up: 3, Total: 4}
	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {
				displayName: "web",
				checkNames:  []string{"http"},
				checkTypes:  map[string]string{"http": "http"},
				status:      func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
			},
		},
		sla: fakeSLAReader{series: map[string][]state.SLAPoint{
			"web":         {servicePoint},
			"web\x00http": {checkPoint},
		}},
	}

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	if len(detail.Checks) != 1 {
		t.Fatalf("checks = %+v, want one", detail.Checks)
	}

	points, ok, _ := b.Series(context.Background(), "web", "", "", time.Hour)
	if !ok || len(points) != 1 || points[0].Total != 10 {
		t.Fatalf("service series = %+v ok=%v, want the service point", points, ok)
	}
	points, ok, _ = b.Series(context.Background(), "web", "http", "", time.Hour)
	if !ok || len(points) != 1 || points[0].Total != 4 {
		t.Fatalf("check series = %+v ok=%v, want the check point", points, ok)
	}
	if _, ok, _ := b.Series(context.Background(), "web", "absent", "", time.Hour); ok {
		t.Fatal("a check the service does not define must not resolve")
	}
}

// A history the state database could not give is an error, not an empty series:
// the page would say that nothing was ever measured.
func TestWebBackendReportsAHistoryItCannotRead(t *testing.T) {
	store := openRuleStateStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	graphs := []checks.GraphMetric{{Key: "used_pct", Unit: metrics.MetricUnitPercent}}
	b := &WebBackend{
		entries: map[string]*webEntry{"web": {
			checkTypes:  map[string]string{"http": checks.CheckTypeHTTP},
			checkGraphs: map[string][]checks.GraphMetric{"http": graphs},
		}},
		watches: map[string]*webWatch{"disk": {name: "disk", checkType: checks.CheckTypeStorage, graphs: graphs}},
		sla:     store, measure: store,
	}
	checkUnread := func(history string, found bool, err error) {
		t.Helper()
		if !found || err == nil {
			t.Errorf("%s: found = %v, error = %v; want a read error", history, found, err)
		}
	}
	_, found, err := b.Series(t.Context(), "web", "", "", time.Hour)
	checkUnread("service availability", found, err)
	_, found, err = b.Series(t.Context(), "web", "http", "", time.Hour)
	checkUnread("check availability", found, err)
	_, found, err = b.Metrics(t.Context(), "web", "http", "", time.Hour)
	checkUnread("check latency", found, err)
	_, found, err = b.Metrics(t.Context(), "web", "http", "used_pct", time.Hour)
	checkUnread("check metric", found, err)
	_, found, err = b.WatchMetrics(t.Context(), "disk", "used_pct", time.Hour)
	checkUnread("watch metric", found, err)
}

// TestWebBackendApplicationsMarkServiceSLA pins which applications the dashboard
// draws an availability section for: only one that maps to a monitored service,
// whose series it then reads from that service's own endpoint. An application
// with no service behind it has no availability to show.
func TestWebBackendApplicationsMarkServiceSLA(t *testing.T) {
	source := []web.CatalogItem{{Name: "nginx", Status: appinspect.StatusOK}, {Name: "orphan", Status: appinspect.StatusOK}}
	load := func(context.Context) []web.CatalogItem {
		return source
	}
	b := &WebBackend{
		entries: map[string]*webEntry{"nginx": {}},
	}

	apps := b.applicationsForTest(context.Background(), load)
	if len(apps) != 2 {
		t.Fatalf("apps = %+v", apps)
	}
	if !apps[0].KeepsSLA {
		t.Fatal("nginx maps to a monitored service, so it must keep an SLA section")
	}
	if apps[1].KeepsSLA {
		t.Fatalf("orphan maps to no service, so it must keep none")
	}
	if source[0].KeepsSLA {
		t.Fatal("application decoration must not mutate the injected inventory")
	}
}

func TestWebBackendApplicationsIncludeLastEvent(t *testing.T) {
	events := NewEventLog(10)
	t0 := time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	events.now = func() time.Time { return t0 }
	events.Add(Event{App: "nginx", Kind: eventKindFiring, Message: "version changed"})
	events.now = func() time.Time { return t0.Add(time.Minute) }
	events.Add(Event{App: "nginx", Kind: eventKindRecovered, Message: "ok"})

	load := func(context.Context) []web.CatalogItem {
		return []web.CatalogItem{{Name: "nginx", Status: appinspect.StatusOK}, {Name: "orphan", Status: appinspect.StatusOK}}
	}
	b := &WebBackend{
		events: events,
	}

	apps := b.applicationsForTest(context.Background(), load)
	if len(apps) != 2 {
		t.Fatalf("apps = %+v", apps)
	}
	if apps[0].LastEvent == nil || apps[0].LastEvent.Kind != eventKindRecovered || apps[0].LastEvent.Message != "ok" {
		t.Fatalf("nginx LastEvent = %+v, want recovered ok", apps[0].LastEvent)
	}
	if apps[1].LastEvent != nil {
		t.Fatalf("orphan LastEvent = %+v, want nil", apps[1].LastEvent)
	}
}

func TestWebBackendViewMonitorSource(t *testing.T) {
	at := time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	store := newFakeStore()
	store.now = func() time.Time { return at }
	if err := store.SetActive("web", false, state.SourceCLI); err != nil {
		t.Fatalf("SetActive: %v", err)
	}

	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {unit: "nginx", backend: string(servicemgr.BackendSystemd)},
		},
		store: store,
	}

	svc := b.view(context.Background(), "web", b.entries["web"])
	if svc.Monitored || svc.MonitorSource != state.SourceCLI {
		t.Fatalf("service = %+v", svc)
	}
	wantAt := at.UTC().Format(time.RFC3339)
	if svc.MonitorChangedAt != wantAt {
		t.Fatalf("MonitorChangedAt = %q, want %q", svc.MonitorChangedAt, wantAt)
	}
}

func TestWebBackendMonitorChangeInvalidatesCachedInitStatus(t *testing.T) {
	t0 := time.Date(2026, 8, 6, 18, 48, 0, 0, time.UTC)
	now := t0
	store := newFakeStore()
	store.now = func() time.Time { return now }
	statuses := []servicemgr.Status{servicemgr.StatusActive, servicemgr.StatusInactive}
	statusCalls := 0
	e := &webEntry{status: func(context.Context) (servicemgr.Status, error) {
		status := statuses[min(statusCalls, len(statuses)-1)]
		statusCalls++
		return status, nil
	}}
	b := &WebBackend{
		now:     func() time.Time { return now },
		entries: map[string]*webEntry{"web": e},
		store:   store,
	}

	if first := b.view(context.Background(), "web", e); first.Status != string(servicemgr.StatusActive) {
		t.Fatalf("first status = %q, want active", first.Status)
	}
	now = t0.Add(5 * time.Second)
	if err := store.SetActive("web", false, state.SourceCLIManualStop); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	stopped := b.view(context.Background(), "web", e)
	if stopped.Status != string(servicemgr.StatusInactive) || stopped.State != TargetStateStopped {
		t.Fatalf("stopped service = %+v", stopped)
	}
	if statusCalls != 2 {
		t.Fatalf("status calls = %d, want cache invalidated once", statusCalls)
	}
}

func TestWebBackendViewInterval(t *testing.T) {
	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {unit: "nginx", backend: string(servicemgr.BackendSystemd), interval: 10 * time.Second},
		},
	}
	svc := b.view(context.Background(), "web", b.entries["web"])
	if svc.Interval != "10s" {
		t.Fatalf("Interval = %q, want %q", svc.Interval, "10s")
	}
}

func TestWebBackendMonitoringStatusAvoidsServiceViewWork(t *testing.T) {
	store := newFakeStore()
	if err := store.SetActive("paused", false, state.SourceCLI); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	statusCalls := 0
	b := &WebBackend{
		order: []string{"active", "paused", "disabled"},
		entries: map[string]*webEntry{
			"active": {
				status: func(context.Context) (servicemgr.Status, error) {
					statusCalls++
					return servicemgr.StatusActive, nil
				},
			},
			"paused": {
				status: func(context.Context) (servicemgr.Status, error) {
					statusCalls++
					return servicemgr.StatusActive, nil
				},
			},
			"disabled": {disabled: true},
		},
		store: store,
	}

	got := b.MonitoringStatus(context.Background())
	if got.Total != 2 || got.Monitored != 1 || got.Paused != 1 {
		t.Fatalf("MonitoringStatus = %+v, want total=2 monitored=1 paused=1", got)
	}
	if statusCalls != 0 {
		t.Fatalf("MonitoringStatus called service status %d times, want 0", statusCalls)
	}
}

func cachedBackendStatus(entry *webEntry, ctx context.Context, now time.Time) string {
	status, _ := entry.backendStatusSnapshot(ctx, now)
	return status
}

func TestWebBackendStatusCacheIgnoresCancelledRequests(t *testing.T) {
	now := time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC)
	calls := 0
	e := &webEntry{status: func(ctx context.Context) (servicemgr.Status, error) {
		calls++
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return servicemgr.StatusActive, nil
	}}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if got := cachedBackendStatus(e, cancelled, now); got != string(servicemgr.StatusUnknown) {
		t.Fatalf("cold cancelled status = %q, want unknown", got)
	}
	if !e.statusAt.IsZero() {
		t.Fatalf("cancelled request populated statusAt = %v, want zero", e.statusAt)
	}

	if got := cachedBackendStatus(e, context.Background(), now); got != string(servicemgr.StatusActive) {
		t.Fatalf("status = %q, want active", got)
	}

	// A cancelled probe after TTL expiry must serve the previous entry instead
	// of caching "error" for every other viewer.
	later := now.Add(serviceStatusCacheTTL + time.Second)
	if got := cachedBackendStatus(e, cancelled, later); got != string(servicemgr.StatusActive) {
		t.Fatalf("cancelled status after expiry = %q, want cached active", got)
	}
	if got := cachedBackendStatus(e, context.Background(), later); got != string(servicemgr.StatusActive) {
		t.Fatalf("status after cancelled probe = %q, want active from a fresh probe", got)
	}
	if calls != 4 {
		t.Fatalf("status probe calls = %d, want 4", calls)
	}
}

func TestWebBackendServiceCheckRefreshesOlderStatusCache(t *testing.T) {
	now := time.Date(2026, 8, 4, 18, 0, 0, 0, time.UTC)
	var statusCalls int
	snaps := NewSnapshots()
	snaps.now = func() time.Time { return now }
	b := &WebBackend{
		now:       func() time.Time { return now },
		snapshots: snaps,
		entries: map[string]*webEntry{
			"web": {
				interval:          time.Minute,
				noResidentProcess: true,
				checkNames:        []string{"service"},
				checkTypes:        map[string]string{"service": checks.CheckTypeService},
				checkIntervals:    map[string]time.Duration{"service": time.Minute},
				status: func(context.Context) (servicemgr.Status, error) {
					statusCalls++
					return servicemgr.StatusInactive, nil
				},
			},
		},
	}

	first := b.view(context.Background(), "web", b.entries["web"])
	if first.Status != string(servicemgr.StatusInactive) || first.State != TargetStateFailed {
		t.Fatalf("initial service = %+v, want failed/inactive", first)
	}

	now = now.Add(5 * time.Second)
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"service": {
			Check: "service", OK: true,
			Data: map[string]any{checks.DataKeyStatus: string(servicemgr.StatusActive)},
		},
	}, map[string]bool{"service": true}, map[string]string{"service": checks.CheckTypeService})

	refreshed := b.view(context.Background(), "web", b.entries["web"])
	if refreshed.Status != string(servicemgr.StatusActive) || refreshed.State == TargetStateFailed {
		t.Fatalf("fresh service check must replace stale backend status: %+v", refreshed)
	}
	if statusCalls != 1 {
		t.Fatalf("status calls = %d, want cache-only one call", statusCalls)
	}
}

func TestWebBackendStatusProbeHasInitQueryDeadline(t *testing.T) {
	called := false
	e := &webEntry{status: func(ctx context.Context) (servicemgr.Status, error) {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > serviceInitQueryTimeout {
			t.Fatalf("status context deadline = %v, %t; want bounded init query", deadline, ok)
		}
		return "", context.DeadlineExceeded
	}}

	if got := cachedBackendStatus(e, context.Background(), time.Now()); got != backendStatusError {
		t.Fatalf("status after bounded query failure = %q, want %q", got, backendStatusError)
	}
	if !called {
		t.Fatal("status query was not called")
	}
}

func TestWebBackendLastEventIndexes(t *testing.T) {
	events := NewEventLog(10)
	t0 := time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	add := func(at time.Time, e Event) {
		events.now = func() time.Time { return at }
		events.Add(e)
	}
	add(t0, Event{Service: "web", Kind: eventKindAction, Action: string(rules.ActionStart), Status: eventStatusOK})
	add(t0.Add(time.Minute), Event{Service: "db", Kind: eventKindAction, Action: string(rules.ActionRestart), Status: eventStatusOK})
	add(t0.Add(2*time.Minute), Event{Watch: "storage-root", Kind: eventKindNotify, Message: "sent"})
	add(t0.Add(3*time.Minute), Event{Watch: "storage-root", Kind: eventKindError, Message: "ignored"})
	add(t0.Add(4*time.Minute), Event{Service: "web", Kind: eventKindAction, Action: string(rules.ActionRestart), Status: eventStatusBlocked})
	add(t0.Add(5*time.Minute), Event{Watch: "storage-root", Kind: eventKindHookFail, Message: "failed"})

	b := &WebBackend{
		events:     events,
		order:      []string{"web", "db"},
		entries:    map[string]*webEntry{"web": {}, "db": {}},
		watchOrder: []string{"storage-root"},
	}

	services := b.lastServiceEvents()
	if got := services["web"]; got == nil || got.Action != string(rules.ActionRestart) || got.Status != eventStatusBlocked {
		t.Fatalf("web last event = %+v, want restart/blocked", got)
	}
	if got := services["db"]; got == nil || got.Action != string(rules.ActionRestart) || got.Status != eventStatusOK {
		t.Fatalf("db last event = %+v, want restart/ok", got)
	}

	activities := b.lastWatchActivities()
	wantAt := t0.Add(5 * time.Minute)
	if got := activities["storage-root"]; got.Kind != eventKindHookFail || !got.At.Equal(wantAt) {
		t.Fatalf("storage-root activity = %+v, want hook-failed at %s", got, wantAt)
	}
}

func TestWebBackendActivitySummaryCountsErrors(t *testing.T) {
	events := NewEventLog(16)
	for _, action := range serviceLifecycleActions {
		events.Add(Event{Service: "web", Kind: eventKindAction, Action: action, Status: eventStatusOK})
	}
	// Cascade targets mirror the primary's kind mapping: a successful or
	// blocked cascade is not an error, any failure is.
	events.Add(Event{Service: "db", Kind: eventKindCascade, Action: string(rules.ActionRestart), Status: eventStatusOK, Message: "cascade from web"})
	events.Add(Event{Service: "cache", Kind: eventKindCascade, Action: string(rules.ActionRestart), Status: eventStatusBlocked, Message: "cascade from web"})
	events.Add(Event{Service: "queue", Kind: eventKindCascade, Action: string(rules.ActionRestart), Status: eventStatusFailed, Message: "cascade from web"})
	events.Add(Event{Service: "search", Kind: eventKindCascade, Action: string(rules.ActionRestart), Status: string(operation.ResultSkipped), Message: "not operated: web restart blocked"})
	events.Add(Event{Watch: "storage-root", Kind: eventKindHook, Status: eventStatusOK})
	events.Add(Event{Watch: "storage-root", Kind: eventKindExpand, Message: "grew vg0/data"})
	events.Add(Event{Watch: "runaway", Kind: eventKindKillFailed, Message: "pid 42 survived"})
	events.Add(Event{Watch: "storage-root", Kind: eventKindNotify, Status: eventStatusOK})
	// An advisory watch's unavailable probe is an error graded below an outage.
	events.Add(Event{Watch: "api", Kind: eventKindError, Severity: severity.Warning, Check: watchAvailabilityCheck, Message: checkUnavailablePrefix + "timeout"})
	events.Add(Event{Kind: eventKindError, Message: "boom"})

	b := &WebBackend{events: events}
	got := b.ActivitySummary(context.Background())
	// Only the error event and the failed cascade count as errors: successful,
	// blocked and skipped operations, hooks, expands, kills, notifies and an advisory's
	// error do not.
	if got.Errors != 2 {
		t.Fatalf("ActivitySummary = %+v, want errors=2 (error event + failed cascade)", got)
	}
	if got.LastEventKind != eventKindError {
		t.Fatalf("LastEventKind = %q, want %q", got.LastEventKind, eventKindError)
	}
}

func TestWebBackendLastWatchActivityIncludesRecovered(t *testing.T) {
	events := NewEventLog(10)
	t0 := time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	add := func(at time.Time, e Event) {
		events.now = func() time.Time { return at }
		events.Add(e)
	}
	add(t0, Event{Watch: "uplink-dns", Kind: eventKindFiring, Message: "dns timeout"})
	add(t0.Add(time.Minute), Event{Watch: "uplink-dns", Kind: eventKindRecovered, Message: "dns ok"})
	add(t0.Add(2*time.Minute), Event{Watch: "runaway", Kind: eventKindKill, Message: "sent TERM to pid 42"})

	b := &WebBackend{
		events:     events,
		watchOrder: []string{"uplink-dns", "runaway"},
	}
	activities := b.lastWatchActivities()
	wantAt := t0.Add(time.Minute)
	if got := activities["uplink-dns"]; got.Kind != eventKindRecovered || !got.At.Equal(wantAt) {
		t.Fatalf("uplink-dns activity = %+v, want recovered at %s", got, wantAt)
	}
	// A process-watch kill is watch activity too; it used to leave the watch's
	// last activity stale.
	if got := activities["runaway"]; got.Kind != eventKindKill {
		t.Fatalf("runaway activity = %+v, want the kill event", got)
	}
}

func TestWatchViewFailedIgnoresActivityBeforeMonitorChange(t *testing.T) {
	changedAt := time.Date(2026, time.June, 17, 14, 14, 53, 500, time.UTC)
	for _, tc := range []struct {
		name     string
		kind     string
		activity time.Time
		wantFail bool
	}{
		{"before", eventKindFiring, changedAt.Add(-time.Minute), false},
		{"before in same second", eventKindFiring, changedAt.Add(-time.Nanosecond), false},
		{"equal", eventKindFiring, changedAt, true},
		{"after", eventKindFiring, changedAt.Add(time.Minute), true},
		{"missing keeps conservative failure", eventKindFiring, time.Time{}, true},
		{"recovered", eventKindRecovered, changedAt.Add(time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := watchViewState(&webWatch{}, web.Watch{LastActivityKind: tc.kind}, tc.activity, changedAt); got != tc.wantFail {
				t.Fatalf("failed = %v, want %v", got, tc.wantFail)
			}
		})
	}
}

// Dropping the metric that fired from the configuration logs no recovery, and
// the row must not read failed for a metric nothing watches any more.
func TestWebBackendWatchForgetsTheFiringOfARemovedMetric(t *testing.T) {
	now := time.Date(2026, time.October, 5, 12, 0, 0, 0, time.UTC)
	var rxErrors uint64
	events := NewEventLog(10)
	events.now = func() time.Time { return now }
	snapshots := NewWatchSnapshots()
	snapshots.now = events.now
	checkDeps := checks.Deps{NetSampler: func(string) (checks.NetSample, error) {
		return checks.NetSample{State: checks.NetStateUp, Counters: map[string]uint64{checks.NetCounterRXErrors: rxErrors}}, nil
	}}
	deps := Deps{Now: events.now, Emit: events.Add, Events: events, WatchSnapshots: snapshots, WatchAlarms: NewWatchAlarms(nil, nil), WatchCheckDeps: &checkDeps}
	uplink := func(metrics map[string]any) (*config.Config, []*Watch) {
		cfg := cfgWithWatches(map[string]any{"uplink": map[string]any{
			"check": map[string]any{"type": "net", "interface": "eth0"}, "metrics": metrics,
		}})
		watches, warnings := BuildWatches(cfg, deps, 30*time.Second)
		if len(warnings) != 0 {
			t.Fatalf("warnings = %v, want none", warnings)
		}
		return cfg, watches
	}
	cycle := func(watches []*Watch) {
		now = now.Add(30 * time.Second)
		for _, w := range watches {
			w.RunCycle(t.Context())
		}
	}
	checkState := func(cfg *config.Config, want string) {
		t.Helper()
		b, _ := NewWebBackend(t.Context(), cfg, deps)
		if got := b.Watches(t.Context())[0]; got.State != want {
			t.Fatalf("state = %q after a %q activity, want %q", got.State, got.LastActivityKind, want)
		}
	}
	linkState := map[string]any{"expect": "down"}
	cfg, watches := uplink(map[string]any{"state": linkState, "errors": map[string]any{
		"counters": []any{"rx_errors"}, "delta": map[string]any{"op": ">", "value": 100},
	}})
	cycle(watches)
	rxErrors = 500
	cycle(watches)
	checkState(cfg, TargetStateFailed)
	cfg, watches = uplink(map[string]any{"state": linkState})
	cycle(watches)
	checkState(cfg, TargetStateOK)
}

func TestWebBackendApplicationsCache(t *testing.T) {
	if catalogInventoryCacheTTL < 5*time.Minute {
		t.Fatalf("catalogInventoryCacheTTL = %s, want at least 5m to avoid frequent version probes", catalogInventoryCacheTTL)
	}

	now := time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC)
	calls := 0
	load := func(context.Context) []web.CatalogItem {
		calls++
		name := "first"
		if calls > 1 {
			name = "second"
		}
		return []web.CatalogItem{{Name: name}}
	}
	b := &WebBackend{
		now: func() time.Time { return now },
	}

	first := b.applicationsForTest(context.Background(), load)
	if calls != 1 || len(first) != 1 || first[0].Name != "first" {
		t.Fatalf("first Applications = %v, calls=%d", first, calls)
	}
	first[0].Name = "mutated"

	second := b.applicationsForTest(context.Background(), load)
	if calls != 1 || len(second) != 1 || second[0].Name != "first" {
		t.Fatalf("cached Applications = %v, calls=%d; want cached first", second, calls)
	}

	now = now.Add(catalogInventoryCacheTTL + time.Nanosecond)
	third := b.applicationsForTest(context.Background(), load)
	if calls != 2 || len(third) != 1 || third[0].Name != "second" {
		t.Fatalf("expired Applications = %v, calls=%d; want refreshed second", third, calls)
	}
}

func TestWebBackendApplicationsCacheIgnoresCancelledRequests(t *testing.T) {
	load := func(ctx context.Context) []web.CatalogItem {
		if ctx.Err() != nil {
			// A cancelled request aborts inspection early and yields a
			// partial inventory; model that as an empty list.
			return nil
		}
		return []web.CatalogItem{{Name: "complete"}}
	}
	b := &WebBackend{}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if got := b.applicationsForTest(cancelled, load); len(got) != 0 {
		t.Fatalf("cold cancelled Applications = %v, want empty partial result", got)
	}
	if !b.applications.at.IsZero() {
		t.Fatalf("cancelled request populated inventory time = %v, want zero", b.applications.at)
	}

	if got := b.applicationsForTest(context.Background(), load); len(got) != 1 || got[0].Name != "complete" {
		t.Fatalf("Applications = %v, want complete inventory", got)
	}

	b.applications.at = time.Now().Add(-catalogInventoryCacheTTL - time.Nanosecond)
	if got := b.applicationsForTest(cancelled, load); len(got) != 1 || got[0].Name != "complete" {
		t.Fatalf("cancelled Applications after expiry = %v, want previous complete cache", got)
	}
}

// blockingCatalogLoader returns a loader whose first scan closes
// scanning and blocks until release closes, counting every scan in calls.
func blockingCatalogLoader(calls *atomic.Int32, scanning, release chan struct{}) func(context.Context) []web.CatalogItem {
	return func(context.Context) []web.CatalogItem {
		if calls.Add(1) == 1 {
			close(scanning)
			<-release
		}
		return []web.CatalogItem{{Name: "fresh"}}
	}
}

func TestWebBackendApplicationsServeStaleWhileRefreshing(t *testing.T) {
	scanning := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	load := blockingCatalogLoader(&calls, scanning, release)
	b := &WebBackend{}
	b.applications.items = []web.CatalogItem{{Name: "stale"}}
	b.applications.at = time.Now().Add(-catalogInventoryCacheTTL - time.Nanosecond)

	leader := make(chan []web.CatalogItem)
	go func() { leader <- b.applicationsForTest(context.Background(), load) }()
	<-scanning

	// While the scan holds the refresh slot, other viewers must be served the
	// expired-but-complete inventory instead of queueing behind the scan.
	if got := b.applicationsForTest(context.Background(), load); len(got) != 1 || got[0].Name != "stale" {
		t.Fatalf("Applications during refresh = %v, want stale cache", got)
	}
	close(release)
	if got := <-leader; len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("refreshing Applications = %v, want fresh inventory", got)
	}
	if got := b.applicationsForTest(context.Background(), load); len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("Applications after refresh = %v, want fresh cache", got)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("applicationsList calls = %d, want 1", n)
	}
}

func TestWebBackendApplicationsColdStartSingleScan(t *testing.T) {
	scanning := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	load := blockingCatalogLoader(&calls, scanning, release)
	b := &WebBackend{}

	leader := make(chan []web.CatalogItem)
	go func() { leader <- b.applicationsForTest(context.Background(), load) }()
	<-scanning

	// A cold-start viewer has no previous inventory to serve, so it waits for
	// the running scan and shares its result rather than starting a second one.
	follower := make(chan []web.CatalogItem)
	go func() { follower <- b.applicationsForTest(context.Background(), load) }()

	// A cold-start viewer that goes away stops waiting instead of scanning.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := b.applicationsForTest(cancelled, load); got != nil {
		t.Fatalf("cancelled cold-start Applications = %v, want nil", got)
	}

	close(release)
	if got := <-leader; len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("cold-start Applications = %v, want fresh inventory", got)
	}
	if got := <-follower; len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("cold-start follower Applications = %v, want shared fresh inventory", got)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("applicationsList calls = %d, want 1", n)
	}
}

type concurrentAppRunner struct {
	delay    time.Duration
	mu       sync.Mutex
	inFlight int
	max      int
}

func (r *concurrentAppRunner) Run(ctx context.Context, _ string, _ ...string) (execx.Result, error) {
	r.mu.Lock()
	r.inFlight++
	if r.inFlight > r.max {
		r.max = r.inFlight
	}
	r.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-time.After(r.delay):
	}

	r.mu.Lock()
	r.inFlight--
	r.mu.Unlock()
	return execx.Result{Stdout: "app 1.2.3\n", ExitCode: 0}, nil
}

func (r *concurrentAppRunner) Max() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.max
}

func TestWebBackendApplicationsInspectInParallel(t *testing.T) {
	root := t.TempDir()
	names := []string{"app-a", "app-b", "app-c", "app-d"}
	cfg := &config.Config{AppNames: names, Apps: map[string]*config.Document{}}
	for _, name := range names {
		bin := filepath.Join(root, name)
		if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.Apps[name] = &config.Document{Name: name, Body: map[string]any{
			"name": name,
			"preflight": map[string]any{
				"binary": map[string]any{"type": "binary", "path": bin},
				"version": map[string]any{
					"type":    "command",
					"command": []any{bin, "--version"},
				},
			},
		}}
	}

	runner := &concurrentAppRunner{delay: 25 * time.Millisecond}
	b := &WebBackend{cfg: cfg, execRunner: runner}
	apps := b.loadApplications(context.Background())
	if len(apps) != len(names) {
		t.Fatalf("apps = %+v, want %d apps", apps, len(names))
	}
	if runner.Max() < 2 {
		t.Fatalf("max concurrent app probes = %d, want at least 2", runner.Max())
	}
}

// TestWebBackendApplicationsServeWatchSamples pins that the Applications page
// reuses the app watches' own inspections instead of re-running every version
// probe per page load: a slow probe (salt-minion took 5-6 s) used to run once
// for its watch and again for every viewer.
func TestWebBackendApplicationsServeWatchSamples(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{AppNames: []string{"sampled", "unsampled"}, Apps: map[string]*config.Document{}}
	for _, name := range cfg.AppNames {
		bin := filepath.Join(root, name)
		if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.Apps[name] = &config.Document{Name: name, Body: map[string]any{
			"name": name,
			"preflight": map[string]any{
				"binary":  map[string]any{"type": "binary", "path": bin},
				"version": map[string]any{"type": "command", "command": []any{bin, "--version"}},
			},
		}}
	}
	samples := NewArtifactSamples()
	samples.RegisterApp("sampled")
	samples.StoreAppReport("sampled", appinspect.Report{
		Name: "sampled", DisplayName: "Sampled", Binary: filepath.Join(root, "sampled"),
		Version: "sampled 9.9.9", VersionShort: "9.9.9", Installed: true, OK: true, Status: appinspect.StatusOK,
	})
	runner := &countingRunner{result: execx.Result{Stdout: "app 1.2.3\n"}}
	b := &WebBackend{cfg: cfg, execRunner: runner, artifactSamples: samples}

	apps := b.loadApplications(context.Background())
	byName := map[string]web.CatalogItem{}
	for _, a := range apps {
		byName[a.Name] = a
	}
	if got := byName["sampled"]; got.Version != "sampled 9.9.9" || got.State != TargetStateOK {
		t.Fatalf("sampled app = %+v, want the watch sample", got)
	}
	if _, ok := byName["unsampled"]; !ok {
		t.Fatalf("unsampled app missing: %+v", apps)
	}
	if calls := runner.calls.Load(); calls != 1 {
		t.Fatalf("version probes = %d, want 1 (only the unsampled app)", calls)
	}
}

func TestWebBackendLibrariesInspectInstalledCatalogFiles(t *testing.T) {
	root := t.TempDir()
	libraryPath := filepath.Join(root, "libdemo.so")
	if err := os.WriteFile(libraryPath, []byte("library"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		LibraryNames: []string{"libdemo"},
		Libraries: map[string]*config.Document{
			"libdemo": {Name: "libdemo", Body: map[string]any{
				"name":         "libdemo",
				"display_name": "Demo library",
				"category":     "runtime",
				"preflight": map[string]any{
					"file": map[string]any{"type": "file", "path": libraryPath},
				},
			}},
		},
	}
	b := &WebBackend{cfg: cfg}
	libraries := b.Libraries(context.Background())
	if len(libraries) != 1 {
		t.Fatalf("Libraries = %+v, want one installed library", libraries)
	}
	got := libraries[0]
	if got.Name != "libdemo" || got.DisplayName != "Demo library" || got.Category != "runtime" || got.Binary != libraryPath {
		t.Fatalf("library = %+v, want resolved installed catalog library", got)
	}
}

func TestWebBackendWatchPolarityUsesSharedHealthTypes(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"count":   map[string]any{"check": map[string]any{"type": "count"}},
		"gateway": map[string]any{"check": map[string]any{"type": "route"}},
		"mysql":   map[string]any{"check": map[string]any{"type": "mysql"}},
		"ports":   map[string]any{"check": map[string]any{"type": "ports"}},
		"ws":      map[string]any{"check": map[string]any{"type": "websocket"}},
	})

	b, warns := NewWebBackend(t.Context(), cfg, Deps{})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	got := map[string]bool{}
	for _, w := range b.Watches(context.Background()) {
		got[w.Name] = w.FireOnFail
	}
	for _, name := range []string{"gateway", "mysql", "ports", "ws"} {
		if !got[name] {
			t.Fatalf("%s watch should be health-style: %v", name, got)
		}
	}
	if got["count"] {
		t.Fatalf("count watch should be condition-style: %v", got)
	}
}

func TestWebBackendWatchesExposeMonitorMode(t *testing.T) {
	store := newFakeStore()
	if err := store.SetActive(WatchMonitorKey("storage-root"), false, state.SourceConfig); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	cfg := cfgWithWatches(map[string]any{
		"storage-root": map[string]any{
			"display_name": "Root disk",
			"category":     "storage",
			"monitor":      config.MonitorDisabled,
			"check":        map[string]any{"type": "storage", "path": "/"},
		},
	})

	b, warns := NewWebBackend(t.Context(), cfg, Deps{Monitor: store})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 {
		t.Fatalf("got %d watches", len(watches))
	}
	if watches[0].DisplayName != "Root disk" || watches[0].Category != "storage" || watches[0].Monitor != config.MonitorDisabled || watches[0].Monitored {
		t.Fatalf("watch monitor view = %+v", watches[0])
	}
}

func TestWebBackendProbeWatchRecordsSnapshotAndEvent(t *testing.T) {
	now := time.Date(2026, 7, 13, 9, 30, 0, 0, time.UTC)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	var events []Event
	b := &WebBackend{
		inFlight:       newWebInFlight(),
		watchOrder:     []string{"disk-speed"},
		watches:        map[string]*webWatch{"disk-speed": diskSpeedWatch(200)},
		watchSnapshots: snapshots,
		execRunner: &execxtest.Runner{ByName: map[string]execx.Result{
			checks.CheckTypeHdparm: {ExitCode: 0, Stdout: " Timing buffered disk reads: 500 MB in 3.00 seconds = 166.67 MB/sec\n"},
		}, Default: execx.Result{ExitCode: 127}},
		emit: func(event Event) { events = append(events, event) },
	}

	result := b.ProbeWatch(context.Background(), "disk-speed")
	if !result.OK || readingByField(result.Readings, "read").Value == "" {
		t.Fatalf("probe result = %+v, want healthy hdparm reading", result)
	}
	if len(events) != 2 || events[0].Watch != "disk-speed" || events[0].Action != eventActionProbe || events[0].Status != eventStatusRunning || events[1].Kind != eventKindAction || events[1].Status != eventStatusOK || !strings.Contains(events[1].Message, "completed in") {
		t.Fatalf("probe events = %+v", events)
	}
	if got := snapshots.Get("disk-speed", checks.CheckTypeHdparm); len(got) != 1 || !got[0].Ran || got[0].At != now {
		t.Fatalf("probe snapshots = %+v", got)
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].LastCheckedAt != now.Format(time.RFC3339) {
		t.Fatalf("watch last checked = %+v, want %s", watches, now.Format(time.RFC3339))
	}
}

func TestWebBackendProbeWatchShowsRunningStateAndRejectsDuplicate(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	runner := &blockingProbeRunner{started: make(chan struct{}, 1), release: make(chan struct{})}
	var events []Event
	b := &WebBackend{
		inFlight:   newWebInFlight(),
		watchOrder: []string{"disk-speed"},
		watches:    map[string]*webWatch{"disk-speed": diskSpeedWatch(200)},
		execRunner: runner,
		now:        func() time.Time { return startedAt },
		emit:       func(event Event) { events = append(events, event) },
	}
	resultCh := make(chan web.ActionResult, 1)
	go func() { resultCh <- b.ProbeWatch(context.Background(), "disk-speed") }()

	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("manual probe did not start")
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].Probe == nil || watches[0].Probe.State != eventStatusRunning || watches[0].Probe.StartedAt != startedAt.Format(time.RFC3339) {
		t.Fatalf("running probe watch = %+v", watches)
	}
	duplicate := b.ProbeWatch(context.Background(), "disk-speed")
	if duplicate.OK || !strings.Contains(duplicate.Message, "already running") || len(events) != 1 || events[0].Status != eventStatusRunning {
		t.Fatalf("duplicate probe = %+v events=%+v", duplicate, events)
	}

	close(runner.release)
	result := <-resultCh
	if !result.OK || len(events) != 2 || events[1].Status != eventStatusOK || !strings.Contains(events[1].Message, "completed in") {
		t.Fatalf("completed probe = %+v events=%+v", result, events)
	}
	if watches := b.Watches(context.Background()); watches[0].Probe != nil {
		t.Fatalf("completed probe remained visible: %+v", watches[0].Probe)
	}
}

func TestWebBackendProbeWatchFailureEventIncludesDuration(t *testing.T) {
	startedAt := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(1500 * time.Millisecond)
	nowCalls := 0
	var events []Event
	b := &WebBackend{
		inFlight: newWebInFlight(),
		watches:  map[string]*webWatch{"disk-speed": diskSpeedWatch(100)},
		execRunner: &execxtest.Runner{ByName: map[string]execx.Result{
			checks.CheckTypeHdparm: {ExitCode: 0, Stdout: " Timing buffered disk reads: 500 MB in 3.00 seconds = 166.67 MB/sec\n"},
		}, Default: execx.Result{ExitCode: 127}},
		now: func() time.Time {
			nowCalls++
			if nowCalls == 1 {
				return startedAt
			}
			return finishedAt
		},
		emit: func(event Event) { events = append(events, event) },
	}

	result := b.ProbeWatch(context.Background(), "disk-speed")
	if result.OK || len(events) != 2 || events[0].Status != eventStatusRunning || events[1].Status != eventStatusFailed || !strings.Contains(events[1].Message, "failed after") {
		t.Fatalf("failed probe result=%+v events=%+v", result, events)
	}
}

func TestWebBackendProbeSmartStartsShortSelfTest(t *testing.T) {
	now := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	runner := execxtest.Fixed(execx.Result{ExitCode: execx.ExitCodeSuccess}, nil)
	var events []Event
	b := &WebBackend{
		inFlight:   newWebInFlight(),
		watchOrder: []string{"smart-sda"},
		watches: map[string]*webWatch{
			"smart-sda": {
				name:      "smart-sda",
				checkType: checks.CheckTypeSmart,
				check: map[string]any{
					checks.CheckKeyType:   checks.CheckTypeSmart,
					checks.CheckKeyDevice: "/dev/sda",
				},
			},
		},
		watchSnapshots: snapshots,
		execRunner:     runner,
		now:            func() time.Time { return now },
		emit:           func(event Event) { events = append(events, event) },
	}

	result := b.ProbeWatch(context.Background(), "smart-sda")
	if !result.OK || result.Message != "smart /dev/sda short self-test started" || readingByField(result.Readings, checks.DataKeyResult).Value != "short self-test started" {
		t.Fatalf("SMART short test result = %+v", result)
	}
	if lines := runner.Lines(); len(lines) != 1 || lines[0] != "smartctl --test=short /dev/sda" {
		t.Fatalf("smartctl invocation = %v", lines)
	}
	if got := snapshots.Get("smart-sda", checks.CheckTypeSmart); len(got) != 1 || got[0].Message != result.Message || got[0].At != now {
		t.Fatalf("SMART short test snapshot = %+v", got)
	}
	if got := b.Watches(context.Background()); len(got) != 1 || got[0].State != checks.DeviceStateTesting {
		t.Fatalf("SMART short test watch state = %+v, want testing", got)
	}
	if len(events) != 2 || events[0].Status != eventStatusRunning || events[1].Status != eventStatusOK || !strings.Contains(events[1].Message, "completed in") {
		t.Fatalf("SMART short test events = %+v", events)
	}
}

// diskSpeedWatch builds an hdparm webWatch on /dev/sda whose read speed must
// exceed threshold MB/s.
func diskSpeedWatch(threshold int) *webWatch {
	w := &webWatch{
		name:      "disk-speed",
		checkType: checks.CheckTypeHdparm,
		check: map[string]any{
			checks.CheckKeyType:   checks.CheckTypeHdparm,
			checks.CheckKeyDevice: "/dev/sda",
			"read": map[string]any{
				checks.CheckKeyOp:    ">",
				checks.CheckKeyValue: threshold,
			},
		},
	}
	assignWatchConfigID(w)
	return w
}

// webBackendWithEntry builds a WebBackend holding one active "web" entry that
// exposes the given check names and types backed by snaps.
func webBackendWithEntry(snaps *Snapshots, checkNames []string, checkTypes map[string]string) *WebBackend {
	entry := &webEntry{
		displayName: "web",
		checkNames:  checkNames,
		checkTypes:  checkTypes,
		status:      func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
	}
	bindServiceSnapshots(entry, snaps, "web")
	return &WebBackend{
		order:     []string{"web"},
		entries:   map[string]*webEntry{"web": entry},
		snapshots: snaps,
	}
}

type blockingProbeRunner struct {
	started chan struct{}
	release chan struct{}
}

func (r *blockingProbeRunner) Run(ctx context.Context, _ string, _ ...string) (execx.Result, error) {
	select {
	case r.started <- struct{}{}:
	default:
	}
	select {
	case <-r.release:
		return execx.Result{ExitCode: 0, Stdout: " Timing buffered disk reads: 500 MB in 3.00 seconds = 166.67 MB/sec\n"}, nil
	case <-ctx.Done():
		return execx.Result{}, ctx.Err()
	}
}

func readingByField(readings []web.WatchReading, field string) web.WatchReading {
	for _, reading := range readings {
		if reading.Field == field {
			return reading
		}
	}
	return web.WatchReading{}
}

func TestFailedUnitsWatchConditions(t *testing.T) {
	// An explicit count is rendered generically; the default is spelled out here
	// so a check that omits it still shows what fires.
	generated := watchConditions(map[string]any{
		checks.CheckKeyType:    checks.CheckTypeFailedUnits,
		checks.CheckKeyBackend: "systemd",
		checks.CheckKeyCount:   map[string]any{checks.CheckKeyOp: ">", checks.CheckKeyValue: 0},
	}, nil)
	want := []web.WatchCondition{
		{Field: "count", Op: ">", Value: "0"},
		{Field: "backend", Op: "==", Value: "systemd"},
	}
	if !slices.Equal(generated, want) {
		t.Fatalf("generated conditions = %+v, want %+v", generated, want)
	}

	minimal := watchConditions(map[string]any{checks.CheckKeyType: checks.CheckTypeFailedUnits}, nil)
	wantMinimal := []web.WatchCondition{
		{Field: "backend", Op: "==", Value: "auto"},
		{Field: "count", Op: ">", Value: "0"},
	}
	if !slices.Equal(minimal, wantMinimal) {
		t.Fatalf("minimal conditions = %+v, want %+v", minimal, wantMinimal)
	}
}

// A stale_mounts watch with no declared count still shows what fires.
func TestStaleMountsWatchConditions(t *testing.T) {
	minimal := watchConditions(map[string]any{checks.CheckKeyType: checks.CheckTypeStaleMounts}, nil)
	if want := []web.WatchCondition{{Field: "count", Op: ">", Value: "0"}}; !slices.Equal(minimal, want) {
		t.Fatalf("minimal conditions = %+v, want %+v", minimal, want)
	}
	declared := watchConditions(map[string]any{
		checks.CheckKeyType:  checks.CheckTypeStaleMounts,
		checks.CheckKeyCount: map[string]any{checks.CheckKeyOp: ">=", checks.CheckKeyValue: 2},
	}, nil)
	if want := []web.WatchCondition{{Field: "count", Op: ">=", Value: "2"}}; !slices.Equal(declared, want) {
		t.Fatalf("declared conditions = %+v, want %+v", declared, want)
	}
}

// A usb watch shows what it selects by; a selector left out leaves no row.
func TestUSBWatchConditions(t *testing.T) {
	both := watchConditions(map[string]any{
		checks.CheckKeyType:         checks.CheckTypeUSB,
		checks.CheckKeyDevice:       "0480:a00c",
		checks.CheckKeySerialNumber: "A1",
	}, nil)
	want := []web.WatchCondition{
		{Field: "device", Op: "==", Value: "0480:a00c"},
		{Field: "serial_number", Op: "==", Value: "A1"},
	}
	if !slices.Equal(both, want) {
		t.Fatalf("conditions = %+v, want %+v", both, want)
	}
	serialOnly := watchConditions(map[string]any{checks.CheckKeyType: checks.CheckTypeUSB, checks.CheckKeySerialNumber: "A1"}, nil)
	if !slices.Equal(serialOnly, want[1:]) {
		t.Fatalf("serial-only conditions = %+v, want %+v", serialOnly, want[1:])
	}
}

// A size check shows each configured limit: the absolute max, the growth
// window, or both; an absent one leaves no row behind.
func TestSizeWatchConditions(t *testing.T) {
	both := watchConditions(map[string]any{
		checks.CheckKeyType: checks.CheckTypeSize, checks.CheckKeyPath: "/var/lib/mysql/mariadb*",
		checks.CheckKeyMax: "20G", checks.CheckKeyGrowBy: "1G", checks.CheckKeyWithin: "30m",
	}, nil)
	want := []web.WatchCondition{
		{Field: "path", Value: "/var/lib/mysql/mariadb*"},
		{Field: "size", Op: ">", Value: "20G"},
		{Field: "growth", Op: ">=", Value: "1G"},
		{Field: "within", Value: "30m"},
	}
	if !slices.Equal(both, want) {
		t.Fatalf("conditions = %+v, want %+v", both, want)
	}
	maxOnly := watchConditions(map[string]any{
		checks.CheckKeyType: checks.CheckTypeSize, checks.CheckKeyPath: "/var/spool", checks.CheckKeyMax: "5G",
	}, nil)
	wantMaxOnly := []web.WatchCondition{{Field: "path", Value: "/var/spool"}, {Field: "size", Op: ">", Value: "5G"}}
	if !slices.Equal(maxOnly, wantMaxOnly) {
		t.Fatalf("max-only conditions = %+v, want %+v", maxOnly, wantMaxOnly)
	}
}

func TestWatchConditionsUseCheckPredicateRegistry(t *testing.T) {
	tests := []struct {
		name      string
		checkType string
		field     string
	}{
		{name: "users", checkType: checks.CheckTypeUsers, field: checks.DataKeyCount},
		{name: "ssh idle", checkType: checks.CheckTypeSSHIdle, field: checks.DataKeyProtectedCount},
		{name: "terminal sessions", checkType: checks.CheckTypeTerminalSessions, field: checks.DataKeyAttached},
		{name: "process count", checkType: checks.CheckTypeProcessCount, field: checks.DataKeyCount},
		{name: "tcp connections", checkType: checks.CheckTypeTCPConnections, field: checks.DataKeyCount},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			condition := map[string]any{checks.CheckKeyOp: ">", checks.CheckKeyValue: 2}
			got := watchConditions(map[string]any{
				checks.CheckKeyType: tt.checkType,
				tt.field:            condition,
			}, nil)
			want := []web.WatchCondition{{Field: tt.field, Op: ">", Value: "2"}}
			if !slices.Equal(got, want) {
				t.Fatalf("conditions = %+v, want %+v", got, want)
			}
		})
	}
}

func TestDBQueriesWatchConditionsIncludeResourcePredicates(t *testing.T) {
	for _, duration := range []string{"", "30s"} {
		check := map[string]any{
			"type": "db_queries", "engine": "mariadb",
			"cpu":        map[string]any{"op": ">", "value": 10},
			"cpu_thread": map[string]any{"op": ">=", "value": "90%"},
			"memory":     map[string]any{"op": ">", "value": "256MiB"},
		}
		want := []web.WatchCondition{
			{Field: "cpu", Op: ">", Value: "10"},
			{Field: "cpu_thread", Op: ">=", Value: "90%"},
			{Field: "memory", Op: ">", Value: "256MiB"},
		}
		if duration != "" {
			check["min_duration"] = duration
			want = append(want, web.WatchCondition{Field: "min_duration", Op: ">=", Value: duration})
		}
		if _, err := checks.ParseDBQueryConfig(check); err != nil {
			t.Fatal(err)
		}
		if got := watchConditions(check, nil); !slices.Equal(got, want) {
			t.Fatalf("duration %q: conditions=%+v, want %+v", duration, got, want)
		}
	}
}

func TestWatchMetricConditionsComparisons(t *testing.T) {
	conditions := watchMetricConditions(map[string]any{
		"errors": map[string]any{
			checks.CheckKeyDelta:     map[string]any{checks.CheckKeyOp: ">", checks.CheckKeyValue: 10},
			checks.CheckKeyThreshold: map[string]any{checks.CheckKeyOp: ">=", checks.CheckKeyValue: 20},
			checks.LevelFieldUsedPct: map[string]any{checks.CheckKeyOp: ">", checks.CheckKeyValue: 80},
		},
	})
	want := []web.WatchCondition{
		{Field: "errors.delta", Op: ">", Value: "10"},
		{Field: "errors.threshold", Op: ">=", Value: "20"},
		{Field: "errors.used_pct", Op: ">", Value: "80"},
	}
	if !slices.Equal(conditions, want) {
		t.Fatalf("watchMetricConditions = %+v, want %+v", conditions, want)
	}
}

// fakeSwapReader is the minimal metrics.Reader (plus optional TotalSwap) the
// swap watch view needs.
type fakeSwapReader struct {
	total, used uint64
}

func (fakeSwapReader) ProcessCPU(int) (uint64, bool)        { return 0, false }
func (fakeSwapReader) ProcessRSS(int) (uint64, bool)        { return 0, false }
func (fakeSwapReader) ProcessIO(int) (uint64, uint64, bool) { return 0, 0, false }
func (fakeSwapReader) ProcessFDs(int) (uint64, bool)        { return 0, false }
func (fakeSwapReader) ProcessThreads(int) (uint64, bool)    { return 0, false }
func (fakeSwapReader) SystemCPU() (metrics.SystemCPUTicks, bool) {
	return metrics.SystemCPUTicks{}, false
}
func (fakeSwapReader) LoadAverages() (float64, float64, float64, bool) {
	return 0, 0, 0, false
}
func (fakeSwapReader) NumCPU() int         { return 1 }
func (fakeSwapReader) ClockTicks() float64 { return 100 }

type countingSystemReader struct {
	memoryCalls int
	loadCalls   int
	swapCalls   int
}

func (*countingSystemReader) ProcessCPU(int) (uint64, bool)        { return 0, false }
func (*countingSystemReader) ProcessRSS(int) (uint64, bool)        { return 0, false }
func (*countingSystemReader) ProcessIO(int) (uint64, uint64, bool) { return 0, 0, false }
func (*countingSystemReader) ProcessFDs(int) (uint64, bool)        { return 0, false }
func (*countingSystemReader) ProcessThreads(int) (uint64, bool)    { return 0, false }
func (*countingSystemReader) SystemCPU() (metrics.SystemCPUTicks, bool) {
	return metrics.SystemCPUTicks{}, false
}
func (*countingSystemReader) NumCPU() int         { return 4 }
func (*countingSystemReader) ClockTicks() float64 { return 100 }

func (r *countingSystemReader) LoadAverages() (float64, float64, float64, bool) {
	r.loadCalls++
	return 1, 2, 3, true
}

func TestWebBackendSwapWatchIncludesUsage(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"swap": map[string]any{
			"check": map[string]any{"type": "swap"},
			"metrics": map[string]any{
				"usage": map[string]any{
					"used_pct": map[string]any{"op": ">=", "value": 80},
					"then":     map[string]any{"notify": []any{"none"}},
				},
			},
		},
	})
	b, warns := NewWebBackend(t.Context(), cfg, Deps{Collector: metrics.New(fakeSwapReader{total: 2048, used: 512})})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].Swap == nil {
		t.Fatalf("watches = %+v, want one with swap usage", watches)
	}
	if watches[0].State == "failed" || len(watches[0].Readings) != 0 {
		t.Fatalf("swap watch state/readings = %q/%+v, want no probe failure", watches[0].State, watches[0].Readings)
	}
	sw := watches[0].Swap
	if sw.TotalBytes != 2048 || sw.UsedBytes != 512 || sw.FreeBytes != 1536 || sw.UsedPct != 25 {
		t.Fatalf("swap view = %+v, want 512/2048 used (25%%, 1536 free)", sw)
	}
}

func TestWebBackendWatchesShareSystemSnapshot(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"load":   map[string]any{"check": map[string]any{"type": "load"}},
		"memory": map[string]any{"check": map[string]any{"type": "memory"}},
		"swap":   map[string]any{"check": map[string]any{"type": "swap"}},
	})
	reader := &countingSystemReader{}
	collector := metrics.New(reader)
	collector.SystemFreshness = 0
	b, warns := NewWebBackend(t.Context(), cfg, Deps{Collector: collector})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	watches := b.Watches(context.Background())
	if len(watches) != 3 {
		t.Fatalf("watches = %+v, want 3", watches)
	}
	if reader.memoryCalls != 1 || reader.loadCalls != 1 || reader.swapCalls != 1 {
		t.Fatalf("system samples memory/load/swap = %d/%d/%d, want 1/1/1", reader.memoryCalls, reader.loadCalls, reader.swapCalls)
	}
}

// snapshotOnlyBackend builds a backend whose storage view may only read the
// published watch snapshots: any statfs or mount-table sampling fails the test.
func snapshotOnlyBackend(t *testing.T, cfg *config.Config, snapshots *WatchSnapshots, now time.Time) *WebBackend {
	t.Helper()
	// These fixtures describe cfg; supply the same provenance as its producers.
	raw, errs := cfg.ResolveWatches()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for name, slots := range snapshots.byWatch {
		entry, _ := raw[name].(map[string]any)
		for slot, snapshot := range slots {
			snapshot.ConfigID = watchSnapshotConfigID(entry)
			slots[slot] = snapshot
		}
	}
	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		WatchSnapshots: snapshots,
		Now:            func() time.Time { return now },
		StorageUsage: func(string) (checks.StorageStats, error) {
			t.Fatal("web storage view must not call statfs")
			return checks.StorageStats{}, nil
		},
		MountSampler: func() ([]checks.Mount, error) {
			t.Fatal("web storage view must not read mounts")
			return nil, nil
		},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	return b
}

func TestWebBackendStorageWatchUsesSnapshot(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-data": map[string]any{
			"interval": "45s",
			"check": map[string]any{
				"type":     "storage",
				"path":     "/data",
				"free_pct": map[string]any{"op": "<", "value": 10},
			},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("storage-data", checks.CheckTypeStorage, checks.Result{
		Check:     "storage-data",
		Condition: true,
		Message:   "/data used 87.5% free 12.5% inodes 80.0% used",
		Data: map[string]any{
			checks.DataKeyPath:          "/data",
			checks.DataKeyMounted:       true,
			checks.DataKeyMountPoint:    "/data",
			checks.DataKeyDevice:        "/dev/mapper/data",
			checks.DataKeyFSType:        "xfs",
			checks.DataKeyOptions:       "rw,noatime",
			checks.DataKeyUsedPct:       87.5,
			checks.DataKeyFreePct:       12.5,
			checks.DataKeyTotalBytes:    uint64(1000),
			checks.DataKeyUsedBytes:     uint64(875),
			checks.DataKeyFreeBytes:     uint64(125),
			checks.DataKeyInodesTotal:   uint64(100),
			checks.DataKeyInodesFree:    uint64(20),
			checks.DataKeyInodesUsedPct: 80.0,
			checks.DataKeyInodesFreePct: 20.0,
		},
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].Storage == nil {
		t.Fatalf("watch storage info = %+v", watches)
	}
	info := watches[0].Storage
	if info.MountPoint != "/data" || info.Device != "/dev/mapper/data" || info.FileSystem != "xfs" || !slices.Equal(info.Options, []string{"rw", "noatime"}) || info.UsedBytes != 875 || info.FreeBytes != 125 || info.InodesFree != 20 {
		t.Fatalf("storage snapshot = %+v", info)
	}
}

// A host watch without its own interval runs at engine.interval in the
// daemon; the web listing (and its snapshot freshness window) must use the
// same cadence rather than the built-in default.
func TestWebBackendHostWatchInheritsEngineInterval(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"load": map[string]any{
			"check": map[string]any{"type": "load", "load1": map[string]any{"op": ">", "value": 8}},
		},
		"load-fast": map[string]any{
			"interval": "10s",
			"check":    map[string]any{"type": "load", "load1": map[string]any{"op": ">", "value": 8}},
		},
	})
	cfg.Global.Raw["engine"] = map[string]any{"interval": "2m"}
	b, warns := NewWebBackend(t.Context(), cfg, Deps{})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if got := b.watches["load"].interval; got != 2*time.Minute {
		t.Fatalf("load interval = %s, want engine.interval 2m", got)
	}
	if got := b.watches["load-fast"].interval; got != 10*time.Second {
		t.Fatalf("load-fast interval = %s, want its own 10s", got)
	}
}

func TestWebBackendStorageMountOnlyUsesSnapshot(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"mount-backup": map[string]any{
			"check": map[string]any{
				"type":    "storage",
				"path":    "/mnt/backup",
				"mounted": true,
			},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("mount-backup", checks.CheckTypeStorage, checks.Result{
		Check:     "mount-backup",
		Condition: true,
		Message:   "/mnt/backup mounted as expected",
		Data: map[string]any{
			checks.DataKeyPath:       "/mnt/backup",
			checks.DataKeyMounted:    true,
			checks.DataKeyMountPoint: "/mnt/backup",
			checks.DataKeyDevice:     "server:/backup",
			checks.DataKeyFSType:     "nfs4",
			checks.DataKeyOptions:    "rw,hard",
		},
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)

	watches := b.Watches(context.Background())
	if len(watches) != 1 {
		t.Fatalf("got %d watches, want 1: %+v", len(watches), watches)
	}
	w := watches[0]
	if w.State != TargetStateOK {
		t.Fatalf("state = %q, want ok", w.State)
	}
	if w.Summary != "/mnt/backup: mounted on nfs4" {
		t.Fatalf("summary = %q", w.Summary)
	}
	if w.Storage == nil || !w.Storage.Mounted || w.Storage.MountPoint != "/mnt/backup" || w.Storage.FileSystem != "nfs4" {
		t.Fatalf("storage info = %+v", w.Storage)
	}
	if w.Storage.TotalBytes != 0 || w.Storage.FreeBytes != 0 {
		t.Fatalf("mount-only storage usage fields = %+v, want unset", w.Storage)
	}
}

func TestWebBackendStorageMountedExpectationProjectsSnapshot(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-boot-desktop": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/var/spool/boot_desktop",
				"mounted":  true,
				"free_pct": map[string]any{"op": "<", "value": 10},
			},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("storage-boot-desktop", checks.CheckTypeStorage, checks.Result{
		Check:     "storage-boot-desktop",
		OK:        true,
		Condition: true,
		Message:   "/var/spool/boot_desktop is not mounted",
		Data: map[string]any{
			checks.DataKeyPath:    "/var/spool/boot_desktop",
			checks.DataKeyMounted: false,
		},
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)

	watches := b.Watches(context.Background())
	if len(watches) != 1 {
		t.Fatalf("got %d watches, want 1: %+v", len(watches), watches)
	}
	w := watches[0]
	if w.State != TargetStateFailed {
		t.Fatalf("state = %q, want failed", w.State)
	}
	if w.Summary != "/var/spool/boot_desktop: not mounted" {
		t.Fatalf("summary = %q", w.Summary)
	}
	if w.Storage == nil {
		t.Fatal("storage info missing")
	}
	if w.Storage.Mounted || w.Storage.MountPoint != "" || w.Storage.Device != "" {
		t.Fatalf("storage info = %+v, want not mounted with no parent mount", w.Storage)
	}
}

func TestWebBackendNotifiersExposeEnabledState(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		"notifiers": map[string]any{
			"muted": map[string]any{"enabled": false, "type": "slack", "webhook": "https://hooks.example/x"},
			"ops":   map[string]any{"type": "email", "dsn": "smtp://x", "from": "x@y", "to": []any{"a@b"}},
		},
		"watches": map[string]any{
			"disk": map[string]any{
				"check": map[string]any{"type": "storage", "path": "/"},
				"then":  map[string]any{"notify": []any{"ops"}},
			},
		},
	}}}
	b, warns := NewWebBackend(t.Context(), cfg, Deps{})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	got := b.Notifiers(context.Background())
	if len(got) != 4 {
		t.Fatalf("notifiers = %+v, want 4 entries", got)
	}
	byName := map[string]web.Notifier{}
	for _, n := range got {
		byName[n.Name] = n
	}
	if !byName["ops"].Enabled {
		t.Fatalf("ops should default enabled: %+v", byName["ops"])
	}
	if byName["muted"].Enabled {
		t.Fatalf("muted should be disabled: %+v", byName["muted"])
	}
	if byName["ops"].Summary != "a@b" || byName["ops"].UsedBy != 1 {
		t.Fatalf("ops summary/usage = %+v, want a@b and used_by 1", byName["ops"])
	}
	if byName["muted"].Summary != "hooks.example" {
		t.Fatalf("muted summary = %q, want hooks.example", byName["muted"].Summary)
	}
	if !byName["tty"].Enabled || byName["tty"].Summary != "all active terminals" || byName["tty"].UsedBy != 0 {
		t.Fatalf("tty notifier metadata = %+v", byName["tty"])
	}
	if !byName["wall"].Enabled || byName["wall"].Summary != "all active terminals" || byName["wall"].UsedBy != 0 {
		t.Fatalf("wall notifier metadata = %+v", byName["wall"])
	}
}

// A watch with `metrics:` has its actions inside each metric.
func TestWebBackendListsTheActionsOfEachMetric(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{"uplink": map[string]any{
		"check": map[string]any{"type": "net", "interface": "eth0"},
		"metrics": map[string]any{
			"errors": map[string]any{"delta": map[string]any{"op": ">", "value": 100}, "then": map[string]any{"notify": []any{"ops"}}},
			"state": map[string]any{"expect": "down", "then": map[string]any{
				"notify": []any{"ops", "tty"}, "hook": map[string]any{"command": []any{"/usr/local/bin/net-state.sh"}},
			}},
		},
	}})
	cfg.Global.Raw["notifiers"] = map[string]any{"ops": map[string]any{"type": "email", "to": "ops@example.com"}}
	b, warnings := NewWebBackend(t.Context(), cfg, Deps{})
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	got := b.Watches(t.Context())[0]
	if !slices.Equal(got.Notifiers, []string{"ops", "tty"}) || got.NotifierCount != 2 || !got.HasHook ||
		!slices.Equal(got.HookCommand, []string{"/usr/local/bin/net-state.sh"}) {
		t.Fatalf("notifiers = %v (%d), hook = %v %v; want ops and tty, and the state hook", got.Notifiers, got.NotifierCount, got.HasHook, got.HookCommand)
	}
	for _, n := range b.Notifiers(t.Context()) {
		if n.Name == "ops" && n.UsedBy != 1 {
			t.Fatalf("ops used_by = %d, want 1 watch", n.UsedBy)
		}
	}
}

func TestWebBackendTestNotifier(t *testing.T) {
	n := &fakeNotifier{name: "ops"}
	var events []Event
	b := &WebBackend{
		notifiers:        map[string]*webNotifier{"ops": {name: "ops", enabled: true}},
		notifierRegistry: map[string]notify.Notifier{"ops": n},
		defaultTimeout:   time.Second,
		emit:             func(e Event) { events = append(events, e) },
	}
	result := b.TestNotifier(context.Background(), "ops")
	if !result.OK || result.Message != "test notification sent to ops" {
		t.Fatalf("TestNotifier result = %+v", result)
	}
	if len(n.msgs) != 1 || n.msgs[0].Subject != notify.TestSubject {
		t.Fatalf("notifier messages = %+v", n.msgs)
	}
	if len(events) != 1 || events[0].Kind != eventKindNotify || events[0].Action != eventActionNotifierTest {
		t.Fatalf("events = %+v", events)
	}
}

func TestWebBackendTestNotifierRejectsDisabledAndUnavailable(t *testing.T) {
	b := &WebBackend{notifiers: map[string]*webNotifier{
		"muted":  {name: "muted", enabled: false},
		"broken": {name: "broken", enabled: true},
	}}
	if result := b.TestNotifier(context.Background(), "muted"); result.OK || !strings.Contains(result.Message, "disabled") {
		t.Fatalf("disabled result = %+v", result)
	}
	if result := b.TestNotifier(context.Background(), "broken"); result.OK || !strings.Contains(result.Message, "unavailable") {
		t.Fatalf("unavailable result = %+v", result)
	}
}

func TestWebBackendExpandWatchExpands(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
	}{
		{"configured path and size", false},
		{"ignores dry-run for manual command", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watch := map[string]any{
				"check": map[string]any{
					"type":     "storage",
					"path":     "/data/app",
					"used_pct": map[string]any{"op": ">=", "value": 90},
				},
				"then": map[string]any{"expand": map[string]any{"by": "5G"}},
			}
			if tc.dryRun {
				watch["dry_run"] = true
			}
			cfg := cfgWithWatches(map[string]any{"storage-data": watch})
			exp := &fakeExpander{res: volume.Result{VG: "vg0", LV: "data", GrewBytes: 5 << 30}}
			var events []Event
			b, warns := NewWebBackend(t.Context(), cfg, Deps{
				VolumeExpander:   exp,
				Runtime:          t.TempDir(),
				OperationTimeout: time.Second,
				Emit:             func(e Event) { events = append(events, e) },
			})
			if len(warns) != 0 {
				t.Fatalf("unexpected warnings: %v", warns)
			}

			res := b.ExpandWatch(context.Background(), "storage-data", "")
			if !res.OK {
				t.Fatalf("ExpandWatch = %+v, want success", res)
			}
			if !slices.Equal(exp.calls, []string{"/data/app:5368709120"}) {
				t.Fatalf("expand calls = %v, want configured path and 5G", exp.calls)
			}
			if len(events) != 1 || events[0].Watch != "storage-data" || events[0].Kind != eventKindExpand || events[0].Action != eventActionExpand || events[0].Status != eventStatusOK {
				t.Fatalf("events = %+v, want successful expand event", events)
			}
		})
	}
}

// An admin may choose the growth only within expand_control.max; without a
// size the manual expand grows by then.expand.by. Every refusal is audited and
// never reaches the expander.
func TestWebBackendExpandWatchChosenSize(t *testing.T) {
	storageCheck := map[string]any{"type": "storage", "path": "/data/app", "used_pct": map[string]any{"op": ">=", "value": 90}}
	cfg := cfgWithWatches(map[string]any{
		"configured": map[string]any{"check": storageCheck, "then": map[string]any{"expand": map[string]any{"by": "5G"}}},
		"chosen": map[string]any{
			"check":          storageCheck,
			"then":           map[string]any{"expand": map[string]any{"by": "5G"}},
			"expand_control": map[string]any{"max": "20G"},
		},
		"chosen-only": map[string]any{"check": storageCheck, "expand_control": map[string]any{"max": "20G"}},
	})
	for _, tc := range []struct {
		name, watch, by string
		wantCall        string
		wantRefusal     string
	}{
		{name: "configured size", watch: "chosen", wantCall: "/data/app:5368709120"},
		{name: "chosen size", watch: "chosen", by: "10G", wantCall: "/data/app:10737418240"},
		{name: "chosen size at max", watch: "chosen-only", by: "20G", wantCall: "/data/app:21474836480"},
		{name: "over max", watch: "chosen", by: "21G", wantRefusal: "over the 20 GiB expand_control.max"},
		{name: "unitless size", watch: "chosen", by: "10", wantRefusal: "must be a positive size"},
		{name: "zero size", watch: "chosen", by: "0G", wantRefusal: "must be a positive size"},
		{name: "no control", watch: "configured", by: "10G", wantRefusal: "has no expand_control.max"},
		{name: "control without size", watch: "chosen-only", wantRefusal: "choose one up to 20 GiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp := &fakeExpander{res: volume.Result{VG: "vg0", LV: "data", GrewBytes: 1 << 30}}
			var events []Event
			b, warns := NewWebBackend(t.Context(), cfg, Deps{
				VolumeExpander: exp, Runtime: t.TempDir(), OperationTimeout: time.Second,
				Emit: func(e Event) { events = append(events, e) },
			})
			if len(warns) != 0 {
				t.Fatalf("unexpected warnings: %v", warns)
			}
			res := b.ExpandWatch(context.Background(), tc.watch, tc.by)
			if tc.wantRefusal != "" {
				if res.OK || !strings.Contains(res.Message, tc.wantRefusal) || len(exp.calls) != 0 {
					t.Fatalf("ExpandWatch = %+v calls=%v, want refusal %q", res, exp.calls, tc.wantRefusal)
				}
				if len(events) != 1 || events[0].Kind != eventKindExpandSkipped || events[0].Status != eventStatusBlocked {
					t.Fatalf("events = %+v, want one blocked expand", events)
				}
				return
			}
			if !res.OK || !slices.Equal(exp.calls, []string{tc.wantCall}) {
				t.Fatalf("ExpandWatch = %+v calls=%v, want %s", res, exp.calls, tc.wantCall)
			}
		})
	}

	b, _ := NewWebBackend(t.Context(), cfg, Deps{VolumeExpander: &fakeExpander{}, Runtime: t.TempDir()})
	views := map[string]*web.WatchExpand{}
	for _, w := range b.Watches(t.Context()) {
		views[w.Name] = w.Expand
	}
	if got := views["chosen"]; got == nil || got.ByBytes != 5<<30 || got.MaxBytes != 20<<30 {
		t.Fatalf("chosen expand view = %+v", got)
	}
	if got := views["chosen-only"]; got == nil || got.ByBytes != 0 || got.MaxBytes != 20<<30 {
		t.Fatalf("chosen-only expand view = %+v", got)
	}
	if got := views["configured"]; got == nil || got.MaxBytes != 0 {
		t.Fatalf("configured expand view = %+v", got)
	}
}

// blockingExpander holds the first expansion until released, so a test can
// issue a second one while the first is still growing the volume. Later calls
// return at once so an unserialized expansion fails the test instead of hanging.
type blockingExpander struct {
	mu       sync.Mutex
	calls    int
	entered  chan struct{}
	released chan struct{}
}

func (e *blockingExpander) ExpandPath(context.Context, string, int64) (volume.Result, error) {
	e.mu.Lock()
	e.calls++
	first := e.calls == 1
	e.mu.Unlock()
	if first {
		e.entered <- struct{}{}
		<-e.released
	}
	return volume.Result{VG: "vg0", LV: "data", GrewBytes: 5 << 30}, nil
}

func (e *blockingExpander) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func expandTestConfig() *config.Config {
	return cfgWithWatches(map[string]any{"storage-data": map[string]any{
		"check": map[string]any{
			"type":     "storage",
			"path":     "/data/app",
			"used_pct": map[string]any{"op": ">=", "value": 90},
		},
		"then": map[string]any{"expand": map[string]any{"by": "5G"}},
	}})
}

// A second expansion of the same path while the first is still running is
// refused: each would resolve the VG free space on its own and grow the
// volume by expand.by again. The automatic then.expand shares the same lock.
func TestWebBackendExpandWatchRefusesConcurrentExpansion(t *testing.T) {
	exp := &blockingExpander{entered: make(chan struct{}, 1), released: make(chan struct{})}
	deps := Deps{VolumeExpander: exp, Runtime: t.TempDir(), OperationTimeout: 10 * time.Second}
	var eventsMu sync.Mutex
	var events []Event
	deps.Emit = func(e Event) {
		eventsMu.Lock()
		events = append(events, e)
		eventsMu.Unlock()
	}
	b, warns := NewWebBackend(t.Context(), expandTestConfig(), deps)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	first := make(chan web.ActionResult, 1)
	go func() { first <- b.ExpandWatch(context.Background(), "storage-data", "") }()
	<-exp.entered

	second := b.ExpandWatch(context.Background(), "storage-data", "")
	if second.OK || !strings.Contains(second.Message, "already in progress") {
		close(exp.released)
		t.Fatalf("second ExpandWatch = %+v, want in-progress refusal", second)
	}

	var auto []Event
	w := &Watch{
		Name:      "storage-data",
		CheckType: checks.CheckTypeStorage,
		Check:     stubCheck{name: "storage", ok: true, data: map[string]any{"path": "/data/app"}},
		Expand:    &ExpandSpec{By: 5 << 30},
		Expander:  configuredVolumeExpander(deps),
		Emission:  emission.Policy{Events: emission.ModeEveryCycle},
		Policy:    rules.Policy{Cooldown: time.Hour},
		Emit:      func(e Event) { auto = append(auto, e) },
	}
	w.RunCycle(context.Background())
	if !hasEventKind(auto, eventKindExpandSkipped) || hasEventKind(auto, eventKindExpandFailed) {
		t.Fatalf("automatic expand events = %+v, want expand-skipped while the manual one runs", auto)
	}

	close(exp.released)
	if res := <-first; !res.OK {
		t.Fatalf("first ExpandWatch = %+v, want success", res)
	}
	if got := exp.callCount(); got != 1 {
		t.Fatalf("expander calls = %d, want only the first expansion", got)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	if !slices.ContainsFunc(events, func(e Event) bool {
		return e.Kind == eventKindExpandSkipped && e.Status == eventStatusBlocked
	}) {
		t.Fatalf("web events = %+v, want a blocked expand-skipped event", events)
	}
}

func TestWebBackendExpandWatchRejectsUnconfiguredAction(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-data": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/data/app",
				"used_pct": map[string]any{"op": ">=", "value": 90},
			},
			"then": map[string]any{"notify": []any{"ops"}},
		},
	})
	exp := &fakeExpander{res: volume.Result{VG: "vg0", LV: "data", GrewBytes: 5 << 30}}
	b, warns := NewWebBackend(t.Context(), cfg, Deps{VolumeExpander: exp, OperationTimeout: time.Second})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	res := b.ExpandWatch(context.Background(), "storage-data", "")
	if res.OK || !strings.Contains(res.Message, "no then.expand") {
		t.Fatalf("ExpandWatch = %+v, want missing expand rejection", res)
	}
	if len(exp.calls) != 0 {
		t.Fatalf("expand must not run without then.expand, calls=%v", exp.calls)
	}
}

func TestWebBackendStorageWatchProjectsSnapshotErrors(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"storage-data": map[string]any{
			"check": map[string]any{
				"type":     "storage",
				"path":     "/data",
				"free_pct": map[string]any{"op": "<", "value": 15},
			},
			"then": map[string]any{"notify": []any{"ops"}},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("storage-data", checks.CheckTypeStorage, checks.Result{
		Check:     "storage-data",
		Condition: true,
		Message:   "statfs /data: statfs failed",
		Data: map[string]any{
			checks.DataKeyPath:             "/data",
			checks.DataKeySampleError:      "statfs failed",
			checks.DataKeyMountSampleError: "mount table failed",
		},
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)

	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].Storage == nil {
		t.Fatalf("watch storage info = %+v", watches)
	}
	if watches[0].Storage.SampleError != "statfs failed" || watches[0].Storage.MountSampleError != "mount table failed" {
		t.Fatalf("storage errors = %+v", watches[0].Storage)
	}
	if !strings.Contains(watches[0].Summary, "statfs failed") {
		t.Fatalf("summary = %q, want statfs error", watches[0].Summary)
	}
}

func TestWebBackendDetailAtTimestamp(t *testing.T) {
	t0 := time.Date(2026, 6, 7, 12, 30, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	snaps := NewSnapshots()
	snaps.now = func() time.Time { return t0 }
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"fast": {Check: "fast", OK: true},
		"slow": {Check: "slow", OK: true},
	}, map[string]bool{"fast": true, "slow": true}, map[string]string{"fast": "tcp", "slow": "http"})

	snaps.now = func() time.Time { return t1 }
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"fast": {Check: "fast", OK: true},
		"slow": {Check: "slow", OK: true, Message: "cached"},
	}, map[string]bool{"fast": true}, map[string]string{"fast": "tcp", "slow": "http"})

	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {
				checkNames: []string{"fast", "slow", "new"},
				checkTypes: map[string]string{"fast": "tcp", "slow": "http", "new": "command"},
			},
		},
		snapshots: snaps,
		now:       func() time.Time { return t1 },
	}

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	byName := map[string]struct {
		ran bool
		at  string
	}{}
	for _, c := range detail.Checks {
		byName[c.Name] = struct {
			ran bool
			at  string
		}{c.Ran, c.At}
	}
	wantT1 := t1.UTC().Format(time.RFC3339)
	wantT0 := t0.UTC().Format(time.RFC3339)
	if !byName["fast"].ran || byName["fast"].at != wantT1 {
		t.Fatalf("fast = %+v, want ran=true at=%s", byName["fast"], wantT1)
	}
	if byName["slow"].ran || byName["slow"].at != wantT0 {
		t.Fatalf("cached slow = %+v, want ran=false at=%s", byName["slow"], wantT0)
	}
	if byName["new"].ran || byName["new"].at != "" {
		t.Fatalf("unobserved new = %+v", byName["new"])
	}
}

func TestWebBackendIncludesDisabledServices(t *testing.T) {
	// NewWebBackend (and thus the web list) must include services that have
	// `enabled: false` so they are visible in the dashboard for the operator
	// to know they exist and can be activated (by editing config + reload).
	b := &WebBackend{
		order: []string{"mysql", "web"},
		entries: map[string]*webEntry{
			"mysql": {displayName: "MySQL", category: "database", unit: "mysqld", backend: string(servicemgr.BackendSystemd), disabled: true},
			"web": {
				displayName: "Web",
				category:    "frontend",
				unit:        "nginx",
				backend:     string(servicemgr.BackendSystemd),
				status:      func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
			},
		},
	}

	svcs := b.Services(context.Background())
	if len(svcs) != 2 {
		t.Fatalf("got %d services, want 2 (including the disabled one)", len(svcs))
	}
	byName := map[string]web.Service{}
	for _, s := range svcs {
		byName[s.Name] = s
	}

	dis := byName["mysql"]
	if dis.Enabled || dis.Status != "disabled" || dis.State != TargetStateDisabled || dis.Monitored {
		t.Fatalf("disabled service = %+v, want Enabled=false, Status=disabled, State=disabled, Monitored=false", dis)
	}
	if dis.Category != "database" {
		t.Fatalf("disabled service category = %q, want database", dis.Category)
	}

	en := byName["web"]
	if !en.Enabled || en.Status == "disabled" || en.State != TargetStateMonitored || !en.Monitored {
		t.Fatalf("normal service = %+v, want Enabled=true, State=monitored, Monitored=true", en)
	}
	if en.Category != "frontend" {
		t.Fatalf("normal service category = %q, want frontend", en.Category)
	}

	// Detail for disabled should succeed (returns basic info) but have no checks etc.
	d, ok := b.Detail(context.Background(), "mysql")
	if !ok || d.Name != "mysql" || d.Enabled {
		t.Fatalf("detail for disabled: ok=%v d=%+v", ok, d)
	}
	if len(d.Checks) != 0 {
		t.Fatalf("disabled detail should not expose checks")
	}

	// Operate must be rejected for disabled
	res := b.Operate(context.Background(), "mysql", string(rules.ActionRestart), web.OperateOpts{})
	if res.OK {
		t.Fatal("operate on disabled must fail")
	}
	if res.Message == "" || !strings.Contains(res.Message, "disabled") {
		t.Fatalf("operate error message should mention disabled: %q", res.Message)
	}

	// Preflight on disabled should not be found (no engine)
	if _, ok := b.Preflight(context.Background(), "mysql"); ok {
		t.Fatal("preflight on disabled should not succeed")
	}
}

// can_pause follows the engine: only a backend that wired a pause verb
// (libvirt domain, Docker container) offers the toggle.
func TestWebBackendExposesPauseCapability(t *testing.T) {
	status := func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil }
	b := &WebBackend{
		order: []string{"vm", "web"},
		entries: map[string]*webEntry{
			"vm":  {unit: "vm", backend: string(servicemgr.BackendLibvirt), status: status, engine: operation.Engine{PauseFunc: func(context.Context) error { return nil }}},
			"web": {unit: "nginx", backend: string(servicemgr.BackendSystemd), status: status},
		},
		emit: func(Event) {},
	}
	got := map[string]bool{}
	for _, svc := range b.Services(context.Background()) {
		got[svc.Name] = svc.CanPause
	}
	if !got["vm"] || got["web"] {
		t.Fatalf("can_pause = %v, want vm only", got)
	}
}

func TestWebBackendReloadUnsupportedIsExposedAndBlocked(t *testing.T) {
	var events []Event
	b := &WebBackend{
		order: []string{"acpid"},
		entries: map[string]*webEntry{
			"acpid": {
				displayName: "ACPI Daemon",
				category:    "hardware",
				unit:        "acpid",
				backend:     string(servicemgr.BackendOpenRC),
				status:      func(context.Context) (servicemgr.Status, error) { return servicemgr.StatusActive, nil },
				canReload:   false,
			},
		},
		emit: func(e Event) { events = append(events, e) },
	}

	svcs := b.Services(context.Background())
	if len(svcs) != 1 {
		t.Fatalf("services = %+v, want one", svcs)
	}
	if svcs[0].Name != "acpid" || svcs[0].CanReload {
		t.Fatalf("service reload support = %+v, want acpid CanReload=false", svcs[0])
	}

	res := b.Operate(context.Background(), "acpid", "reload", web.OperateOpts{})
	if res.OK || !strings.Contains(res.Message, "does not support reload") {
		t.Fatalf("reload result = %+v, want unsupported reload error", res)
	}
	if len(events) != 1 || events[0].Kind != eventKindError || events[0].Action != eventActionReload {
		t.Fatalf("events = %+v, want one reload error event", events)
	}
}

func TestWebBackendReloadSupportedByInitBackend(t *testing.T) {
	cfg := &config.Config{
		ServiceNames: []string{"nginx"},
		Services: map[string]*config.Document{
			"nginx": {Name: "nginx", Body: map[string]any{
				"name":    "nginx",
				"service": "nginx",
			}},
		},
	}

	b, warns := NewWebBackend(t.Context(), cfg, Deps{
		Backend: servicemgr.BackendOpenRC,
		Manager: fakeManager{},
	})
	if len(warns) != 0 {
		t.Fatalf("NewWebBackend warnings = %v, want none", warns)
	}
	svcs := b.Services(context.Background())
	if len(svcs) != 1 {
		t.Fatalf("services = %+v, want one", svcs)
	}
	if svcs[0].Name != "nginx" || !svcs[0].CanReload {
		t.Fatalf("service reload support = %+v, want nginx CanReload=true from init backend", svcs[0])
	}
}

type mutableReloadManager struct {
	fakeManager
	supported *bool
	reloads   *int
}

func (m mutableReloadManager) Reload(context.Context, string) error {
	(*m.reloads)++
	return nil
}

func (m mutableReloadManager) SupportsReload(context.Context, string) (bool, error) {
	return *m.supported, nil
}

func TestWebBackendReloadRechecksLiveCapability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		supported := false
		reloads := 0
		cfg := &config.Config{
			ServiceNames: []string{"nginx"},
			Services: map[string]*config.Document{
				"nginx": {Name: "nginx", Body: map[string]any{
					"name":    "nginx",
					"service": "nginx",
				}},
			},
		}
		b, warns := NewWebBackend(t.Context(), cfg, Deps{
			Backend: servicemgr.BackendOpenRC,
			Manager: mutableReloadManager{supported: &supported, reloads: &reloads},
			Runtime: t.TempDir(),
		})
		if len(warns) != 0 {
			t.Fatalf("NewWebBackend warnings = %v, want none", warns)
		}
		if b.Services(t.Context())[0].CanReload {
			t.Fatal("CanReload = true before backend capability appeared")
		}

		supported = true
		result := b.Operate(t.Context(), "nginx", string(rules.ActionReload), web.OperateOpts{})
		if !result.OK || reloads != 1 {
			t.Fatalf("reload result = %+v, reloads = %d; want live capability to permit one reload", result, reloads)
		}
		if !b.Services(t.Context())[0].CanReload {
			t.Fatal("CanReload stayed stale after the live capability check succeeded")
		}
	})
}

func TestWebBackendApplicationsStartingUnsettled(t *testing.T) {
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingAppKey("git")})

	b := &WebBackend{
		cfg: &config.Config{
			AppNames: []string{"git"},
			Apps: map[string]*config.Document{
				"git": {Body: map[string]any{"name": "git", "display_name": "Git"}},
			},
		},
		settling: settling,
	}

	apps := b.loadApplications(context.Background())
	if len(apps) != 1 {
		t.Fatalf("unsettled apps = %+v, want one placeholder", apps)
	}
	if apps[0].State != TargetStateStarting || apps[0].Name != "git" {
		t.Fatalf("unsettled app = %+v, want git starting", apps[0])
	}

	settling.MarkObserved(SettlingAppKey("git"))
	apps = b.loadApplications(context.Background())
	for _, a := range apps {
		if a.State == TargetStateStarting {
			t.Fatalf("settled app still starting: %+v", a)
		}
	}
}

// The inventory cache must not freeze startup placeholders for its whole TTL:
// once the app's first cycle has observed it, the next poll shows its report.
func TestWebBackendApplicationsCacheSkipsStartingPlaceholders(t *testing.T) {
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingAppKey("git")})
	samples := NewArtifactSamples()
	now := time.Unix(1000, 0)
	b := &WebBackend{
		cfg: &config.Config{
			AppNames: []string{"git"},
			Apps: map[string]*config.Document{
				"git": {Body: map[string]any{"name": "git", "display_name": "Git"}},
			},
		},
		settling:        settling,
		artifactSamples: samples,
		now:             func() time.Time { return now },
	}

	if apps := b.Applications(context.Background()); len(apps) != 1 || apps[0].State != TargetStateStarting {
		t.Fatalf("unsettled apps = %+v, want git starting", apps)
	}

	samples.StoreAppReport("git", appinspect.Report{Name: "git", Installed: true, OK: true, Version: "2.45.0", Status: "ok"})
	settling.MarkObserved(SettlingAppKey("git"))
	now = now.Add(30 * time.Second)
	apps := b.Applications(context.Background())
	if len(apps) != 1 || apps[0].State != TargetStateOK || apps[0].Version != "2.45.0" {
		t.Fatalf("observed apps = %+v, want git ok 2.45.0 instead of the cached placeholder", apps)
	}
}

func TestWebBackendStartingStateUnsettled(t *testing.T) {
	settling := NewSettling(nil)
	settling.Reset([]string{SettlingServiceKey("web"), SettlingWatchKey("disk")})

	b := &WebBackend{
		order: []string{"web"},
		entries: map[string]*webEntry{
			"web": {
				displayName: "Web",
				status: func(context.Context) (servicemgr.Status, error) {
					return servicemgr.StatusInactive, nil
				},
			},
		},
		watchOrder: []string{"disk"},
		watches: map[string]*webWatch{
			"disk": {name: "disk", checkType: "storage"},
		},
		settling: settling,
	}

	svcs := b.Services(context.Background())
	if len(svcs) != 1 || svcs[0].State != TargetStateStarting {
		t.Fatalf("unsettled service = %+v, want state starting", svcs[0])
	}
	watches := b.Watches(context.Background())
	if len(watches) != 1 || watches[0].State != TargetStateStarting {
		t.Fatalf("unsettled watch = %+v, want state starting", watches[0])
	}

	settling.MarkObserved(SettlingServiceKey("web"))
	settling.MarkObserved(SettlingWatchKey("disk"))

	svcs = b.Services(context.Background())
	if svcs[0].State != TargetStateFailed {
		t.Fatalf("settled inactive service = %+v, want state failed", svcs[0])
	}
	watches = b.Watches(context.Background())
	if watches[0].State != TargetStateOK {
		t.Fatalf("settled healthy watch = %+v, want state ok", watches[0])
	}
}

// TestWatchSnapshotsFeedHeavyProbeView verifies that /api/watches renders
// expensive disk checks from daemon-cycle snapshots and never starts hdparm/smart
// from the web handler.
func TestWatchSnapshotsFeedHeavyProbeView(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	runner := &execxtest.Runner{}
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	b := &WebBackend{
		watchOrder: []string{"disk"},
		watches: map[string]*webWatch{
			"disk": {
				name:      "disk",
				checkType: checks.CheckTypeHdparm,
				interval:  time.Hour,
				check: map[string]any{
					checks.CheckKeyType:   checks.CheckTypeHdparm,
					checks.CheckKeyDevice: "/dev/sda",
					"read": map[string]any{
						checks.CheckKeyOp:    "<",
						checks.CheckKeyValue: 100,
					},
				},
			},
		},
		watchSnapshots: snapshots,
		execRunner:     runner,
		now:            func() time.Time { return now },
	}

	// Cold heavy probes are not run by the web handler.
	ws := b.Watches(context.Background())
	if len(ws) != 1 || strings.Contains(ws[0].Summary, "hdparm") {
		t.Fatalf("cold Watches() = %+v, want no hdparm summary", ws)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("cold heavy probe ran %d commands, want 0", len(runner.Calls()))
	}

	publishWatchFor(snapshots, b.watches["disk"], checks.Result{
		Check:     "disk",
		Condition: true,
		Message:   "hdparm /dev/sda read=500.0 MB/s",
		Data: map[string]any{
			checks.DataKeyDevice: "/dev/sda",
			"read":               500.0,
		},
	})
	ws = b.Watches(context.Background())
	if len(ws) != 1 || !strings.Contains(ws[0].Summary, "hdparm") || readingByField(ws[0].Readings, "read").Value == "" {
		t.Fatalf("snapshot Watches() = %+v, want hdparm summary/readings", ws)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("snapshot heavy probe ran %d commands, want 0", len(runner.Calls()))
	}
}

func TestWebBackendWatchSampleState(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	result := checks.Result{
		Check:   "firewall",
		OK:      true,
		Message: "firewall nft has 3 rules",
		Data: map[string]any{
			checks.DataKeyBackend: checks.FirewallBackendNftables,
			checks.DataKeyRules:   3,
		},
	}
	tests := []struct {
		name           string
		age            time.Duration
		publish        bool
		previousTarget bool
		monitorMode    string
		wantState      string
		wantSample     string
		wantReading    bool
	}{
		{name: "awaiting first sample", wantState: TargetStateCollecting, wantSample: web.WatchSampleStateCollecting},
		{name: "fresh sample", age: time.Minute, publish: true, wantState: TargetStateOK, wantSample: web.WatchSampleStateFresh, wantReading: true},
		{name: "stale sample", age: 2*time.Minute + time.Nanosecond, publish: true, wantState: TargetStateStale, wantSample: web.WatchSampleStateStale},
		{name: "previous target", age: time.Minute, publish: true, previousTarget: true, wantState: TargetStateCollecting, wantSample: web.WatchSampleStateCollecting},
		{name: "paused watch", age: 2*time.Minute + time.Nanosecond, publish: true, monitorMode: config.MonitorDisabled, wantState: TargetStateDisabled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshots := NewWatchSnapshots()
			snapshots.now = func() time.Time { return now.Add(-tt.age) }
			w := &webWatch{
				name: "firewall", checkType: checks.CheckTypeFirewallRules, interval: time.Minute,
				monitorMode: tt.monitorMode,
				check:       map[string]any{checks.CheckKeyType: checks.CheckTypeFirewallRules},
			}
			if tt.publish {
				if tt.previousTarget {
					w.configID = "new-device"
					snapshots.publishConfigured(w.name, w.checkType, result, "old-device")
				} else {
					publishWatchFor(snapshots, w, result)
				}
			}
			b := &WebBackend{
				watchOrder:     []string{"firewall"},
				watches:        map[string]*webWatch{"firewall": w},
				watchSnapshots: snapshots,
				now:            func() time.Time { return now },
			}

			watches := b.Watches(context.Background())
			if len(watches) != 1 {
				t.Fatalf("Watches() = %+v, want one watch", watches)
			}
			got := watches[0]
			if got.State != tt.wantState || got.SampleState != tt.wantSample {
				t.Fatalf("watch state/sample = %q/%q, want %q/%q", got.State, got.SampleState, tt.wantState, tt.wantSample)
			}
			if (len(got.Readings) > 0) != tt.wantReading {
				t.Fatalf("watch readings = %+v, want present=%v", got.Readings, tt.wantReading)
			}
			if tt.previousTarget {
				if got.LastCheckedAt != "" {
					t.Fatalf("previous target last checked = %q, want empty", got.LastCheckedAt)
				}
			} else if tt.publish && got.LastCheckedAt != now.Add(-tt.age).Format(time.RFC3339) {
				t.Fatalf("last checked = %q, want %q", got.LastCheckedAt, now.Add(-tt.age).Format(time.RFC3339))
			}
		})
	}
}

func TestWebBackendWatchIgnoresRemovedMetricSnapshot(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("uplink", checks.CheckTypeICMP, checks.Result{
		Check: "uplink",
		Data: map[string]any{
			checks.DataKeyMetric: checks.NetMetricState,
			checks.DataKeyValue:  checks.NetStateUp,
		},
	})
	b := &WebBackend{
		watchOrder: []string{"uplink"},
		watches: map[string]*webWatch{
			"uplink": {
				name: "uplink", checkType: checks.CheckTypeICMP, interval: time.Minute,
				metrics: map[string]any{checks.IcmpMetricLatency: map[string]any{}},
			},
		},
		watchSnapshots: snapshots,
		now:            func() time.Time { return now },
	}

	watch := b.Watches(context.Background())[0]
	if watch.LastCheckedAt != "" || watch.SampleState != web.WatchSampleStateCollecting || watch.State != TargetStateCollecting {
		t.Fatalf("watch with only a removed metric snapshot = %+v, want collecting without last check", watch)
	}
}

func TestWatchDashboardViewNeverRunsLiveFallback(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	runner := &execxtest.Runner{}
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	b := &WebBackend{
		watchOrder: []string{"fw"},
		watches: map[string]*webWatch{
			"fw": {
				name:      "fw",
				checkType: checks.CheckTypeFirewallRules,
				interval:  time.Minute,
				check: map[string]any{
					checks.CheckKeyType:     checks.CheckTypeFirewallRules,
					checks.CheckKeyMinRules: 2,
				},
			},
		},
		execRunner: runner,
		now:        func() time.Time { return now },
	}

	ws := b.Watches(context.Background())
	if len(ws) != 1 || strings.Contains(ws[0].Summary, "firewall") {
		t.Fatalf("cold Watches() = %+v, want no live firewall summary", ws)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("web watch view ran %d commands without snapshots, want 0", len(runner.Calls()))
	}

	b.watchSnapshots = snapshots
	publishWatchFor(snapshots, b.watches["fw"], checks.Result{
		Check:     "fw",
		OK:        true,
		Condition: false,
		Message:   "firewall nft has 3 rules",
		Data: map[string]any{
			checks.DataKeyBackend:  checks.FirewallBackendNftables,
			checks.DataKeyRules:    3,
			checks.DataKeyMinRules: 2,
		},
	})
	ws = b.Watches(context.Background())
	if len(ws) != 1 || !strings.Contains(ws[0].Summary, "firewall") || len(ws[0].Readings) != 3 {
		t.Fatalf("snapshot Watches() = %+v, want firewall summary/readings", ws)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("snapshot web watch view ran %d commands, want 0", len(runner.Calls()))
	}
}

func TestWatchSnapshotsFeedProcessView(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	b := &WebBackend{
		watchOrder: []string{"hot-workers"},
		watches: map[string]*webWatch{
			"hot-workers": {
				name:      "hot-workers",
				checkType: checks.CheckTypeProcess,
				interval:  time.Minute,
				check: map[string]any{
					checks.CheckKeyType: checks.CheckTypeProcess,
					checks.CheckKeyName: "apache2",
					checks.CheckKeyUser: "apache",
				},
			},
		},
		watchSnapshots: snapshots,
		now:            func() time.Time { return now },
	}

	ws := b.Watches(context.Background())
	if len(ws) != 1 || ws[0].Summary != "" || len(ws[0].Readings) != 0 {
		t.Fatalf("cold process Watches() = %+v, want no live process summary", ws)
	}
	publishWatchFor(snapshots, b.watches["hot-workers"], checks.Result{
		Check:   "hot-workers",
		OK:      true,
		Message: "process apache2 user apache: 2 matching processes, rss 300 B",
		Data: map[string]any{
			watchReadingFieldProcess:  "apache2",
			watchReadingFieldUser:     "apache",
			watchReadingFieldMatches:  2,
			checks.DataKeyPIDs:        "7, 42",
			watchReadingFieldRSS:      uint64(300),
			watchReadingFieldCPUTicks: uint64(50),
			metrics.MetricIO:          uint64(500),
		},
	})
	ws = b.Watches(context.Background())
	if len(ws) != 1 || !strings.Contains(ws[0].Summary, "2 matching processes") {
		t.Fatalf("snapshot process Watches() = %+v, want process summary", ws)
	}
	if got := readingByField(ws[0].Readings, checks.DataKeyPIDs).Value; got != "7, 42" {
		t.Fatalf("process pids reading = %q, want snapshot pids", got)
	}
}

func TestWatchSnapshotsFeedProcessPolicyView(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	b := &WebBackend{
		watchOrder: []string{"postgres-policy"},
		watches: map[string]*webWatch{
			"postgres-policy": {
				name:       "postgres-policy",
				checkType:  checks.CheckTypeProcessPolicy,
				interval:   time.Minute,
				fireOnFail: true,
				check: map[string]any{
					checks.CheckKeyType: checks.CheckTypeProcessPolicy,
					checks.CheckKeyUser: "postgres",
				},
			},
		},
		watchSnapshots: snapshots,
		now:            func() time.Time { return now },
	}

	publishWatchFor(snapshots, b.watches["postgres-policy"], checks.Result{
		Check:   "postgres-policy",
		OK:      false,
		Message: "process policy user postgres: pid 42 executable is not allowlisted (/usr/bin/bash)",
		Data: map[string]any{
			watchReadingFieldUser:        "postgres",
			watchReadingFieldMatches:     3,
			checks.DataKeyViolationCount: 1,
			checks.DataKeyPIDs:           "42",
			checks.DataKeyViolations:     "pid 42: executable is not allowlisted (/usr/bin/bash)",
		},
	})

	ws := b.Watches(context.Background())
	if len(ws) != 1 || ws[0].State != TargetStateFailed || !ws[0].FireOnFail {
		t.Fatalf("process policy watch = %+v, want failed health-style view", ws)
	}
	if got := readingByField(ws[0].Readings, checks.DataKeyViolationCount).Value; got != "1" {
		t.Fatalf("policy violation reading = %q, want 1", got)
	}
	if condition := ws[0].Conditions; len(condition) != 1 || condition[0].Field != checks.CheckKeyUser || condition[0].Value != "postgres" {
		t.Fatalf("policy conditions = %+v", condition)
	}
}

func TestWebBackendPropagatesCustomExecxRunnerToWatchHooks(t *testing.T) {
	// Minimal config with a watch that has a hook. The check is a simple command that always succeeds.
	cfgContent := `
engine:
  runtime: /tmp
paths:
  services: []

defaults:
  policy:
    cooldown: 1m
watches:
  test-hook-watch:
    check:
      type: command
      command: ["/bin/true"]
    then:
      hook:
        command: ["/bin/custom-web-hook", "web-alert"]
`
	globalPath := filepath.Join(t.TempDir(), "sermo.yml")
	if err := os.WriteFile(globalPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadTestConfig(t, globalPath)

	fake := &execxtest.Runner{}
	deps := Deps{
		Backend:        servicemgr.BackendSystemd,
		Manager:        fakeManager{},
		ExecxRunner:    fake,
		DefaultTimeout: time.Second,
		Now:            time.Now,
		Emit:           func(Event) {},
	}

	// NewWebBackend will internally call BuildWatches with the deps, propagating ExecxRunner
	// to the OSHookRunner for the watch.
	_, warnings := NewWebBackend(t.Context(), cfg, deps)
	if len(warnings) > 0 {
		t.Fatalf("NewWebBackend warnings: %v", warnings)
	}

	// To exercise the hook, we simulate a watch cycle. Since watches are built internally,
	// we use BuildWatches directly with same deps to get the watch and run it (this mirrors
	// what NewWebBackend does for watch part).
	watches, wwarns := BuildWatches(cfg, deps, 30*time.Second)
	if len(wwarns) != 0 || len(watches) != 1 {
		t.Fatalf("expected 1 watch, warnings=%v", wwarns)
	}
	w := watches[0]
	// Command check is health-style (FireOnFail=true by default), so success (OK=true) means !fired.
	// Override to force fire on success for this test (we only care about runner being called with env).
	w.FireOnFail = false
	w.RunCycle(context.Background())

	// The command check itself runs through Run; the hook is the only RunEnv call.
	hookCalls := slices.DeleteFunc(fake.Calls(), func(c execxtest.Call) bool { return c.Env == nil })
	if len(hookCalls) != 1 {
		t.Fatalf("expected 1 call to custom execx runner from web backend watch hook, got %d", len(hookCalls))
	}
	call := hookCalls[0]
	if call.Name != "/bin/custom-web-hook" || len(call.Args) != 1 || call.Args[0] != "web-alert" {
		t.Fatalf("wrong argv to custom runner: %s %v", call.Name, call.Args)
	}
	// Verify specific env from the watch (SERMO_WATCH and data from the command check result if any, plus type)
	hasWatch := false
	hasType := false
	for _, e := range call.Env {
		if e == "SERMO_WATCH=test-hook-watch" {
			hasWatch = true
		}
		if e == "SERMO_CHECK_TYPE=command" {
			hasType = true
		}
	}
	if !hasWatch || !hasType {
		t.Fatalf("custom runner via webbackend Deps did not receive expected SERMO_ env: %v", call.Env)
	}
}

// A state sensor must reach the dashboard tagged as such, so the detail table
// can label it active/inactive instead of ok/fail. The mode comes from
// configuration, not from the published result, so it is right on the first
// cycle and after a restart.
func TestWebBackendDetailCarriesReportingMode(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"backup": {Check: "backup", OK: false, Reports: checks.ReportsState, Message: "state absent"},
		"port":   {Check: "port", OK: true, Message: "connected"},
	}, map[string]bool{"backup": true, "port": true},
		map[string]string{"backup": "process", "port": "tcp"})

	b := webBackendWithEntry(snaps, []string{"backup", "port"}, map[string]string{"backup": "process", "port": "tcp"})
	b.entries["web"].checkReports = map[string]string{"backup": checks.ReportsState}

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	got := map[string]string{}
	for _, c := range detail.Checks {
		got[c.Name] = c.Reports
	}
	if got["backup"] != checks.ReportsState {
		t.Errorf("backup reports = %q, want %q", got["backup"], checks.ReportsState)
	}
	if got["port"] != "" {
		t.Errorf("port reports = %q, want empty for the default health semantics", got["port"])
	}
}

// A verdictless check reports no availability, so the detail must carry no SLA
// windows for it: an empty series renders as "n/a", while stale windows left
// over from before the mode was declared would keep implying uptime it never had.
func TestWebBackendDetailOmitsSLAForVerdictlessChecks(t *testing.T) {
	snaps := NewSnapshots()
	snaps.publishWithCheckTypes("web", map[string]checks.Result{
		"backup": {Check: "backup", OK: false, Reports: checks.ReportsState},
		"gauge":  {Check: "gauge", OK: true, Reports: checks.ReportsValue},
		"port":   {Check: "port", OK: true},
	}, map[string]bool{"backup": true, "gauge": true, "port": true},
		map[string]string{"backup": "process", "gauge": "sql", "port": "tcp"})

	b := webBackendWithEntry(snaps, []string{"backup", "gauge", "port"},
		map[string]string{"backup": "process", "gauge": "sql", "port": "tcp"})
	b.entries["web"].checkReports = map[string]string{
		"backup": checks.ReportsState,
		"gauge":  checks.ReportsValue,
	}
	// Every check has a recorded series, so an empty one in the result can only
	// come from the omission under test.
	series := []state.SLAPoint{{Start: t0, Up: 10, Total: 10}}
	b.sla = fakeSLAReader{series: map[string][]state.SLAPoint{
		"web\x00backup": series,
		"web\x00gauge":  series,
		"web\x00port":   series,
	}}

	detail, ok := b.Detail(context.Background(), "web")
	if !ok {
		t.Fatal("detail not found")
	}
	for _, c := range detail.Checks {
		points, ok, _ := b.Series(context.Background(), "web", c.Name, "", time.Hour)
		if !ok {
			t.Errorf("check %q has no series", c.Name)
			continue
		}
		if checks.VerdictlessMode(c.Reports) && len(points) != 0 {
			t.Errorf("check %q reports %q but serves %d SLA points", c.Name, c.Reports, len(points))
		}
		if !checks.VerdictlessMode(c.Reports) && len(points) == 0 {
			t.Errorf("check %q should keep its SLA series", c.Name)
		}
	}
}

// TestWebBackendMissingDevicePublishesMissingState pins the whole chain the
// operator sees when a disk stops answering: the check's unavailable result must
// reach the dashboard as the "missing" watch state, a health reading of the same
// name — not a blank cell — and an error carrying the message.
func TestWebBackendMissingDevicePublishesMissingState(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"smart-sda": map[string]any{
			"check": map[string]any{"type": checks.CheckTypeSmart, "device": "/dev/sda"},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("smart-sda", checks.CheckTypeSmart, checks.Result{
		Check:       "smart-sda",
		Condition:   true,
		Unavailable: true,
		Message:     "smart /dev/sda: device missing",
		Data:        checks.MissingDeviceResultData("/dev/sda"),
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)

	watches := b.Watches(context.Background())
	if len(watches) != 1 {
		t.Fatalf("got %d watches, want 1: %+v", len(watches), watches)
	}
	w := watches[0]
	if w.State != checks.DeviceStateMissing {
		t.Errorf("state = %q, want %q", w.State, checks.DeviceStateMissing)
	}
	if got := readingByField(w.Readings, checks.DataKeyHealth).Value; got != checks.DeviceStateMissing {
		t.Errorf("health reading = %q, want %q — a blank cell hides the dead disk", got, checks.DeviceStateMissing)
	}
	if got := readingByField(w.Readings, watchReadingFieldError).Error; got != w.Summary {
		t.Errorf("error reading = %q, want the summary %q", got, w.Summary)
	}
}

// The operation a device runs is not a verdict: a failed drive under self-test
// stays among the watches that need attention.
func TestWebBackendDeviceOperationKeepsTheVerdict(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"smart-sda": map[string]any{"check": map[string]any{"type": checks.CheckTypeSmart, "device": "/dev/sda"}},
	})
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name   string
		result checks.Result
		want   string
	}{
		{"healthy", checks.Result{Data: map[string]any{checks.DataKeyHealth: "passed"}}, checks.DeviceStateTesting},
		{"failed", checks.Result{OK: true, Condition: true, Message: "smart /dev/sda: failed", Data: map[string]any{checks.DataKeyHealth: "failed"}}, TargetStateFailed},
		{"advisory", checks.Result{OK: true, Condition: true, Severity: severity.Warning, Message: "smart /dev/sda: 4 reallocated sectors", Data: map[string]any{checks.DataKeyHealth: "passed"}}, TargetStateWarning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshots := NewWatchSnapshots()
			snapshots.now = func() time.Time { return now }
			tc.result.Data[checks.DataKeyDevice] = "/dev/sda"
			tc.result.Data[checks.DataKeyDeviceState] = checks.DeviceStateTesting
			snapshots.publish("smart-sda", checks.CheckTypeSmart, tc.result)
			if got := snapshotOnlyBackend(t, cfg, snapshots, now).Watches(t.Context())[0].State; got != tc.want {
				t.Fatalf("state during a self-test = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebCheckMetricsUsesSmartDeviceCapabilities(t *testing.T) {
	graphs := checks.ResolvedGraphMetrics(checks.CheckTypeSmart, "", map[string]any{})
	readings := []web.WatchReading{
		{Field: checks.SmartFieldTemperature, Value: "41 °C"},
		{Field: checks.LastSampleKey("power_on_hours"), Value: "16mo 20d"},
	}

	got := webCheckMetricsForReadings(checks.CheckTypeSmart, graphs, nil, readings)
	if len(got) != 2 {
		t.Fatalf("SMART metrics = %+v, want only the two device-supported metrics", got)
	}
	if got[0].Name != checks.SmartFieldTemperature || got[1].Name != "power_on_hours" {
		t.Fatalf("SMART metrics = %+v, want temperature and last-known power-on time", got)
	}

	users := checks.ResolvedGraphMetrics(checks.CheckTypeUsers, "", map[string]any{})
	if fixed := webCheckMetricsForReadings(checks.CheckTypeUsers, users, nil, nil); len(fixed) != len(users) {
		t.Fatalf("fixed-schema metrics = %+v, want all declared metrics", fixed)
	}
}

func TestWebBackendSmartWatchAdvertisesOnlyObservedMetrics(t *testing.T) {
	cfg := cfgWithWatches(map[string]any{
		"smart-sda": map[string]any{
			"check": map[string]any{"type": checks.CheckTypeSmart, "device": "/dev/sda"},
		},
	})
	now := time.Unix(1000, 0)
	snapshots := NewWatchSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publish("smart-sda", checks.CheckTypeSmart, checks.Result{
		Check:   "smart-sda",
		OK:      true,
		Message: "smart /dev/sda health=PASSED",
		Data: map[string]any{
			checks.SmartFieldTemperature: 41.0,
		},
	})
	b := snapshotOnlyBackend(t, cfg, snapshots, now)

	watches := b.Watches(context.Background())
	if len(watches) != 1 {
		t.Fatalf("got %d watches, want 1: %+v", len(watches), watches)
	}
	if got := watches[0].Metrics; len(got) != 1 || got[0].Name != checks.SmartFieldTemperature {
		t.Fatalf("SMART metrics = %+v, want only temperature", got)
	}
}

func TestWebBackendSmartServiceCheckAdvertisesOnlyObservedMetrics(t *testing.T) {
	now := time.Unix(1000, 0)
	snapshots := NewSnapshots()
	snapshots.now = func() time.Time { return now }
	snapshots.publishWithCheckTypes("web", map[string]checks.Result{
		"disk": {
			Check: "disk",
			OK:    true,
			Data:  map[string]any{checks.SmartFieldTemperature: 41.0},
		},
	}, map[string]bool{"disk": true}, map[string]string{"disk": checks.CheckTypeSmart})
	b := webBackendWithEntry(snapshots, []string{"disk"}, map[string]string{"disk": checks.CheckTypeSmart})
	b.now = func() time.Time { return now }
	b.entries["web"].interval = time.Minute
	b.entries["web"].checkGraphs = map[string][]checks.GraphMetric{
		"disk": checks.ResolvedGraphMetrics(checks.CheckTypeSmart, "", map[string]any{}),
	}

	got := b.observeService("web", b.entries["web"]).checkView("disk", b.entries["web"])
	if len(got.Metrics) != 1 || got.Metrics[0].Name != checks.SmartFieldTemperature {
		t.Fatalf("SMART service metrics = %+v, want only temperature", got.Metrics)
	}
}

func TestReloadSupportRefreshHasDeadline(t *testing.T) {
	entry := &webEntry{reloadSupported: func(ctx context.Context) (bool, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > serviceInitQueryTimeout {
			t.Fatalf("deadline=%v present=%v", deadline, ok)
		}
		return true, nil
	}}
	if supported, err := entry.reloadSupportSnapshot(t.Context(), time.Now(), true); !supported || err != nil {
		t.Fatalf("supported=%v err=%v", supported, err)
	}
}

// view is concise fixture setup for service row projection tests.
func (b *WebBackend) view(ctx context.Context, name string, e *webEntry) web.Service {
	svc := b.viewWithRuntime(ctx, name, e, b.observeService(name, e), b.lastServiceEvent(name), serviceLockView{})
	svc.LastOperation = b.lastOperations(name)[name]
	return svc
}

// applicationsForTest exercises publication and cache ownership with an injected loader.
func (b *WebBackend) applicationsForTest(ctx context.Context, load func(context.Context) []web.CatalogItem) []web.CatalogItem {
	return b.decorateApplications(b.catalogItems(ctx, &b.applications, func(ctx context.Context) []web.CatalogItem {
		return b.withApplicationSLA(slices.Clone(load(ctx)))
	}))
}

func (fakeSwapReader) ProcessSwap(int) (uint64, bool)    { return 0, false }
func (fakeSwapReader) ProcessFDLimit(int) (uint64, bool) { return 0, false }
func (r fakeSwapReader) MemoryTotals(_ time.Duration) metrics.MemoryTotals {
	return metrics.MemoryTotals{MemoryTotal: 1 << 30, MemoryUsed: 1 << 29, MemoryOK: true, SwapTotal: r.total, SwapUsed: r.used, SwapOK: true}
}

func (*countingSystemReader) ProcessSwap(int) (uint64, bool)    { return 0, false }
func (*countingSystemReader) ProcessFDLimit(int) (uint64, bool) { return 0, false }
func (r *countingSystemReader) MemoryTotals(_ time.Duration) metrics.MemoryTotals {
	r.memoryCalls++
	r.swapCalls++
	return metrics.MemoryTotals{MemoryTotal: 1000, MemoryUsed: 250, MemoryOK: true, SwapTotal: 2000, SwapUsed: 500, SwapOK: true}
}
