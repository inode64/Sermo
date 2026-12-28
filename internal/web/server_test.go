package web

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"sermo/internal/mountctl"
	"sermo/internal/operation"
	"sermo/internal/rules"
)

// testGeneration is the generation of a StaticBackend, which the mutation
// helpers postReq and req send.
const testGeneration = 1

// StaticBackend serves one fixed Backend whose configuration never reloads.
type StaticBackend struct {
	Backend Backend
}

func (b StaticBackend) BeginBackendRead() (Backend, uint64) { return b.Backend, testGeneration }

// testSeriesCheck is the only check name fakeBackend serves an SLA series for,
// so an unknown one still resolves to a 404.
const testSeriesCheck = "http"

const (
	cspDirectiveScriptUnsafeInline = "script-src " + cspSourceSelf + " " + cspSourceUnsafeInline
	apiActionStart                 = string(rules.ActionStart)
	apiActionStop                  = string(rules.ActionStop)
	apiActionRestart               = string(rules.ActionRestart)
	apiActionRepair                = operation.ActionRepair
	eventKindAction                = "action"
	eventKindAlert                 = string(rules.ActionAlert)
	eventKindHook                  = "hook"
	eventKindHookFailed            = eventKindHook + "-" + eventKindFailedFragment
	eventStatusOK                  = apiStatusOK
	eventStatusFailed              = string(operation.ResultFailed)
)

type fakeBackend struct {
	services                    []Service
	sessions                    SessionInventory
	applications                []CatalogItem
	libraries                   []CatalogItem
	mounts                      []Mount
	mountAction                 MountActionResult
	mountBlockers               MountBlockersResult
	mountAlert                  MountAlertResult
	mountOperated               []string
	operated                    []string // "name/action"
	sshSessionsClosed           []SSHSession
	terminalSessionsClosed      []TerminalSession
	emptyTerminalSessionsClosed []string
	monitored                   map[string]bool
	watchMonitored              map[string]bool
	serviceMutes                map[string]time.Duration
	watchMutes                  map[string]time.Duration
	notifierMutes               map[string]time.Duration
	panic                       bool
	watchExpanded               []string
	watchExpandBy               []string
	watchProbed                 []string
	refreshed                   []string
	raidControlled              []string
	replicationStarted          []string
	buttonsPressed              []string
	failOp                      bool
	seriesSince                 time.Duration
	seriesCheck                 string
	eventQuery                  EventQuery
	metricCheck                 string
	historyErr                  error
	metricSince                 time.Duration
	preflightCalled             string
	events                      []Event
	locks                       []Lock // nil is a scan that failed
	releasedLocks               []string
	releaseOK                   bool
	notifierTested              string
	notifierResult              ActionResult
	pruneErr                    error
	watches                     []Watch
}

func (f *fakeBackend) ServiceCount() int                  { return len(f.services) }
func (f *fakeBackend) Services(context.Context) []Service { return f.services }
func (f *fakeBackend) ServicesAndLocks(context.Context) ([]Service, []Lock) {
	return f.services, f.locks
}
func (f *fakeBackend) Sessions(context.Context) SessionInventory { return f.sessions }
func (f *fakeBackend) Watches(context.Context) []Watch           { return f.watches }

// testAvailabilityWatch is the only watch the fake keeps a series for, so a
// handler test can tell the answered case from the refused one.
const testAvailabilityWatch = "net-eth0"

// testWatchMetric is the one numeric series the fake watch publishes.
const testWatchMetric = "used_pct"

// testBandWatch keeps the fake's one state band (a raid-like condition watch),
// and testBandMetric names it on both the watch and the service check.
const testBandWatch = "raid-md0"

const testBandMetric = "degraded"

func (f *fakeBackend) Notifiers(context.Context) []Notifier { return nil }
func (f *fakeBackend) TestNotifier(_ context.Context, name string) ActionResult {
	f.notifierTested = name
	if f.notifierResult.Message != "" {
		return f.notifierResult
	}
	return ActionResult{OK: true, Message: "test sent"}
}
func (f *fakeBackend) Applications(context.Context) []CatalogItem {
	return f.applications
}
func (f *fakeBackend) Libraries(context.Context) []CatalogItem { return f.libraries }
func (f *fakeBackend) Mounts(context.Context) []Mount          { return f.mounts }
func (f *fakeBackend) MountAction(_ context.Context, name, action string, opts MountActionOptions) MountActionResult {
	var suffix []string
	if opts.AllowForce {
		suffix = append(suffix, "force")
	}
	if opts.AllowLazy {
		suffix = append(suffix, "lazy")
	}
	if opts.KillBlockers {
		suffix = append(suffix, "kill")
	}
	flagText := ""
	if len(suffix) > 0 {
		flagText = "?" + strings.Join(suffix, "&")
	}
	f.mountOperated = append(f.mountOperated, name+"/"+action+flagText)
	if f.mountAction.Message != "" || f.mountAction.Name != "" {
		return f.mountAction
	}
	return MountActionResult{OK: true, Name: name, Action: action, Status: eventStatusOK, Message: "ok"}
}
func (f *fakeBackend) MountBlockers(_ context.Context, name string) MountBlockersResult {
	if f.mountBlockers.Name != "" || f.mountBlockers.Message != "" || len(f.mountBlockers.Blockers) > 0 {
		return f.mountBlockers
	}
	return MountBlockersResult{OK: true, Name: name}
}
func (f *fakeBackend) AlertMountUsers(_ context.Context, name string) MountAlertResult {
	if f.mountAlert.Name != "" || f.mountAlert.Message != "" {
		return f.mountAlert
	}
	return MountAlertResult{OK: true, Name: name, Message: "alert sent"}
}
func (f *fakeBackend) DaemonInfo(context.Context) DaemonInfo    { return DaemonInfo{} }
func (f *fakeBackend) HostMetrics(context.Context) []HostMetric { return nil }
func (f *fakeBackend) DaemonMetrics(context.Context, time.Duration) DaemonMetrics {
	return DaemonMetrics{
		Since:   "24h0m0s",
		Current: DaemonRuntime{At: "2026-06-07T10:00:00Z", PID: 123, RSS: 1024, FDs: 9, Threads: 4},
		CPU:     MetricSeries{Check: "sermod", Metric: "cpu", Unit: "%", Points: []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 1, Avg: 1.5, Min: 1.5, Max: 1.5}}},
	}
}
func (f *fakeBackend) Locks(context.Context) ([]Lock, error) {
	if f.locks == nil {
		return nil, errors.New("scan runtime locks: permission denied")
	}
	return f.locks, nil
}
func (f *fakeBackend) ReleaseLock(_ context.Context, service, name string) ActionResult {
	f.releasedLocks = append(f.releasedLocks, service+"."+name)
	if !f.releaseOK {
		return ActionResult{OK: false, Message: "release blocked"}
	}
	return ActionResult{OK: true, Message: "released"}
}
func (f *fakeBackend) ActivitySummary(context.Context) ActivitySummary   { return ActivitySummary{} }
func (f *fakeBackend) MonitoringStatus(context.Context) MonitoringStatus { return MonitoringStatus{} }
func (f *fakeBackend) Detail(_ context.Context, name string) (Detail, bool) {
	for _, s := range f.services {
		if s.Name == name {
			return Detail{
				Service:   s,
				Checks:    []Check{{Name: "http", Type: "http", OK: true, Ran: true, Message: "status 200"}},
				Processes: []Process{{PID: 101, Exe: "/usr/bin/python3", Cmdline: []string{"python3", "--token=hunter2"}}},
			}, true
		}
	}
	return Detail{}, false
}
func (f *fakeBackend) Series(_ context.Context, name, check, metric string, since time.Duration) ([]SeriesPoint, bool, error) {
	// The one band the fake declares, so the handler's served and refused
	// paths are both exercised.
	if metric != "" {
		if name != "web" || check != testSeriesCheck || metric != testBandMetric {
			return nil, false, nil
		}
		f.seriesSince, f.seriesCheck = since, check+":"+metric
		return []SeriesPoint{{Start: "2026-06-07T10:00:00Z", Up: 5, Total: 6}}, true, f.historyErr
	}
	if check != "" && check != testSeriesCheck {
		return nil, false, nil
	}
	for _, s := range f.services {
		if s.Name != name {
			continue
		}
		f.seriesSince, f.seriesCheck = since, check
		total := int64(2)
		if check != "" {
			total = 4 // distinguishes the check series from the service's
		}
		return []SeriesPoint{{Start: "2026-06-07T10:00:00Z", Up: 2, Total: total}}, true, f.historyErr
	}
	return nil, false, nil
}

