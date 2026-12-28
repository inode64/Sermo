package operation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/locks"
	"sermo/internal/metrics"
	"sermo/internal/process"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

type fakeManager struct {
	stopped          bool
	resetKeepsState  bool
	stopLeavesActive bool
	stopErr          error
	startErr         error
	reloadErr        error
	resumeErr        error
	pauseErr         error
	pauseKeepsState  bool // Pause succeeds but the backend still reports the old status
	resetErr         error
	status           servicemgr.Status
	statusSteps      []servicemgr.Status
	statusCalls      int
	statusErr        error
	calls            []string
	errOn            map[string]error // per-call ("start <unit>"/"stop <unit>") error override
	canReload        bool             // SupportsReload result
	reloadSupportErr error
}

// record logs a "verb unit" call and returns the per-call errOn override if set,
// otherwise dflt.
func (m *fakeManager) record(verb, s string, dflt error) error {
	call := verb + " " + s
	m.calls = append(m.calls, call)
	if err, ok := m.errOn[call]; ok {
		return err
	}
	return dflt
}

func (m *fakeManager) Start(_ context.Context, s string) error {
	m.stopped = false
	return m.record("start", s, m.startErr)
}

func (m *fakeManager) Stop(_ context.Context, s string) error {
	err := m.record("stop", s, m.stopErr)
	if err == nil && !m.stopLeavesActive {
		m.stopped = true
	}
	return err
}

func (m *fakeManager) Reload(_ context.Context, s string) error {
	m.calls = append(m.calls, "reload "+s)
	return m.reloadErr
}

func (m *fakeManager) Resume(_ context.Context, s string) error {
	m.calls = append(m.calls, "resume "+s)
	return m.resumeErr
}

func (m *fakeManager) Pause(_ context.Context, s string) error {
	m.calls = append(m.calls, "pause "+s)
	if m.pauseErr == nil && !m.pauseKeepsState {
		m.status = servicemgr.StatusPaused
	}
	return m.pauseErr
}

func (m *fakeManager) SupportsReload(_ context.Context, s string) (bool, error) {
	m.calls = append(m.calls, "supports-reload "+s)
	return m.canReload, m.reloadSupportErr
}

func (m *fakeManager) Status(_ context.Context, s string) (servicemgr.ServiceStatus, error) {
	if m.stopped {
		return servicemgr.ServiceStatus{Status: servicemgr.StatusInactive}, m.statusErr
	}
	if m.statusCalls < len(m.statusSteps) {
		status := m.statusSteps[m.statusCalls]
		m.statusCalls++
		return servicemgr.ServiceStatus{Status: status}, m.statusErr
	}
	return servicemgr.ServiceStatus{Status: m.status}, m.statusErr
}

func (m *fakeManager) ResetState(_ context.Context, s string) error {
	m.calls = append(m.calls, "reset "+s)
	if m.resetErr == nil && !m.resetKeepsState {
		m.stopped = true
	}
	return m.resetErr
}

func (m *fakeManager) did(call string) bool {
	return slices.Contains(m.calls, call)
}

type harness struct {
	mgr           *fakeManager
	backend       string
	lockErr       error
	released      int
	named         []locks.Lock
	guardRule     string
	guardReason   string
	guardErr      error
	preflight     checks.Outcome
	postflight    checks.Outcome
	discoverSteps [][]process.Process
	discoverErrs  []error
	discoverCalls int
	reaper        process.Reaper
	killPolicy    process.KillPolicy
	emitted       []Result
}

func defaultHarness() *harness {
	return &harness{
		mgr:        &fakeManager{status: servicemgr.StatusActive},
		backend:    string(servicemgr.BackendSystemd),
		preflight:  checks.Outcome{OK: true},
		postflight: checks.Outcome{OK: true},
	}
}

func (h *harness) discover() ([]process.Process, error) {
	i := h.discoverCalls
	h.discoverCalls++
	var err error
	if i < len(h.discoverErrs) {
		err = h.discoverErrs[i]
	}
	if i < len(h.discoverSteps) {
		return h.discoverSteps[i], err
	}
	if len(h.discoverSteps) == 0 {
		return nil, err
	}
	return h.discoverSteps[len(h.discoverSteps)-1], err
}

func (h *harness) engine() Engine {
	return Engine{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: h.backend,
		Manager: h.mgr,
		AcquireLock: func(time.Duration) (func() error, error) {
			if h.lockErr != nil {
				return nil, h.lockErr
			}
			return func() error { h.released++; return nil }, nil
		},
		NamedLocks: func() ([]locks.Lock, error) { return h.named, nil },
		Guard: func(context.Context, string) (rules.GuardBlock, error) {
			return rules.GuardBlock{Rule: h.guardRule, Reason: h.guardReason}, h.guardErr
		},
		Preflight:        func(context.Context) checks.Outcome { return h.preflight },
		Postflight:       func(context.Context) checks.Outcome { return h.postflight },
		ReloadFunc:       func(ctx context.Context) error { return h.mgr.Reload(ctx, "mysqld") },
		ResumeFunc:       func(ctx context.Context) error { return h.mgr.Resume(ctx, "mysqld") },
		PauseFunc:        func(ctx context.Context) error { return h.mgr.Pause(ctx, "mysqld") },
		Discover:         h.discover,
		Reaper:           h.reaper,
		KillPolicy:       h.killPolicy,
		Sleep:            func(time.Duration) {},
		OperationTimeout: DefaultOperationTimeout,
		Emit:             func(r Result) { h.emitted = append(h.emitted, r) },
	}
}

func (h *harness) action(t *testing.T, action string) Result {
	t.Helper()
	res := h.engine().Do(context.Background(), action)
	if len(h.emitted) != 1 {
		t.Fatalf("Emit called %d times, want exactly 1", len(h.emitted))
	}
	if h.emitted[0].Status != res.Status {
		t.Fatalf("emitted result %q != returned %q", h.emitted[0].Status, res.Status)
	}
	return res
}

func (h *harness) restart(t *testing.T) Result {
	t.Helper()
	return h.action(t, "restart")
}

// newInvalidTreeEngine builds an Engine over a real locker/scanner/discoverer on a
// throwaway TempDir with the given config Tree, returning the engine and its fake
// manager so callers can assert on manager calls. defaultHarness cannot cover a
// custom Tree, which is what these config-validation tests exercise.
func newInvalidTreeEngine(t *testing.T, service, unit string, tree map[string]any) (Engine, *fakeManager) {
	t.Helper()
	return newInvalidTreeEngineWithCheckDeps(t, service, unit, tree, checks.Deps{})
}

func newInvalidTreeEngineWithCheckDeps(t *testing.T, service, unit string, tree map[string]any, checkDeps checks.Deps) (Engine, *fakeManager) {
	t.Helper()
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service:    service,
		Unit:       unit,
		Backend:    "systemd",
		Tree:       tree,
		Manager:    mgr,
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{Reader: &countingPIDReader{}},
		CheckDeps:  checkDeps,
		Sleep:      func(time.Duration) {},
	})
	return engine, mgr
}

func TestRestartOK(t *testing.T) {
	h := defaultHarness()
	res := h.restart(t)
	if !res.OK() {
		t.Fatalf("status = %q, want ok (%s)", res.Status, res.Message)
	}
	if !h.mgr.did("stop mysqld") || !h.mgr.did("start mysqld") {
		t.Fatalf("expected stop then start, calls=%v", h.mgr.calls)
	}
	if h.released != 1 {
		t.Errorf("op lock released %d times, want 1", h.released)
	}
}

// A lock that could not be released blocks the service until its TTL; the
// operation's single event must say so instead of discarding the error.
func TestReleaseErrorIsReportedInTheEvent(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.AcquireLock = func(time.Duration) (func() error, error) {
		return func() error { return errors.New("lock directory busy") }, nil
	}
	res := e.Do(context.Background(), "restart")
	if !res.OK() || !strings.Contains(res.Message, "release operation lock: lock directory busy") {
		t.Fatalf("result = %s %q, want the release failure as a warning", res.Status, res.Message)
	}
	if len(h.emitted) != 1 || h.emitted[0].Message != res.Message {
		t.Fatalf("emitted = %+v, want one event carrying the warning", h.emitted)
	}
}

type panicOnStartManager struct{ *fakeManager }

func (m panicOnStartManager) Start(context.Context, string) error { panic("backend bug") }

// A panic after the stop phase must not be audited as "restart ok": the one
// event reports failure, the lock is released and the panic still propagates.
func TestPanicEmitsFailedEventAndReleasesLock(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	e.Manager = panicOnStartManager{h.mgr}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		e.Do(context.Background(), "restart")
	}()
	if recovered == nil {
		t.Fatal("panic was swallowed; the caller's recovery must still see it")
	}
	if len(h.emitted) != 1 || h.emitted[0].Status != ResultFailed || !strings.Contains(h.emitted[0].Message, "panic during restart: backend bug") {
		t.Fatalf("emitted = %+v, want one failed event naming the panic", h.emitted)
	}
	if h.released != 1 {
		t.Fatalf("op lock released %d times, want 1", h.released)
	}
}

func TestSectionRunnerBuildIssueBlocksRequiredPreflight(t *testing.T) {
	tree := map[string]any{
		"preflight": map[string]any{
			"cpu": map[string]any{"type": "metric", "name": "cpu", "op": ">", "value": "90"},
		},
	}

	out := sectionRunner(tree, checks.Deps{Service: "web", DefaultTimeout: time.Second}, nil)(context.Background())
	if out.OK {
		t.Fatalf("outcome OK = true, want required build warning to fail: %+v", out)
	}
	if len(out.Results) != 1 || out.Results[0].Check != "cpu" || out.Results[0].OK || out.Results[0].Optional {
		t.Fatalf("results = %+v, want required failed build-warning result", out.Results)
	}
}

// A cert endpoint that cannot be reached keeps OK so failed: stays quiet, but
// nothing was observed: a gate must not take that as a pass.
func TestSectionRunnersRefuseAnUnreachedCertEndpoint(t *testing.T) {
	deps := checks.Deps{Service: "web", DefaultTimeout: time.Second, CertSampler: func(context.Context, string, string, string, bool) (checks.CertSample, error) {
		return checks.CertSample{}, errors.New("connection refused")
	}}
	entry := func(optional bool) map[string]any {
		return map[string]any{"type": checks.CheckTypeCert, "host": "host-a", "verify": true, "optional": optional}
	}
	for _, tc := range []struct {
		name string
		run  func(optional bool) checks.Outcome
	}{
		{"preflight", func(optional bool) checks.Outcome {
			tree := map[string]any{"preflight": map[string]any{"cert": entry(optional)}}
			return sectionRunner(tree, deps, nil)(context.Background())
		}},
		{"verify", func(optional bool) checks.Outcome {
			tree := map[string]any{"checks": map[string]any{"cert": entry(optional)}}
			return verifyRunner(tree, deps, nil)(context.Background())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := tc.run(false)
			if out.OK {
				t.Fatalf("outcome OK with the endpoint unreachable: %+v", out)
			}
			if len(out.Results) != 1 || out.Results[0].OK {
				t.Fatalf("results = %+v, want the row that blocked to read as not passed", out.Results)
			}
			if !tc.run(true).OK {
				t.Fatal("an optional check warns, it does not block")
			}
		})
	}
}

