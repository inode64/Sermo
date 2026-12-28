package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sermo/internal/execx"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sermo/internal/appinspect"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/execx/execxtest"
	"sermo/internal/notify"
	"sermo/internal/rules"
	"sermo/internal/servicemgr"
)

func TestArtifactWatchInterval(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
		want time.Duration
	}{
		{
			name: "default",
			cfg:  &config.Config{},
			want: DefaultEngineArtifactInterval,
		},
		{
			name: "engine override",
			cfg: &config.Config{Global: config.Global{Raw: map[string]any{
				config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"},
			}}},
			want: 7 * time.Minute,
		},
		{
			name: "library override",
			cfg: &config.Config{
				Global:       config.Global{Raw: map[string]any{config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"}}},
				LibraryNames: []string{"demo"},
				Libraries: map[string]*config.Document{
					"demo": {Name: "demo", Body: map[string]any{"interval": "11m"}},
				},
			},
			want: 11 * time.Minute,
		},
		{
			name: "app override",
			cfg: &config.Config{
				Global:   config.Global{Raw: map[string]any{config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"}}},
				AppNames: []string{"demo"},
				Apps: map[string]*config.Document{
					"demo": {Name: "demo", Body: map[string]any{"interval": "9m"}},
				},
			},
			want: 9 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			category := config.CategoryLibrary
			if tt.name == "app override" {
				category = config.CategoryApp
			}
			if got := artifactWatchInterval(tt.cfg, category, "demo"); got != tt.want {
				t.Fatalf("artifactWatchInterval() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestArtifactSamplesShareAppVersion(t *testing.T) {
	samples := NewArtifactSamples()
	samples.RegisterApp("demo")
	w := &Worker{artifactSamples: samples, libBaseline: NewArtifactBaseline()}

	samples.StoreAppReport("demo", appinspect.Report{Version: "1.2.3", Status: appinspect.StatusOK})
	if changed, err := w.changedAppVersion(context.Background(), "demo", 3); err != nil || changed {
		t.Fatalf("first app sample = changed:%t err:%v, want false nil", changed, err)
	}
	samples.StoreAppReport("demo", appinspect.Report{Version: "1.3.0", Status: appinspect.StatusOK})
	if changed, err := w.changedAppVersion(context.Background(), "demo", 3); err != nil || !changed {
		t.Fatalf("updated app sample = changed:%t err:%v, want true nil", changed, err)
	}
}

func TestArtifactCheckStoresSamples(t *testing.T) {
	appSamples := NewArtifactSamples()
	appCheck := artifactCheck{
		name:    "demo",
		samples: appSamples,
		store:   (*ArtifactSamples).StoreAppReport,
		inspect: func(context.Context) appinspect.Report {
			return appinspect.Report{Version: "1.2.3", Status: appinspect.StatusOK}
		},
	}
	appCheck.Run(t.Context())
	report, sampled := appSamples.AppReport("demo")
	if !sampled || report.Version != "1.2.3" || report.Status != appinspect.StatusOK {
		t.Fatalf("app sample = version:%q status:%q sampled:%t", report.Version, report.Status, sampled)
	}

	path := filepath.Join(t.TempDir(), "demo.so")
	if err := os.WriteFile(path, []byte("library"), 0o644); err != nil {
		t.Fatal(err)
	}
	librarySamples := NewArtifactSamples()
	libraryCheck := artifactCheck{
		name:    "demo-library",
		samples: librarySamples,
		store:   storeLibrarySample,
		inspect: func(context.Context) appinspect.Report {
			return appinspect.Report{Binary: path, Status: appinspect.StatusOK}
		},
	}
	libraryCheck.Run(t.Context())
	_, tracked, sampled := librarySamples.FileFingerprint(path)
	if !tracked || !sampled {
		t.Fatalf("library sample = tracked:%t sampled:%t", tracked, sampled)
	}
}

func TestChangedRulePaths(t *testing.T) {
	tree := map[string]any{rules.SectionRules: map[string]any{
		"one": map[string]any{rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldPath: "/etc/demo.conf"}}},
		"two": map[string]any{rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldPath: "/etc/demo.conf"}}},
		"three": map[string]any{rules.RuleFieldIf: map[string]any{rules.ConditionAnd: []any{
			map[string]any{rules.ConditionChanged: map[string]any{rules.FieldPath: "/etc/other.conf"}},
		}}},
	}}
	paths := changedRuleValues(tree, rules.FieldPath)
	if len(paths) != 2 || paths[0] != "/etc/demo.conf" || paths[1] != "/etc/other.conf" {
		t.Fatalf("changedRulePaths = %v", paths)
	}
	apps := changedRuleValues(tree, rules.FieldApp)
	if len(apps) != 0 {
		t.Fatalf("changedRuleApps = %v, want none", apps)
	}
}

func TestChangedRuleApps(t *testing.T) {
	tree := map[string]any{rules.SectionRules: map[string]any{
		"one": map[string]any{rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: "demo"}}},
		"two": map[string]any{rules.RuleFieldIf: map[string]any{rules.ConditionOr: []any{
			map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: "demo"}},
			map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: "other"}},
		}}},
	}}
	apps := changedRuleValues(tree, rules.FieldApp)
	if len(apps) != 2 || apps[0] != "demo" || apps[1] != "other" {
		t.Fatalf("changedRuleApps = %v", apps)
	}
}

