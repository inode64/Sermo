package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sermo/internal/app"
	"sermo/internal/cfgval"
	"sermo/internal/config"
	"sermo/internal/operation"
	"sermo/internal/state"
)

// runAction performs a start/stop/restart/reload/resume/repair through the safe
// operation engine: the resolved service is run under the internal operation lock,
// active named runtime locks, required preflight, guards, residual-process
// handling and postflight. Manual sermoctl actions are not rate limited, but are
// fully guarded.
func (a App) runAction(ctx context.Context, opts options, action string) int {
	cfg, service, resolved, code := a.resolveServiceCommand(opts, action)
	if code != exitSuccess {
		return code
	}
	if cfg == nil {
		return a.fail(opts, "service command resolved without configuration")
	}
	restoreSIGPIPE := a.finishWithoutReader()
	defer restoreSIGPIPE()
	if action == actionReload {
		if issues := config.Validate(cfg); len(issues) > 0 {
			a.printIssues(opts, issues)
			return exitConfigInvalid
		}
	}
	var (
		actionStore *state.Store
		err         error
	)
	if operation.IsServiceAction(action) {
		actionStore, err = app.OpenStateStore(ctx, cfg)
		if err != nil {
			a.recordAccess(cfg, action, service, accessStatusError, err.Error())
			return a.fail(opts, fmt.Sprintf("operation state unavailable: %v", err))
		}
	}
	if actionStore != nil {
		defer func() { _ = actionStore.Close() }()
	}
	// Keep the audit store on the caller context so an operation deadline does
	// not prevent recording its outcome. Store queries retain their own bounds.
	ctx, cancel := withExplicitTimeout(ctx, opts)
	defer cancel()
	runner, closeRunner, err := a.prepareManualOperationRunner(ctx, opts, cfg, resolved, service, action, actionStore)
	if err != nil {
		a.recordRefusedAction(ctx, actionStore, service, action, err)
		a.recordAccess(cfg, action, service, accessStatusError, err.Error())
		return a.fail(opts, err.Error())
	}
	defer closeRunner()
	result, cascade, err := a.operateWithCascade(ctx, opts, cfg, resolved, service, action, actionStore, runner)
	if err != nil {
		a.recordAccess(cfg, action, service, accessStatusError, err.Error())
		return a.fail(opts, err.Error())
	}
	a.notifyInteractiveBlockedAction(ctx, result)

	status := accessStatusOK
	if result.Status != operation.ResultOK && result.Status != operation.ResultSkipped {
		status = accessStatusError
	}
	a.recordAccess(cfg, action, service, status, result.Summary())

	if opts.json {
		writeJSON(a.Stdout, actionJSON{Result: result, Cascade: cascade})
	} else if !opts.quiet {
		a.printOperation(result)
	}
	return operationExit(result.Status)
}

// recordRefusedAction records the event of a service action that failed before
// it reached the engine, which records the outcome of every action it takes. The
// action already failed, so a record that cannot be written only warns.
func (a App) recordRefusedAction(ctx context.Context, store *state.Store, service, action string, err error) {
	if store == nil {
		return
	}
	refused := operation.Result{Service: service, Action: action, Status: operation.ResultFailed, Message: err.Error()}
	if recordErr := recordManualActionEvent(ctx, store, app.OperationEventRecord(refused)); recordErr != nil {
		fmt.Fprintf(a.Stderr, cliWarningFormat, recordErr.Error())
	}
}

// finishWithoutReader lets an operation end when the reader of its output has
// left (`| head -1`): the write to the closed pipe fails, instead of a SIGPIPE
// that ends sermoctl between two targets of a cascade or before the outcome is
// recorded. The signal is caught because an ignored one would stay ignored in
// the commands the operation runs; only a write to the process's own output
// raises it. The caller defers the returned function.
func (a App) finishWithoutReader() func() {
	if a.Stdout != os.Stdout {
		return func() {}
	}
	closed := make(chan os.Signal, 1)
	signal.Notify(closed, syscall.SIGPIPE)
	return func() { signal.Stop(closed) }
}