func TestVerifyRunnerSourcesOnlyVerifyChecks(t *testing.T) {
	deps := checks.Deps{Service: "web", DefaultTimeout: time.Second}
	missing := "/nonexistent-verify-probe-xyz"

	// Only the verify-flagged check counts; a plain monitoring check is ignored.
	tree := map[string]any{"checks": map[string]any{
		"present":   map[string]any{"type": "file_exists", "path": "/", "verify": true},
		"monitored": map[string]any{"type": "file_exists", "path": missing},
	}}
	out := verifyRunner(tree, deps, nil)(context.Background())
	if !out.OK {
		t.Fatalf("outcome OK = false; only the passing verify check should count: %+v", out)
	}
	if len(out.Results) != 1 || out.Results[0].Check != "present" {
		t.Fatalf("results = %+v, want only the verify check", out.Results)
	}

	// A required verify check that fails blocks the outcome (postflight_failed).
	bad := map[string]any{"checks": map[string]any{
		"health": map[string]any{"type": "file_exists", "path": missing, "verify": true},
	}}
	if verifyRunner(bad, deps, nil)(context.Background()).OK {
		t.Fatalf("a failing required verify check must fail the outcome")
	}

	// An optional verify failure is a warning, not a failure.
	opt := map[string]any{"checks": map[string]any{
		"health": map[string]any{"type": "file_exists", "path": missing, "verify": true, "optional": true},
	}}
	if !verifyRunner(opt, deps, nil)(context.Background()).OK {
		t.Fatalf("a failing OPTIONAL verify check is a warning, not a failure")
	}

	// No verify checks at all is a trivial pass (as a missing postflight was).
	none := map[string]any{"checks": map[string]any{
		"mon": map[string]any{"type": "file_exists", "path": missing},
	}}
	if !verifyRunner(none, deps, nil)(context.Background()).OK {
		t.Fatalf("no verify checks should be a trivial pass")
	}
}

// TestNewWiresVerifyChecksAsPostflight locks the wiring: operation.New must build
// the engine's Postflight closure from verify:true checks (not a postflight section).
func TestNewWiresVerifyChecksAsPostflight(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	missing := "/nonexistent-verify-wiring-xyz"
	engine := New(Config{
		Service: "web",
		Unit:    "nginx",
		Backend: "systemd",
		Tree: map[string]any{"checks": map[string]any{
			"health":    map[string]any{"type": "file_exists", "path": missing, "verify": true},
			"monitored": map[string]any{"type": "file_exists", "path": missing}, // no verify → not run
		}},
		CheckDeps:  checks.Deps{DefaultTimeout: time.Second},
		Manager:    &fakeManager{status: servicemgr.StatusActive},
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{Reader: &countingPIDReader{}},
		Sleep:      func(time.Duration) {},
	})
	out := engine.Postflight(context.Background())
	if out.OK {
		t.Fatalf("Postflight must fail when a required verify check fails: %+v", out)
	}
	if len(out.Results) != 1 || out.Results[0].Check != "health" {
		t.Fatalf("Postflight must source ONLY verify:true checks, got %+v", out.Results)
	}
}

func TestSectionRunnerMetricSampleEnablesMetricPreflight(t *testing.T) {
	tree := map[string]any{
		"preflight": map[string]any{
			"load": map[string]any{"type": "metric", "name": "load1", "scope": "system", "op": "<", "value": "10"},
		},
	}
	sample := func(context.Context) checks.MetricReader {
		return func(scope, name string) (metrics.Reading, bool) {
			if scope != "system" || name != "load1" {
				return metrics.Reading{}, false
			}
			return metrics.Reading{Absolute: 1.5, HasAbsolute: true, Ready: true}, true
		}
	}

	out := sectionRunner(tree, checks.Deps{Service: "web", DefaultTimeout: time.Second}, sample)(context.Background())
	if !out.OK {
		t.Fatalf("outcome OK = false, want metric preflight to pass with MetricSample: %+v", out)
	}
}

func TestSectionRunnerOptionalBuildIssueDoesNotBlock(t *testing.T) {
	tree := map[string]any{
		"preflight": map[string]any{
			"cpu": map[string]any{"type": "metric", "name": "cpu", "op": ">", "value": "90", "optional": true},
		},
	}

	out := sectionRunner(tree, checks.Deps{Service: "web", DefaultTimeout: time.Second}, nil)(context.Background())
	if !out.OK {
		t.Fatalf("outcome OK = false, want optional build warning to pass: %+v", out)
	}
	if len(out.Results) != 1 || out.Results[0].Check != "cpu" || !out.Results[0].Optional {
		t.Fatalf("results = %+v, want optional build-warning result", out.Results)
	}
}

func TestResumeOK(t *testing.T) {
	h := defaultHarness()
	res := h.engine().Do(context.Background(), actionResume)
	if !res.OK() {
		t.Fatalf("status = %q, want ok (%s)", res.Status, res.Message)
	}
	if !h.mgr.did("resume mysqld") {
		t.Fatalf("expected resume call, calls=%v", h.mgr.calls)
	}
}

// Pause freezes the workload in place: like stop it skips preflight (a failing
// config check must not keep an operator from pausing), and it succeeds only
// once the backend reports the target paused.
func TestPauseOK(t *testing.T) {
	h := defaultHarness()
	h.preflight = checks.Outcome{OK: false, Results: []checks.Result{{Check: "config", OK: false}}}
	res := h.action(t, ActionPause)
	if !res.OK() {
		t.Fatalf("status = %q, want ok (%s)", res.Status, res.Message)
	}
	if !h.mgr.did("pause mysqld") || h.mgr.did("stop mysqld") {
		t.Fatalf("calls = %v, want only the pause", h.mgr.calls)
	}
	if h.released != 1 {
		t.Fatalf("operation lock released %d times, want 1", h.released)
	}
}

func TestPauseFailsWhenBackendDoesNotReportPaused(t *testing.T) {
	h := defaultHarness()
	h.mgr.pauseKeepsState = true
	res := h.action(t, ActionPause)
	if res.Status != ResultFailed || res.Message != "service not paused after pause" {
		t.Fatalf("res = %s %q, want failed/not paused", res.Status, res.Message)
	}
}

func TestPauseBackendErrorSurfaces(t *testing.T) {
	h := defaultHarness()
	h.mgr.pauseErr = errors.New("domain is not running")
	res := h.action(t, ActionPause)
	if res.Status != ResultFailed || !strings.Contains(res.Message, "domain is not running") {
		t.Fatalf("res = %s %q, want the backend error", res.Status, res.Message)
	}
}

func TestPauseUnsupported(t *testing.T) {
	h := defaultHarness()
	engine := h.engine()
	engine.PauseFunc = nil
	res := engine.Do(context.Background(), ActionPause)
	if res.Status != ResultFailed || !strings.Contains(res.Message, "unsupported") {
		t.Fatalf("res = %s %q, want failed/unsupported", res.Status, res.Message)
	}
	if h.mgr.did("pause mysqld") {
		t.Fatalf("must not call manager without PauseFunc, calls=%v", h.mgr.calls)
	}
}

func TestResumeUnsupported(t *testing.T) {
	h := defaultHarness()
	engine := h.engine()
	engine.ResumeFunc = nil
	res := engine.Do(context.Background(), actionResume)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "unsupported") {
		t.Fatalf("message = %q, want unsupported", res.Message)
	}
	if h.mgr.did("resume mysqld") {
		t.Fatalf("must not call manager without ResumeFunc, calls=%v", h.mgr.calls)
	}
}

func TestServiceFailedAfterVerb(t *testing.T) {
	cases := []struct {
		verb string
		call func(Engine, context.Context) Result
	}{
		{"resume", func(e Engine, ctx context.Context) Result { return e.Do(ctx, actionResume) }},
		{"reload", func(e Engine, ctx context.Context) Result { return e.Do(ctx, actionReload) }},
	}
	for _, c := range cases {
		t.Run(c.verb, func(t *testing.T) {
			h := defaultHarness()
			h.mgr.status = servicemgr.StatusFailed
			res := c.call(h.engine(), context.Background())
			want := "service failed after " + c.verb
			if res.Status != ResultFailed || res.Message != want {
				t.Fatalf("res = %+v, want failed with %q", res, want)
			}
		})
	}
}

// failureCauseManager is a backend that knows why its unit failed.
type failureCauseManager struct {
	*fakeManager
	cause string
}

func (m failureCauseManager) FailureCause(context.Context, string) string { return m.cause }

// The result carries what the backend knows of the failure, so "port already
// in use" and "crashed" do not read the same; a backend that knows nothing
// leaves the plain message.
func TestServiceFailedAfterVerbCarriesTheCause(t *testing.T) {
	for _, cause := range []string{"main process exited with status 1; journalctl -u mysqld.service has its output", ""} {
		h := defaultHarness()
		h.mgr.status = servicemgr.StatusFailed
		e := h.engine()
		e.Manager = failureCauseManager{fakeManager: h.mgr, cause: cause}
		res := e.Do(context.Background(), actionResume)
		want := "service failed after resume"
		if cause != "" {
			want += ": " + cause
		}
		if res.Status != ResultFailed || res.Message != want {
			t.Fatalf("res = %+v, want failed with %q", res, want)
		}
	}
}

func TestStopReconcilesInitState(t *testing.T) {
	h := defaultHarness()
	res := h.engine().Do(context.Background(), actionStop)
	if !res.OK() {
		t.Fatalf("stop status = %q (%s)", res.Status, res.Message)
	}
	// A clean stop (no residuals) must reconcile the init's recorded state.
	want := []string{"stop mysqld", "reset mysqld"}
	if !reflect.DeepEqual(h.mgr.calls, want) {
		t.Fatalf("calls = %v, want %v", h.mgr.calls, want)
	}
}

func TestRestartReconcilesBetweenStopAndStart(t *testing.T) {
	h := defaultHarness()
	res := h.restart(t)
	if !res.OK() {
		t.Fatalf("status = %q (%s)", res.Status, res.Message)
	}
	want := []string{"stop mysqld", "reset mysqld", "start mysqld"}
	if !reflect.DeepEqual(h.mgr.calls, want) {
		t.Fatalf("calls = %v, want stop->reset->start", h.mgr.calls)
	}
}

func TestStopWithResidualsSkipsReset(t *testing.T) {
	h := defaultHarness()
	// ForceKill is false, so a discovered residual is reported as an orphan and
	// the stop does not complete cleanly.
	h.discoverSteps = [][]process.Process{{{PID: 4242}}}
	res := h.engine().Do(context.Background(), actionStop)
	if res.Status != ResultOrphanProcesses {
		t.Fatalf("status = %q, want orphan_processes", res.Status)
	}
	if h.mgr.did("reset mysqld") {
		t.Fatalf("must not reconcile init state while residuals remain, calls=%v", h.mgr.calls)
	}
}