// WatchSeries answers for a watch that keeps availability, and refuses one that
// does not, which is the distinction the handler has to carry to the API.
func (f *fakeBackend) WatchSeries(_ context.Context, name, metric string, since time.Duration) ([]SeriesPoint, bool, error) {
	if metric != "" {
		if name != testBandWatch || metric != testBandMetric {
			return nil, false, nil
		}
		f.seriesSince = since
		return []SeriesPoint{{Start: "2026-06-07T10:00:00Z", Up: 11, Total: 12}}, true, f.historyErr
	}
	if name != testAvailabilityWatch {
		return nil, false, nil
	}
	f.seriesSince = since
	return []SeriesPoint{{Start: "2026-06-07T10:00:00Z", Up: 3, Total: 3}}, true, f.historyErr
}

// WatchMetrics answers for the one metric the fake watch publishes and refuses
// anything else, which is the distinction the handler carries to the API.
func (f *fakeBackend) WatchMetrics(_ context.Context, name, metric string, since time.Duration) (MetricSeries, bool, error) {
	if name != testAvailabilityWatch || metric != testWatchMetric {
		return MetricSeries{}, false, nil
	}
	f.seriesSince = since
	return MetricSeries{Check: "net", Metric: metric, Since: since.String(), Unit: "%",
		Points: []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 1, Avg: 12, Min: 12, Max: 12}}}, true, f.historyErr
}

func (f *fakeBackend) EventPage(_ context.Context, query EventQuery) EventPage {
	f.eventQuery = query
	events := f.events
	if events == nil {
		events = []Event{{Time: "2026-06-07T10:00:00Z", Service: "web", Kind: eventKindAction, Action: apiActionRestart, Message: "restarted"}}
	}
	hasMore := len(events) > query.Limit
	if hasMore {
		events = events[:query.Limit]
	}
	page := EventPage{Events: events, HasMore: hasMore}
	if hasMore && len(events) > 0 {
		page.NextBeforeID = events[len(events)-1].ID
	}
	return page
}
func (f *fakeBackend) ServiceEvents(_ context.Context, name string, limit int) ([]Event, bool) {
	for _, s := range f.services {
		if s.Name == name {
			return []Event{{Time: "2026-06-07T10:00:00Z", Service: name, Kind: eventKindAlert, Message: "down"}}, true
		}
	}
	return nil, false
}

func (f *fakeBackend) ApplicationEvents(_ context.Context, name string, limit int) ([]Event, bool) {
	for _, a := range f.applications {
		if a.Name == name {
			return []Event{{Time: "2026-06-07T10:00:00Z", App: name, Kind: "firing", Message: "error: exit 1"}}, true
		}
	}
	return nil, false
}
func (f *fakeBackend) PruneEvents(_ context.Context, before time.Time) (int, error) {
	if f.pruneErr != nil {
		return 0, f.pruneErr
	}
	if before.IsZero() {
		n := len(f.events)
		f.events = nil
		return n, nil
	}
	// simple impl for tests: drop if their (string) Time parses before
	kept := f.events[:0]
	for _, e := range f.events {
		if t, err := time.Parse(time.RFC3339, e.Time); err == nil && !t.Before(before) {
			kept = append(kept, e)
		}
	}
	cleared := len(f.events) - len(kept)
	f.events = kept
	return cleared, nil
}
func (f *fakeBackend) Metrics(_ context.Context, name, check, _ string, since time.Duration) (MetricSeries, bool, error) {
	for _, s := range f.services {
		if s.Name == name {
			f.metricCheck, f.metricSince = check, since
			return MetricSeries{
				Check: check, Since: since.String(), Unit: "ms",
				Summary: MetricSummary{Count: 10, Avg: 12.5, Min: 3, Max: 40},
				Points:  []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 2, Avg: 12.5, Min: 3, Max: 40}},
			}, true, f.historyErr
		}
	}
	return MetricSeries{}, false, nil
}
func (f *fakeBackend) ServiceRuntime(_ context.Context, name string, since time.Duration) (ServiceRuntimeMetrics, bool) {
	for _, s := range f.services {
		if s.Name == name {
			f.metricSince = since
			return ServiceRuntimeMetrics{
				Since: since.String(),
				Current: ServiceRuntime{
					At: "2026-06-07T10:00:00Z", Count: 2, RSS: 2048, IORead: 100, IOWrite: 200, CPU: 3.5, HasCPU: true,
					UptimeSeconds: 3600,
				},
				CPU:    MetricSeries{Check: "runtime", Metric: "cpu", Unit: "%", Points: []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 1, Avg: 3.5, Min: 3.5, Max: 3.5}}},
				Memory: MetricSeries{Check: "runtime", Metric: "memory", Unit: "bytes", Points: []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 1, Avg: 2048, Min: 2048, Max: 2048}}},
				IO:     MetricSeries{Check: "runtime", Metric: "io", Unit: "B/s", Points: []MetricPoint{{Start: "2026-06-07T10:00:00Z", N: 1, Avg: 25, Min: 25, Max: 25}}},
			}, true
		}
	}
	return ServiceRuntimeMetrics{}, false
}
func (f *fakeBackend) Operate(_ context.Context, name, action string, opts OperateOpts) ActionResult {
	suffix := ""
	if opts.NoCascade {
		suffix = "?no_cascade"
	}
	f.operated = append(f.operated, name+"/"+action+suffix)
	if f.failOp {
		return ActionResult{OK: false, Message: "blocked", Status: "blocked"}
	}
	return ActionResult{OK: true, Message: "ok"}
}

func (f *fakeBackend) CloseSSHSession(_ context.Context, _ string, session SSHSession) ActionResult {
	f.sshSessionsClosed = append(f.sshSessionsClosed, session)
	if f.failOp {
		return ActionResult{OK: false, Message: "close rejected"}
	}
	return ActionResult{OK: true, Message: "close SSH session ok"}
}
func (f *fakeBackend) CloseTerminalSession(_ context.Context, _ string, session TerminalSession) ActionResult {
	f.terminalSessionsClosed = append(f.terminalSessionsClosed, session)
	if f.failOp {
		return ActionResult{OK: false, Message: "close rejected"}
	}
	return ActionResult{OK: true, Message: "close terminal session ok"}
}
func (f *fakeBackend) CloseEmptyTerminalSession(_ context.Context, name, check string) ActionResult {
	f.emptyTerminalSessionsClosed = append(f.emptyTerminalSessionsClosed, name+"/"+check)
	if f.failOp {
		return ActionResult{OK: false, Message: "close rejected"}
	}
	return ActionResult{OK: true, Message: "close empty terminal session source ok"}
}
func (f *fakeBackend) CloseSMBSession(context.Context, string, string, string) ActionResult {
	return ActionResult{}
}

func (f *fakeBackend) KillDBQuery(context.Context, string, DBQueryKillRequest) ActionResult {
	return ActionResult{}
}

func (f *fakeBackend) KillWatchProcess(context.Context, string, WatchProcessKillRequest) ActionResult {
	return ActionResult{}
}

func (f *fakeBackend) CompactState(_ context.Context, before time.Time) StateCompactResult {
	return StateCompactResult{
		OK:     true,
		Pruned: 3,
		Before: before.UTC().Format(time.RFC3339),
	}
}
func (f *fakeBackend) SetMonitored(_ context.Context, name string, monitored bool) error {
	if f.monitored == nil {
		f.monitored = map[string]bool{}
	}
	f.monitored[name] = monitored
	return nil
}
func (f *fakeBackend) SetWatchMonitored(_ context.Context, name string, monitored bool) error {
	if f.watchMonitored == nil {
		f.watchMonitored = map[string]bool{}
	}
	f.watchMonitored[name] = monitored
	return nil
}
func (f *fakeBackend) SetServiceNotifyMute(_ context.Context, name string, d time.Duration) error {
	if f.serviceMutes == nil {
		f.serviceMutes = map[string]time.Duration{}
	}
	f.serviceMutes[name] = d
	return nil
}
func (f *fakeBackend) SetWatchNotifyMute(_ context.Context, name string, d time.Duration) error {
	if f.watchMutes == nil {
		f.watchMutes = map[string]time.Duration{}
	}
	f.watchMutes[name] = d
	return nil
}
func (f *fakeBackend) SetNotifierNotifyMute(_ context.Context, name string, d time.Duration) error {
	if f.notifierMutes == nil {
		f.notifierMutes = map[string]time.Duration{}
	}
	f.notifierMutes[name] = d
	return nil
}
func (f *fakeBackend) SetPanic(_ context.Context, on bool) ActionResult {
	f.panic = on
	return ActionResult{OK: true}
}
func (f *fakeBackend) ExpandWatch(_ context.Context, name, by string) ActionResult {
	f.watchExpanded = append(f.watchExpanded, name)
	f.watchExpandBy = append(f.watchExpandBy, by)
	return ActionResult{OK: true, Message: "expanded"}
}
func (f *fakeBackend) ProbeWatch(_ context.Context, name string) ActionResult {
	f.watchProbed = append(f.watchProbed, name)
	return ActionResult{OK: true, Message: "probed"}
}
func (f *fakeBackend) RefreshApplications(context.Context) ActionResult {
	f.refreshed = append(f.refreshed, "applications")
	return ActionResult{OK: true, Message: "refreshed applications"}
}
func (f *fakeBackend) RefreshLibraries(context.Context) ActionResult {
	f.refreshed = append(f.refreshed, "libraries")
	return ActionResult{OK: true, Message: "refreshed libraries"}
}
func (f *fakeBackend) RefreshWatches(_ context.Context, names []string) ActionResult {
	f.refreshed = append(f.refreshed, "watches:"+strings.Join(names, ","))
	return ActionResult{OK: true, Message: "refreshed watches"}
}
func (f *fakeBackend) ControlRAID(_ context.Context, name, action, confirmation string) ActionResult {
	f.raidControlled = append(f.raidControlled, name+"/"+action+"/"+confirmation)
	return ActionResult{OK: true, Message: "controlled"}
}
func (f *fakeBackend) ControlReplication(_ context.Context, name string) ActionResult {
	f.replicationStarted = append(f.replicationStarted, name)
	return ActionResult{OK: true, Message: "replication started"}
}
func (f *fakeBackend) ServiceButton(_ context.Context, service, button string) ActionResult {
	f.buttonsPressed = append(f.buttonsPressed, service+"/"+button)
	return ActionResult{OK: true, Message: "button ok"}
}
func (f *fakeBackend) Preflight(_ context.Context, name string) (PreflightResult, bool) {
	for _, s := range f.services {
		if s.Name == name {
			f.preflightCalled = name
			return PreflightResult{
				OK:     true,
				Checks: []Check{{Name: "storage", OK: true, Ran: true, Message: "ok"}},
			}, true
		}
	}
	return PreflightResult{}, false
}