// actionJSON is the --json output of a service action: the primary result's
// fields plus one entry per also_apply cascade target.
type actionJSON struct {
	operation.Result

	Cascade []cascadeTargetJSON `json:"cascade,omitempty"`
}

// cascadeTargetJSON is one cascade target's final outcome. Error is set when
// the target could not be operated at all (for example it failed to resolve).
type cascadeTargetJSON struct {
	Service string                 `json:"service"`
	Action  string                 `json:"action"`
	Status  operation.ResultStatus `json:"status,omitempty"`
	Message string                 `json:"message,omitempty"`
	Error   string                 `json:"error,omitempty"`
}

// operateWithCascade runs the action on the primary service, and — unless
// --no-cascade — on the services it lists in also_apply, in dependency order
// (start/restart: primary first; stop: additionals first). Targets run through
// their own guarded operation; each target's outcome is printed, or returned
// for the JSON document with --json so stdout stays one JSON value. The
// primary's result is returned and drives the exit code.
func (a App) operateWithCascade(ctx context.Context, opts options, cfg *config.Config, resolved config.Resolved, service, action string, actionStore *state.Store, runner manualOperationRunner) (operation.Result, []cascadeTargetJSON, error) {
	targets := config.CascadeTargets(resolved.Tree)
	// also_apply cascades only lifecycle actions that change running state. A
	// manual repair always acts on the one service the operator named.
	if opts.noCascade || !operation.CascadesAlsoApply(action) || len(targets) == 0 {
		result, err := a.operateWithManualState(ctx, cfg, resolved, service, action, actionStore, runner)
		return result, nil, err
	}
	cascade := cascadeOutcomes{index: map[string]int{}}
	resolvedByService := map[string]config.Resolved{service: resolved}
	resolveErrors := map[string]error{}
	resolve := func(svc string) (config.Resolved, error) {
		if res, ok := resolvedByService[svc]; ok {
			return res, nil
		}
		if err, ok := resolveErrors[svc]; ok {
			return config.Resolved{}, err
		}
		res, errs := cfg.Resolve(svc)
		if len(errs) > 0 {
			err := fmt.Errorf("resolve cascade target %s: %s", svc, errs[0])
			resolveErrors[svc] = err
			return config.Resolved{}, err
		}
		resolvedByService[svc] = res
		return res, nil
	}
	lookup := func(svc string) []string {
		res, err := resolve(svc)
		if err != nil {
			return nil
		}
		return config.CascadeTargets(res.Tree)
	}
	// record persists one cascade event, keeping the first failure to report
	// after the cascade; without a store nothing is recorded.
	var cascadeEventErr error
	record := func(subject, what string, rec state.EventRecord) {
		if actionStore == nil {
			return
		}
		if err := recordManualActionEvent(ctx, actionStore, rec); err != nil && cascadeEventErr == nil {
			cascadeEventErr = fmt.Errorf("record cascade %s for %s: %w", what, subject, err)
		}
	}
	cascadeCfg := app.CascadeConfig{
		Lookup: lookup,
		Operate: func(ctx context.Context, svc, action string) (operation.Result, error) {
			res, err := resolve(svc)
			if err != nil {
				return operation.Result{}, err
			}
			if svc != service && cfgval.Disabled(res.Tree) {
				return operation.Result{}, fmt.Errorf("service %s is disabled in configuration", svc)
			}
			return a.operateWithManualState(ctx, cfg, res, svc, action, actionStore, runner)
		},
		Target: func(svc string, out operation.Result, err error) {
			record(svc, "event", app.CascadeEventRecord(service, out))
			cascade.record(svc, action, out, err)
			if err != nil {
				fmt.Fprintf(a.Stderr, "cascade %s: %v\n", svc, err)
			} else if !opts.json && !opts.quiet {
				fmt.Fprintf(a.Stdout, "cascade %s: %s %s\n", svc, action, out.Status)
			}
			if err == nil {
				a.notifyInteractiveBlockedAction(ctx, out)
			}
		},
		// The root's own event already recorded its success.
		Downgraded: func(primary operation.Result) {
			record(service, "result", app.OperationEventRecord(primary))
		},
	}
	primary, primaryErr := app.RunCascade(ctx, service, action, cascadeCfg)
	if primaryErr == nil && cascadeEventErr != nil {
		primaryErr = cascadeEventErr
	}
	return primary, cascade.targets, primaryErr
}