func TestServiceArtifactInterval(t *testing.T) {
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"},
	}}}
	if got := serviceArtifactInterval(cfg, map[string]any{}); got != 7*time.Minute {
		t.Fatalf("default service artifact interval = %s, want 7m", got)
	}
	if got := serviceArtifactInterval(cfg, map[string]any{config.EntryKeyInterval: "45s"}); got != 45*time.Second {
		t.Fatalf("service artifact override = %s, want 45s", got)
	}
}

func TestArtifactSamplesDeferChangeUntilSampled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "libdemo.so")
	if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	samples := NewArtifactSamples()
	samples.RegisterFile(path)
	baseline := NewArtifactBaseline()

	if changed, err := baseline.Changed(path, samples); err != nil || changed {
		t.Fatalf("unsampled library = changed:%t err:%v, want false nil", changed, err)
	}
	samples.StoreFile(path)
	if changed, err := baseline.Changed(path, samples); err != nil || changed {
		t.Fatalf("first sample = changed:%t err:%v, want false nil", changed, err)
	}
	if err := os.WriteFile(path, []byte("second value"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := baseline.Changed(path, samples); err != nil || changed {
		t.Fatalf("stale sample = changed:%t err:%v, want false nil", changed, err)
	}
	samples.StoreFile(path)
	if changed, err := baseline.Changed(path, samples); err != nil || !changed {
		t.Fatalf("updated sample = changed:%t err:%v, want true nil", changed, err)
	}
}

// hungSamples is an artifact cache whose file reads block like a hard mount gone
// dead, through the guard the host reads go through.
func hungSamples(hung *hungRead) *ArtifactSamples {
	samples := NewArtifactSamples()
	samples.read = func(path string) (string, bool) {
		return boundedFingerprint(path, 20*time.Millisecond, func(string) (fs.FileInfo, error) {
			hung.block()
			return nil, fs.ErrNotExist
		})
	}
	return samples
}

func TestArtifactHungStatLeavesTheMonitorRunning(t *testing.T) {
	hung := newHungRead(t)
	samples := hungSamples(hung)
	path := filepath.Join(t.TempDir(), "hung")
	stuck := &Watch{Name: artifactWatchNamePrefix + path, Cycle: func(context.Context) { samples.StoreFile(path) }}
	assertMonitorSurvives(t, hung, stuck)
}

// The samples are one lock every worker's changed: conditions read under, so a
// stat held inside it stopped services that have nothing to do with that path.
func TestArtifactHungStatDoesNotStopOtherServices(t *testing.T) {
	hung := newHungRead(t)
	samples := hungSamples(hung)
	go samples.StoreFile(filepath.Join(t.TempDir(), "hung"))
	awaitWithin(t, hung.entered, "the blocked read")

	done := make(chan struct{})
	go func() {
		defer close(done)
		samples.FileFingerprint("/etc/demo.conf")
	}()
	awaitWithin(t, done, "another service's sample read")
}

// A stat with no answer is no reading. Storing the "" of a missing file would
// announce a change, and clearing a pending one would announce a recovery.
func TestArtifactHungStatKeepsThePreviousSample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hung")
	hung := newHungRead(t)
	samples := hungSamples(hung)
	samples.files[path] = artifactFileSample{fingerprint: "1:1", sampled: true}
	idle := testArtifactBaseline(map[string]string{path: "1:1"})
	pending := testArtifactBaseline(map[string]string{path: "0:0"})

	for range 3 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			samples.StoreFile(path)
		}()
		awaitWithin(t, done, "a sample of a hung path")
		if changed, err := idle.Changed(path, samples); err != nil || changed {
			t.Fatalf("unchanged path = changed:%t err:%v, want false nil", changed, err)
		}
		if changed, err := pending.Changed(path, samples); err != nil || !changed {
			t.Fatalf("pending change = changed:%t err:%v, want true nil", changed, err)
		}
	}
	if got := hung.calls.Load(); got != 1 {
		t.Fatalf("blocked reads = %d, want the first one only", got)
	}
}

