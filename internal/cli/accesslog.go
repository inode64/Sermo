package cli

import (
	"fmt"
	"time"

	"sermo/internal/config"
	"sermo/internal/logfile"
)

const (
	accessStatusOK    = "ok"
	accessStatusError = "error"
	accessSourceCLI   = "cli"
)

const (
	accessCommandStateCompact = "state compact"
	accessCommandLockAcquire  = "lock acquire"
	accessCommandLockRelease  = "lock release"
	accessCommandLockWrap     = "lock wrap"
	accessCommandEventsClear  = "events clear"
	accessCommandDaemonReload = "daemon reload"
)

// recordAccess appends one CLI access record when engine.access is configured.
// The command already ran, so a record that cannot be written only warns.
func (a App) recordAccess(cfg *config.Config, command, target, status, message string) {
	path := config.EngineString(cfg, config.EngineKeyAccess)
	if path == "" {
		return
	}
	w, err := logfile.Open(path)
	if err == nil {
		defer func() { _ = w.Close() }()
		err = w.Write(map[string]any{
			cliJSONKeyTime:    time.Now().UTC().Format(time.RFC3339),
			cliJSONKeySource:  accessSourceCLI,
			cliJSONKeyActor:   loginUser(a.Env),
			cliJSONKeyCommand: command,
			cliJSONKeyTarget:  target,
			cliJSONKeyStatus:  status,
			cliJSONKeyMessage: message,
		})
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, cliWarningFormat, "record the command in "+config.SectionEngine+"."+config.EngineKeyAccess+": "+err.Error())
	}
}