// cascadeOutcomes collects one entry per cascade target in first-run order.
type cascadeOutcomes struct {
	targets []cascadeTargetJSON
	index   map[string]int
}

// record stores a target's outcome; a retried target (blocked, then run
// again) keeps only its final outcome.
func (c *cascadeOutcomes) record(svc, action string, out operation.Result, err error) {
	entry := cascadeTargetJSON{Service: svc, Action: action, Status: out.Status, Message: out.Summary()}
	if err != nil {
		entry = cascadeTargetJSON{Service: svc, Action: action, Error: err.Error()}
	}
	if i, seen := c.index[svc]; seen {
		c.targets[i] = entry
		return
	}
	c.index[svc] = len(c.targets)
	c.targets = append(c.targets, entry)
}

// operateWithManualState runs one manual service action and records its
// monitoring and settling transition. The direct and cascade paths share it so
// every action, including manual-only repair, has identical post-operation
// state handling.
func (a App) operateWithManualState(ctx context.Context, cfg *config.Config, resolved config.Resolved, service, action string, actionStore *state.Store, runner manualOperationRunner) (operation.Result, error) {
	prior := a.beginManualOperationSettling(cfg, actionStore, service, action)
	result, err := runner.operate(ctx, resolved, service, action)
	activeAfterPostflightFailure := runner.activeAfter(ctx, resolved, service, action, result, err)
	a.finishManualOperationSettling(ctx, cfg, actionStore, service, action, result, err, activeAfterPostflightFailure, prior)
	return result, err
}

// withStateStore opens the store, runs fn, and always closes the store. onOpenErr
// maps an open failure to a command exit code (typically a.fail with a prefix).
// Prefer this over app.OpenStateStore + defer Close at each call site.
func withStateStore(ctx context.Context, cfg *config.Config, onOpenErr func(error) int, fn func(*state.Store) int) int {
	store, err := app.OpenStateStore(ctx, cfg)
	if err != nil {
		return onOpenErr(err)
	}
	defer func() { _ = store.Close() }()
	return fn(store)
}

// errLegacyHistory refuses a history command while the stored history is still in
// the tables of an earlier release, where it would read as missing.
var errLegacyHistory = errors.New("stored history still has the layout of an earlier release; sermod converts it when it starts")

// withHistoryStore is withStateStore for a command that reads or prunes stored
// history.
func withHistoryStore(ctx context.Context, cfg *config.Config, onOpenErr func(error) int, fn func(*state.Store) int) int {
	return withStateStore(ctx, cfg, onOpenErr, func(store *state.Store) int {
		legacy, err := store.HasLegacyHistory(ctx)
		if err == nil && legacy {
			err = errLegacyHistory
		}
		if err != nil {
			return onOpenErr(err)
		}
		return fn(store)
	})
}

func (a App) beginManualOperationSettling(cfg *config.Config, store *state.Store, service, action string) string {
	if store == nil {
		return ""
	}
	prior, err := app.BeginOperationSettling(store, service, action)
	if err != nil {
		msg := err.Error()
		fmt.Fprintf(a.Stderr, cliWarningFormat, msg)
		a.recordAccess(cfg, action+"-settling", service, accessStatusError, msg)
	}
	return prior
}

func (a App) finishManualOperationSettling(ctx context.Context, cfg *config.Config, store *state.Store, service, action string, result operation.Result, opErr error, activeAfterPostflightFailure bool, prior string) {
	if store == nil {
		return
	}
	change, err := app.CompleteManualOperation(store, store, service, action, result, opErr,
		app.ManualOperationSources{Stop: state.SourceCLIManualStop, Restore: state.SourceCLI}, activeAfterPostflightFailure, prior)
	a.recordManualMonitorChange(ctx, store, app.Event{Service: service}, action, change, err)
	if err != nil {
		msg := err.Error()
		fmt.Fprintf(a.Stderr, cliWarningFormat, msg)
		a.recordAccess(cfg, action+"-settling", service, accessStatusError, msg)
	}
	if change.Changed {
		a.recordAccess(cfg, change.Action, service, accessStatusOK, change.Message)
	}
}