// A path no artifact watch samples is read directly, so a stat with no answer
// leaves the verdict unknown instead of a false one that adopts nothing.
func TestArtifactHungDirectReadIsUnknown(t *testing.T) {
	const path = "/mnt/data/hung-direct"
	baseline := testArtifactBaseline(map[string]string{path: "1:1"})
	changed, err := baseline.changedWithFingerprint(path, nil, func(string) (string, bool) { return "", false })
	if changed || !errors.Is(err, rules.ErrUnavailable) {
		t.Fatalf("hung direct read = changed:%t err:%v, want an unavailable condition", changed, err)
	}
	if got := baselineFingerprints(baseline)[path]; got != "1:1" {
		t.Fatalf("baseline = %q, want it kept", got)
	}
}

func TestArtifactPathChangedUsesCachedSampleWithoutFingerprinting(t *testing.T) {
	const path = "/etc/demo.conf"
	samples := NewArtifactSamples()
	samples.RegisterFile(path)
	samples.StoreFile(path)
	fingerprint, _, _ := samples.FileFingerprint(path)
	baseline := testArtifactBaseline(map[string]string{path: fingerprint})

	if changed, err := baseline.changedWithFingerprint(path, samples, func(string) (string, bool) {
		t.Fatal("cached artifact must not call the direct fingerprinter")
		return "", false
	}); err != nil || changed {
		t.Fatalf("cached artifact = changed:%t err:%v, want false nil", changed, err)
	}
}

func TestAcknowledgeChangesRefreshesArtifactSample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.conf")
	if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	samples := NewArtifactSamples()
	samples.RegisterFile(path)
	samples.StoreFile(path)
	if err := os.WriteFile(path, []byte("changed after sample"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, _ := fileFingerprint(path)

	w := &Worker{artifactSamples: samples, libBaseline: testArtifactBaseline(map[string]string{path: "previous"})}
	w.acknowledgeChanges()
	if got := baselineFingerprints(w.libBaseline)[path]; got != want {
		t.Fatalf("acknowledged fingerprint = %q, want refreshed sample %q", got, want)
	}
	if got, _, _ := samples.FileFingerprint(path); got != want {
		t.Fatalf("cached fingerprint = %q, want refreshed sample %q", got, want)
	}
}

func TestArtifactSamplesCacheAppStatus(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		wantErr bool
	}{
		{name: "missing binary", status: appinspect.StatusNotInstalled},
		{name: "missing required version", status: appinspect.StatusPrefixNotInstalled + " version mismatch"},
		{name: "probe failure", status: appinspect.StatusPrefixError + " exit 1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			samples := NewArtifactSamples()
			samples.RegisterApp("demo")
			runner := execxtest.Outputs("demo v1.2.3")
			w := &Worker{
				artifactSamples: samples,
				libBaseline:     NewArtifactBaseline(),
				CheckDeps:       checks.Deps{Runner: runner},
			}
			samples.StoreAppReport("demo", appinspect.Report{Status: tt.status})

			changed, err := w.changedAppVersion(context.Background(), "demo", 3)
			if changed || (err != nil) != tt.wantErr {
				t.Fatalf("cached app status %q = changed:%t err:%v, want false error:%t", tt.status, changed, err, tt.wantErr)
			}
			if len(runner.Calls()) != 0 {
				t.Fatalf("worker must not re-run a cached app probe, calls=%d", len(runner.Calls()))
			}
		})
	}
}