func TestOperationLockBlocksAllServiceActions(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart", "reload", "resume"} {
		t.Run(action, func(t *testing.T) {
			h := defaultHarness()
			h.lockErr = &locks.HeldError{Service: "mysql-main", Lock: locks.Lock{Path: "/run/sermo/ops/mysql-main.lock"}}

			res := h.action(t, action)
			if res.Status != ResultBlocked || res.Message != "operation in progress" {
				t.Fatalf("res = %+v, want blocked/operation in progress", res)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("service action must not run while op lock is held; calls=%v", h.mgr.calls)
			}
			if h.released != 0 {
				t.Fatalf("must not release a lock it never acquired (released=%d)", h.released)
			}
			if len(res.Locks) != 1 {
				t.Fatalf("blocked-by-lock result should carry the held lock")
			}
		})
	}
}

func TestNamedRuntimeLockBlocksAllServiceActions(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart", "reload", "resume"} {
		t.Run(action, func(t *testing.T) {
			h := defaultHarness()
			h.named = []locks.Lock{{Service: "mysql-main", Name: "backup", State: locks.StateActive}}

			res := h.action(t, action)
			if res.Status != ResultBlocked || res.Message != "blocked by active runtime lock" {
				t.Fatalf("res = %+v, want blocked by active runtime lock", res)
			}
			if len(res.Locks) != 1 || res.Locks[0].Name != "backup" {
				t.Fatalf("result should list the active named lock: %+v", res.Locks)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("service action must not run while a named lock is active; calls=%v", h.mgr.calls)
			}
			if h.released != 1 {
				t.Fatalf("op lock must be released (released=%d)", h.released)
			}
		})
	}
}

func TestRestartIgnoresStaleNamedLock(t *testing.T) {
	h := defaultHarness()
	h.named = []locks.Lock{{Service: "mysql-main", State: locks.StateExpired}}
	if res := h.restart(t); !res.OK() {
		t.Fatalf("an expired named lock must not block: %+v", res)
	}
}

func TestReloadRunsPreflightThenReload(t *testing.T) {
	h := defaultHarness()
	res := h.engine().Do(context.Background(), actionReload)
	if res.Status != ResultOK {
		t.Fatalf("status = %q, want ok", res.Status)
	}
	if !h.mgr.did("reload mysqld") {
		t.Errorf("reload must call Manager.Reload; calls=%v", h.mgr.calls)
	}
	if h.mgr.did("stop mysqld") || h.mgr.did("start mysqld") {
		t.Errorf("reload must not stop/start; calls=%v", h.mgr.calls)
	}
}

func TestReloadWithoutConfiguredFunctionFailsClosed(t *testing.T) {
	h := defaultHarness()
	engine := h.engine()
	engine.ReloadFunc = nil

	res := engine.Do(context.Background(), actionReload)
	if res.Status != ResultFailed || !strings.Contains(res.Message, "unsupported") {
		t.Fatalf("reload result = %+v, want unsupported failure", res)
	}
	if h.mgr.did("reload mysqld") {
		t.Fatalf("reload without a configured function called manager directly: %v", h.mgr.calls)
	}
}

func TestReloadSupportedUsesNativeOrBackendCapability(t *testing.T) {
	ctx := context.Background()

	native, err := ReloadSupported(ctx, map[string]any{
		"reload": map[string]any{"command": []any{"/bin/true"}},
	}, &fakeManager{}, "acpid")
	if err != nil || !native {
		t.Fatalf("native reload support = %v, %v; want true, nil", native, err)
	}

	mgr := &fakeManager{canReload: true}
	backend, err := ReloadSupported(ctx, map[string]any{}, mgr, "nginx")
	if err != nil || !backend {
		t.Fatalf("backend reload support = %v, %v; want true, nil", backend, err)
	}
	if !mgr.did("supports-reload nginx") {
		t.Fatalf("manager calls = %v, want supports-reload nginx", mgr.calls)
	}

	unsupported, err := ReloadSupported(ctx, map[string]any{}, &fakeManager{}, "acpid")
	if err != nil || unsupported {
		t.Fatalf("unsupported reload = %v, %v; want false, nil", unsupported, err)
	}

	invalid, err := ReloadSupported(ctx, map[string]any{
		"reload": map[string]any{"signal": "NOPE"},
	}, &fakeManager{}, "bad")
	if err == nil || invalid {
		t.Fatalf("invalid reload = %v, %v; want false with error", invalid, err)
	}
}

func TestPreflightBlocksReloadAndResume(t *testing.T) {
	for _, action := range []string{"reload", "resume"} {
		t.Run(action, func(t *testing.T) {
			h := defaultHarness()
			h.preflight = checks.Outcome{OK: false, Results: []checks.Result{{Check: "config", OK: false}}}

			res := h.action(t, action)
			if res.Status != ResultPreflightFailed {
				t.Fatalf("status = %q, want preflight_failed", res.Status)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("must not run %s when preflight fails; calls=%v", action, h.mgr.calls)
			}
			if len(res.Checks) != 1 {
				t.Fatalf("result should carry the preflight check results")
			}
		})
	}
}

func TestReloadFailureSurfaces(t *testing.T) {
	h := defaultHarness()
	h.mgr.reloadErr = errors.New("no ExecReload")
	res := h.engine().Do(context.Background(), actionReload)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
}

func TestRestartPreflightFailed(t *testing.T) {
	h := defaultHarness()
	h.preflight = checks.Outcome{OK: false, Results: []checks.Result{{Check: "config", OK: false}}}
	res := h.restart(t)
	if res.Status != ResultPreflightFailed {
		t.Fatalf("status = %q, want preflight_failed", res.Status)
	}
	if h.mgr.did("stop mysqld") {
		t.Error("must not stop when preflight fails")
	}
	if len(res.Checks) != 1 {
		t.Errorf("result should carry the preflight check results")
	}
}

func TestRestartGuardBlocks(t *testing.T) {
	h := defaultHarness()
	h.guardRule = "block-restart-during-backup"
	h.guardReason = "backup running"
	res := h.restart(t)
	if res.Status != ResultBlocked || res.Message != "backup running" || res.Guard != "block-restart-during-backup" {
		t.Fatalf("res = %+v, want blocked/backup running by the named guard", res)
	}
	if h.mgr.did("stop mysqld") {
		t.Error("must not stop when a guard blocks")
	}
}

func TestGuardBlocksStartStopReloadAndResume(t *testing.T) {
	for _, action := range []string{"start", "stop", "reload", "resume", ActionPause} {
		t.Run(action, func(t *testing.T) {
			h := defaultHarness()
			h.guardRule = "block-restart-during-backup"
			h.guardReason = "backup running"

			res := h.action(t, action)
			if res.Status != ResultBlocked || res.Message != "backup running" {
				t.Fatalf("res = %+v, want blocked/backup running", res)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("must not run %s when a guard blocks; calls=%v", action, h.mgr.calls)
			}
		})
	}
}

func TestRestartGuardErrorFailsSafe(t *testing.T) {
	h := defaultHarness()
	h.guardErr = errors.New("cannot evaluate")
	if res := h.restart(t); res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed on guard error", res.Status)
	}
}

// A restart whose authority the engine could not read never touched the service:
// it is no attempt that arms the cooldown or carries a cascade.
func TestRestartTheEngineCannotAuthorizeIsNoAttempt(t *testing.T) {
	unreadable := errors.New("input/output error")
	for name, breakEngine := range map[string]func(*harness, *Engine){
		"configuration": func(_ *harness, e *Engine) { e.ConfigError = unreadable },
		"lock":          func(h *harness, _ *Engine) { h.lockErr = unreadable },
		"named locks":   func(_ *harness, e *Engine) { e.NamedLocks = func() ([]locks.Lock, error) { return nil, unreadable } },
		"guard":         func(h *harness, _ *Engine) { h.guardErr = unreadable },
	} {
		t.Run(name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			breakEngine(h, &e)
			res := e.Do(t.Context(), "restart")
			if res.Status != ResultFailed || res.RecordsRemediation() {
				t.Fatalf("result = %+v, records remediation = %v; want a failure that is no attempt", res, res.RecordsRemediation())
			}
		})
	}
}

// Repair ends in a start, so a guard that forbids starting the service (e.g.
// during a volume migration) must also deny repair.
func TestRepairBlockedByStartGuard(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "migrating")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tree := map[string]any{
		"rules": map[string]any{
			"block-start-during-migration": map[string]any{
				"type": "guard", "blocks": []any{"start"},
				"if":   map[string]any{"file": map[string]any{"path": flag, "exists": true}},
				"then": map[string]any{"action": "block", "message": "volume migration"},
			},
		},
	}
	engine, mgr := newInvalidTreeEngine(t, "app", "app", tree)
	mgr.status = servicemgr.StatusFailed
	res := engine.Do(context.Background(), ActionRepair)
	// The result names the reading that made the guard hold apart from the
	// guard's message, and the summary an operator sees joins them.
	if res.Status != ResultBlocked || res.Message != "volume migration" || res.GuardEvidence != "file: "+flag+" exists" {
		t.Fatalf("Repair = %s %q evidence %q, want blocked by the start guard", res.Status, res.Message, res.GuardEvidence)
	}
	if want := "volume migration; observed file: " + flag + " exists"; res.Summary() != want || res.AuditMessage() != want {
		t.Fatalf("summary %q, audit %q, want %q", res.Summary(), res.AuditMessage(), want)
	}
	for _, call := range mgr.calls {
		if strings.HasPrefix(call, "start ") || strings.HasPrefix(call, "reset ") {
			t.Fatalf("manager calls = %v, want no start or reset after a guard block", mgr.calls)
		}
	}
}

func TestGuardClosureFailsSafeOnUnavailableSQLCheck(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	tree := map[string]any{
		"checks": map[string]any{
			"clients": map[string]any{
				"type": "sql", "engine": "sqlite", "path": missing,
				"query": "SELECT count(*) FROM sessions", "op": ">", "value": "0", "reports": "state",
			},
		},
		"rules": map[string]any{
			"block-restart-with-clients": map[string]any{
				"type": "guard", "blocks": []any{"restart"},
				"if":   map[string]any{"active": map[string]any{"check": "clients"}},
				"then": map[string]any{"action": "block", "message": "clients connected"},
			},
		},
	}
	engine, _ := newInvalidTreeEngine(t, "db", "postgresql", tree)
	block, err := engine.Guard(context.Background(), "restart")
	if err == nil || block.Rule != "" {
		t.Fatalf("unavailable SQL guard = blocked by %q, err:%v, want evaluation error", block.Rule, err)
	}
}

func TestGuardClosureFailsSafeOnUnavailableSSHIdleCheck(t *testing.T) {
	tree := map[string]any{
		"checks": map[string]any{
			"idle-sessions": map[string]any{
				"type": "ssh_idle", "idle_for": "30m", "sshd_exe": "/usr/sbin/sshd",
				"count": map[string]any{"op": ">", "value": "0"}, "reports": "state",
			},
		},
		"rules": map[string]any{
			"block-restart-with-idle-sessions": map[string]any{
				"type": "guard", "blocks": []any{"restart"},
				"if":   map[string]any{"active": map[string]any{"check": "idle-sessions"}},
				"then": map[string]any{"action": "block", "message": "idle SSH session"},
			},
		},
	}
	deps := checks.Deps{
		DefaultTimeout: time.Second,
		SSHIdleSampler: func(checks.SSHIdleConfig) (checks.SSHIdleSample, error) {
			return checks.SSHIdleSample{}, errors.New("utmp unavailable")
		},
	}
	engine, _ := newInvalidTreeEngineWithCheckDeps(t, "db", "postgresql", tree, deps)
	block, err := engine.Guard(context.Background(), "restart")
	if err == nil || block.Rule != "" {
		t.Fatalf("unavailable SSH idle guard = blocked by %q, err:%v, want evaluation error", block.Rule, err)
	}
}

