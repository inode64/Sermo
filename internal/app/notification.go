package app

import (
	"context"
	"errors"
	"slices"

	"sermo/internal/config"
	"sermo/internal/notify"
	"sermo/internal/severity"
)

// notifySubjectTag opens every notification subject Sermo generates.
const notifySubjectTag = "[sermo]"

// subjectPrefix is the tag a notification subject starts with. An error keeps
// the unmarked "[sermo]" form it always had; every other grade names itself
// ("[sermo][warning]", "[sermo][critical]"), because the subject is the one
// string an operator reads in mail or chat before deciding whether to get up.
func subjectPrefix(level severity.Level) string {
	resolved := level.Resolved()
	if resolved == severity.Error {
		return notifySubjectTag
	}
	return notifySubjectTag + "[" + resolved.String() + "]"
}

// recoveredMessagePrefix opens the message of a recovery notification.
const recoveredMessagePrefix = "recovered: "

// deliverNotification sends msg to every notifier that allow admits (nil
// admits all) and whose min_severity the message meets, reporting each
// delivery; a target the operator muted reports each one as withheld, and a
// muted notifier its own. It is the one monitoring delivery loop: operator
// actions (a notifier test, an inventory report) call Send directly and are
// never filtered.
func deliverNotification(ctx context.Context, notifiers []notify.Notifier, msg notify.Message, allow func(notify.Notifier) bool, report func(notify.Notifier, error)) {
	scope, _ := ctx.Value(watchAlarmContextKey{}).(watchAlarmScope)
	epoch, allowed := scope.notificationEpoch()
	if !allowed {
		return
	}
	admitted := slices.DeleteFunc(slices.Clone(notifiers), func(n notify.Notifier) bool {
		return (allow != nil && !allow(n)) || !notify.Accepts(n, msg.Severity)
	})
	if muted, until := notifyMutedFrom(ctx); muted {
		for _, n := range notify.PreferWall(admitted) {
			report(n, notificationsMutedError{until: until})
		}
		return
	}
	admitted = slices.DeleteFunc(admitted, func(n notify.Notifier) bool {
		muted, until := notifierMutedFrom(ctx, n.Name())
		if muted {
			report(n, notificationsMutedError{until: until, notifier: true})
		}
		return muted
	})
	// Only a wall that takes this message covers the terminals of a tty.
	for _, n := range notify.PreferWall(admitted) {
		if !scope.alarms.allowsNotification(scope.name, epoch) {
			return
		}
		report(n, n.Send(ctx, msg))
	}
}

// deliveryReport is the report deliverNotification calls: one notify,
// notify-failed or (for a muted target) notify-suppressed event per notifier,
// on the subject that sent the message (a watch, a rule).
func deliveryReport(emit func(Event), subject Event) func(notify.Notifier, error) {
	return func(n notify.Notifier, err error) {
		e := subject
		var muted notificationsMutedError
		switch {
		case errors.As(err, &muted):
			e.Kind, e.Message = eventKindNotifySuppressed, n.Name()+": "+muted.Error()
		case err != nil:
			e.Kind, e.Message = eventKindNotifyFail, n.Name()+": "+err.Error()
		default:
			e.Kind, e.Message = eventKindNotify, "notified "+n.Name()
		}
		emit(e)
	}
}

// dryRunFilter is the delivery filter of a site in dry-run mode: a simulated
// notification reaches only the console (wall) notifiers. Nil admits all.
func dryRunFilter(dryRun bool) func(notify.Notifier) bool {
	if dryRun {
		return dryRunConsoleNotifier
	}
	return nil
}

// BuildNotifiers constructs the configured notifiers the daemon delivers
// through: with the configured templates, and linking every message to its
// row on the dashboard when web.public_url is set.
func BuildNotifiers(cfg *config.Config) (map[string]notify.Notifier, []string) {
	return notify.Build(cfg.Notifiers(),
		notify.WithTemplateDir(cfg.Global.TemplateDir()),
		notify.WithPanelURL(cfg.Global.WebPublicURL()))
}
