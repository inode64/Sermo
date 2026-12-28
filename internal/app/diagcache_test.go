package app

import (
	"testing"
	"time"

	"sermo/internal/config"
	"sermo/internal/logfile"
)

func TestDiagnosticLogExport(t *testing.T) {
	path := t.TempDir() + "/diagnostics.log"
	file, err := logfile.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cfg := &config.Config{Global: config.Global{Raw: map[string]any{
		"engine": map[string]any{"interval": "30s"},
	}}}
	log := NewDiagnosticLog(cfg, file, func() time.Time {
		return time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	}, func(err error) { t.Errorf("export: %v", err) })
	log.Export()
	if err := file.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// An export log on a full disk loses its lines: the daemon has to say so.
func TestExportLogsReportLostRecords(t *testing.T) {
	full, err := logfile.Open("/dev/full")
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	lost := 0
	onError := func(error) { lost++ }

	NewDiagnosticLog(&config.Config{}, full, nil, onError).Export()
	if lost != 1 {
		t.Errorf("lost diagnostics snapshots reported = %d, want 1", lost)
	}

	events, err := NewPersistentEventLog(1, nil, onError)
	if err != nil {
		t.Fatal(err)
	}
	events.SetEventFile(full)
	events.Add(Event{Service: "web", Kind: eventKindFiring})
	if lost != 2 {
		t.Errorf("lost records reported after an event = %d, want 2", lost)
	}
}