func TestRestartStopError(t *testing.T) {
	h := defaultHarness()
	h.mgr.stopErr = errors.New("unit refused")
	res := h.restart(t)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if h.mgr.did("start mysqld") {
		t.Error("must not start after a failed stop")
	}
}

func TestRestartOrphanProcessesDoesNotStart(t *testing.T) {
	h := defaultHarness()
	// force_kill=false: residuals are returned as orphans untouched.
	h.discoverSteps = [][]process.Process{{{PID: 100, Exe: "/opt/x", ExeOK: true}}}
	h.killPolicy = process.KillPolicy{ForceKill: false}
	res := h.restart(t)
	if res.Status != ResultOrphanProcesses {
		t.Fatalf("status = %q, want orphan_processes", res.Status)
	}
	if h.mgr.did("start mysqld") {
		t.Error("must NOT start the service when residuals remain")
	}
	if len(res.Processes) != 1 {
		t.Errorf("result should list remaining residuals")
	}
}

func TestRestartAcceptsSystemdBackendReactivation(t *testing.T) {
	h := defaultHarness()
	h.discoverSteps = [][]process.Process{{{
		PID: 100, StartTicks: 20,
		Source: process.SourceBackend,
	}}}
	signaler := &recordingSignaler{}
	h.killPolicy = process.KillPolicy{
		ForceKill:  true,
		KillOnlyIf: process.NewKillSelector([]string{"mysql"}, []string{"/opt/mysqld"}),
	}
	h.reaper = process.Reaper{
		Signaler:    signaler,
		ResolveUser: func(string) (uint32, bool) { return 1001, true },
		Sleep:       func(time.Duration) {},
	}

	h.mgr.stopLeavesActive = true
	engine := h.engine()
	engine.Lifecycle.AuxiliaryUnits = []config.AuxiliaryUnit{{Unit: "mysqld.socket"}}
	observations := 0
	engine.ObserveProcesses = func() (process.Observation, error) {
		observations++
		if observations == 1 {
			return process.Observation{Trusted: true, Processes: []process.Process{{PID: 99, StartTicks: 10, Source: process.SourceBackend}}}, nil
		}
		d := process.Discoverer{
			Reader: &countingPIDReader{ids: map[int]process.Identity{100: {
				PID: 100, PPID: 1, UID: 1001, Exe: "/opt/mysqld", ExeOK: true, StartTicks: 20, StartTicksOK: true,
			}}},
			BackendPIDs: func() []int { return []int{100} },
			ResolveUser: func(string) (uint32, bool) { return 1001, true },
		}
		return d.Observe([]process.Selector{{Name: process.RoleMain, Type: process.SelectorCommandMatch, Exe: "/opt/mysqld", User: "mysql"}})
	}
	res := engine.Do(context.Background(), actionRestart)
	if !res.OK() {
		t.Fatalf("status = %q, want ok (%s)", res.Status, res.Message)
	}
	if h.mgr.did("start mysqld") {
		t.Fatalf("systemd reactivation must not start the unit a second time, calls=%v", h.mgr.calls)
	}
	if !h.mgr.did("stop mysqld.socket") || !h.mgr.did("start mysqld.socket") {
		t.Fatalf("reactivation must restore auxiliary units, calls=%v", h.mgr.calls)
	}
	if !h.mgr.did("stop mysqld") {
		t.Fatalf("systemd reactivation must retain the isolated primary stop, calls=%v", h.mgr.calls)
	}
	if len(signaler.calls) != 0 {
		t.Fatalf("systemd reactivation must not signal the new backend process, calls=%v", signaler.calls)
	}
	if !strings.Contains(res.Message, "systemd reactivated the same unit") {
		t.Fatalf("message = %q, want systemd reactivation detail", res.Message)
	}
}

func TestRestartSystemdReactivationRequiresTrustedActiveUnit(t *testing.T) {
	tests := []struct {
		name     string
		backend  string
		status   servicemgr.Status
		residual process.Process
	}{
		{
			name:     "selector residual is not backend attributed",
			backend:  string(servicemgr.BackendSystemd),
			status:   servicemgr.StatusActive,
			residual: process.Process{PID: 100, Source: process.SelectorCommandMatch},
		},
		{
			name:     "inactive systemd unit",
			backend:  string(servicemgr.BackendSystemd),
			status:   servicemgr.StatusInactive,
			residual: process.Process{PID: 100, Source: process.SourceBackend},
		},
		{
			name:     "openrc never accepts systemd reactivation",
			backend:  string(servicemgr.BackendOpenRC),
			status:   servicemgr.StatusActive,
			residual: process.Process{PID: 100, Source: process.SourceBackend},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := defaultHarness()
			h.backend = tt.backend
			h.mgr.status = tt.status
			h.discoverSteps = [][]process.Process{{tt.residual}}
			h.killPolicy = process.KillPolicy{ForceKill: false}

			res := h.restart(t)
			if res.Status != ResultOrphanProcesses {
				t.Fatalf("status = %q, want orphan_processes (%s)", res.Status, res.Message)
			}
			if h.mgr.did("start mysqld") {
				t.Fatalf("untrusted residual must not start the unit, calls=%v", h.mgr.calls)
			}
		})
	}
}

func TestRestartDiscoveryErrorDoesNotStart(t *testing.T) {
	h := defaultHarness()
	h.discoverErrs = []error{errors.New("selector config: process selector has invalid cmd regex")}
	res := h.restart(t)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "process discovery: selector config") {
		t.Fatalf("message = %q, want process discovery selector error", res.Message)
	}
	if h.mgr.did("start mysqld") {
		t.Error("must NOT start when residual discovery is unreliable")
	}
}

func TestRestartResidualsClearedThenStarts(t *testing.T) {
	h := defaultHarness()
	killable := process.Process{PID: 100, UID: 110, Exe: "/opt/x", ExeOK: true}
	// Initial discovery sees the residual; after SIGTERM rediscovery is empty.
	h.discoverSteps = [][]process.Process{{killable}, {}}
	h.killPolicy = process.KillPolicy{
		ForceKill:   true,
		KillOnlyIf:  process.NewKillSelector([]string{"mysql"}, []string{"/opt/x"}),
		TermTimeout: time.Second,
	}
	h.reaper = process.Reaper{
		Signaler:    noopSignaler{},
		ResolveUser: func(string) (uint32, bool) { return 110, true },
		Sleep:       func(time.Duration) {},
	}
	res := h.restart(t)
	if !res.OK() {
		t.Fatalf("status = %q, want ok after residuals cleared (%s)", res.Status, res.Message)
	}
	if !h.mgr.did("start mysqld") {
		t.Error("should start once residuals are cleared")
	}
}

func TestRestartRediscoveryErrorDoesNotStart(t *testing.T) {
	h := defaultHarness()
	killable := process.Process{PID: 100, UID: 110, Exe: "/opt/x", ExeOK: true}
	h.discoverSteps = [][]process.Process{{killable}, {}}
	h.discoverErrs = []error{nil, errors.New("runtime discovery: pidfile missing")}
	h.killPolicy = process.KillPolicy{
		ForceKill:   true,
		KillOnlyIf:  process.NewKillSelector([]string{"mysql"}, []string{"/opt/x"}),
		TermTimeout: time.Second,
	}
	h.reaper = process.Reaper{
		Signaler:    noopSignaler{},
		ResolveUser: func(string) (uint32, bool) { return 110, true },
		Sleep:       func(time.Duration) {},
	}
	res := h.restart(t)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "process discovery: runtime discovery") {
		t.Fatalf("message = %q, want process discovery runtime error", res.Message)
	}
	if h.mgr.did("start mysqld") {
		t.Error("must NOT start when rediscovery fails")
	}
}

func TestNewInvalidReloadBlocksRestart(t *testing.T) {
	tests := []struct {
		name   string
		reload any
		want   string
	}{
		{name: "not a map", reload: "HUP", want: "reload must be a mapping"},
		{name: "both", reload: map[string]any{"signal": "HUP", "command": []any{"reloadctl"}}, want: "use exactly one"},
		{name: "bad when", reload: map[string]any{"signal": "HUP", "when": "sometimes"}, want: "reload.when"},
		{name: "invalid signal", reload: map[string]any{"signal": "NOTASIGNAL"}, want: "reload.signal"},
		{name: "empty command", reload: map[string]any{"command": []any{}}, want: "non-empty argv array"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine, mgr := newInvalidTreeEngine(t, "web", "nginx", map[string]any{"reload": tc.reload})
			res := engine.Do(context.Background(), actionRestart)
			if res.Status != ResultFailed {
				t.Fatalf("status = %q, want failed", res.Status)
			}
			if !strings.Contains(res.Message, tc.want) {
				t.Fatalf("message = %q, want %q", res.Message, tc.want)
			}
			if mgr.did("start nginx") {
				t.Error("must NOT start when reload config is invalid")
			}
		})
	}
}

func TestNewInvalidProcessSelectorBlocksRestart(t *testing.T) {
	engine, mgr := newInvalidTreeEngine(t, "mysql-main", "mysqld",
		map[string]any{"processes": map[string]any{"main": map[string]any{"user": "mysql"}}})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "selector config") {
		t.Fatalf("message = %q, want selector config warning", res.Message)
	}
	if mgr.did("start mysqld") {
		t.Error("must NOT start when operation.New sees an invalid process selector")
	}
}

func TestNewNonBooleanDelegatedSelectorBlocksRestart(t *testing.T) {
	engine, mgr := newInvalidTreeEngine(t, "containerd", "containerd",
		map[string]any{"processes": map[string]any{
			"shim": map[string]any{
				"exe":       "/usr/bin/containerd-shim",
				"user":      "root",
				"delegated": "true",
			},
		}})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "delegated must be a boolean") {
		t.Fatalf("message = %q, want delegated boolean config error", res.Message)
	}
	if mgr.did("stop containerd") || mgr.did("start containerd") || mgr.did("restart containerd") {
		t.Fatalf("invalid delegated selector reached backend action, calls=%v", mgr.calls)
	}
}

// countingPIDReader counts how often the live process table is walked, so a test
// can prove residual discovery bypasses the CachingReader's freshness window.
type countingPIDReader struct {
	ids   map[int]process.Identity
	walks int
}

func (r *countingPIDReader) PIDs() ([]int, error) {
	r.walks++
	pids := make([]int, 0, len(r.ids))
	for pid := range r.ids {
		pids = append(pids, pid)
	}
	return pids, nil
}

