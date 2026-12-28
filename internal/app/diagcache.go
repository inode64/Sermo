package app

import (
	"context"
	"sync"
	"time"

	"sermo/internal/config"
	"sermo/internal/diag"
	"sermo/internal/logfile"
	"sermo/internal/severity"
)

// DiagnosticLog runs scheduled diagnostics and appends snapshots to
// engine.diagnostics when configured.
type DiagnosticLog struct {
	mu   sync.Mutex
	cfg  *config.Config
	file *logfile.Writer
	now  func() time.Time
	host diag.Host
	// onWriteError hears of each snapshot that did not reach file.
	onWriteError func(error)
}

const (
	diagFieldTime     = "time"
	diagFieldErrors   = "errors"
	diagFieldWarnings = "warnings"
	diagFieldFindings = "findings"

	diagScopeLocks                 = "locks"
	diagnosticExtraFindingCapacity = 4
)

// NewDiagnosticLog builds a scheduled diagnostics exporter. file must be set.
func NewDiagnosticLog(cfg *config.Config, file *logfile.Writer, now func() time.Time, onWriteError func(error)) *DiagnosticLog {
	return &DiagnosticLog{
		cfg:          cfg,
		file:         file,
		now:          clockOrNow(now),
		host:         diag.NewOSHost(DefaultEngineCheckTimeout),
		onWriteError: onWriteError,
	}
}

// UpdateConfig swaps the configuration used for the next export (config reload).
func (l *DiagnosticLog) UpdateConfig(cfg *config.Config) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.cfg = cfg
	l.mu.Unlock()
}

// Export runs diagnostics and appends one JSON line to the log file.
func (l *DiagnosticLog) Export() {
	if l == nil {
		return
	}
	l.mu.Lock()
	cfg := l.cfg
	l.mu.Unlock()

	findings := collectDiagnosticFindings(cfg, l.host)
	at := l.now().UTC()
	errors, warnings := countDiagFindingLevels(findings)
	reportCallbackError(l.onWriteError, l.file.Write(map[string]any{
		diagFieldTime:     at.Format(time.RFC3339),
		diagFieldErrors:   errors,
		diagFieldWarnings: warnings,
		diagFieldFindings: findings,
	}))
}

// Run exports immediately and then on every interval until ctx is cancelled.
func (l *DiagnosticLog) Run(ctx context.Context, interval time.Duration) {
	if l == nil || interval <= 0 {
		return
	}
	RunEvery(ctx, interval, l.Export)
}

func collectDiagnosticFindings(cfg *config.Config, host diag.Host) []diag.Finding {
	r := diag.Diagnose(cfg, host)
	out := make([]diag.Finding, 0, len(r.Findings)+diagnosticExtraFindingCapacity)
	out = append(out, r.Findings...)
	out = append(out, lockDiagFindings(cfg)...)
	return out
}

func countDiagFindingLevels(findings []diag.Finding) (errors, warnings int) {
	for _, f := range findings {
		switch f.Level {
		case severity.Error:
			errors++
		case severity.Warning:
			warnings++
		default: // diagnostics grade nothing else
		}
	}
	return errors, warnings
}

func lockDiagFindings(cfg *config.Config) []diag.Finding {
	if cfg == nil {
		return nil
	}
	warnings, err := locksScanner(cfg).ScanDir()
	var out []diag.Finding
	if err != nil {
		out = append(out, diag.Finding{Level: severity.Error, Scope: diagScopeLocks, Message: err.Error()})
	}
	for _, w := range warnings {
		out = append(out, diag.Finding{Level: severity.Warning, Scope: diagScopeLocks, Message: w})
	}
	return out
}
