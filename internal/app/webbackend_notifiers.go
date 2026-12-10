package app

import (
	"context"
	"sermo/internal/notify"
	"sermo/internal/web"
)

// Notifiers returns the configured notification targets.
func (b *WebBackend) Notifiers(_ context.Context) []web.Notifier {
	if len(b.notifierOrder) == 0 {
		return nil
	}
	usedBy := map[string]int{}
	for _, w := range b.watches {
		if w == nil {
			continue
		}
		for _, n := range w.notifiers {
			usedBy[n]++
		}
	}
	mutes := b.notifyMuteRecords()
	now := b.webNow()
	out := make([]web.Notifier, 0, len(b.notifierOrder))
	for _, name := range b.notifierOrder {
		n := b.notifiers[name]
		if n == nil {
			continue
		}
		view := web.Notifier{
			Name:        n.name,
			Type:        n.typ,
			Enabled:     n.enabled,
			Summary:     n.summary,
			UsedBy:      usedBy[name],
			MinSeverity: n.minSeverity.String(),
		}
		view.NotifyMutedUntil, view.NotifyMuteSource, _ = notifyMuteView(mutes, now, NotifierMuteKey(name))
		out = append(out, view)
	}
	return out
}

// TestNotifier sends an explicit operator-requested test message through one
// enabled notifier. It is independent of watch/rule delivery and is bounded by
// the daemon's normal default timeout.
func (b *WebBackend) TestNotifier(ctx context.Context, name string) web.ActionResult {
	emit := SubjectEmitter(Event{}, b.emit)
	refuse := func(msg string) web.ActionResult {
		emit(eventActionNotifierTest, eventKindError, eventStatusFailed, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	configured := b.notifiers[name]
	if configured == nil {
		return refuse("unknown notifier " + name)
	}
	if !configured.enabled {
		return refuse("notifier " + name + " is disabled in configuration")
	}
	n, ok := b.notifierRegistry[name]
	if !ok {
		return refuse("notifier " + name + " is unavailable")
	}
	timeout := b.defaultTimeout
	if timeout <= 0 {
		timeout = DefaultEngineCheckTimeout
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := n.Send(sendCtx, notify.TestMessage())
	msg := ReportNotifierTest(emit, name, err)
	return web.ActionResult{OK: err == nil, Message: msg}
}