func (r *countingPIDReader) Identity(pid int) (process.Identity, bool) {
	id, ok := r.ids[pid]
	return id, ok
}

type steppedPIDReader struct {
	manager *fakeManager
	live    map[int]process.Identity
	started map[int]process.Identity
	steps   []map[int]process.Identity
	current map[int]process.Identity
	walks   int
}

func (r *steppedPIDReader) PIDs() ([]int, error) {
	if len(r.steps) == 0 {
		r.current = nil
		return nil, nil
	}
	if r.manager != nil && (!r.manager.stopped) {
		r.current = r.live
		if r.started != nil && slices.ContainsFunc(r.manager.calls, func(call string) bool { return strings.HasPrefix(call, "start ") }) {
			r.current = r.started
		}
	} else {
		idx := min(r.walks, len(r.steps)-1)
		r.current = r.steps[idx]
		r.walks++
	}
	pids := make([]int, 0, len(r.current))
	for pid := range r.current {
		pids = append(pids, pid)
	}
	return pids, nil
}

func (r *steppedPIDReader) Identity(pid int) (process.Identity, bool) {
	id, ok := r.current[pid]
	return id, ok
}

func TestNewResidualDiscoveryReadsLiveProcfs(t *testing.T) {
	// The residual-discovery closure must read live /proc on every call, never a
	// cached monitoring snapshot — otherwise the reaper would SIGKILL PIDs that
	// already exited (safety invariants 1, 4, 12). With a long freshness window a
	// plain CachingReader would walk /proc once; the operation engine must
	// invalidate it before each discovery.
	inner := &countingPIDReader{ids: map[int]process.Identity{100: {PID: 100, PPID: 1}}}
	discoverer := process.NewDiscovererWithUserLookup(nil)
	discoverer.Reader = process.NewCachingReader(inner, time.Hour)

	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	engine := New(Config{
		Service:    "mysql-main",
		Unit:       "mysqld",
		Backend:    "systemd",
		Tree:       map[string]any{"processes": map[string]any{"main": map[string]any{"exe": "/usr/sbin/mysqld", "user": "mysql"}}},
		Manager:    &fakeManager{status: servicemgr.StatusActive},
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: discoverer,
		Sleep:      func(time.Duration) {},
	})

	if _, err := engine.Discover(); err != nil {
		t.Fatalf("first Discover: %v", err)
	}
	if _, err := engine.Discover(); err != nil {
		t.Fatalf("second Discover: %v", err)
	}
	if inner.walks != 2 {
		t.Fatalf("live /proc walks = %d; want 2 (cache invalidated before each residual discovery)", inner.walks)
	}
}

func TestNewEnablesAutomaticResidualReapingFromStrictProcessSelector(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "snmpd")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	engine := New(Config{
		Service: "snmpd",
		Unit:    "snmpd",
		Tree: map[string]any{
			"stop_policy": map[string]any{"force_kill": process.StopPolicyForceKillAuto},
			"processes": map[string]any{
				"main": map[string]any{"exe": exe, "user": "root"},
			},
		},
		Manager: &fakeManager{status: servicemgr.StatusActive},
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			ResolveUser: func(name string) (uint32, bool) { return 0, name == "root" },
		},
	})
	if !engine.KillPolicy.Automatic || !engine.KillPolicy.ForceKill {
		t.Fatalf("kill policy = %+v, want automatic force kill", engine.KillPolicy)
	}
	if !engine.KillPolicy.KillOnlyIf.Killable(process.Process{PID: 7, UID: 0, Exe: exe, ExeOK: true}, engine.Reaper.ResolveUser) {
		t.Fatal("automatic policy must authorize the exact configured snmpd identity")
	}
}

func TestNewAutomaticResidualReapingClearsBeforeRestart(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "snmpd")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	reader := &steppedPIDReader{steps: []map[int]process.Identity{
		{46: {PID: 46, PPID: 1, UID: 0, Exe: exe, ExeOK: true, State: "S"}},
		{},
	}}
	mgr := &fakeManager{status: servicemgr.StatusActive}
	reader.manager, reader.live, reader.walks = mgr, reader.steps[0], 0
	engine := New(Config{
		Service: "snmpd",
		Unit:    "snmpd",
		Tree: map[string]any{
			"stop_policy": map[string]any{"force_kill": process.StopPolicyForceKillAuto},
			"processes": map[string]any{
				"main": map[string]any{"exe": exe, "user": "root"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader:      reader,
			ResolveUser: func(name string) (uint32, bool) { return 0, name == "root" },
		},
		Sleep: func(time.Duration) {},
	})
	// The residual is deliberately exercised after the backend stop. This test
	// covers cleanup itself, not the separate active-service identity preflight.
	signaler := &recordingSignaler{}
	engine.Reaper.Signaler = signaler

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	wantSignal := fmt.Sprintf("%d %s", 46, syscall.SIGTERM)
	if !slices.Contains(signaler.calls, wantSignal) {
		t.Fatalf("signals = %v, want %q", signaler.calls, wantSignal)
	}
	if !mgr.did("start snmpd") {
		t.Fatalf("restart must start only after reaping the residual, calls=%v", mgr.calls)
	}
}

// OpenRC answers `inactive` while a starting service waits for its readiness
// callback; the settle window must ride that out and succeed once the backend
// reports active — and still fail, with the settled verdict, when it never does.
func TestStartSettlesThroughTransientInactive(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{
		statusSteps: []servicemgr.Status{servicemgr.StatusInactive, servicemgr.StatusInactive, servicemgr.StatusInactive},
		status:      servicemgr.StatusActive,
	}
	engine := New(Config{
		Service: "openvpntun1", Unit: "openvpn.tun1", Backend: "openrc",
		Tree:    map[string]any{},
		Manager: mgr, Locker: &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Sleep:   func(time.Duration) {},
	})
	res := engine.Do(context.Background(), actionStart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok after the backend settles active", res.Status, res.Message)
	}

	never := &fakeManager{status: servicemgr.StatusInactive}
	engine2 := New(Config{
		Service: "openvpntun1", Unit: "openvpn.tun1", Backend: "openrc",
		Tree:    map[string]any{},
		Manager: never, Locker: &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Sleep:   func(time.Duration) {},
	})
	res2 := engine2.Do(context.Background(), actionStart)
	if res2.Status != ResultFailed || !strings.Contains(res2.Message, "not active after start") {
		t.Fatalf("never-settling start = %q (%s), want the settled failure", res2.Status, res2.Message)
	}
}

// A missing pidfile is a proven absence — after a stop it is the expected
// state — so it must not abort the restart; that abort used to strand the
// very service the operator asked to repair stopped (openvpn on a production host).
func TestRuntimeDiscoveryAbsentPidfileDoesNotBlockRestart(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: "systemd",
		Tree: map[string]any{
			"pidfile":   filepath.Join(dir, "missing.pid"),
			"processes": map[string]any{"main": map[string]any{"exe": "/opt/mysqld", "user": "1001"}},
		},
		Manager:    mgr,
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{Reader: &steppedPIDReader{manager: mgr, live: map[int]process.Identity{200: {PID: 200, UID: 1001, Exe: "/opt/mysqld", ExeOK: true}}, steps: []map[int]process.Identity{{}}}, ResolveUser: func(string) (uint32, bool) { return 1001, true }},
		Sleep:      func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok: a proven-absent pidfile must not block repair", res.Status, res.Message)
	}
	if !mgr.did("start mysqld") {
		t.Error("restart must reach start when the only discovery finding is a proven absence")
	}
}

// A pidfile that exists but cannot be read as one (here: a directory) is a
// genuine uncertainty, and signalling on top of it could target the wrong
// processes — that still blocks, exactly as before.
func TestRuntimeDiscoveryUncertaintyBlocksRestart(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "pid.d")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: "systemd",
		Tree: map[string]any{
			"pidfile": unreadable,
		},
		Manager:    mgr,
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{Reader: &countingPIDReader{}},
		Sleep:      func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Message, "runtime discovery") {
		t.Fatalf("message = %q, want runtime discovery warning", res.Message)
	}
	if mgr.did("start mysqld") {
		t.Error("must NOT start when runtime discovery is unreliable")
	}
}