func TestBuildArtifactWatchesSamplesChangedMissingApp(t *testing.T) {
	missingBinary := filepath.Join(t.TempDir(), "missing-app")
	cfg := &config.Config{
		Global: config.Global{Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"},
		}},
		AppNames: []string{"demo"},
		Apps: map[string]*config.Document{
			"demo": {Name: "demo", Kind: config.CategoryApp, Body: map[string]any{
				"variables": map[string]any{"binary": missingBinary},
				"preflight": map[string]any{
					"version": map[string]any{"type": "command", "command": []any{"${binary}", "--version"}},
				},
			}},
		},
		ServiceNames: []string{"web"},
		Services: map[string]*config.Document{
			"web": {Name: "web", Kind: config.CategoryService, Body: map[string]any{
				"service": "web",
				"apps":    []string{"demo"},
				"rules": map[string]any{
					"restart-after-app-change": map[string]any{
						rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: "demo"}},
					},
				},
			}},
		},
	}
	samples := NewArtifactSamples()
	store := newFakeStore()
	store.panicFound = true
	store.panicOn = true
	watches := BuildArtifactWatches(t.Context(), cfg, Deps{
		ArtifactSamples: samples,
		Panic:           NewPanicGate(store),
	})
	var sampler *Watch
	for _, watch := range watches {
		if watch.Name == artifactWatchNamePrefix+"demo" {
			sampler = watch
			break
		}
	}
	if sampler == nil || sampler.Cycle == nil {
		t.Fatalf("artifact app watches = %+v, want silent sampler for demo", watches)
	}
	if sampler.Interval != 7*time.Minute {
		t.Fatalf("sampler interval = %s, want 7m", sampler.Interval)
	}

	if sampler.InPanic == nil || !sampler.InPanic() {
		t.Fatal("artifact app sampler must carry the active daemon panic gate")
	}
	sampler.RunCycle(context.Background())
	report, sampled := samples.AppReport("demo")
	if !sampled || report.Status != appinspect.StatusNotInstalled {
		t.Fatalf("missing app sample = sampled:%t status:%q, want true %q", sampled, report.Status, appinspect.StatusNotInstalled)
	}
}

func TestBuildAppWatchesKeepsCheckingButSuppressesNotifyInPanic(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "demo")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		AppNames: []string{"demo"},
		Apps: map[string]*config.Document{
			"demo": {Name: "demo", Kind: config.CategoryApp, Body: map[string]any{
				"variables": map[string]any{"binary": binary},
			}},
		},
	}
	store := newFakeStore()
	store.panicFound = true
	store.panicOn = true
	notifier := &fakeNotifier{name: "ops"}
	samples := NewArtifactSamples()
	var events []Event
	watches, _ := buildAppWatches(t.Context(), cfg, Deps{
		ArtifactSamples: samples,
		GlobalNotify:    []string{"ops"},
		Notifiers:       map[string]notify.Notifier{"ops": notifier},
		Panic:           NewPanicGate(store),
		Emit:            func(event Event) { events = append(events, event) },
	}, nil)
	if len(watches) != 1 {
		t.Fatalf("app watches = %d, want 1", len(watches))
	}
	if err := os.Remove(binary); err != nil {
		t.Fatal(err)
	}

	watches[0].RunCycle(t.Context())

	report, sampled := samples.AppReport("demo")
	if !sampled || report.Status != appinspect.StatusNotInstalled {
		t.Fatalf("app sample = sampled:%t status:%q, want true %q", sampled, report.Status, appinspect.StatusNotInstalled)
	}
	if len(notifier.msgs) != 0 {
		t.Fatalf("panic mode must suppress catalog app notifications, sent=%d", len(notifier.msgs))
	}
	if !hasEventKind(events, eventKindFiring) || !hasEventKind(events, eventKindPanicSuppressed) {
		t.Fatalf("panic mode must preserve app firing visibility and report suppression, events=%v", events)
	}
}

