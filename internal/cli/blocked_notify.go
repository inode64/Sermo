package cli

import (
	"context"
	"fmt"
	"os/user"
	"strings"

	"sermo/internal/notify"
	"sermo/internal/operation"
)

const blockedActionTTYNotifierName = "operator-tty"

// The catalog guards that deny a restart while a database backup or restore
// runs (mysql, mariadb, postgres and pgBackRest). The terminal notice keys on
// the guard, so an override that rewords its message keeps the notice, and
// another block whose message mentions a backup does not raise it.
const (
	guardBlockRestartDuringBackup          = "block-restart-during-backup"
	guardBlockRestartDuringBackupOrRestore = "block-restart-during-backup-or-restore"
)

func (a App) notifyInteractiveBlockedAction(ctx context.Context, result operation.Result) {
	if !shouldNotifyInteractiveBlockedAction(result) {
		return
	}
	userName, ok := a.interactiveUser()
	if !ok {
		return
	}
	notifyBlocked := a.NotifyBlockedAction
	if notifyBlocked == nil {
		notifyBlocked = notifyBlockedActionTTY
	}
	_ = notifyBlocked(ctx, result, userName)
}

func shouldNotifyInteractiveBlockedAction(result operation.Result) bool {
	return result.Status == operation.ResultBlocked &&
		result.Action == actionRestart &&
		(result.Guard == guardBlockRestartDuringBackup || result.Guard == guardBlockRestartDuringBackupOrRestore)
}

func (a App) interactiveUser() (string, bool) {
	if a.InteractiveUser != nil {
		return a.InteractiveUser()
	}
	if !stdinIsTerminal(a.Stdin) {
		return "", false
	}
	name := loginUser(a.Env)
	return name, name != ""
}

// loginUserVariables name the account a command runs for, the one behind sudo
// or doas first.
func loginUserVariables() []string { return []string{"SUDO_USER", "DOAS_USER", "LOGNAME", "USER"} }

func loginUser(env func(string) string) string {
	for _, key := range loginUserVariables() {
		if value := strings.TrimSpace(env(key)); value != "" {
			return value
		}
	}
	current, err := user.Current()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(current.Username)
}

func notifyBlockedActionTTY(ctx context.Context, result operation.Result, userName string) error {
	notifier, err := notify.NewTargetedTTY(blockedActionTTYNotifierName, []string{userName})
	if err != nil {
		return fmt.Errorf("build blocked-action notifier: %w", err)
	}
	if err = notifier.Send(ctx, notify.Message{
		Subject: fmt.Sprintf("Sermo denied %s restart", result.Service),
		Body:    fmt.Sprintf("A restart request for %s was denied: %s.", result.Service, result.Summary()),
		Fields: map[string]string{
			cliFieldSermoService: result.Service,
			cliFieldSermoAction:  result.Action,
			cliFieldSermoStatus:  string(result.Status),
		},
	}); err != nil {
		return fmt.Errorf("send blocked-action notification: %w", err)
	}
	return nil
}
