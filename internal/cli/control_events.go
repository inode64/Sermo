package cli

import (
	"context"
	"fmt"

	"sermo/internal/app"
	"sermo/internal/config"
)

// controlEvents collects the events of a control sermoctl applies itself, so
// they reach the shared store only once the control has run.
type controlEvents struct {
	events []app.Event
}

func (c *controlEvents) add(e app.Event) { c.events = append(c.events, e) }

// subject returns an emitter that collects outcomes for subject (a service, a
// watch, or neither for a host-wide control).
func (c *controlEvents) subject(subject app.Event) app.ControlEventEmitter {
	return app.SubjectEmitter(subject, c.add)
}

// record writes the collected events to the store the daemon's event feed
// reads, so the dashboard's activity shows the control as it shows the same web
// request. The control already ran: a failure is the caller's to report, so a
// change never passes without its audit record unnoticed.
func (c *controlEvents) record(ctx context.Context, store manualActionRecorder) error {
	for _, e := range c.events {
		if err := recordManualActionEvent(ctx, store, app.ManualEventRecord(e)); err != nil {
			return err
		}
	}
	return nil
}

// recordInState opens the shared store and records the events in it, for a
// command that holds no store open of its own.
func (c *controlEvents) recordInState(ctx context.Context, cfg *config.Config) error {
	if len(c.events) == 0 {
		return nil
	}
	store, err := app.OpenStateStore(ctx, cfg)
	if err != nil {
		return fmt.Errorf("open state store to record the event: %w", err)
	}
	defer func() { _ = store.Close() }()
	return c.record(ctx, store)
}