// TestBuildArtifactWatchesSurviveReload pins that a config reload rebuilds the
// artifact samplers. The samples store outlives generations, so deciding
// ownership from its registrations made the second build skip every sampler as
// "already owned" while the old generation's were cancelled: `changed: {path}`
// kept its stale fingerprint until sermod restarted.
func TestBuildArtifactWatchesSurviveReload(t *testing.T) {
	cfg := &config.Config{
		AppNames:     []string{"alpha"},
		Apps:         map[string]*config.Document{"alpha": artifactAppDocument("alpha", "5m")},
		ServiceNames: []string{"api"},
		Services: map[string]*config.Document{
			"api": artifactServiceDocument("api", "3m", []string{"alpha"}, []string{"/etc/demo/api.conf"}),
		},
	}
	deps := Deps{ArtifactSamples: NewArtifactSamples()}
	artifactNames := func(watches []*Watch) []string {
		var names []string
		for _, w := range watches {
			if strings.HasPrefix(w.Name, artifactWatchNamePrefix) {
				names = append(names, w.Name)
			}
		}
		slices.Sort(names)
		return names
	}
	first := artifactNames(BuildArtifactWatches(t.Context(), cfg, deps))
	reloaded := artifactNames(BuildArtifactWatches(t.Context(), cfg, deps))
	if len(first) == 0 || !slices.Equal(first, reloaded) {
		t.Fatalf("artifact watches after reload = %v, want %v", reloaded, first)
	}
}

func TestBuildArtifactWatchesCollectsSharedDependencies(t *testing.T) {
	const (
		appAlpha   = "alpha"
		appBeta    = "beta"
		pathAPI    = "/etc/demo/api.conf"
		pathShared = "/etc/demo/shared.conf"
		pathWeb    = "/etc/demo/web.conf"
	)
	cfg := &config.Config{
		Global: config.Global{Raw: map[string]any{
			config.SectionEngine: map[string]any{config.EngineKeyArtifactInterval: "7m"},
		}},
		AppNames: []string{appAlpha, appBeta},
		Apps: map[string]*config.Document{
			appAlpha: artifactAppDocument(appAlpha, "5m"),
			appBeta:  artifactAppDocument(appBeta, "11m"),
		},
		ServiceNames: []string{"api", "web"},
		Services: map[string]*config.Document{
			"api": artifactServiceDocument("api", "3m", []string{appBeta}, []string{pathAPI, pathShared}),
			"web": artifactServiceDocument("web", "9m", []string{appAlpha}, []string{pathShared, pathWeb}),
		},
	}

	watches := BuildArtifactWatches(t.Context(), cfg, Deps{ArtifactSamples: NewArtifactSamples()})
	want := map[string]time.Duration{
		artifactWatchNamePrefix + appAlpha:   5 * time.Minute,
		artifactWatchNamePrefix + appBeta:    11 * time.Minute,
		artifactWatchNamePrefix + pathAPI:    3 * time.Minute,
		artifactWatchNamePrefix + pathShared: 3 * time.Minute,
		artifactWatchNamePrefix + pathWeb:    9 * time.Minute,
	}
	got := map[string]*Watch{}
	for _, watch := range watches {
		if strings.HasPrefix(watch.Name, artifactWatchNamePrefix) {
			got[watch.Name] = watch
		}
	}
	if len(got) != len(want) {
		t.Fatalf("artifact watch count = %d, want %d", len(got), len(want))
	}
	for name, interval := range want {
		watch := got[name]
		if watch == nil {
			t.Errorf("missing artifact watch %q", name)
			continue
		}
		if watch.Interval != interval {
			t.Errorf("%s interval = %s, want %s", name, watch.Interval, interval)
		}
		if watch.Check != nil || watch.Cycle == nil {
			t.Errorf("%s = %+v, want a silent custom sampler", name, watch)
		}
	}
}