func TestNewActiveServiceWithoutExactProcessMatchBlocksRestart(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rspamd")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service: "rspamd",
		Unit:    "rspamd",
		Backend: "systemd",
		Tree: map[string]any{
			"processes": map[string]any{
				"main": map[string]any{"exe": exe, "user": "rspamd"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader: &countingPIDReader{ids: map[int]process.Identity{
				200: {PID: 200, PPID: 1, UID: 1001, ExeOK: false, State: "S"},
			}},
			BackendPIDs: func() []int { return []int{200} },
			ResolveUser: func(name string) (uint32, bool) { return 1001, name == "rspamd" },
		},
		Sleep: func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultBlocked {
		t.Fatalf("status = %q (%s), want blocked", res.Status, res.Message)
	}
	if !strings.Contains(res.Message, "exact exe/user") {
		t.Fatalf("message = %q, want exact identity reason", res.Message)
	}
	if mgr.did("stop rspamd") || mgr.did("start rspamd") {
		t.Fatalf("restart must not call service manager when active process identity is untrusted, calls=%v", mgr.calls)
	}
}

func TestNewActiveServiceWithStaleBinaryCanRestart(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	stale := map[int]process.Identity{
		200: {
			PID:     200,
			PPID:    1,
			UID:     1001,
			ExeOK:   false,
			ExePrev: "/usr/sbin/rspamd",
			State:   "S",
		},
	}
	// Model a replaced executable before stop and the current binary after start.
	reader := &steppedPIDReader{steps: []map[int]process.Identity{stale, stale, stale, stale, {}}}
	reader.manager, reader.live, reader.walks = mgr, reader.steps[0], len(reader.steps)-1
	reader.started = map[int]process.Identity{
		201: {PID: 201, PPID: 1, UID: 1001, Exe: "/usr/sbin/rspamd", ExeOK: true, State: "S"},
	}
	engine := New(Config{
		Service: "rspamd",
		Unit:    "rspamd",
		Backend: "systemd",
		Tree: map[string]any{
			"processes": map[string]any{
				"main": map[string]any{"exe": "/usr/sbin/rspamd", "user": "rspamd"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader: reader,
			ResolveUser: func(name string) (uint32, bool) {
				return 1001, name == "rspamd"
			},
		},
		Sleep: func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	if !mgr.did("stop rspamd") || !mgr.did("start rspamd") {
		t.Fatalf("stale binary restart must reach the backend, calls=%v", mgr.calls)
	}
}

func TestNewActiveServiceWithCommandOnlyProcessCanRestart(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	reader := &steppedPIDReader{steps: []map[int]process.Identity{
		{
			200: {
				PID:     200,
				PPID:    1,
				UID:     0,
				Exe:     "/usr/bin/python3.12",
				ExeOK:   true,
				Cmdline: []string{"/usr/bin/python3.12", "/usr/lib/python-exec/python3.12/salt-minion"},
				State:   "S",
			},
		},
		{},
	}}
	reader.manager, reader.live, reader.walks = mgr, reader.steps[0], 1
	engine := New(Config{
		Service: "salt-minion",
		Unit:    "salt-minion",
		Backend: "openrc",
		Tree: map[string]any{
			"processes": map[string]any{
				"main": map[string]any{"cmd": "(^|/)salt-minion( |$)", "user": "root"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader: reader,
			ResolveUser: func(name string) (uint32, bool) {
				return 0, name == "root"
			},
		},
		Sleep: func(time.Duration) {},
	})

	procs, err := engine.Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(procs) != 1 || procs[0].PID != 200 {
		t.Fatalf("discovered processes = %+v, want Python-wrapped salt-minion", procs)
	}

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	if !mgr.did("stop salt-minion") || !mgr.did("start salt-minion") {
		t.Fatalf("command-only restart must reach the backend, calls=%v", mgr.calls)
	}
}

func TestNewAutomaticResidualReapingSignalsOnlySaltSupervisor(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	supervisor := process.Identity{
		PID:     100,
		PPID:    1,
		UID:     0,
		Exe:     "/usr/bin/supervise-daemon",
		ExeOK:   true,
		Cmdline: []string{"supervise-daemon", "salt-minion", "--start"},
		State:   "S",
	}
	minion := process.Identity{
		PID:     101,
		PPID:    100,
		UID:     0,
		Exe:     "/usr/bin/python3.12",
		ExeOK:   true,
		Cmdline: []string{"/usr/bin/python3.12", "/usr/lib/python-exec/python3.12/salt-minion"},
		State:   "S",
	}
	reader := &steppedPIDReader{steps: []map[int]process.Identity{
		{100: supervisor, 101: minion},
		{100: supervisor, 101: minion},
		{100: supervisor, 101: minion},
		{100: supervisor, 101: minion},
		{},
	}}
	mgr := &fakeManager{status: servicemgr.StatusActive}
	reader.manager, reader.live, reader.walks = mgr, reader.steps[0], 3
	engine := New(Config{
		Service: "salt-minion",
		Unit:    "salt-minion",
		Backend: "openrc",
		Tree: map[string]any{
			"stop_policy": map[string]any{
				"force_kill":   process.StopPolicyForceKillAuto,
				"term_timeout": "5s",
				"kill_timeout": "5s",
			},
			"processes": map[string]any{
				"main":       map[string]any{"cmd": "(^|[[:space:]])/usr/lib/python-exec/python[0-9.]+/salt-minion([[:space:]]|$)", "user": "root"},
				"supervisor": map[string]any{"exe": "/usr/bin/supervise-daemon", "cmd": "^supervise-daemon salt-minion --start([[:space:]]|$)", "user": "root"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader: reader,
			ResolveUser: func(name string) (uint32, bool) {
				return 0, name == "root"
			},
		},
		Sleep: func(time.Duration) {},
	})
	signaler := &recordingSignaler{}
	engine.Reaper.Signaler = signaler
	procs, err := engine.Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(procs) != 2 || procs[0].PID != supervisor.PID || procs[1].PID != minion.PID {
		t.Fatalf("discovered processes = %+v, want supervisor and Python minion", procs)
	}
	observation, err := engine.ObserveProcesses()
	if err != nil || !observation.Trusted {
		t.Fatalf("observation = %+v, %v; want trusted", observation, err)
	}

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	want := fmt.Sprintf("%d %s", supervisor.PID, syscall.SIGTERM)
	if !slices.Contains(signaler.calls, want) {
		t.Fatalf("signals = %v, want %q", signaler.calls, want)
	}
	for _, call := range signaler.calls {
		if strings.HasPrefix(call, fmt.Sprintf("%d ", minion.PID)) {
			t.Fatalf("signals = %v, must not signal Python minion", signaler.calls)
		}
	}
}

func TestNewFailedServiceWithoutExactProcessMatchCanRestart(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rspamd")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusFailed}
	engine := New(Config{
		Service: "rspamd",
		Unit:    "rspamd",
		Backend: "systemd",
		Tree: map[string]any{
			"processes": map[string]any{
				"main": map[string]any{"exe": exe, "user": "rspamd"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader:      &countingPIDReader{ids: map[int]process.Identity{}},
			ResolveUser: func(name string) (uint32, bool) { return 1001, name == "rspamd" },
		},
		Sleep: func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultFailed || res.Message != "service failed after start" {
		t.Fatalf("status = %q message=%q, want restart to reach backend and fail on post-start failed status", res.Status, res.Message)
	}
	if !mgr.did("stop rspamd") || !mgr.did("start rspamd") {
		t.Fatalf("failed service restart should still reach backend, calls=%v", mgr.calls)
	}
}

func TestNewRuntimeDiscoveryWarningWithCommandMatchDoesNotBlockRestart(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "mysqld")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: "systemd",
		Tree: map[string]any{
			"pidfile": filepath.Join(dir, "missing.pid"),
			"processes": map[string]any{
				"main": map[string]any{"exe": exe, "user": "mysql"},
			},
		},
		Manager: mgr,
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			Reader: &steppedPIDReader{manager: mgr, walks: 1, live: map[int]process.Identity{200: {PID: 200, PPID: 1, UID: 1001, Exe: exe, ExeOK: true, State: "S"}}, steps: []map[int]process.Identity{
				{
					200: {PID: 200, PPID: 1, UID: 1001, Exe: exe, ExeOK: true, State: "S"},
				},
				{},
			}},
			ResolveUser: func(name string) (uint32, bool) { return 1001, name == "mysql" },
		},
		Sleep: func(time.Duration) {},
	})

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	if !mgr.did("start mysqld") {
		t.Fatalf("restart should proceed when an exact process selector can rediscover residuals; calls=%v", mgr.calls)
	}
}

func TestNewInvalidStopPolicyDurationBlocksBeforeServiceAction(t *testing.T) {
	for _, value := range []any{"notaduration", "0s", "-1s"} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			engine, mgr := newInvalidTreeEngine(t, "mysql-main", "mysqld",
				map[string]any{"stop_policy": map[string]any{"term_timeout": value}})

			res := engine.Do(context.Background(), actionRestart)
			if res.Status != ResultFailed {
				t.Fatalf("status = %q, want failed", res.Status)
			}
			if !strings.Contains(res.Message, "config: stop_policy") {
				t.Fatalf("message = %q, want stop_policy config error", res.Message)
			}
			if mgr.did("stop mysqld") || mgr.did("start mysqld") {
				t.Fatalf("must not call service manager with invalid stop_policy, calls=%v", mgr.calls)
			}
		})
	}
}

func TestNewWiresDefaultRuntimeDeps(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "mysqld")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	reader := &countingPIDReader{
		ids: map[int]process.Identity{
			200: {PID: 200, PPID: 1, UID: 1001, Exe: exe, ExeOK: true, State: "S"},
		},
	}
	discoverer := process.Discoverer{
		Reader:      reader,
		ResolveUser: func(name string) (uint32, bool) { return 1001, name == "mysql" },
	}
	mgr := &fakeManager{status: servicemgr.StatusActive}
	engine := New(Config{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: "systemd",
		Tree: map[string]any{
			"preflight": map[string]any{
				"service": map[string]any{"type": "service", "expect": "active"},
				"process": map[string]any{"type": "process", "exe": exe, "user": "mysql", "state": "running"},
			},
		},
		Manager:    mgr,
		Locker:     &locker,
		Scanner:    locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: discoverer,
		Sleep:      func(time.Duration) {},
	})

	acquire := engine.AcquireLock
	var ttl time.Duration
	engine.AcquireLock = func(d time.Duration) (func() error, error) {
		ttl = d
		return acquire(d)
	}
	res := engine.Do(context.Background(), actionStart)
	if ttl != 5*time.Minute {
		t.Fatalf("lock TTL = %v, want default 5m", ttl)
	}
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), checks=%+v", res.Status, res.Message, res.Checks)
	}
	if !mgr.did("start mysqld") {
		t.Fatalf("start did not reach manager; calls=%v", mgr.calls)
	}
	if reader.walks == 0 {
		t.Fatal("process preflight did not use the Discoverer observer")
	}
}

func TestNewPreservesExplicitResolveUser(t *testing.T) {
	dir := t.TempDir()
	locker := locks.NewOperationLocker(locks.RuntimeOpsDir(dir))
	engine := New(Config{
		Service: "mysql-main",
		Unit:    "mysqld",
		Backend: "systemd",
		Tree:    map[string]any{},
		Manager: &fakeManager{status: servicemgr.StatusActive},
		Locker:  &locker,
		Scanner: locks.NewScanner(locks.RuntimeLocksDir(dir)),
		Discoverer: process.Discoverer{
			ResolveUser: func(string) (uint32, bool) { return 7, true },
		},
		ResolveUser: func(name string) (uint32, bool) {
			return 42, name == "mysql"
		},
		Sleep: func(time.Duration) {},
	})

	uid, ok := engine.Reaper.ResolveUser("mysql")
	if !ok || uid != 42 {
		t.Fatalf("ResolveUser(mysql) = %d, %v; want explicit resolver uid 42", uid, ok)
	}
}

func TestRestartStartError(t *testing.T) {
	h := defaultHarness()
	h.mgr.startErr = errors.New("boom")
	if res := h.restart(t); res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
}

func TestRestartServiceFailedAfterStart(t *testing.T) {
	h := defaultHarness()
	h.mgr.status = servicemgr.StatusFailed
	if res := h.restart(t); res.Status != ResultFailed {
		t.Fatalf("status = %q, want failed (service failed after start)", res.Status)
	}
}

func TestRestartServiceInactiveAfterStart(t *testing.T) {
	h := defaultHarness()
	h.mgr.status = servicemgr.StatusInactive
	res := h.restart(t)
	if res.Status != ResultFailed || res.Message != "service not active after start" {
		t.Fatalf("result = %+v, want inactive post-start failure", res)
	}
}

func TestRestartServiceFailsDuringPostflightWindow(t *testing.T) {
	h := defaultHarness()
	h.mgr.statusSteps = []servicemgr.Status{servicemgr.StatusActive, servicemgr.StatusActive, servicemgr.StatusFailed}
	res := h.restart(t)
	if res.Status != ResultFailed || res.Message != "service failed after restart" {
		t.Fatalf("result = %+v, want delayed backend failure", res)
	}
}

func TestRestartPostflightFailed(t *testing.T) {
	h := defaultHarness()
	h.postflight = checks.Outcome{OK: false, Results: []checks.Result{{Check: "http", OK: false}}}
	res := h.restart(t)
	if res.Status != ResultPostflightFailed {
		t.Fatalf("status = %q, want postflight_failed", res.Status)
	}
	if !h.mgr.did("start mysqld") {
		t.Error("postflight runs after a successful start; the service stays up")
	}
}

func TestRestartPostflightRetriesUntilServiceIsReady(t *testing.T) {
	h := defaultHarness()
	engine := h.engine()
	attempts := 0
	engine.Postflight = func(context.Context) checks.Outcome {
		attempts++
		return checks.Outcome{
			OK: attempts == 3,
			Results: []checks.Result{{
				Check: "tcp",
				OK:    attempts == 3,
			}},
		}
	}

	res := engine.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("status = %q (%s), want ok", res.Status, res.Message)
	}
	if attempts != 3 {
		t.Fatalf("postflight attempts = %d, want 3", attempts)
	}
	if len(res.Checks) != 1 || !res.Checks[0].OK {
		t.Fatalf("final postflight checks = %+v, want only the ready result", res.Checks)
	}
}

func TestStopRunsNoPreflightOrStart(t *testing.T) {
	h := defaultHarness()
	h.preflight = checks.Outcome{OK: false} // would block restart, must be ignored by stop
	res := h.engine().Do(context.Background(), actionStop)
	if !res.OK() {
		t.Fatalf("stop status = %q, want ok (%s)", res.Status, res.Message)
	}
	if h.mgr.did("start mysqld") {
		t.Error("stop must never start the service")
	}
	if !h.mgr.did("stop mysqld") {
		t.Error("stop must call backend stop")
	}
}

// Only the engine can tell a start that launched the service from one that found
// it running, and the difference decides whether a changed artifact is taken in:
// the status it reads before acting is the whole evidence, and anything but a
// service proven down is no relaunch.
func TestResultReportsWhetherTheActionRelaunched(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		action string
		status servicemgr.Status
		want   bool
	}{
		{name: "start on a running service", action: actionStart, status: servicemgr.StatusActive},
		{name: "start of a stopped service", action: actionStart, status: servicemgr.StatusInactive, want: true},
		{name: "start of a failed service", action: actionStart, status: servicemgr.StatusFailed, want: true},
		{name: "start on an unknown status", action: actionStart, status: servicemgr.StatusUnknown},
		{name: "restart of a running service", action: actionRestart, status: servicemgr.StatusActive, want: true},
		{name: "restart on an unknown status", action: actionRestart, status: servicemgr.StatusUnknown, want: true},
		{name: "reload", action: actionReload, status: servicemgr.StatusActive},
		{name: "resume", action: actionResume, status: servicemgr.StatusActive},
		{name: "stop", action: actionStop, status: servicemgr.StatusActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := defaultHarness()
			h.mgr.statusSteps = []servicemgr.Status{tc.status}

			res := h.engine().Do(context.Background(), tc.action)

			if !res.OK() {
				t.Fatalf("status = %q, want ok (%s)", res.Status, res.Message)
			}
			if res.Relaunched != tc.want {
				t.Fatalf("Relaunched = %t, want %t", res.Relaunched, tc.want)
			}
		})
	}
}

// An active unit with no process left is stale init state: the engine clears it
// and the start that follows launches the service for real.
func TestStartOverStaleActiveStateRelaunches(t *testing.T) {
	t.Parallel()
	h := defaultHarness()
	h.backend = string(servicemgr.BackendOpenRC)
	e := h.engine()
	e.Lifecycle.ProcessMode = config.ServiceProcessResident
	e.ObserveProcesses = func() (process.Observation, error) {
		if h.mgr.did("start mysqld") {
			return process.Observation{Trusted: true, Processes: []process.Process{{PID: 100}}}, nil
		}
		return process.Observation{AbsenceKnown: true}, nil
	}

	res := e.Do(context.Background(), actionStart)

	if !res.OK() || !res.Relaunched || !h.mgr.did("reset mysqld") {
		t.Fatalf("result = %+v calls = %v, want a reconciled start", res, h.mgr.calls)
	}
}

func TestStartRunsNoStop(t *testing.T) {
	h := defaultHarness()
	res := h.engine().Do(context.Background(), actionStart)
	if !res.OK() {
		t.Fatalf("start status = %q, want ok", res.Status)
	}
	if h.mgr.did("stop mysqld") {
		t.Error("start must not stop the service")
	}
	if !h.mgr.did("start mysqld") {
		t.Error("start must call backend start")
	}
}

func TestCloseSessionRevalidatesThenSendsOnlyTERM(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	signaler := &recordingSignaler{}
	verified := 0
	e.SessionVerifier = func(_ context.Context, target SessionTarget) (SessionBoundary, error) {
		verified++
		if target != (SessionTarget{PID: 96, StartTicks: 1234, Terminal: "pts/11"}) {
			t.Fatalf("target = %+v", target)
		}
		return SessionBoundary{Exe: "/usr/lib/sshd-session", UID: 81}, nil
	}
	e.SessionSignaler = signaler
	e.SessionExited = func(int, uint64) (bool, error) { return true, nil }

	res := e.CloseSession(context.Background(), SessionTarget{PID: 96, StartTicks: 1234, Terminal: "pts/11"})
	if res.Status != ResultOK || res.Action != actionCloseSession {
		t.Fatalf("result = %+v", res)
	}
	if verified != 1 || len(signaler.calls) != 1 || !strings.Contains(signaler.calls[0], "terminated") {
		t.Fatalf("verified=%d signals=%v, want one SIGTERM after verification", verified, signaler.calls)
	}
	if len(h.mgr.calls) != 0 {
		t.Fatalf("manager calls = %v, session close must not restart sshd", h.mgr.calls)
	}
	if len(h.emitted) != 1 || h.emitted[0].Action != actionCloseSession {
		t.Fatalf("events = %+v, want one close-session event", h.emitted)
	}

}

func TestCloseSessionNeverSignalsWhenVerificationRejectsIt(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	signaler := &recordingSignaler{}
	e.SessionVerifier = func(context.Context, SessionTarget) (SessionBoundary, error) {
		return SessionBoundary{}, errors.New("SSH session changed")
	}
	e.SessionSignaler = signaler

	res := e.CloseSession(context.Background(), SessionTarget{PID: 96, StartTicks: 1234, Terminal: "pts/11"})
	if res.Status != ResultFailed || !strings.Contains(res.Message, "SSH session changed") {
		t.Fatalf("result = %+v", res)
	}
	if len(signaler.calls) != 0 {
		t.Fatalf("signals = %v, want none", signaler.calls)
	}
}

func TestCloseManagedSessionUsesManagerWithoutSignalling(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	signaler := &recordingSignaler{}
	e.SessionSignaler = signaler
	want := SessionTarget{PID: 96, StartTicks: 1234, Terminal: "pts/11", ManagedByLogind: true}
	closed := 0
	e.ManagedSessionCloser = func(_ context.Context, target SessionTarget) error {
		closed++
		if target != want {
			t.Fatalf("target = %+v, want %+v", target, want)
		}
		return nil
	}

	res := e.CloseSession(context.Background(), want)
	if res.Status != ResultOK || closed != 1 {
		t.Fatalf("result = %+v closed=%d", res, closed)
	}
	if len(signaler.calls) != 0 {
		t.Fatalf("signals = %v, managed session must not be signalled directly", signaler.calls)
	}
}

func TestCloseManagedSessionFailsClosedWhenManagerRejectsIt(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	signaler := &recordingSignaler{}
	e.SessionSignaler = signaler
	e.ManagedSessionCloser = func(context.Context, SessionTarget) error { return errors.New("login session changed") }

	res := e.CloseSession(context.Background(), SessionTarget{PID: 96, StartTicks: 1234, Terminal: "pts/11", ManagedByLogind: true})
	if res.Status != ResultFailed || !strings.Contains(res.Message, "login session changed") {
		t.Fatalf("result = %+v", res)
	}
	if len(signaler.calls) != 0 {
		t.Fatalf("signals = %v, want none", signaler.calls)
	}
}

func TestCloseTerminalSessionUsesOperationSafetyPath(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	want := TerminalSessionTarget{Check: "tmux", Multiplexer: "tmux", Name: "ops", User: "deploy", Identity: "$7:90"}
	closed := 0
	e.TerminalSessionCloser = func(_ context.Context, target TerminalSessionTarget) error {
		closed++
		if target != want {
			t.Fatalf("target = %+v, want %+v", target, want)
		}
		return nil
	}

	res := e.CloseTerminalSession(context.Background(), want)
	if res.Status != ResultOK || res.Action != actionCloseSession || closed != 1 {
		t.Fatalf("result = %+v closed=%d", res, closed)
	}
	if len(h.mgr.calls) != 0 {
		t.Fatalf("manager calls = %v, terminal close must not restart the service", h.mgr.calls)
	}
	if len(h.emitted) != 1 || h.emitted[0].Action != actionCloseSession {
		t.Fatalf("events = %+v, want one close-session event", h.emitted)
	}
	for _, field := range []string{`multiplexer="tmux"`, `session="ops"`, `user="deploy"`, `check="tmux"`, `identity="$7:90"`} {
		if !strings.Contains(res.Message, field) || !strings.Contains(h.emitted[0].Message, field) {
			t.Fatalf("result/event missing target %s: %+v / %+v", field, res, h.emitted)
		}
	}
}

func TestCloseTerminalSessionFailsClosedWhenUnavailableOrRejected(t *testing.T) {
	for _, tt := range []struct {
		name   string
		closer func(context.Context, TerminalSessionTarget) error
		want   string
	}{
		{name: "unavailable", want: "unavailable"},
		{name: "rejected", closer: func(context.Context, TerminalSessionTarget) error { return errors.New("session changed") }, want: "session changed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.TerminalSessionCloser = tt.closer
			res := e.CloseTerminalSession(context.Background(), TerminalSessionTarget{Check: "tmux", Multiplexer: "tmux", Name: "ops", User: "deploy", Identity: "$7:90"})
			if res.Status != ResultFailed || !strings.Contains(res.Message, tt.want) {
				t.Fatalf("result = %+v, want failure containing %q", res, tt.want)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("manager calls = %v", h.mgr.calls)
			}
		})
	}
}

