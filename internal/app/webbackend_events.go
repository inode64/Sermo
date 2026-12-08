package app

import (
	"context"
	"slices"
	"time"

	"sermo/internal/config"
	"sermo/internal/operation"
	"sermo/internal/rules"
	"sermo/internal/web"
)

const (
	// activitySummaryEventScanLimit bounds the recent event scan used for the
	// dashboard rollup; event list endpoints keep their own request limits.
	activitySummaryEventScanLimit = 500
	activityTargetSeparator       = ":"
	webEventPageScanSize          = 500
	webEventPageMaxScan           = 5000
)

// serviceLifecycleActions is every service lifecycle action, manual-only
// repair and pause included: the outcomes that mark a service's buttons and
// the actions an active named lock blocks.
var serviceLifecycleActions = operation.ServiceActions()

// ActivitySummary returns a rollup of recent events for the dashboard: the
// errors still standing and what they are about. An error stops standing when
// a later event shows that what failed works again:
//
//   - its target recovered under the same rule (or, for an error no rule
//     raised, under none): a check that was unavailable is available again, a
//     rule whose action failed no longer needs it;
//   - or the same action later succeeded on that target: the restart that
//     failed went through.
//
// Anything else leaves it standing — another rule's recovery, another action,
// an operation still running or one that failed again. The log keeps neither
// the check nor the metric an event belongs to, so this cannot be the
// notifier's incident identity (eventNotifyIdentity); it is an advisory count of
// what the log itself shows unresolved, never incident state.
func (b *WebBackend) ActivitySummary(_ context.Context) web.ActivitySummary {
	summary := web.ActivitySummary{}
	if b.events == nil {
		return summary
	}

	events := b.events.Recent("", activitySummaryEventScanLimit)
	if len(events) > 0 {
		summary.LastEventKind = events[0].Kind
	}
	// Newest first: by the time an error is reached, every later event of its
	// target has been seen.
	settled := make(map[activitySettlement]bool)
	for i := range events {
		e := &events[i].Event
		target, name := activityTarget(e)
		switch {
		case activityError(e):
			if settled[activitySettlement{target: target, rule: e.Rule}] ||
				(e.Action != "" && settled[activitySettlement{target: target, action: e.Action}]) {
				continue
			}
			summary.Errors++
			if !slices.Contains(summary.ErrorTargets, name) {
				summary.ErrorTargets = append(summary.ErrorTargets, name)
			}
		case e.Kind == eventKindRecovered:
			settled[activitySettlement{target: target, rule: e.Rule}] = true
		default:
			if action := activitySucceeded(e); action != "" {
				settled[activitySettlement{target: target, action: action}] = true
			}
		}
	}
	return summary
}

// activitySettlement is what a later event settles: a target's errors under
// one rule (a recovery; action is empty) or its errors of one action (that
// action succeeding; rule is empty).
type activitySettlement struct {
	target string
	rule   string
	action string
}

// activityError reports an event the rollup counts as an error.
func activityError(e *Event) bool {
	if e.Kind == eventKindCascade && rules.ActionType(e.Action).IsOperation() {
		// Cascade keeps one kind for every outcome (the primary encodes
		// failures via eventKindForResult), so gate on status here: blocked
		// and skipped (a target not operated) stay uncounted like suppressed
		// primaries, any failure is an error.
		return e.Status != eventStatusOK && e.Status != eventStatusBlocked && e.Status != string(operation.ResultSkipped)
	}
	return e.Kind == eventKindError && !e.advisoryError()
}

// activitySucceeded names the action an event shows succeeding, or "" for any
// other event. The action kind also carries outcomes that are not a success (a
// refresh that missed its deadline, a probe still running), so the status
// decides. A completed config reload has a kind of its own and no action.
func activitySucceeded(e *Event) string {
	switch e.Kind {
	case eventKindReload:
		return eventActionReload
	case eventKindAction, eventKindCascade:
		if e.Status == eventStatusOK {
			return e.Action
		}
	}
	return ""
}

// activityTarget identifies what an event is about, as a key and as the name
// the dashboard shows: its service, watch or application, or the daemon itself.
func activityTarget(e *Event) (key, name string) {
	switch {
	case e.Service != "":
		return eventNotifyDimensionService + activityTargetSeparator + e.Service, e.Service
	case e.Watch != "":
		return eventNotifyDimensionWatch + activityTargetSeparator + e.Watch, e.Watch
	case e.App != "":
		return eventNotifyDimensionApp + activityTargetSeparator + e.App, e.App
	default:
		return eventNotifyDimensionDaemon, eventNotifyDimensionDaemon
	}
}

// Events returns the most recent events, newest first.
func (b *WebBackend) Events(_ context.Context, limit int) []web.Event {
	if b.events == nil {
		return nil
	}
	return toWebEvents(b.events.Recent("", limit))
}

// EventPage returns one stable, filtered cursor page from the persisted event
// feed. It scans bounded raw batches so selective filters can still fill a page.
func (b *WebBackend) EventPage(_ context.Context, query web.EventQuery) web.EventPage {
	if b.events == nil || query.Limit <= 0 {
		return web.EventPage{}
	}
	scan := newWebEventPageScan(query, b.eventPageCutoff(query))
	for {
		batch := b.events.Page(scan.cursor, webEventPageScanSize+1)
		if len(batch) == 0 {
			return scan.page(false)
		}
		batch, hasRawMore := trimWebEventPageBatch(batch)
		if page, complete := scan.addBatch(batch, hasRawMore); complete {
			return page
		}
		if scan.scanned >= webEventPageMaxScan && hasRawMore {
			return scan.page(true)
		}
		if !hasRawMore {
			return scan.page(false)
		}
	}
}

