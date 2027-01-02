// Package checks runs a service's monitoring/preflight checks.
// Each Run invocation is single-shot; checks that track
// change over time keep their state in the built check instance. The runner
// executes a set concurrently and returns one Result per check.
//
// The built-in vocabulary, and which types a service, a preflight entry or a
// watch may use, lives in TypeInfo and is dispatched by buildCheck.
package checks

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
	"sermo/internal/severity"
)

// Reporting modes a check can declare with `reports:`. They describe what the
// result *means*, which is what decides availability, SLA and how the dashboard
// labels the check — not how the probe runs.
const (
	// ReportsHealth is the default: OK means the target is available, so the
	// check reads ok/fail and counts toward availability.
	ReportsHealth = "health"
	// ReportsState marks a state sensor: OK means the sensed state is present
	// (a backup is running), and neither side is good or bad. It has no verdict,
	// so it never counts toward health or SLA and reads active/inactive.
	ReportsState = "state"
	// ReportsCondition is alert-style: OK means the condition fired, so
	// availability is inverted. It is what most non-health types get by default;
	// declaring it makes that explicit, or applies it to a type whose default is
	// health.
	ReportsCondition = "condition"
	// ReportsValue marks a measurement: the check publishes a number and passes
	// no judgement on it. Like a state sensor it has no verdict and no SLA; the
	// dashboard shows the reading and rules compare it themselves.
	ReportsValue = "value"
)

// reportingModes is the immutable package-owned catalog of values `reports:`
// accepts. Consumers receive a copy through ReportingModes so they cannot alter
// validation or registry invariants at runtime.
var reportingModes = [...]string{ReportsHealth, ReportsState, ReportsCondition, ReportsValue}

// ReportingModes returns the values `reports:` accepts, in display order.
func ReportingModes() []string { return slices.Clone(reportingModes[:]) }

// conditionByDefault reports whether a check of this type is alert-style unless
// `reports:` says otherwise. The type only supplies the default: the same type
// can be a health assertion in one service and a sensor in another, so the
// check has the last word.
func conditionByDefault(typ string) bool {
	if info, ok := TypeInfoFor(typ); ok {
		return info.DefaultReports == ReportsCondition
	}
	return !IsHealthType(typ)
}

// EntryReports returns the reporting mode a check entry declares, or else the
// default of a type that passes no verdict. It is empty for an undeclared health
// or condition check, whose polarity ResolveCondition takes from the type.
func EntryReports(entry map[string]any) string {
	if raw, present := entry[CheckKeyReports]; present {
		return cfgval.AsString(raw)
	}
	if info, ok := TypeInfoFor(cfgval.AsString(entry[CheckKeyType])); ok && VerdictlessMode(info.DefaultReports) {
		return info.DefaultReports
	}
	return ""
}

// ResolveCondition decides whether a check is alert-style: an explicit
// `reports:` wins, otherwise the check type's default applies.
func ResolveCondition(typ, reports string) bool {
	switch {
	case reports == ReportsCondition:
		return true
	case reports == ReportsHealth || VerdictlessMode(reports):
		return false
	default:
		return conditionByDefault(typ)
	}
}

// IsReportingMode reports whether s names a supported `reports:` value.
func IsReportingMode(s string) bool { return slices.Contains(reportingModes[:], s) }

// verdictlessModes are the reporting modes that assert nothing: they observe a
// state or a number without judging it, so they never count toward health and
// record no availability.
var verdictlessModes = []string{ReportsState, ReportsValue}

// VerdictlessMode reports whether a declared `reports:` value passes no
// judgement, so the check has no availability to report. The configured
// counterpart of Result.Verdictless, for callers that hold the declaration
// rather than a result.
func VerdictlessMode(reports string) bool { return slices.Contains(verdictlessModes, reports) }