// TestCollectArtifactDependenciesSkipsDisabledServices: a service with
// top-level `enabled: false` is disabled entirely, so its `changed:` targets
// must not keep artifact samplers running.
func TestCollectArtifactDependenciesSkipsDisabledServices(t *testing.T) {
	disabled := artifactServiceDocument("web", "1m", []string{"alpha"}, []string{"/usr/lib/libweb.so"})
	disabled.Body["enabled"] = false
	cfg := &config.Config{
		AppNames:     []string{"alpha", "beta"},
		Apps:         map[string]*config.Document{"alpha": artifactAppDocument("alpha", "1m"), "beta": artifactAppDocument("beta", "1m")},
		ServiceNames: []string{"api", "web"},
		Services: map[string]*config.Document{
			"api": artifactServiceDocument("api", "1m", []string{"beta"}, []string{"/usr/lib/libapi.so"}),
			"web": disabled,
		},
	}

	got := collectArtifactDependencies(cfg)
	if !slices.Equal(got.apps, []string{"beta"}) || len(got.paths) != 1 || got.paths["/usr/lib/libapi.so"] == 0 {
		t.Fatalf("artifact dependencies = %+v, want only the enabled api service", got)
	}
}

func artifactAppDocument(name, interval string) *config.Document {
	return &config.Document{Name: name, Kind: config.CategoryApp, Body: map[string]any{
		config.EntryKeyInterval: interval,
		"variables":             map[string]any{"binary": "/nonexistent/" + name},
		"preflight": map[string]any{
			"version": map[string]any{"type": "command", "command": []any{"${binary}", "--version"}},
		},
	}}
}

func artifactServiceDocument(name, interval string, apps, paths []string) *config.Document {
	rulesByName := map[string]any{}
	for i, app := range apps {
		rulesByName["app-"+strconv.Itoa(i)] = map[string]any{
			rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldApp: app}},
		}
	}
	for i, path := range paths {
		rulesByName["path-"+strconv.Itoa(i)] = map[string]any{
			rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldPath: path}},
		}
	}
	return &config.Document{Name: name, Kind: config.CategoryService, Body: map[string]any{
		"service":               name,
		config.EntryKeyInterval: interval,
		"apps":                  apps,
		"rules":                 rulesByName,
	}}
}

func TestBuildArtifactPathWatchesSampleSilently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.conf")
	if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ServiceNames: []string{"web"},
		Services: map[string]*config.Document{
			"web": {Name: "web", Kind: config.CategoryService, Body: map[string]any{
				"service": "web",
				"rules": map[string]any{
					"restart-after-config-change": map[string]any{
						rules.RuleFieldIf: map[string]any{rules.ConditionChanged: map[string]any{rules.FieldPath: path}},
					},
				},
			}},
		},
	}
	samples := NewArtifactSamples()
	store := newFakeStore()
	store.panicFound = true
	store.panicOn = true
	var events []Event
	watches := BuildArtifactWatches(t.Context(), cfg, Deps{
		ArtifactSamples: samples,
		Panic:           NewPanicGate(store),
		Emit:            func(event Event) { events = append(events, event) },
	})
	name := artifactWatchNamePrefix + path
	var sampler *Watch
	for _, watch := range watches {
		if watch.Name == name {
			sampler = watch
			break
		}
	}
	if sampler == nil || sampler.Cycle == nil || sampler.Check != nil {
		t.Fatalf("artifact path sampler = %+v, want a custom sampling cycle", sampler)
	}
	if sampler.InPanic == nil || !sampler.InPanic() {
		t.Fatal("artifact path sampler must carry the active daemon panic gate")
	}

	sampler.RunCycle(context.Background())
	if _, tracked, sampled := samples.FileFingerprint(path); !tracked || !sampled {
		t.Fatalf("artifact path sample = tracked:%t sampled:%t, want true true", tracked, sampled)
	}
	if len(events) != 0 {
		t.Fatalf("artifact path sampler must not emit events, got %+v", events)
	}

	baseline := NewArtifactBaseline()
	if changed, err := baseline.Changed(path, samples); err != nil || changed {
		t.Fatalf("first artifact sample = changed:%t err:%v, want false nil", changed, err)
	}
	if err := os.WriteFile(path, []byte("updated"), 0o644); err != nil {
		t.Fatal(err)
	}
	sampler.RunCycle(context.Background())
	if changed, err := baseline.Changed(path, samples); err != nil || !changed {
		t.Fatalf("updated artifact sample = changed:%t err:%v, want true nil", changed, err)
	}
	if len(events) != 0 {
		t.Fatalf("artifact path sampler must remain silent after a change, got %+v", events)
	}
}