// newServer serves b; a fake that tracks generations (implements
// BackendSource itself) is used directly, any other Backend is served as is.
func newServer(b Backend) http.Handler {
	source, ok := b.(BackendSource)
	if !ok {
		source = StaticBackend{Backend: b}
	}
	return (&Server{Backend: source, Readiness: readyWith(b.ServiceCount())}).Handler()
}

func TestDashboardSnapshotEndpoint(t *testing.T) {
	b := &fakeBackend{
		services: []Service{{Name: "web", State: "monitored"}},
		mounts:   []Mount{{Name: "data", Path: "/data"}},
		sessions: SessionInventory{SSH: []SSHSession{{Service: "ssh", User: "root", Terminal: "pts/1"}}},
	}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testAPIPath(apiSegmentDashboard), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboard status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got DashboardSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}
	if len(got.Services) != 1 || got.Services[0].Name != "web" || len(got.Mounts) != 1 || len(got.Sessions.SSH) != 1 {
		t.Fatalf("dashboard inventory = %+v", got)
	}
	if !got.Ready.Ready || got.Ready.Services != 1 || got.Live.Services != 1 {
		t.Fatalf("dashboard probes = ready:%+v live:%+v", got.Ready, got.Live)
	}
}

func TestSessionsEndpoint(t *testing.T) {
	b := &fakeBackend{sessions: SessionInventory{
		Sources: []SessionSource{{Kind: SessionKindSSH, Service: "ssh", State: SessionSourceAvailable}},
		SSH: []SSHSession{{
			Service: "ssh", User: "deploy", Terminal: "pts/4", PID: 42,
			RSS: 4096, MemoryReady: true, CPU: 1.5, CPUReady: true,
		}},
	}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testAPIPath(apiSegmentSessions), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("sessions status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got SessionInventory
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(got.Sources) != 1 || len(got.SSH) != 1 || got.SSH[0].Service != "ssh" ||
		got.SSH[0].RSS != 4096 || !got.SSH[0].MemoryReady || got.SSH[0].CPU != 1.5 || !got.SSH[0].CPUReady {
		t.Fatalf("sessions = %+v", got)
	}
}

type generationBackend struct {
	fakeBackend
	generation uint64
}

func (b *generationBackend) BeginBackendRead() (Backend, uint64) {
	return b, b.generation
}

type pinnedGenerationBackend struct {
	fakeBackend
	generation uint64
}

// pinnedMutationBackend answers BeginBackendRead with itself, so the recorded
// Operate calls prove the action ran against the pinned instance.
type pinnedMutationBackend struct {
	fakeBackend
	generation uint64
}

func (b *pinnedMutationBackend) BeginBackendRead() (Backend, uint64) {
	return b, b.generation
}

func (b *pinnedGenerationBackend) BeginBackendRead() (Backend, uint64) {
	return &b.fakeBackend, b.generation
}

func TestBackendReadResponsesCarryGeneration(t *testing.T) {
	b := &generationBackend{generation: 7}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testAPIPath(apiSegmentServices), nil))
	if got := rec.Header().Get(HeaderGeneration); got != "7" {
		t.Fatalf("response generation = %q, want 7", got)
	}
}

func TestBackendReadResponseUsesPinnedGeneration(t *testing.T) {
	b := &pinnedGenerationBackend{generation: 9}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testAPIPath(apiSegmentDashboard), nil))
	if got := rec.Header().Get(HeaderGeneration); got != "9" {
		t.Fatalf("pinned response generation = %q, want 9", got)
	}
	var snapshot DashboardSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}
	if snapshot.Generation != 9 {
		t.Fatalf("dashboard generation = %d, want 9", snapshot.Generation)
	}
}

// postReq is a POST request carrying the CSRF header (as the dashboard sends).
func postReq(path string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Header.Set(HeaderCSRF, "1")
	r.Header.Set(HeaderGeneration, strconv.Itoa(testGeneration))
	return r
}

func TestTargetMutationRequiresCurrentGeneration(t *testing.T) {
	tests := []struct {
		name       string
		generation string
		wantStatus int
		wantCalls  int
	}{
		{name: "missing", wantStatus: http.StatusPreconditionRequired},
		{name: "invalid", generation: "old", wantStatus: http.StatusBadRequest},
		{name: "stale", generation: "6", wantStatus: http.StatusPreconditionFailed},
		{name: "current", generation: "7", wantStatus: http.StatusOK, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &pinnedMutationBackend{generation: 7}
			req := postReq(testServicePath("web", apiActionRestart))
			req.Header.Set(HeaderGeneration, tt.generation)
			rec := httptest.NewRecorder()
			newServer(b).ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d body=%s, want %d", rec.Code, rec.Body.String(), tt.wantStatus)
			}
			if len(b.operated) != tt.wantCalls {
				t.Fatalf("operate calls = %v, want %d", b.operated, tt.wantCalls)
			}
			if got := rec.Header().Get(HeaderGeneration); got != "7" {
				t.Fatalf("response generation = %q, want 7", got)
			}
		})
	}
}

func TestHandlePanicToggles(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testAPIPath(apiSegmentPanic, apiActionPanicOn)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/panic/on = %d", rec.Code)
	}
	if !b.panic {
		t.Fatal("backend panic flag should be enabled")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testAPIPath(apiSegmentPanic, apiActionPanicOff)))
	if rec.Code != http.StatusOK || b.panic {
		t.Fatalf("POST /api/panic/off = %d, panic=%v", rec.Code, b.panic)
	}
}

// POST requests the server must refuse, each against the bare fake backend: the
// row pins the status the router or the backend result maps to. The fake accepts
// nothing, so a change in routing or in the OK-to-status mapping shows up here.
func TestPostRequestRejections(t *testing.T) {
	tests := []struct {
		name string
		path string
		want int
	}{
		{name: "unknown panic action", path: testAPIPath(apiSegmentPanic, "maybe"), want: http.StatusBadRequest},
		{name: "unknown mount action", path: testMountPath("mount-backup", "reboot"), want: http.StatusBadRequest},
		{name: "unknown service action", path: testServicePath("web", "destroy"), want: http.StatusBadRequest},
		{name: "preflight on an unknown service", path: testServicePath("ghost", apiSegmentPreflight), want: http.StatusNotFound},
		{name: "release refused by the backend", path: testLockPath(apiActionRelease), want: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			newServer(&fakeBackend{}).ServeHTTP(rec, postReq(tt.path))
			if rec.Code != tt.want {
				t.Fatalf("POST %s = %d, want %d", tt.path, rec.Code, tt.want)
			}
		})
	}
}

func TestHandleNotifierTest(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testTargetPath(apiSegmentNotifiers, "ops", apiActionTest)))
	if rec.Code != http.StatusOK || b.notifierTested != "ops" {
		t.Fatalf("POST notifier test = %d, tested=%q", rec.Code, b.notifierTested)
	}

	b.notifierResult = ActionResult{OK: false, Message: "disabled"}
	rec = httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testTargetPath(apiSegmentNotifiers, "ops", apiActionTest)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed notifier test = %d, want %d", rec.Code, http.StatusConflict)
	}
}