func TestCloseEmptyTerminalSessionUsesOperationSafetyPath(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	closed := 0
	e.EmptyTerminalSessionCloser = func(_ context.Context, target TerminalSessionSourceTarget) error {
		closed++
		if target != (TerminalSessionSourceTarget{Check: "tmux"}) {
			t.Fatalf("target = %+v", target)
		}
		return nil
	}

	res := e.CloseEmptyTerminalSession(context.Background(), TerminalSessionSourceTarget{Check: "tmux"})
	if res.Status != ResultOK || res.Action != actionCloseTerminalSource || closed != 1 {
		t.Fatalf("result = %+v closed=%d", res, closed)
	}
	if len(h.mgr.calls) != 0 {
		t.Fatalf("manager calls = %v, empty terminal close must not restart the service", h.mgr.calls)
	}
	if len(h.emitted) != 1 || h.emitted[0].Action != actionCloseTerminalSource {
		t.Fatalf("events = %+v, want one close-terminal-source event", h.emitted)
	}
}

func TestCloseEmptyTerminalSessionFailsClosedWhenUnavailableOrRejected(t *testing.T) {
	for _, tt := range []struct {
		name   string
		closer func(context.Context, TerminalSessionSourceTarget) error
		target TerminalSessionSourceTarget
		want   string
	}{
		{name: "unavailable", target: TerminalSessionSourceTarget{Check: "tmux"}, want: "unavailable"},
		{name: "invalid source", closer: func(context.Context, TerminalSessionSourceTarget) error { return nil }, want: "invalid terminal session source"},
		{name: "rejected", closer: func(context.Context, TerminalSessionSourceTarget) error {
			return errors.New("server has active sessions")
		}, target: TerminalSessionSourceTarget{Check: "tmux"}, want: "server has active sessions"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.EmptyTerminalSessionCloser = tt.closer
			res := e.CloseEmptyTerminalSession(context.Background(), tt.target)
			if res.Status != ResultFailed || !strings.Contains(res.Message, tt.want) {
				t.Fatalf("result = %+v, want failure containing %q", res, tt.want)
			}
			if len(h.mgr.calls) != 0 {
				t.Fatalf("manager calls = %v", h.mgr.calls)
			}
		})
	}
}