// Result is the observable outcome of one check.
type Result struct {
	Service string `json:"service,omitempty"`
	Check   string `json:"check"`
	OK      bool   `json:"ok"`
	// Condition inverts availability: OK means the condition fired, not that
	// the target is well. Derived from the check type.
	Condition bool `json:"-"`
	// Reports is the declared reporting mode; empty means ReportsHealth.
	Reports string `json:"-"`
	// Severity is how grave a failure of this check is; unset means
	// severity.Error. It never changes the verdict — Observation() owns that — only
	// how loudly the verdict is reported, so a guard can never read a warning as
	// healthy. It is the declared severity, except that a check whose
	// configuration declares none may grade its own finding (a SMART predicate
	// holding under a PASSED verdict is an advisory); a declaration always wins.
	Severity severity.Level `json:"-"`
	Optional bool           `json:"optional,omitempty"`
	Skipped  bool           `json:"skipped,omitempty"` // no verdict this cycle: gated off (requires/skip_when_changed/skip_when_idle) or a first counter sample
	// Unavailable marks a failed observation that a guard must treat as unsafe
	// rather than as a false condition.
	Unavailable bool `json:"-"`
	// Died marks a health command a signal killed: it ran and did not exit with
	// expect_exit, so Observation reads it as failing. Unavailable stays set for
	// rules and guards, whose comparison got no answer from it.
	Died bool `json:"-"`
	// TimedOut marks an unavailable command that did not finish in its timeout:
	// a slow host or a hung program, never an answer.
	TimedOut bool `json:"-"`
	// EndpointFailed marks an unavailable health probe whose endpoint did not
	// answer, or did not answer as its protocol requires. A watch fires on it;
	// rules, guards and services keep reading Unavailable.
	EndpointFailed bool `json:"-"`
	// ActionBlocked retains advisory evidence for alerts while preventing it
	// from driving operations or watch hooks, including through negation.
	ActionBlocked bool `json:"action_blocked,omitempty"`
	// Busy marks a failure in which the probed server answered that it is
	// alive but cannot serve now (conn.Busy): saturated, loading or starting
	// up. Health and alerts see it as a failure; no lifecycle action ever fires
	// on it (rules.Evaluator.EvalRule). Persisted through DataKeyBusyReason.
	Busy    bool           `json:"-"`
	Message string         `json:"message,omitempty"`
	Latency time.Duration  `json:"latency_ns,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

// ObservationState is the canonical interpretation of one check result. Raw OK
// remains part of Result because rules consume the comparison itself, but every
// health/event/UI consumer uses this state so condition polarity, unavailable
// samples, skipped gates and verdictless sensors cannot be reinterpreted at each
// layer.
type ObservationState string

const (
	// ObservationHealthy is an available sample whose health assertion passes.
	ObservationHealthy ObservationState = "healthy"
	// ObservationFailing is an available sample whose health assertion fails.
	ObservationFailing ObservationState = "failing"
	// ObservationUnavailable means the check could not produce a trustworthy sample.
	ObservationUnavailable ObservationState = "unavailable"
	// ObservationSkipped means that this cycle gives no verdict: a gate suppressed
	// the check, or it only took the sample that the next one is measured against.
	ObservationSkipped ObservationState = "skipped"
	// ObservationNeutral is a verdictless state/value sample.
	ObservationNeutral ObservationState = "neutral"
)

// Valid reports whether state is one of the states Sermo can persist and
// publish. The empty state is deliberately invalid.
func (s ObservationState) Valid() bool {
	switch s {
	case ObservationHealthy, ObservationFailing, ObservationUnavailable, ObservationSkipped, ObservationNeutral:
		return true
	default:
		return false
	}
}

// Healthy reports whether state leaves target availability healthy. Skipped and
// neutral observations make no negative assertion, while unavailable fails
// closed just like an explicit failing observation.
func (s ObservationState) Healthy() bool {
	return s == ObservationHealthy || s == ObservationSkipped || s == ObservationNeutral
}

// AffectsHealth reports whether state is a real availability verdict. It keeps
// skipped and verdictless observations out of health edges and action windows.
func (s ObservationState) AffectsHealth() bool {
	return s == ObservationHealthy || s == ObservationFailing || s == ObservationUnavailable
}

// Observation interprets the raw check comparison once. Ordering matters:
// unavailable and skipped are transport/scheduler facts that override reporting
// polarity, and verdictless checks deliberately carry no health verdict.
func (r Result) Observation() ObservationState {
	switch {
	case r.Unavailable && !r.Died:
		return ObservationUnavailable
	case r.Skipped:
		return ObservationSkipped
	case r.Verdictless():
		return ObservationNeutral
	case r.Condition && r.OK:
		return ObservationFailing
	case r.Condition:
		return ObservationHealthy
	case r.OK:
		return ObservationHealthy
	default:
		return ObservationFailing
	}
}

// Advisory reports whether this result is a failure graded below an outage
// (debug, info or warning): a bad or unobservable sample worth showing and not
// worth waking anyone. Severity grades a failure — it never invents one and
// never cancels one, so a healthy, skipped or verdictless result is never an
// advisory.
func (r Result) Advisory() bool {
	return !r.Observation().Healthy() && r.Severity.Advisory()
}

// CountsTowardHealth reports whether this result may move aggregate health or
// the SLA. It is the single gate those consumers use: Observation says whether
// there is a verdict at all, severity says whether that verdict is grave enough
// to hold against the target. Availability guards deliberately do not consult
// it — they keep reading Observation, so a warning can never read as healthy.
func (r Result) CountsTowardHealth() bool {
	return r.Observation().AffectsHealth() && !r.Advisory()
}

// Verdictless reports whether this result passes no judgement, so it never
// counts toward health and records no availability: a state sensor and a
// measurement both observe without asserting. Rules still read OK directly, so
// a guard keyed on `active: {check: …}` is unaffected.
func (r Result) Verdictless() bool { return VerdictlessMode(r.Reports) }

// Healthy reports whether this result means the target is available. Most
// checks are health-style (OK means healthy); condition checks are alert-style
// (OK means the condition fired), so their availability is inverted. A state
// sensor asserts nothing about availability and is never unhealthy.
func (r Result) Healthy() bool {
	return r.Observation().Healthy()
}

// Check is a single-shot probe.
type Check interface {
	Name() string
	Run(ctx context.Context) Result
}

// resultMetadataProvider exposes the fields common to every built check without
// widening Check for test doubles and specialized callers outside this package.
type resultMetadataProvider interface {
	resultMetadata() Result
}

// Execute runs one check behind the package's panic barrier. All callers that
// execute a built check directly use this entry point so a malformed host
// response or checker defect becomes an unavailable observation instead of
// escaping into the daemon scheduler.
func Execute(ctx context.Context, check Check) (result Result) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = checkResultMetadata(check)
			result.Unavailable = true
			result.Message = fmt.Sprintf("check panicked: %v", recovered)
		}
	}()
	return check.Run(ctx)
}

func checkResultMetadata(check Check) Result {
	if check == nil {
		return Result{Check: "unknown"}
	}
	if provider, ok := check.(resultMetadataProvider); ok {
		if result, ok := safeResultMetadata(provider); ok {
			if result.Check == "" {
				result.Check = safeCheckName(check)
			}
			return result
		}
	}
	return Result{Check: safeCheckName(check)}
}

func safeResultMetadata(provider resultMetadataProvider) (result Result, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return provider.resultMetadata(), true
}

func safeCheckName(check Check) (name string) {
	name = "unknown"
	defer func() { _ = recover() }()
	if checkName := check.Name(); checkName != "" {
		name = checkName
	}
	return name
}

// IsHealthType reports whether OK==true means the check is healthy. Host watches
// invert these checks and fire on failure; condition-style checks fire on OK.
func IsHealthType(typ string) bool {
	if info, ok := TypeInfoFor(typ); ok {
		return info.DefaultReports == ReportsHealth
	}
	if info, ok := WatchOnlyTypeInfo(typ); ok {
		return info.DefaultReports == ReportsHealth
	}
	_, ok := conn.Lookup(typ)
	return ok
}

// FiresOnFailure reports whether a watch on typ fires when its check fails
// rather than while it is active: every health type, and every type that
// defaults to a verdictless inventory, whose OK means it found nothing.
func FiresOnFailure(typ string) bool {
	info, _ := TypeInfoFor(typ)
	return IsHealthType(typ) || info.DefaultReports == ReportsState
}

// Built pairs a check with whether its failure is optional (a warning) or
// required (blocks the action), per policy.
type Built struct {
	Check    Check
	Optional bool
}

// Run executes checks concurrently and returns one result per built check in
// input order, including when cancellation prevents a check from starting.
// maxParallel bounds this batch's workers; 0 means unbounded workers. Built
// checks also acquire their shared Deps.Limiter budget before executing.
func Run(ctx context.Context, built []Built, maxParallel int) []Result {
	results := make([]Result, len(built))
	if len(built) == 0 {
		return results
	}
	if len(built) > 1 {
		built = shareStatSamples(built)
	}
	if maxParallel <= 0 {
		runUnbounded(ctx, built, results)
		return results
	}
	runBounded(ctx, built, results, min(maxParallel, len(built)))
	return results
}

func runUnbounded(ctx context.Context, built []Built, results []Result) {
	var wg sync.WaitGroup
	for i := range built {
		wg.Go(func() {
			results[i] = executeBuilt(ctx, built[i])
		})
	}
	wg.Wait()
}

func runBounded(ctx context.Context, built []Built, results []Result, workers int) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				if err := ctx.Err(); err != nil {
					results[i] = checkNotStartedResult(built[i], err)
					return
				}
				results[i] = executeBuilt(ctx, built[i])
			}
		})
	}
	for i := range built {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			for pending := i; pending < len(built); pending++ {
				results[pending] = checkNotStartedResult(built[pending], ctx.Err())
			}
			return
		}
	}
	close(jobs)
	wg.Wait()
}

func checkNotStartedResult(built Built, err error) Result {
	result := checkResultMetadata(built.Check)
	result.Optional = built.Optional
	result.Unavailable = true
	result.Message = fmt.Sprintf("check not started: %v", err)
	return result
}

func executeBuilt(ctx context.Context, built Built) Result {
	res := Execute(ctx, built.Check)
	// A check may mark its own result optional (a warning, e.g. an output
	// pattern match graded `warning`); keep that, and the static flag also makes
	// a check optional.
	res.Optional = res.Optional || built.Optional
	return res
}

// base carries the fields every check shares and applies the per-check timeout.
type base struct {
	name      string
	service   string
	timeout   time.Duration
	condition bool
	reports   string
	severity  severity.Level
	// levels are the kept `levels:` tiers, ascending. Level-predicate types
	// also carry them parsed as grades; other gradable types parse their own.
	levels     []levelSpec
	grades     grades[[]levelPred]
	gradeAnyOf bool
}

func (b base) Name() string { return b.name }

// changeSeverity grades an on_change detection when the check declares no
// severity: a version or configuration that changed is news worth recording,
// not an outage. A failing command or an invalid configuration keeps the
// default error grade.
const changeSeverity = severity.Info

// changeResult grades a change-detection failure (see changeSeverity).
func (b base) changeResult(res Result) Result {
	if !b.severity.Valid() {
		res.Severity = changeSeverity
	}
	return res
}

func (b base) resultMetadata() Result {
	return Result{
		Service:   b.service,
		Check:     b.name,
		Condition: b.condition,
		Reports:   b.reports,
		Severity:  b.severity,
	}
}

// checkRun owns the common lifecycle of a potentially blocking check run.
// Local, non-blocking samplers deliberately skip it to avoid a context
// allocation in the daemon's hot path.
type checkRun struct {
	start  time.Time
	cancel context.CancelFunc
}

// begin starts latency accounting and derives the check's bounded context.
func (b base) begin(ctx context.Context) (context.Context, checkRun) {
	start := time.Now()
	var cancel context.CancelFunc
	if b.timeout <= 0 {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, b.timeout)
	}
	return ctx, checkRun{start: start, cancel: cancel}
}

func (r checkRun) close() { r.cancel() }

func (b base) result(ok bool, message string, start time.Time) Result {
	r := b.resultMetadata()
	r.OK, r.Message, r.Latency = ok, message, time.Since(start)
	return r
}

// unavailableResult builds a failed observation that guards must not interpret
// as an inactive condition.
func (b base) unavailableResult(message string, start time.Time) Result {
	res := b.result(false, message, start)
	res.Unavailable = true
	return res
}

// probeFailure builds the unavailable result of a network probe that err cut
// short. A condition or verdictless check never blames the endpoint: it has no
// reading to compare, whatever the reason.
func (b base) probeFailure(message string, err error, start time.Time) Result {
	res := b.unavailableResult(message, start)
	res.EndpointFailed = !b.condition && !VerdictlessMode(b.reports) && endpointFailed(err)
	return res
}

// baselineResult builds the first sample of a check that compares two of its
// own. It measured nothing, so it is no verdict: it neither closes an episode
// restored after a restart nor reads as a failure of the target. OK stays false
// because a verification has nothing to accept yet.
func (b base) baselineResult(message string, start time.Time) Result {
	res := b.result(false, message, start)
	res.Skipped = true
	return res
}

// NeedsTwoSamples reports whether entry declares a check that measures only what
// changed since an earlier sample of the same instance, so its first run can
// never meet its condition.
func NeedsTwoSamples(entry map[string]any) bool {
	metric := cfgval.AsString(entry[CheckKeyMetric])
	switch cfgval.AsString(entry[CheckKeyType]) {
	case CheckTypeDiskIO, CheckTypeLog, CheckTypeOOM, CheckTypeCoredump:
		return true
	case CheckTypeNet, CheckTypeICMP:
		return metric == NetMetricErrors || FiresOnChange(entry)
	case CheckTypeSwap:
		return metric == SwapMetricIO
	case CheckTypeCount:
		_, growth := entry[CheckKeyDelta]
		return growth
	case CheckTypeSize:
		return GrowthOnlySize(entry)
	case CheckTypeStrays:
		_, growth := entry[CheckKeyMaxIncrease]
		_, level := entry[CheckKeyMax]
		return growth && !level
	default:
		return false
	}
}

// FiresOnChange reports whether a net or icmp entry has no expected value: its
// condition holds only in the cycle that sees the measured one change.
func FiresOnChange(entry map[string]any) bool {
	switch cfgval.AsString(entry[CheckKeyMetric]) {
	case NetMetricState, NetMetricAddress:
		return cfgval.AsString(entry[CheckKeyExpect]) == ""
	case NetMetricSpeed:
		return true
	case IcmpMetricLatency:
		_, step := entry[CheckKeyChange]
		return step
	default:
		return false
	}
}

// GrowthOnlySize reports whether a size entry has no absolute limit, which would
// hold for as long as the path stays over it. An empty value counts as absent,
// as it does for the parser.
func GrowthOnlySize(entry map[string]any) bool {
	return cfgval.String(entry[CheckKeyGrowBy]) != "" && cfgval.String(entry[CheckKeyMax]) == ""
}

// busyResult builds the result of a server that answered it cannot serve now.
// A health check reads it as failing — the service is not serving — while a
// condition or verdictless check reads it as unavailable: it never got the
// reading its comparison needs. Either way Busy keeps lifecycle actions off it.
func (b base) busyResult(message string, start time.Time) Result {
	res := b.result(false, message, start)
	res.Busy = true
	res.Unavailable = b.condition || VerdictlessMode(b.reports)
	return res
}

// driverFailure reports a database driver error (sql, replication): a server
// that answered it is saturated or not ready is a busy verdict with its
// evidence in data, anything else an observation the check could not make.
func (b base) driverFailure(label string, err error, start time.Time, data map[string]any) Result {
	if busy, ok := conn.AsBusy(err); ok {
		res := b.busyResult(label+": "+busy.Message(), start)
		if data == nil {
			data = map[string]any{}
		}
		AddBusyEvidence(data, busy)
		res.Data = data
		return res
	}
	res := b.unavailableResult(label+": "+err.Error(), start)
	res.Data = data
	return res
}

// AddBusyEvidence records a busy verdict's evidence in a result's data, under
// the keys a probe publishes, so every check reports a saturated server alike.
func AddBusyEvidence(data map[string]any, busy conn.Busy) {
	for key, value := range busy.Evidence() {
		data[key] = value
	}
}

// namedCountResult grades how many items a check found against its count
// predicate, and names them: which one it is tells the operator what broke, and
// a count alone would send them back to the host to find out. The same list
// serves the message and the dashboard reading, under namesKey. Both branches
// key off the count, never off the joined text, so an item that came without a
// name is still counted.
func (b base) namedCountResult(names []string, op string, value float64, noun, namesKey string, start time.Time) Result {
	count := uint64(len(names))
	named := strings.Join(names, ", ")
	message := "no " + noun + "s"
	if count > 0 {
		message = fmt.Sprintf("%d %s(s): %s", count, noun, named)
	}
	res := b.gradeValue(b.result(cfgval.CompareFloat(float64(count), op, value), message, start), DataKeyCount, float64(count))
	res.Data = map[string]any{DataKeyCount: count, DataKeyValue: count}
	if count > 0 {
		res.Data[namesKey] = named
	}
	return res
}

// samplerOr returns the check's injected sampler, falling back to the package
// default when no test seam was wired. Every Run that reads the host opens with
// this resolution; the three shapes here cover the samplers whose only inputs
// are the check's own configuration. Samplers with richer signatures (cert,
// firewall, icmp, size) resolve their default at the call site.
func samplerOr[T any](s, def func() (T, error)) func() (T, error) {
	if s == nil {
		return def
	}
	return s
}

// okSamplerOr is samplerOr for the samplers that report availability with a
// bool instead of an error (oom, zombies).
func okSamplerOr[T any](s, def func() (T, bool)) func() (T, bool) {
	if s == nil {
		return def
	}
	return s
}

// keyedSamplerOr is samplerOr for the samplers selected by a single name: a
// device, interface, pressure resource or address family.
func keyedSamplerOr[T any](s, def func(string) (T, error)) func(string) (T, error) {
	if s == nil {
		return def
	}
	return s
}

// runSampledLevelCount samples a kernel-resource count/limit observation and
// evaluates its level predicates. read projects the sampled struct onto the
// count/limit pair; fds, pids and conntrack differ only in sampler, projection,
// and labels.
func runSampledLevelCount[S any](b base, preds []levelPred, sample func() (S, error),
	read func(S) (count, limit uint64), label, unit, countField string,
) Result {
	start := time.Now()
	s, err := sample()
	if err != nil {
		return b.unavailableResult(label+": "+err.Error(), start)
	}
	count, limit := read(s)
	return levelCountResult(b, preds, label, unit, countField, count, limit, start)
}

// runThresholdCheck samples one gauge and compares it against the configured
// threshold — the shared Run body of the single-value level checks (zombies,
// oom). unavailableMsg is the failure message when the sampler reports no
// reading; message renders the sampled value for the result.
func runThresholdCheck(b base, op string, value float64, sample func() (uint64, bool), unavailableMsg string, message func(uint64) string, dataKey string) Result {
	start := time.Now()
	v, ok := sample()
	if !ok {
		return b.unavailableResult(unavailableMsg, start)
	}
	met := cfgval.CompareFloat(float64(v), op, value)
	// Every single-value level check names its one predicate `count`.
	res := b.gradeValue(b.result(met, message(v), start), DataKeyCount, float64(v))
	res.Data = map[string]any{dataKey: v, DataKeyValue: v}
	return res
}

// unlimitedCountMax is the kernel's "no limit" sentinel for a count ceiling:
// fs.file-max reads LONG_MAX on a host that lifts the cap entirely.
const unlimitedCountMax = uint64(math.MaxInt64)

// countLimitUsable reports whether a sampled ceiling can carry a percentage.
//
// Zero means the kernel reported no ceiling at all; LONG_MAX or above means it
// reported an unreachable one. Neither is a denominator. Against a ceiling
// nothing can reach every utilisation rounds to zero, so a gauge built on it
// could only ever say "plenty of headroom" and a threshold written against it
// could never hold — a watch that looks green because it cannot speak. Where
// there is no usable ceiling the count itself is the reading.
func countLimitUsable(limit uint64) bool {
	return limit > 0 && limit < unlimitedCountMax
}

// levelCountFields writes one count-vs-limit dimension's utilisation and free
// headroom into values under the given field names, and reports the utilisation.
// It owns the two rules the count-vs-limit checks share: an unknown limit (0)
// omits both fields so a predicate on them cannot hold, and free is clamped so a
// count momentarily above the limit cannot underflow the unsigned subtraction.
// A multi-dimension check (inotify) calls it once per dimension.
func levelCountFields(values map[string]float64, pctField, freeField string, count, limit uint64) float64 {
	if !countLimitUsable(limit) {
		return 0
	}
	usedPct := float64(count) / float64(limit) * percentScale
	values[pctField] = usedPct
	values[freeField] = float64(limit - min(count, limit))
	return usedPct
}

// levelCountResult builds the Result shared by the count-vs-max level checks
// (fds, pids, conntrack): the used_pct/free predicate fields — with free clamped
// so a count momentarily above the max can't underflow the unsigned subtraction
// — the "label cur/max unit (pct)" message, and the Data map. countField names
// the primary metric in values/Data ("allocated", "count"). The kernel maximum
// (each sample's Max, the DataKeyMax field) is the `limit` parameter: the
// lowercase local is `limit`, not `max`, only to avoid shadowing the Go `max`
// builtin — keep it that way. When it is 0 the maximum is unknown, so used_pct/
// free are omitted and a predicate on them cannot hold (the level check is an AND).
func levelCountResult(b base, preds []levelPred, label, unit, countField string, count, limit uint64, start time.Time) Result {
	values := map[string]float64{countField: float64(count)}
	usedPct := levelCountFields(values, fieldUsedPct, fieldFree, count, limit)
	res := b.grade(b.result(levelPredsHold(preds, values), levelCountMessage(label, unit, count, limit, usedPct), start), values)
	// Without a usable ceiling the percentage, the headroom and the ceiling
	// itself are absent rather than zero. Reporting 0% would read as an idle
	// resource, gauge it against a number nothing can reach, and record a series
	// of flat zeros. The count is what the check has to say, so it is what the
	// scalar carries too.
	res.Data = map[string]any{countField: count}
	fallback := float64(count)
	if countLimitUsable(limit) {
		res.Data[DataKeyMax] = limit
		res.Data[fieldUsedPct] = usedPct
		res.Data[fieldFree] = limit - min(count, limit)
		fallback = usedPct
	}
	res.Data[DataKeyValue] = firstPredValue(preds, values, fallback)
	return res
}

// levelCountMessage words one count-vs-limit sample, naming why a percentage is
// missing when it is: an unreported ceiling and an unreachable one are different
// facts about the host, and "0%" states neither.
func levelCountMessage(label, unit string, count, limit uint64, usedPct float64) string {
	switch {
	case limit == 0:
		return fmt.Sprintf("%s %d %s (limit unknown)", label, count, unit)
	case limit >= unlimitedCountMax:
		return fmt.Sprintf("%s %d %s (no kernel limit)", label, count, unit)
	default:
		return fmt.Sprintf("%s %d/%d %s (%.1f%%)", label, count, limit, unit, usedPct)
	}
}