// A hundred installed apps probed one after another held a loaded VM host's
// daemon start for minutes on one slow version command. Building the app
// watches decides presence from the filesystem and runs no command; the
// first cycle is what probes.
func TestBuildAppWatchesProbesOnlyInTheCycle(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "demo")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		AppNames: []string{"demo"},
		Apps: map[string]*config.Document{
			"demo": {Name: "demo", Kind: config.CategoryApp, Body: map[string]any{
				"name": "demo",
				"preflight": map[string]any{
					"binary":  map[string]any{"type": "binary", "path": binary},
					"version": map[string]any{"type": "command", "command": []any{binary, "--version"}},
				},
			}},
		},
	}
	runner := &countingRunner{result: execx.Result{Stdout: "demo 1.2\n"}}
	samples := NewArtifactSamples()
	watches, _ := buildAppWatches(t.Context(), cfg, Deps{ArtifactSamples: samples, ExecxRunner: runner, Emit: func(Event) {}}, nil)
	if len(watches) != 1 {
		t.Fatalf("app watches = %d, want 1", len(watches))
	}
	if n := runner.calls.Load(); n != 0 {
		t.Fatalf("building the app watches ran %d commands, want none", n)
	}
	watches[0].RunCycle(t.Context())
	if n := runner.calls.Load(); n == 0 {
		t.Fatal("the watch cycle must run the version probe")
	}
	if report, sampled := samples.AppReport("demo"); !sampled || report.Status != appinspect.StatusOK || report.Version == "" {
		t.Fatalf("app sample = version:%q status:%q sampled:%t, want the cycle's version", report.Version, report.Status, sampled)
	}
}

// countingRunner answers every command with one result and counts the calls.
type countingRunner struct {
	result execx.Result
	calls  atomic.Int32
}

func (r *countingRunner) Run(context.Context, string, ...string) (execx.Result, error) {
	r.calls.Add(1)
	return r.result, nil
}

// A service's worker and its web runtime share one `changed:` baseline per
// generation, so a manual action sees the fingerprints the worker acknowledged.
func TestArtifactBaselinesShareOneBaselinePerService(t *testing.T) {
	registry := NewArtifactBaselines()
	w, _, warnings := buildWorker(t.Context(), "web", "web.service", map[string]any{}, Deps{
		Backend: servicemgr.BackendSystemd, Manager: fakeManager{}, Runtime: t.TempDir(),
		DefaultTimeout: time.Second, OperationTimeout: time.Second, ExecxRunner: &execxtest.Runner{},
		Emit: func(Event) {}, ArtifactBaselines: registry,
	}, nil)
	if len(warnings) != 0 {
		t.Fatalf("buildWorker warnings = %v", warnings)
	}
	if w.libBaseline != registry.For("web") {
		t.Fatal("the worker's baseline is not the one the web runtime receives")
	}
	if registry.For("db") == registry.For("web") {
		t.Fatal("services share a baseline")
	}
	var none *ArtifactBaselines
	worker, web := none.For("web"), none.For("web")
	if worker == web {
		t.Fatal("without a registry each caller must get its own baseline")
	}
}

// A service with several service-type checks reads the same way every time,
// whatever order its snapshots come in: active while any of them is healthy.
func TestServiceActiveDoesNotDependOnSnapshotOrder(t *testing.T) {
	for range 64 {
		mixed := map[string]CheckSnapshot{
			"service":  {CheckType: checks.CheckTypeService, Observation: checks.ObservationFailing},
			"sidecar":  {CheckType: checks.CheckTypeService, Observation: checks.ObservationHealthy},
			"http":     {CheckType: "http", Observation: checks.ObservationFailing},
			"zz-other": {CheckType: checks.CheckTypeService, Observation: checks.ObservationFailing},
		}
		if !serviceActive(mixed) {
			t.Fatal("a service with a healthy service check read inactive")
		}
	}
	down := map[string]CheckSnapshot{
		"service": {CheckType: checks.CheckTypeService, Observation: checks.ObservationFailing},
		"sidecar": {CheckType: checks.CheckTypeService, Observation: checks.ObservationFailing},
	}
	if serviceActive(down) {
		t.Fatal("a service whose every service check fails read active")
	}
	if !serviceActive(map[string]CheckSnapshot{"http": {CheckType: "http", Observation: checks.ObservationFailing}}) {
		t.Fatal("a service with no service check must be assumed active")
	}
}