// Manual operations share the state database with a running sermod; on a
// loaded host the daemon's write transactions can hold the SQLite writer lock
// beyond one busy-timeout window, and a single failed insert used to turn a
// completed operation into a bare "database is locked" error. The audit write
// therefore retries inside a bounded window; each attempt already waits the
// store's own busy timeout.
const (
	manualAuditRetryWindow = 30 * time.Second
	manualAuditRetryPause  = 2 * time.Second
)

// manualActionRecorder is the slice of the state store the manual audit path
// needs; it keeps the retry logic testable without a real database.
type manualActionRecorder interface {
	RecordEvent(record state.EventRecord) (int64, error)
}

// recordManualActionEvent writes one manual operation's audit record, retrying
// through transient contention with the daemon. Persistent failure is still an
// error: an executed action without its auditable outcome must fail loudly.
func recordManualActionEvent(ctx context.Context, store manualActionRecorder, rec state.EventRecord) error {
	deadline := time.Now().Add(manualAuditRetryWindow)
	for {
		_, err := store.RecordEvent(rec)
		if err == nil {
			return nil
		}
		if !state.IsSQLiteContention(err) {
			return fmt.Errorf("record manual action event: %w", err)
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("record manual action event after retries: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("record manual action event after retries: %w", err)
		case <-time.After(manualAuditRetryPause):
		}
	}
}

func (a App) printOperation(r operation.Result) {
	switch r.Status {
	case operation.ResultOK:
		fmt.Fprintf(a.Stdout, "%s %s ok\n", r.Service, r.Action)
		// A successful op may still carry a best-effort warning (an also_service
		// unit that failed to stop, a stale artifact left behind) folded into the
		// message after the bare "<action> ok"; surface it instead of dropping it.
		if note := strings.TrimSpace(strings.TrimPrefix(r.Message, r.Action+" ok")); note != "" {
			fmt.Fprintf(a.Stdout, cliWarningFormat, note)
		}
	case operation.ResultBlocked:
		fmt.Fprintf(a.Stdout, "BLOCKED %s %s\n", r.Service, r.Action)
		if r.Message != "" {
			fmt.Fprintf(a.Stdout, "reason: %s\n", r.Summary())
		}
	default:
		fmt.Fprintf(a.Stdout, "%s %s %s\n", r.Service, r.Action, r.Status)
		if r.Message != "" {
			fmt.Fprintf(a.Stdout, "reason: %s\n", r.Message)
		}
	}
	for _, c := range r.Checks {
		if text := operation.FailedCheckText(c); text != "" {
			fmt.Fprintf(a.Stdout, "  %s\n", text)
		}
	}
	for _, p := range r.Processes {
		key, value := processDisplayField(p)
		// Flag the strays: an operator staring at "residual pid=… exe=…" would
		// otherwise go looking for the selector that failed to cover it, and for a
		// stray there is none to find.
		stray := ""
		if p.Stray {
			stray = " stray=true"
		}
		fmt.Fprintf(a.Stdout, "  residual pid=%d %s=%s%s user=%s role=%s\n", p.PID, key, value, stray, orUnknown(p.User), p.Role)
		if p.SignalBlockReason != "" {
			fmt.Fprintf(a.Stdout, "    blocked: %s\n", p.SignalBlockReason)
		}
	}
	for _, attempt := range r.Signals {
		fmt.Fprintf(a.Stdout, "  signal pid=%d %s", attempt.PID, attempt.Signal)
		if attempt.Error != "" {
			fmt.Fprintf(a.Stdout, " failed: %s", attempt.Error)
		}
		fmt.Fprintln(a.Stdout)
	}
}

// operationExit maps an operation result status to a process exit code.
func operationExit(status operation.ResultStatus) int {
	switch status {
	case operation.ResultOK, operation.ResultSkipped:
		return exitSuccess
	case operation.ResultBlocked:
		return exitBlocked
	case operation.ResultFailed:
		return exitRuntimeError
	default: // preflight_failed, postflight_failed, orphan_processes
		return exitNotActive
	}
}