func TestServesDashboard(t *testing.T) {
	h := newServer(&fakeBackend{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, routePathRoot, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("dashboard is not HTML: %s", rec.Body.String()[:64])
	}
	if strings.Contains(rec.Body.String(), templateNoncePlaceholder) {
		t.Fatal("dashboard still contains the CSP nonce placeholder")
	}
	if !strings.Contains(rec.Body.String(), `<script nonce="`) || !strings.Contains(rec.Body.String(), `<style nonce="`) {
		t.Fatalf("dashboard did not receive CSP nonce attributes")
	}
	// The served page is built from internal/web/src by esbuild, so JS function
	// names and dynamic template values are minified away. Assert on markers that
	// survive minification: CSS class selectors and delegated action attributes.
	for _, want := range []string{"usagebar-fill", "usagebar-label", "usage-crit", "data-watch-action"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("dashboard missing storage usage UI marker %q", want)
		}
	}
	if strings.Contains(rec.Body.String(), "transform:scaleX") {
		t.Fatal("dashboard storage usage bar should use width growth, not transform growth")
	}
	for _, inlineHandler := range []string{"onclick=", "onchange=", "oninput=", "onkeydown="} {
		if strings.Contains(rec.Body.String(), inlineHandler) {
			t.Fatalf("dashboard contains inline handler %q", inlineHandler)
		}
	}
	// The dashboard must not be cached, or an upgraded binary's new sections
	// (e.g. host watches) stay invisible behind a stale browser copy.
	if cc := rec.Header().Get(headerCacheControl); cc != headerValueNoCache {
		t.Fatalf("dashboard %s = %q, want %s", headerCacheControl, cc, headerValueNoCache)
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := newServer(&fakeBackend{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, routePathRoot, nil))
	want := map[string]string{
		headerXContentTypeOptions: headerValueNoSniff,
		headerXFrameOptions:       headerValueDeny,
		headerReferrerPolicy:      headerValueNoReferrer,
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if csp := rec.Header().Get(headerContentSecurityPolicy); !strings.Contains(csp, cspDirectiveDefaultSrc) {
		t.Errorf("%s = %q, want it to contain %s", headerContentSecurityPolicy, csp, cspDirectiveDefaultSrc)
	}
	csp := rec.Header().Get(headerContentSecurityPolicy)
	if !strings.Contains(csp, cspDirectiveScriptSrcPrefix) {
		t.Errorf("%s = %q, want script-src nonce", headerContentSecurityPolicy, csp)
	}
	if strings.Contains(csp, cspDirectiveScriptUnsafeInline) {
		t.Errorf("%s = %q, script-src must not allow unsafe-inline", headerContentSecurityPolicy, csp)
	}
}

func TestAPIResponsesAreNotCached(t *testing.T) {
	h := newServer(&fakeBackend{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, APIPathServices, nil))
	if got := rec.Header().Get(headerCacheControl); got != headerValueNoStore {
		t.Fatalf("Cache-Control = %q, want %q on API responses (they can carry cmdlines and config)", got, headerValueNoStore)
	}
}

// getJSON issues a GET against b's server at path, asserts a 200, and decodes the
// JSON body into T.
func getJSON[T any](t *testing.T, b Backend, path string) T {
	t.Helper()
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got T
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return got
}

func TestListServices(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web", Category: "frontend", Status: "active", Monitored: true}}}
	got := getJSON[[]Service](t, b, APIPathServices)
	if len(got) != 1 || got[0].Name != "web" || got[0].Category != "frontend" || !got[0].Monitored {
		t.Fatalf("unexpected services: %+v", got)
	}
}

func TestListServicesExposesCanonicalStateReason(t *testing.T) {
	b := &fakeBackend{services: []Service{{
		Name: "acpid", State: "restart_required", StateReason: "stale_binary",
	}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, APIPathServices, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"state_reason":"stale_binary"`) || strings.Contains(body, "warning_reason") {
		t.Fatalf("service JSON = %s", body)
	}
}

func TestListApplications(t *testing.T) {
	b := &fakeBackend{applications: []CatalogItem{{
		Name: "nginx", DisplayName: "Nginx", Category: "web", Binary: "/usr/bin/nginx",
		Permissions: "-rwxr-xr-x (0755)", User: "root", Group: "root",
		Version:      "nginx version: nginx/1.30.2",
		VersionShort: "1.30.2", VersionSource: "nginx-bin", Status: apiStatusOK}}}
	got := getJSON[[]CatalogItem](t, b, APIPathApplications)
	if len(got) != 1 || got[0].Name != "nginx" || got[0].VersionShort != "1.30.2" ||
		got[0].Binary != "/usr/bin/nginx" || got[0].Permissions != "-rwxr-xr-x (0755)" ||
		got[0].User != "root" || got[0].Group != "root" || got[0].Category != "web" ||
		got[0].VersionSource != "nginx-bin" {
		t.Fatalf("unexpected applications: %+v", got)
	}
}

func TestListLibraries(t *testing.T) {
	b := &fakeBackend{libraries: []CatalogItem{{
		Name: "openssl", DisplayName: "OpenSSL", Category: "crypto", Binary: "/usr/lib64/libssl.so",
		Permissions: "-rwxr-xr-x (0755)", User: "root", Group: "root",
		Version: "OpenSSL 3.5.1", VersionShort: "3.5.1", Status: apiStatusOK}}}
	got := getJSON[[]CatalogItem](t, b, APIPathLibraries)
	if len(got) != 1 || got[0].Name != "openssl" || got[0].VersionShort != "3.5.1" ||
		got[0].Binary != "/usr/lib64/libssl.so" || got[0].Category != "crypto" {
		t.Fatalf("unexpected libraries: %+v", got)
	}
}

func TestListMounts(t *testing.T) {
	b := &fakeBackend{mounts: []Mount{{
		Name: "mount-backup", Path: "/mnt/backup", Mounted: true, Refcount: 2, State: "active", Refcounted: true,
		Operation: &MountOperation{Action: mountctl.ActionUmount, State: "unmounting", StartedAt: "2026-07-13T10:00:00Z"},
	}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, apiPathMounts, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got []Mount
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if strings.Contains(rec.Body.String(), `"source"`) {
		t.Fatalf("mount response should not expose source: %s", rec.Body.String())
	}
	if len(got) != 1 || got[0].Name != "mount-backup" || !got[0].Mounted || got[0].Refcount != 2 {
		t.Fatalf("unexpected mounts: %+v", got)
	}
	if got[0].Operation == nil || got[0].Operation.Action != mountctl.ActionUmount || got[0].Operation.State != "unmounting" {
		t.Fatalf("mount operation = %+v, want unmounting", got[0].Operation)
	}
}

func TestMountAction(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	q := testQueryParam(apiQueryKill, queryBoolOn)
	q += "&" + apiQueryForce + "=" + queryBoolOn
	q += "&" + apiQueryLazy + "=" + queryBoolOn
	newServer(b).ServeHTTP(rec, postReq(
		testPathQuery(testMountPath("mount-backup", mountctl.ActionUmount), q),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := strings.Join(b.mountOperated, ","); got != "mount-backup/umount?force&lazy&kill" {
		t.Fatalf("mount actions = %q", got)
	}
	var res MountActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !res.OK || res.Action != mountctl.ActionUmount {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestMountBlockers(t *testing.T) {
	b := &fakeBackend{mountBlockers: MountBlockersResult{
		OK:            true,
		Name:          "mount-backup",
		HasKillPolicy: true,
		CanKill:       true,
		Blockers: []MountBlocker{{
			PID: 123, User: "backup", UID: 1000, Group: "backup", GID: 1000, Exe: "/usr/bin/rsync", ExeResolved: true, Killable: true,
		}},
	}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testMountPath("mount-backup", apiSegmentBlockers), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got MountBlockersResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.OK || !got.HasKillPolicy || !got.CanKill || len(got.Blockers) != 1 || !got.Blockers[0].Killable || got.Blockers[0].Group != "backup" {
		t.Fatalf("unexpected blockers: %+v", got)
	}
}

func TestMountAlert(t *testing.T) {
	b := &fakeBackend{mountAlert: MountAlertResult{
		OK: true, Name: "mount-backup", Path: "/mnt/backup", Message: "alert sent to backup",
	}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testMountPath("mount-backup", apiActionAlert)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var got MountAlertResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.OK || got.Message != "alert sent to backup" {
		t.Fatalf("unexpected alert: %+v", got)
	}
}

func TestServiceDetail(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web", Status: "active", Monitored: true}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("web"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status %d", rec.Code)
	}
	var d Detail
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.Name != "web" || len(d.Checks) != 1 || d.Checks[0].Name != "http" {
		t.Fatalf("unexpected detail: %+v", d)
	}
}

func TestServiceDetailUnknown(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("ghost"), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown detail = %d, want 404", rec.Code)
	}
}

func TestSLASeries(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParam(apiQuerySince, "168h")),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("series status %d", rec.Code)
	}
	if b.seriesSince != 168*time.Hour {
		t.Fatalf("since not parsed: %v", b.seriesSince)
	}
	var body struct {
		Since  string        `json:"since"`
		Points []SeriesPoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Points) != 1 || body.Points[0].Total != 2 {
		t.Fatalf("unexpected points: %+v", body.Points)
	}
}

// TestBandSeriesRoutes covers ?metric= on both SLA routes: a declared band
// serves the same envelope availability does, and an undeclared one is a 404
// with the band's own wording rather than a series nothing records.
func TestBandSeriesRoutes(t *testing.T) {
	h := newServer(&fakeBackend{services: []Service{{Name: "web"}}})
	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"watch band serves", testPathQuery(testWatchPath(testBandWatch, apiSegmentSLA), testQueryParams(apiQueryMetric, testBandMetric, apiQuerySince, "24h")), http.StatusOK},
		{"watch band undeclared", testPathQuery(testWatchPath(testBandWatch, apiSegmentSLA), testQueryParam(apiQueryMetric, "ghost")), http.StatusNotFound},
		{"service band serves", testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParams(apiQueryCheck, testSeriesCheck, apiQueryMetric, testBandMetric)), http.StatusOK},
		{"service band without its check", testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParam(apiQueryMetric, testBandMetric)), http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusNotFound && !strings.Contains(rec.Body.String(), "state band") {
				t.Fatalf("refusal must name the band, got %s", rec.Body.String())
			}
		})
	}
}

// TestWatchMetricsSeries covers the route a host watch's numeric panel reads: one
// ?metric= names the series, since ?check= would be meaningless for a target that
// has exactly one check.
func TestWatchMetricsSeries(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testWatchPath(testAvailabilityWatch, apiSegmentMetrics),
			testQueryParams(apiQueryMetric, testWatchMetric, apiQuerySince, "168h")),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("watch metrics status %d: %s", rec.Code, rec.Body.String())
	}
	var body MetricSeries
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Metric != testWatchMetric || len(body.Points) != 1 {
		t.Fatalf("unexpected series: %+v", body)
	}
}

// A history that could not be read answers its error instead of an empty series.
func TestSeriesRoutesReportAnUnreadHistory(t *testing.T) {
	h := newServer(&fakeBackend{services: []Service{{Name: "web"}}, historyErr: errors.New("read history: disk I/O error")})
	for _, path := range []string{
		testServicePath("web", apiSegmentSLA),
		testPathQuery(testServicePath("web", apiSegmentMetrics), testQueryParam(apiQueryCheck, testSeriesCheck)),
		testWatchPath(testAvailabilityWatch, apiSegmentSLA),
		testPathQuery(testWatchPath(testAvailabilityWatch, apiSegmentMetrics), testQueryParam(apiQueryMetric, testWatchMetric)),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "disk I/O error") {
			t.Errorf("%s = %d %s, want 500 with the read error", path, rec.Code, rec.Body)
		}
	}
}

// TestWatchMetricsRefusals pins the two ways the route says no: a metric this
// watch does not publish is a 404, and no ?metric= at all is a bad request rather
// than a silent pick of whichever series exists.
func TestWatchMetricsRefusals(t *testing.T) {
	h := newServer(&fakeBackend{})
	for _, tc := range []struct {
		name  string
		query string
		want  int
	}{
		{"unpublished metric", testQueryParam(apiQueryMetric, "not_published"), http.StatusNotFound},
		{"no metric", testQueryParam(apiQuerySince, "24h"), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
				testPathQuery(testWatchPath(testAvailabilityWatch, apiSegmentMetrics), tc.query), nil))
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// TestSLASeriesScopedToCheck covers the query that lets a check's availability
// come from the same endpoint, and the same window, as the service timeline.
func TestSLASeriesScopedToCheck(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	h := newServer(b)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParam(apiQueryCheck, testSeriesCheck)),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("check series status %d", rec.Code)
	}
	if b.seriesCheck != testSeriesCheck {
		t.Fatalf("check not forwarded: %q", b.seriesCheck)
	}
	var body struct {
		Points []SeriesPoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Points) != 1 || body.Points[0].Total != 4 {
		t.Fatalf("points = %+v, want the check series", body.Points)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParam(apiQueryCheck, "absent")),
		nil,
	))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown check status %d, want 404", rec.Code)
	}
}

func TestSLASeriesDefaultsAndCaps(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	h := newServer(b)
	// no since -> default 24h
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, testServicePath("web", apiSegmentSLA), nil))
	if b.seriesSince != 24*time.Hour {
		t.Fatalf("default since = %v, want 24h", b.seriesSince)
	}
	// absurd since -> capped at the retention window
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("web", apiSegmentSLA), testQueryParam(apiQuerySince, "99999h")),
		nil,
	))
	if b.seriesSince != defaultMaxSeriesWindow {
		t.Fatalf("since not capped: %v", b.seriesSince)
	}
}

func TestSLASeriesUnknown(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("ghost", apiSegmentSLA), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series = %d, want 404", rec.Code)
	}
}

func TestGlobalEvents(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(APIPathEvents, testQueryParam(APIQueryLimit, "50")),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("events status %d", rec.Code)
	}
	if b.eventQuery.Limit != 50 {
		t.Fatalf("limit not parsed: %d", b.eventQuery.Limit)
	}
	var got EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Events) != 1 || got.Events[0].Kind != eventKindAction {
		t.Fatalf("unexpected events: %+v", got)
	}
}

func TestGlobalEventsCursorPage(t *testing.T) {
	b := &fakeBackend{events: []Event{
		{ID: 9, Service: "web", Kind: eventKindError, Status: eventStatusFailed},
		{ID: 8, Service: "web", Kind: eventKindAction, Status: eventStatusOK},
	}}
	rec := httptest.NewRecorder()
	query := testQueryParams(apiQueryBeforeID, "10", apiParamService, "web", apiQueryOnlyErrors, queryBoolOne, APIQueryLimit, queryBoolOne)
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPathQuery(APIPathEvents, query), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("events page status %d: %s", rec.Code, rec.Body.String())
	}
	if b.eventQuery.BeforeID != 10 || b.eventQuery.Limit != 1 || b.eventQuery.Service != "web" || !b.eventQuery.OnlyErrors {
		t.Fatalf("event query = %+v", b.eventQuery)
	}
	var got EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Events) != 1 || got.Events[0].ID != 9 || !got.HasMore || got.NextBeforeID != 9 {
		t.Fatalf("event page = %+v", got)
	}
}

func TestGlobalEventsParsesTimeRange(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	query := testQueryParam(apiQuerySince, "24h")
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPathQuery(APIPathEvents, query), nil))
	if rec.Code != http.StatusOK || b.eventQuery.Since != 24*time.Hour {
		t.Fatalf("status=%d event query=%+v", rec.Code, b.eventQuery)
	}

	rec = httptest.NewRecorder()
	query = testQueryParam(apiQuerySince, "forever")
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPathQuery(APIPathEvents, query), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid since status = %d, want 400", rec.Code)
	}
}

func TestGlobalEventsRejectsInvalidCursor(t *testing.T) {
	rec := httptest.NewRecorder()
	query := testQueryParam(apiQueryBeforeID, "invalid")
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPathQuery(APIPathEvents, query), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status = %d, want 400", rec.Code)
	}
}

func TestEventLimitCapAndDefault(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, APIPathEvents, nil))
	if b.eventQuery.Limit != defaultEventLimit {
		t.Fatalf("default limit = %d, want %d", b.eventQuery.Limit, defaultEventLimit)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(
		http.MethodGet,
		testPathQuery(APIPathEvents, testQueryParam(APIQueryLimit, "99999")),
		nil,
	))
	if b.eventQuery.Limit != maxEventLimit {
		t.Fatalf("limit not capped: %d, want %d", b.eventQuery.Limit, maxEventLimit)
	}
}

func TestGlobalEventsForwardsFilters(t *testing.T) {
	events := []Event{
		{Time: "2026-06-07T10:00:04Z", Service: "web", Kind: eventKindAction, Action: apiActionRestart, Status: eventStatusOK, Message: "done"},
		{Time: "2026-06-07T10:00:03Z", Service: "db", Kind: eventKindError, Action: apiActionRestart, Status: eventStatusFailed, Message: "blocked"},
		{Time: "2026-06-07T10:00:02Z", Watch: "storage-root", Kind: eventKindHookFailed, Status: eventStatusFailed, Message: "hook failed"},
		{Time: "2026-06-07T10:00:01Z", Watch: "storage-root", Kind: eventKindHook, Status: eventStatusOK, Message: "hook ok"},
	}
	tests := []struct {
		name  string
		query string
		want  EventQuery
	}{
		{name: "service", query: testQueryParam(apiParamService, "db"), want: EventQuery{Limit: defaultEventLimit, Service: "db"}},
		{name: "watch kind", query: testQueryParams(apiQueryWatch, "storage-root", apiQueryKind, eventKindHookFailed), want: EventQuery{Limit: defaultEventLimit, Watch: "storage-root", Kind: eventKindHookFailed}},
		{name: "status", query: testQueryParam(apiQueryStatus, eventStatusFailed), want: EventQuery{Limit: defaultEventLimit, Status: eventStatusFailed}},
		{name: "only errors", query: testQueryParam(apiQueryOnlyErrors, queryBoolOne), want: EventQuery{Limit: defaultEventLimit, OnlyErrors: true}},
		{name: "only errors on", query: testQueryParam(apiQueryOnlyErrors, queryBoolOn), want: EventQuery{Limit: defaultEventLimit, OnlyErrors: true}},
		{name: "filtered limit", query: testQueryParams(apiQueryOnlyErrors, queryBoolTrue, APIQueryLimit, queryBoolOne), want: EventQuery{Limit: 1, OnlyErrors: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{events: events}
			rec := httptest.NewRecorder()
			newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPathQuery(APIPathEvents, tt.query), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			if b.eventQuery != tt.want {
				t.Fatalf("event query = %+v, want %+v", b.eventQuery, tt.want)
			}
			var got EventPage
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(got.Events) == 0 {
				t.Fatal("event page is empty")
			}
		})
	}
}

func TestQueryBoolVocabulary(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{value: queryBoolOne, want: true},
		{value: queryBoolTrue, want: true},
		{value: queryBoolYes, want: true},
		{value: queryBoolOn, want: true},
		{value: " ON ", want: true},
		{value: "off"},
		{value: ""},
		{value: "invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, APIPathEvents, nil)
			query := r.URL.Query()
			query.Set(apiQueryOnlyErrors, tt.value)
			r.URL.RawQuery = query.Encode()
			if got := queryBool(r, apiQueryOnlyErrors); got != tt.want {
				t.Fatalf("queryBool(%q) = %t, want %t", tt.value, got, tt.want)
			}
		})
	}
}

func TestServiceEvents(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("web", apiSegmentEvents), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("service events status %d", rec.Code)
	}
	var got []Event
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || got[0].Service != "web" {
		t.Fatalf("unexpected service events: %+v", got)
	}

	rec = httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("ghost", apiSegmentEvents), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown service events = %d, want 404", rec.Code)
	}
}

func TestMetrics(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(
			testServicePath("web", apiSegmentMetrics),
			testQueryParams(apiQueryCheck, "http", apiQuerySince, "168h"),
		),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status %d", rec.Code)
	}
	if b.metricCheck != "http" || b.metricSince != 168*time.Hour {
		t.Fatalf("params not parsed: check=%q since=%v", b.metricCheck, b.metricSince)
	}
	var got MetricSeries
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Summary.Avg != 12.5 || got.Summary.Max != 40 || got.Unit != "ms" || len(got.Points) != 1 {
		t.Fatalf("unexpected metrics: %+v", got)
	}

	// missing check -> 400
	rec = httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("web", apiSegmentMetrics), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing check = %d, want 400", rec.Code)
	}
	// unknown service -> 404
	rec = httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("ghost", apiSegmentMetrics), testQueryParam(apiQueryCheck, "http")),
		nil,
	))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown service = %d, want 404", rec.Code)
	}
}

func TestServiceRuntimeMetrics(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testServicePath("web", apiSegmentRuntime), testQueryParam(apiQuerySince, "168h")),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("runtime status %d", rec.Code)
	}
	if b.metricSince != 168*time.Hour {
		t.Fatalf("runtime since not parsed: %v", b.metricSince)
	}
	var got ServiceRuntimeMetrics
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Current.Count != 2 || got.Current.RSS != 2048 || got.CPU.Metric != "cpu" || len(got.CPU.Points) != 1 {
		t.Fatalf("runtime metrics = %+v", got)
	}

	rec = httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("ghost", apiSegmentRuntime), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown runtime service = %d, want 404", rec.Code)
	}
}

func TestDaemonMetrics(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		testPathQuery(testAPIPath(apiSegmentDaemon, apiSegmentMetrics), testQueryParam(apiQuerySince, "1h")),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("daemon metrics status %d", rec.Code)
	}
	var got DaemonMetrics
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Current.PID != 123 || got.Current.FDs != 9 || got.CPU.Metric != "cpu" || len(got.CPU.Points) != 1 {
		t.Fatalf("daemon metrics = %+v", got)
	}
}

func TestReleaseLockEndpoint(t *testing.T) {
	b := &fakeBackend{releaseOK: true}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(
		testPathQuery(testLockPath(apiActionRelease), testQueryParam(apiParamName, "backup")),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("release status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(b.releasedLocks) != 1 || b.releasedLocks[0] != "mysql.backup" {
		t.Fatalf("releasedLocks = %v", b.releasedLocks)
	}
}

func TestOperateActions(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	for _, action := range []string{apiActionStart, apiActionStop, apiActionRestart, apiActionRepair, apiActionPause, apiActionResume} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(testServicePath("web", action)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", action, rec.Code)
		}
	}
	want := []string{"web/" + apiActionStart, "web/" + apiActionStop, "web/" + apiActionRestart, "web/" + apiActionRepair, "web/" + apiActionPause, "web/" + apiActionResume}
	if strings.Join(b.operated, ",") != strings.Join(want, ",") {
		t.Fatalf("operated = %v, want %v", b.operated, want)
	}
}

func TestOperateNoCascadeQuery(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(
		testPathQuery(testServicePath("web", apiActionRestart), testQueryParam(apiQueryNoCascade, queryBoolOn)),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("restart no_cascade = %d", rec.Code)
	}
	if len(b.operated) != 1 || b.operated[0] != "web/restart?no_cascade" {
		t.Fatalf("operated = %v, want web/restart?no_cascade", b.operated)
	}
}

func TestStateCompact(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{}).ServeHTTP(rec, postReq(
		testPathQuery(testAPIPath(apiSegmentState, apiActionCompact), testQueryParam(APIQueryBefore, "720h")),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("state compact = %d body=%s", rec.Code, rec.Body.String())
	}
	var out StateCompactResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK || out.Pruned != 3 {
		t.Fatalf("compact result = %+v", out)
	}
}

// assertMonitorToggle POSTs unmonitor then monitor to path(action) and asserts
// the backend state map (fetched via state, which may be lazily created) flips.
func assertMonitorToggle(t *testing.T, h http.Handler, path func(action string) string, state func() map[string]bool, key string) {
	t.Helper()
	for _, tc := range []struct {
		action string
		want   bool
	}{{apiActionUnmonitor, false}, {apiActionMonitor, true}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(path(tc.action)))
		if rec.Code != http.StatusOK || state()[key] != tc.want {
			t.Fatalf("%s: code=%d monitored=%v", tc.action, rec.Code, state())
		}
	}
}

func TestMonitorActions(t *testing.T) {
	b := &fakeBackend{}
	assertMonitorToggle(t, newServer(b),
		func(action string) string { return testServicePath("web", action) },
		func() map[string]bool { return b.monitored }, "web")
}

func TestWatchMonitorActions(t *testing.T) {
	b := &fakeBackend{}
	assertMonitorToggle(t, newServer(b),
		func(action string) string { return testWatchPath("storage-root", action) },
		func() map[string]bool { return b.watchMonitored }, "storage-root")
}

// A mute carries its duration in the for query and an unmute none; the
// backend owns the bounds, so the route refuses only a missing or unparsable
// duration.
func TestNotifyMuteActions(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	for _, tc := range []struct {
		path string
		code int
	}{
		{testServicePath("web", APIActionMute) + "?" + APIQueryFor + "=4h", http.StatusOK},
		{testWatchPath("storage-root", APIActionMute) + "?" + APIQueryFor + "=15m", http.StatusOK},
		{testServicePath("db", APIActionMute), http.StatusBadRequest},
		{testServicePath("db", APIActionMute) + "?" + APIQueryFor + "=soon", http.StatusBadRequest},
		{testWatchPath("disk", APIActionMute) + "?" + APIQueryFor + "=-1h", http.StatusBadRequest},
		{testTargetPath(apiSegmentNotifiers, "ops", APIActionMute) + "?" + APIQueryFor + "=1h", http.StatusOK},
		{testTargetPath(apiSegmentNotifiers, "pager", APIActionMute), http.StatusBadRequest},
		{testTargetPath(apiSegmentNotifiers, "ops", apiActionMonitor), http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(tc.path))
		if rec.Code != tc.code {
			t.Fatalf("%s: code=%d body=%s, want %d", tc.path, rec.Code, rec.Body.String(), tc.code)
		}
	}
	if b.serviceMutes["web"] != 4*time.Hour || b.watchMutes["storage-root"] != 15*time.Minute || b.notifierMutes["ops"] != time.Hour {
		t.Fatalf("mutes = %v / %v / %v", b.serviceMutes, b.watchMutes, b.notifierMutes)
	}
	if _, refused := b.serviceMutes["db"]; refused {
		t.Fatalf("a mute without a valid duration reached the backend: %v", b.serviceMutes)
	}
	if _, refused := b.notifierMutes["pager"]; refused {
		t.Fatalf("a notifier mute without a duration reached the backend: %v", b.notifierMutes)
	}
	for _, path := range []string{testServicePath("web", APIActionUnmute), testWatchPath("storage-root", APIActionUnmute), testTargetPath(apiSegmentNotifiers, "ops", APIActionUnmute)} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(path))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if d, ok := b.serviceMutes["web"]; !ok || d != 0 {
		t.Fatalf("service unmute = %v, want a zero duration", b.serviceMutes)
	}
	if d, ok := b.watchMutes["storage-root"]; !ok || d != 0 {
		t.Fatalf("watch unmute = %v, want a zero duration", b.watchMutes)
	}
	if d, ok := b.notifierMutes["ops"]; !ok || d != 0 {
		t.Fatalf("notifier unmute = %v, want a zero duration", b.notifierMutes)
	}
}

func TestWatchExpandAction(t *testing.T) {
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testWatchPath("storage-root", apiActionExpand)))
	if rec.Code != http.StatusOK {
		t.Fatalf("watch expand: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(b.watchExpanded) != 1 || b.watchExpanded[0] != "storage-root" {
		t.Fatalf("watchExpanded = %v, want storage-root", b.watchExpanded)
	}
}

func TestWatchProbeAndRAIDActions(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	for _, tc := range []struct{ action, confirmation string }{
		{apiActionProbe, ""},
		{apiActionPause, "md0"},
		{apiActionResume, ""},
	} {
		rec := httptest.NewRecorder()
		req := postReq(testWatchPath("raid-md0", tc.action))
		if tc.confirmation != "" {
			req.Header.Set("X-Sermo-Confirm", tc.confirmation)
		}
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code=%d body=%s", tc.action, rec.Code, rec.Body.String())
		}
	}
	if got := b.watchProbed; len(got) != 1 || got[0] != "raid-md0" {
		t.Fatalf("probed = %v", got)
	}
	if got := b.raidControlled; len(got) != 2 || got[0] != "raid-md0/pause/md0" || got[1] != "raid-md0/resume/" {
		t.Fatalf("RAID controls = %v", got)
	}
}

// The manual replication start rides the same watch-action route family and
// reaches its own backend method, not the RAID fallthrough.
func TestWatchReplicationStartAction(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testWatchPath("db-replication", apiActionReplicationStart)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := b.replicationStarted; len(got) != 1 || got[0] != "db-replication" {
		t.Fatalf("replication starts = %v", got)
	}
	if got := b.raidControlled; len(got) != 0 {
		t.Fatalf("replication start must not reach ControlRAID: %v", got)
	}
}

// A configured operator button rides its own route with the shared mutation
// gates and reaches the backend with both the service and the button name.
func TestServiceButtonRoute(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq("/api/services/exim/button/flush-queue"))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := b.buttonsPressed; len(got) != 1 || got[0] != "exim/flush-queue" {
		t.Fatalf("buttons pressed = %v", got)
	}
}

func TestEventsClear(t *testing.T) {
	b := &fakeBackend{
		events: []Event{
			{Time: "2026-06-01T00:00:00Z", Kind: eventKindAction},
			{Time: "2026-06-10T00:00:00Z", Kind: eventKindAlert},
			{Time: "2026-06-12T00:00:00Z", Kind: eventKindAction},
		},
	}
	h := newServer(b)

	// clear all
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testAPIPath(apiSegmentEvents, apiActionClear)))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear all status %d: %s", rec.Code, rec.Body.String())
	}
	if len(b.events) != 0 {
		t.Fatalf("after clear all, events left: %d", len(b.events))
	}

	// repopulate and clear before a date
	b.events = []Event{
		{Time: "2026-06-01T00:00:00Z", Kind: "old"},
		{Time: "2026-06-12T00:00:00Z", Kind: "keep"},
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(
		testPathQuery(testAPIPath(apiSegmentEvents, apiActionClear), testQueryParam(APIQueryBefore, "2026-06-05T00:00:00Z")),
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear before status %d", rec.Code)
	}
	if len(b.events) != 1 || b.events[0].Kind != "keep" {
		t.Fatalf("after prune before, left=%v", b.events)
	}
}

// TestEventsClearReportsStoreFailure pins that a failed persistent delete is not
// reported as success: the events would reappear after a daemon restart.
func TestEventsClearReportsStoreFailure(t *testing.T) {
	b := &fakeBackend{pruneErr: errors.New("database is locked")}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testAPIPath(apiSegmentEvents, apiActionClear)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("clear with a failing store = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	var res ActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.OK || !strings.Contains(res.Message, "database is locked") {
		t.Fatalf("result = %+v, want ok=false naming the store error", res)
	}
}

func TestFailedOperateIsConflict(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer(&fakeBackend{failOp: true}).ServeHTTP(rec, postReq(testServicePath("web", apiActionRestart)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed operate = %d, want 409", rec.Code)
	}
	var res ActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.OK || res.Status != "blocked" {
		t.Fatalf("body = %s (%v), want the refused operation's status", rec.Body.String(), err)
	}
}

func TestSSHSessionCloseEndpointRequiresFullSessionIdentity(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	path := testServicePath("ssh", apiSegmentSessions, "96", apiActionClose)

	for _, query := range []string{
		"",
		testQueryParam(APIQueryStartTicks, "1234"),
		testQueryParam(apiQueryTerminal, "pts/11"),
		testQueryParams(APIQueryStartTicks, "zero", apiQueryTerminal, "pts/11"),
		testQueryParams(APIQueryStartTicks, "1234", apiQueryTerminal, "pts/11", apiQueryManagedByLogind, "maybe"),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(testPathQuery(path, query)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400", query, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testPathQuery(path, testQueryParams(APIQueryStartTicks, "1234", apiQueryTerminal, "pts/11"))))
	if rec.Code != http.StatusOK {
		t.Fatalf("close session status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := b.sshSessionsClosed; len(got) != 1 || got[0].PID != 96 || got[0].StartTicks != 1234 || got[0].Terminal != "pts/11" {
		t.Fatalf("closed sessions = %+v", got)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testPathQuery(path, testQueryParams(
		APIQueryStartTicks, "1234", apiQueryTerminal, "pts/11", apiQueryManagedByLogind, "true",
	))))
	if rec.Code != http.StatusOK || len(b.sshSessionsClosed) != 2 || !b.sshSessionsClosed[1].ManagedByLogind {
		t.Fatalf("managed close status=%d sessions=%+v", rec.Code, b.sshSessionsClosed)
	}
}

func TestTerminalSessionCloseEndpointRequiresFullSessionIdentity(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	path := testServicePath("shells", apiSegmentTerminalSessions, "tmux-sessions", apiActionClose)
	valid := testQueryParams(
		apiQueryMultiplexer, SessionKindTmux, apiQuerySession, "ops", apiQueryUser, "deploy", APIQueryIdentity, "$7:90",
	)
	for _, query := range []string{"", testQueryParams(apiQueryMultiplexer, SessionKindTmux, apiQuerySession, "ops"), testQueryParams(apiQueryMultiplexer, "other", apiQuerySession, "ops", apiQueryUser, "deploy", APIQueryIdentity, "$7:90")} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postReq(testPathQuery(path, query)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400", query, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(testPathQuery(path, valid)))
	if rec.Code != http.StatusOK {
		t.Fatalf("close terminal session status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := b.terminalSessionsClosed; len(got) != 1 || got[0].Check != "tmux-sessions" || got[0].Name != "ops" || got[0].Identity != "$7:90" {
		t.Fatalf("closed terminal sessions = %+v", got)
	}
}

func TestEmptyTerminalSessionCloseEndpointAcceptsConfiguredCheck(t *testing.T) {
	b := &fakeBackend{}
	h := newServer(b)
	path := testServicePath("shells", apiSegmentTerminalSessions, "tmux-sessions", apiActionCloseEmpty)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postReq(path))
	if rec.Code != http.StatusOK {
		t.Fatalf("close empty terminal session status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := b.emptyTerminalSessionsClosed; len(got) != 1 || got[0] != "shells/tmux-sessions" {
		t.Fatalf("closed empty terminal sessions = %+v", got)
	}
}

func TestPreflightEndpoint(t *testing.T) {
	b := &fakeBackend{services: []Service{{Name: "web"}}}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, postReq(testServicePath("web", apiSegmentPreflight)))
	if rec.Code != http.StatusOK {
		t.Fatalf("preflight status = %d, want 200", rec.Code)
	}
	if b.preflightCalled != "web" {
		t.Fatalf("preflightCalled = %q, want web", b.preflightCalled)
	}
	var body PreflightResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.OK || len(body.Checks) != 1 || body.Checks[0].Name != "storage" {
		t.Fatalf("body = %+v", body)
	}
}

func TestServerWriteTimeoutCoversOperationTimeout(t *testing.T) {
	got := serverWriteTimeout(90 * time.Second)
	if got < 90*time.Second {
		t.Fatalf("write timeout %v shorter than operation timeout", got)
	}
	if got := serverWriteTimeout(0); got < defaultOperationTimeout {
		t.Fatalf("zero operation timeout should default write timeout, got %v", got)
	}
}

func TestActionWriteTimeoutUsesReloadedSource(t *testing.T) {
	server := &Server{
		OperationTimeoutSource: func() time.Duration {
			return 90 * time.Second
		},
	}
	if got, want := server.actionWriteTimeout(), serverWriteTimeout(90*time.Second); got != want {
		t.Fatalf("action write timeout = %s, want %s from current source", got, want)
	}
}

type ctxCapturingBackend struct {
	fakeBackend
	delay   time.Duration
	operCtx context.Context
}

func (b *ctxCapturingBackend) Operate(ctx context.Context, name, action string, _ OperateOpts) ActionResult {
	b.operCtx = ctx
	timer := time.NewTimer(b.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ActionResult{OK: true, Message: "ok"}
	case <-ctx.Done():
		return ActionResult{OK: false, Message: ctx.Err().Error()}
	}
}

func TestOperateContextIgnoresRequestCancel(t *testing.T) {
	b := &ctxCapturingBackend{delay: 40 * time.Millisecond}
	srv := &Server{Backend: StaticBackend{Backend: b}, shutdown: context.Background()}
	h := srv.Handler()

	req := postReq(testServicePath("web", apiActionRestart))
	reqCtx, cancel := context.WithCancel(req.Context())
	cancel() // simulate client disconnect / HTTP deadline
	req = req.WithContext(reqCtx)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("operate status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if b.operCtx == reqCtx {
		t.Fatal("operate must not use the request context")
	}
	if b.operCtx.Err() != nil {
		t.Fatalf("operate context cancelled early: %v", b.operCtx.Err())
	}
}

func TestOperateContextCancelsOnDaemonShutdown(t *testing.T) {
	shutdown, cancel := context.WithCancel(context.Background())
	cancel()
	b := &ctxCapturingBackend{delay: time.Hour}
	srv := &Server{Backend: StaticBackend{Backend: b}, shutdown: shutdown}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, postReq(testServicePath("web", apiActionRestart)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("operate after shutdown = %d, want %d", rec.Code, http.StatusConflict)
	}
	if b.operCtx == nil || b.operCtx.Err() == nil {
		t.Fatal("operation context must be cancelled with daemon shutdown")
	}
}

func TestGetOnActionRouteNotAllowed(t *testing.T) {
	// Only POST is registered for the action route; GET must not operate.
	b := &fakeBackend{}
	rec := httptest.NewRecorder()
	newServer(b).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testServicePath("web", apiActionStart), nil))
	if rec.Code == http.StatusOK || len(b.operated) != 0 {
		t.Fatalf("GET should not trigger an action: code=%d operated=%v", rec.Code, b.operated)
	}
}

// assertQueryParse feeds in as query param on path and checks parse returns want.
func assertQueryParse[T comparable](t *testing.T, path, param, in string, parse func(*http.Request) T, want T) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, testPathQuery(path, testQueryParam(param, in)), nil)
	if got := parse(req); got != want {
		t.Errorf("%s=%s -> %v, want %v", param, in, got, want)
	}
}

func TestEventLimitParsing(t *testing.T) {
	check := func(in string, want int) {
		assertQueryParse(t, APIPathEvents, APIQueryLimit, in, eventLimit, want)
	}
	check("5", 5)
	// A non-positive limit is ignored (n > 0 guard), keeping the default.
	check("0", defaultEventLimit)
	// Over the cap is clamped.
	check("100000", maxEventLimit)
}

func TestSeriesSinceParsing(t *testing.T) {
	srv := &Server{}
	check := func(in string, want time.Duration) {
		assertQueryParse(t, routePathRoot, apiQuerySince, in, srv.seriesSince, want)
	}
	check("2h", 2*time.Hour)
	// A non-positive duration is ignored (d > 0 guard), keeping the default.
	check("0s", defaultSeriesWindow)
	// Without a configured retention the cap is the built-in coarsest window.
	check("100000h", defaultMaxSeriesWindow)

	// A configured retention becomes the cap.
	configured := &Server{MaxSeriesWindow: 48 * time.Hour}
	assertQueryParse(t, routePathRoot, apiQuerySince, "100000h", configured.seriesSince, 48*time.Hour)
}

func TestIsErrorEventClassification(t *testing.T) {
	errorEvents := []Event{
		{Kind: eventKindError},
		{Kind: eventKindError, Severity: "critical"},
		{Kind: eventKindHookFailed},
		{Kind: "notify-failed"},
		{Kind: eventKindAction, Status: eventStatusFailed},
		{Kind: eventKindAction, Status: eventStatusError},
		{Kind: eventKindAction, Status: "blocked"},
		{Kind: eventKindAction, Status: "orphan_processes"},
		{Kind: eventKindAction, Status: "preflight_failed"},
		{Kind: eventKindAction, Status: "postflight_failed"},
	}
	for _, e := range errorEvents {
		if !IsErrorEvent(e) {
			t.Fatalf("IsErrorEvent(%+v) = false, want true", e)
		}
	}
	okEvents := []Event{
		{Kind: eventKindAction, Status: "ok"},
		{Kind: eventKindAlert},
		{Kind: "recovered"},
		{Kind: "recovered", Severity: "debug"},
		{Kind: "recovered", Severity: "info"},
		{Kind: "recovered", Severity: "warning"},
		{Kind: "recovered", Severity: "error"},
		{Kind: "recovered", Severity: "critical"},
		{Kind: "reload"},
		// An advisory watch whose probe became unavailable raises an error
		// graded below an outage: it stays out of the errors-only feed.
		{Kind: eventKindError, Severity: "warning"},
	}
	for _, e := range okEvents {
		if IsErrorEvent(e) {
			t.Fatalf("IsErrorEvent(%+v) = true, want false", e)
		}
	}
}

func (f *fakeBackend) SilenceWatchAlarm(_ context.Context, name, revision string) ActionResult {
	return ActionResult{OK: name != "" && revision != "", Message: "alarm silenced"}
}

func TestWatchSilenceActionGates(t *testing.T) {
	for _, tc := range []struct {
		name, revision, generation string
		csrf                       bool
		status                     int
	}{
		{"silence", "current", "7", true, http.StatusOK},
		{"missing revision", "", "7", true, http.StatusConflict},
		{"stale generation", "current", "6", true, http.StatusPreconditionFailed},
		{"missing CSRF", "current", "7", false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := postReq(testWatchPath("disk", APIActionSilence) + "?" + APIQueryRevision + "=" + tc.revision)
			req.Header.Set(HeaderGeneration, tc.generation)
			if !tc.csrf {
				req.Header.Del(HeaderCSRF)
			}
			rec := httptest.NewRecorder()
			newServer(&pinnedMutationBackend{generation: 7}).ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestServerListenReportsABusyAddress(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	s := &Server{Addr: held.Addr().String()}
	if ln, err := s.Listen(context.Background()); err == nil {
		_ = ln.Close()
		t.Fatal("Listen on a held address succeeded")
	} else if !strings.Contains(err.Error(), held.Addr().String()) {
		t.Fatalf("Listen error = %v, want the address named", err)
	}
}

func TestServerRunServesTheListenerUntilCancelled(t *testing.T) {
	s := &Server{Addr: "127.0.0.1:0", Backend: StaticBackend{Backend: &fakeBackend{}}}
	ln, err := s.Listen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + routePathLivez)
	if err != nil {
		t.Fatalf("GET /livez on the bound listener: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/livez status = %d, want 200", resp.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
