package app

import (
	"context"
	"errors"
	"fmt"
	"math"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/web"
)

// ExpandWatch grows a storage watch's volume on demand: by then.expand.by when
// by is empty, else by the size the admin chose within expand_control.max.
// Either way the expander caps the growth to the free space of the volume group
// or thin pool, and the operation lock keeps it from overlapping an automatic
// then.expand.
func (b *WebBackend) ExpandWatch(ctx context.Context, name, by string) web.ActionResult {
	w := b.watches[name]
	if w == nil {
		msg := fmt.Sprintf(unknownWatchMessageFmt, name)
		b.emitWatchExpandEvent(name, eventKindExpandFailed, eventStatusFailed, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	if w.disabled {
		msg := fmt.Sprintf("watch %q is disabled in configuration", name)
		b.emitWatchExpandEvent(name, eventKindExpandSkipped, eventStatusBlocked, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	if !isStorageCheckType(w.checkType) {
		msg := fmt.Sprintf("watch %q is %q, not storage", name, w.checkType)
		b.emitWatchExpandEvent(name, eventKindExpandSkipped, eventStatusBlocked, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	growth, refusal := w.manualExpandSize(by)
	if refusal != "" {
		b.emitWatchExpandEvent(name, eventKindExpandSkipped, eventStatusBlocked, refusal)
		return web.ActionResult{OK: false, Message: refusal}
	}
	path := cfgval.AsString(w.check[checks.CheckKeyPath])
	if path == "" {
		msg := fmt.Sprintf("watch %q storage check has no path", name)
		b.emitWatchExpandEvent(name, eventKindExpandFailed, eventStatusFailed, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	opCtx, cancel := b.operationContext(ctx, 0)
	defer cancel()
	res, err := b.expander.ExpandPath(withExpandWatch(opCtx, name), path, growth)
	if errors.Is(err, errExpandInProgress) {
		msg := err.Error()
		b.emitWatchExpandEvent(name, eventKindExpandSkipped, eventStatusBlocked, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	if err != nil {
		msg := err.Error()
		b.emitWatchExpandEvent(name, eventKindExpandFailed, eventStatusFailed, msg)
		return web.ActionResult{OK: false, Message: msg}
	}
	msg := expandSuccessMessage(path, res)
	b.emitWatchExpandEvent(name, eventKindExpand, eventStatusOK, msg)
	return web.ActionResult{OK: true, Message: msg}
}

// manualExpandSize resolves the growth of one manual expand, or says why the
// request is refused.
func (w *webWatch) manualExpandSize(by string) (int64, string) {
	if by == "" {
		switch {
		case w.expand != nil:
			return w.expand.By, ""
		case w.expandMax > 0:
			return 0, fmt.Sprintf("watch %q has no then.expand size: choose one up to %s", w.name, checks.HumanizeSignedBytes(w.expandMax))
		default:
			return 0, fmt.Sprintf("watch %q has no then.expand action or expand_control configured", w.name)
		}
	}
	if w.expandMax <= 0 {
		return 0, fmt.Sprintf("watch %q takes no chosen size: it has no expand_control.max", w.name)
	}
	size, ok := cfgval.ByteSize(by)
	if !ok || size == 0 {
		return 0, fmt.Sprintf("expand size %q must be a positive size with a K/M/G/T suffix (e.g. 10G)", by)
	}
	if size > math.MaxInt64 || int64(size) > w.expandMax {
		return 0, fmt.Sprintf("expand size %s is over the %s expand_control.max of watch %q", by, checks.HumanizeSignedBytes(w.expandMax), w.name)
	}
	return int64(size), ""
}

func (b *WebBackend) emitWatchExpandEvent(watch, kind, status, message string) {
	emitSafe(b.emit, Event{
		Watch:   watch,
		Kind:    kind,
		Action:  eventActionExpand,
		Status:  status,
		Message: message,
	})
}