func (b *WebBackend) eventPageCutoff(query web.EventQuery) time.Time {
	if query.Since <= 0 {
		return time.Time{}
	}
	return b.webNow().Add(-query.Since)
}

func trimWebEventPageBatch(batch []LoggedEvent) ([]LoggedEvent, bool) {
	if len(batch) <= webEventPageScanSize {
		return batch, false
	}
	return batch[:webEventPageScanSize], true
}

type webEventPageScan struct {
	query   web.EventQuery
	cutoff  time.Time
	events  []web.Event
	cursor  int64
	scanned int
}

func newWebEventPageScan(query web.EventQuery, cutoff time.Time) webEventPageScan {
	return webEventPageScan{
		query:  query,
		cutoff: cutoff,
		events: make([]web.Event, 0, query.Limit),
		cursor: query.BeforeID,
	}
}

func (scan *webEventPageScan) addBatch(batch []LoggedEvent, hasRawMore bool) (web.EventPage, bool) {
	for i := range batch {
		scan.scanned++
		scan.cursor = batch[i].ID
		if !scan.cutoff.IsZero() && batch[i].Time.Before(scan.cutoff) {
			// The feed is newest first: every event further back is older
			// still, so the page is complete and has no continuation.
			return scan.page(false), true
		}
		event := loggedEventToWeb(batch[i])
		if !webEventMatchesQuery(event, scan.query) {
			continue
		}
		scan.events = append(scan.events, event)
		if len(scan.events) >= scan.query.Limit {
			return scan.page(i < len(batch)-1 || hasRawMore), true
		}
	}
	return web.EventPage{}, false
}

func (scan *webEventPageScan) page(hasMore bool) web.EventPage {
	page := web.EventPage{Events: scan.events, HasMore: hasMore}
	if hasMore {
		page.NextBeforeID = scan.cursor
	}
	return page
}

func webEventMatchesQuery(event web.Event, query web.EventQuery) bool {
	if query.Service != "" && event.Service != query.Service ||
		query.Watch != "" && event.Watch != query.Watch ||
		query.Kind != "" && event.Kind != query.Kind ||
		query.Status != "" && event.Status != query.Status {
		return false
	}
	return !query.OnlyErrors || web.IsErrorEvent(event)
}

// ServiceEvents returns one service's recent events.
func (b *WebBackend) ServiceEvents(_ context.Context, name string, limit int) ([]web.Event, bool) {
	if _, ok := b.entries[name]; !ok {
		return nil, false
	}
	if b.events == nil {
		return nil, true
	}
	return toWebEvents(b.events.Recent(name, limit)), true
}

// ApplicationEvents returns one application's recent monitoring events
// (firing/recovered/notify on the App dimension); ok is false for unknown apps.
func (b *WebBackend) ApplicationEvents(_ context.Context, name string, limit int) ([]web.Event, bool) {
	if !b.knownApp(name) {
		return nil, false
	}
	if b.events == nil {
		return nil, true
	}
	return toWebEvents(b.events.RecentApp(name, limit)), true
}

func (b *WebBackend) knownApp(name string) bool {
	if name == "" || b.cfg == nil {
		return false
	}
	return slices.Contains(b.cfg.CatalogNamesInCategory(config.CategoryApp), name)
}

// PruneEvents removes events older than before (all if zero) from the live log.
func (b *WebBackend) PruneEvents(ctx context.Context, before time.Time) (int, error) {
	if b.events == nil {
		return 0, nil
	}
	return b.events.Prune(ctx, before)
}

func toWebEvents(events []LoggedEvent) []web.Event {
	out := make([]web.Event, 0, len(events))
	for i := range events {
		out = append(out, loggedEventToWeb(events[i]))
	}
	return out
}

func loggedEventToWeb(event LoggedEvent) web.Event {
	// Events restored from the store carry UTC times while fresh ones carry the
	// local zone; normalizing here keeps one timestamp convention (UTC) across
	// restarts in the web UI, sermoctl and notifications.
	return web.Event{
		ID:       event.ID,
		Time:     event.Time.UTC().Format(time.RFC3339),
		Service:  event.Service,
		Watch:    event.Watch,
		App:      event.App,
		Kind:     event.Kind,
		Rule:     event.Rule,
		Action:   event.Action,
		Status:   event.Status,
		Message:  event.Message,
		Output:   event.Output,
		Severity: event.Severity.String(),
	}
}

// lastOperations returns each service's newest lifecycle operation outcome
// (last_operation), from the web, sermoctl, a rule or a cascade; a non-empty
// service limits it to that one.
func (b *WebBackend) lastOperations(service string) map[string]*web.Event {
	if b.events == nil {
		return nil
	}
	outcomes := b.events.LatestOperationOutcomes(service, serviceLifecycleActions)
	out := make(map[string]*web.Event, len(outcomes))
	for name, event := range outcomes {
		webEvent := loggedEventToWeb(event)
		out[name] = &webEvent
	}
	return out
}

func (b *WebBackend) lastServiceEvent(name string) *web.Event {
	if b.events == nil {
		return nil
	}
	events := b.events.Recent(name, 1)
	if len(events) == 0 {
		return nil
	}
	webEvent := loggedEventToWeb(events[0])
	return &webEvent
}