type noopSignaler struct{}

func (noopSignaler) SignalProcess(context.Context, process.Process, syscall.Signal) error { return nil }

type recordingSignaler struct {
	calls []string
}

func (s *recordingSignaler) SignalProcess(_ context.Context, target process.Process, sig syscall.Signal) error {
	s.calls = append(s.calls, fmt.Sprintf("%d %s", target.PID, sig))
	return nil
}

// assertAlsoServiceWrapOrder restarts with the given also_service units and
// asserts the stop/start calls (filtered to the expected set) occur in exactly
// want order.
func assertAlsoServiceWrapOrder(t *testing.T, alsoUnits, want []string) {
	t.Helper()
	h := defaultHarness()
	e := h.engine()
	for _, unit := range alsoUnits {
		e.Lifecycle.AuxiliaryUnits = append(e.Lifecycle.AuxiliaryUnits, config.AuxiliaryUnit{Unit: unit})
	}
	if res := e.Do(context.Background(), actionRestart); res.Status != ResultOK {
		t.Fatalf("status = %q (%s)", res.Status, res.Message)
	}
	wantSet := make(map[string]bool, len(want))
	for _, c := range want {
		wantSet[c] = true
	}
	var seq []string
	for _, c := range h.mgr.calls {
		if wantSet[c] {
			seq = append(seq, c)
		}
	}
	if !slices.Equal(seq, want) {
		t.Fatalf("call seq = %v, want %v", seq, want)
	}
}

func TestAlsoServiceRestartWrapOrder(t *testing.T) {
	// Disable activation before the primary stops; restore it before starting.
	assertAlsoServiceWrapOrder(t, []string{"docker.socket"},
		[]string{"stop docker.socket", "stop mysqld", "start docker.socket", "start mysqld"})
}

// With more than one also_service unit the teardown order matters: down in
// REVERSE declaration order (LIFO nesting), up in declaration order. A
// single-unit test cannot catch a forward-iteration regression.
func TestAlsoServiceMultiUnitWrapOrder(t *testing.T) {
	assertAlsoServiceWrapOrder(t, []string{"a.socket", "b.socket"},
		[]string{"stop b.socket", "stop a.socket", "stop mysqld", "start a.socket", "start b.socket", "start mysqld"})
}

func TestAlsoServiceMixedActivationAndCompanionOrder(t *testing.T) {
	assertAlsoServiceWrapOrder(t, []string{"helper.service", "a.timer", "other.service", "b.path"},
		[]string{"stop b.path", "stop a.timer", "stop mysqld", "stop other.service", "stop helper.service",
			"start helper.service", "start a.timer", "start other.service", "start b.path", "start mysqld"})
}

func TestAlsoServiceStartStrictAborts(t *testing.T) {
	h := defaultHarness()
	h.mgr.errOn = map[string]error{"start docker.socket": errors.New("socket down")}
	e := h.engine()
	e.Lifecycle.AuxiliaryUnits = []config.AuxiliaryUnit{{Unit: "docker.socket"}}
	res := e.Do(context.Background(), actionRestart)
	if res.Status != ResultFailed {
		t.Fatalf("a failing also_service start must fail the op, got %q", res.Status)
	}
	if h.mgr.did("start mysqld") {
		t.Fatal("primary must NOT start when an also_service unit fails to start")
	}
}

func TestAlsoServiceStopBestEffort(t *testing.T) {
	h := defaultHarness()
	h.mgr.errOn = map[string]error{"stop docker.socket": errors.New("socket stuck")}
	e := h.engine()
	e.Lifecycle.AuxiliaryUnits = []config.AuxiliaryUnit{{Unit: "docker.socket"}}
	res := e.Do(context.Background(), actionRestart)
	if res.Status != ResultOK {
		t.Fatalf("a failing also_service stop must not fail the op, got %q (%s)", res.Status, res.Message)
	}
	if !strings.Contains(res.Message, "docker.socket") {
		t.Fatalf("best-effort stop failure should be noted in the message, got %q", res.Message)
	}
	if !h.mgr.did("start mysqld") {
		t.Fatal("primary must still start after a best-effort also_service stop failure")
	}
}

func TestVerifyStoppedWarnsAndRemoves(t *testing.T) {
	dir := t.TempDir()
	pidf := filepath.Join(dir, "svc.pid")
	sock := filepath.Join(dir, "app.sock")
	for _, f := range []string{pidf, sock} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// report-only: a clean stop warns about the lingering pidfile + socket glob.
	h := defaultHarness()
	e := h.engine()
	e.StopArtifacts = config.StopArtifacts{PidfilePaths: []string{pidf}, Files: []string{filepath.Join(dir, "*.sock")}}
	res := e.Do(context.Background(), actionStop)
	if res.Status != ResultOK || !strings.Contains(res.Message, "stale") {
		t.Fatalf("report-only stale artifact must warn (OK + 'stale'), got %q (%s)", res.Status, res.Message)
	}
	if _, err := os.Stat(sock); err != nil {
		t.Fatal("report-only must NOT remove the file")
	}
	// remove: the same stop deletes the stale files.
	h2 := defaultHarness()
	e2 := h2.engine()
	e2.StopArtifacts = config.StopArtifacts{PidfilePaths: []string{pidf}, Files: []string{filepath.Join(dir, "*.sock")}, CleanEnabled: true}
	res2 := e2.Do(context.Background(), actionStop)
	if res2.Status != ResultOK {
		t.Fatalf("remove stop status = %q (%s)", res2.Status, res2.Message)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatal("remove:true must delete the stale socket")
	}
}

func TestCleanOnStopDeletesFilesAndDirs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "foo.tmp")
	subdir := filepath.Join(dir, "work")
	nested := filepath.Join(subdir, "a", "b.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}

	clean := []config.CleanPath{
		{Path: file},                    // plain file
		{Path: subdir, Recursive: true}, // non-empty dir tree
	}

	// clean_after_stop off (default): the list is inert — nothing is deleted.
	h0 := defaultHarness()
	e0 := h0.engine()
	e0.StopArtifacts = config.StopArtifacts{Clean: clean}
	if res := e0.Do(context.Background(), actionStop); res.Status != ResultOK {
		t.Fatalf("clean_on_stop (disabled) status = %q (%s)", res.Status, res.Message)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("clean_on_stop must NOT delete when clean_after_stop is off")
	}
	if _, err := os.Stat(subdir); err != nil {
		t.Fatal("clean_on_stop must NOT delete the dir when clean_after_stop is off")
	}

	// clean_after_stop on: the list is deleted (file and recursive dir tree).
	h := defaultHarness()
	e := h.engine()
	e.StopArtifacts = config.StopArtifacts{CleanEnabled: true, Clean: clean}
	res := e.Do(context.Background(), actionStop)
	if res.Status != ResultOK {
		t.Fatalf("clean_on_stop status = %q (%s)", res.Status, res.Message)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("clean_on_stop must delete the file")
	}
	if _, err := os.Stat(subdir); !os.IsNotExist(err) {
		t.Fatal("recursive clean_on_stop must delete the directory tree")
	}
}

func TestBackendActionFailsWhenPostActionStatusIsUnknown(t *testing.T) {
	for _, action := range []string{actionStart, actionRestart, actionReload, actionResume} {
		for _, timeout := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/timeout=%v", action, timeout), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				mgr := &fakeManager{status: servicemgr.StatusActive}
				engine := Engine{Manager: mgr, Unit: "svc"}
				result := Result{}
				ok := engine.runBackendAction(ctx, &result, action, func(context.Context) error {
					mgr.statusErr = errors.New("status transport unavailable")
					if timeout {
						cancel()
					}
					return nil
				})
				if ok || result.Status != ResultFailed || result.Message == "" {
					t.Fatalf("unknown post-action status: ok=%v result=%+v", ok, result)
				}
				if !timeout && !strings.Contains(result.Message, "status transport unavailable") {
					t.Fatalf("lost status diagnostic: %+v", result)
				}
			})
		}
	}
}

func TestKillDBQueryUsesOperationSafetyPath(t *testing.T) {
	h := defaultHarness()
	e := h.engine()
	want := DBQueryTarget{Watch: "long-queries", ID: 7, Identity: "7:70", Mode: "query"}
	killed := 0
	e.DBQueryKiller = func(_ context.Context, target DBQueryTarget) (string, error) {
		killed++
		if target.Watch != want.Watch || target.ID != want.ID || target.Identity != want.Identity {
			t.Fatalf("target = %+v, want %+v", target, want)
		}
		return "cancelled mariadb query 7", nil
	}
	res := e.KillDBQuery(context.Background(), want)
	if res.Status != ResultOK || res.Action != actionKillQuery || killed != 1 || !strings.Contains(res.Message, "cancelled mariadb query 7") {
		t.Fatalf("result = %+v killed=%d", res, killed)
	}
	if len(h.mgr.calls) != 0 {
		t.Fatalf("manager calls = %v, a query kill must not touch the service", h.mgr.calls)
	}
	if len(h.emitted) != 1 || h.emitted[0].Action != actionKillQuery {
		t.Fatalf("events = %+v, want one kill_query event", h.emitted)
	}
}

func TestKillDBQueryFailsClosed(t *testing.T) {
	target := DBQueryTarget{Watch: "w", ID: 7, Identity: "7:70", Mode: "query"}
	for _, tt := range []struct {
		name   string
		killer func(context.Context, DBQueryTarget) (string, error)
		guard  bool
		want   string
	}{
		{name: "unavailable", want: "unavailable"},
		{name: "changed", killer: func(context.Context, DBQueryTarget) (string, error) { return "", checks.ErrDBQueryChanged }, want: "no longer running"},
		{name: "guarded", killer: func(context.Context, DBQueryTarget) (string, error) {
			t.Fatal("a guard-blocked kill must not reach the killer")
			return "", nil
		}, guard: true, want: "blocked"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := defaultHarness()
			e := h.engine()
			e.DBQueryKiller = tt.killer
			if tt.guard {
				e.Guard = func(_ context.Context, action string) (rules.GuardBlock, error) {
					if action != actionKillQuery {
						return rules.GuardBlock{}, nil
					}
					return rules.GuardBlock{Rule: "block-kill-during-backup", Reason: "blocked: backup running"}, nil
				}
			}
			res := e.KillDBQuery(context.Background(), target)
			if res.Status == ResultOK || !strings.Contains(res.Message, tt.want) {
				t.Fatalf("result = %+v, want failure containing %q", res, tt.want)
			}
			if len(h.emitted) != 1 {
				t.Fatalf("events = %+v, want exactly one audit event", h.emitted)
			}
		})
	}
}
