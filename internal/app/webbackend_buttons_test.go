package app

import (
	"testing"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

// A failed button names the command's stated reason wherever it was printed:
// many tools report errors on stdout.
func TestServiceButtonFailureReportsTheStatedReason(t *testing.T) {
	for name, tc := range map[string]struct {
		res  execx.Result
		want string
	}{
		"stderr": {res: execx.Result{ExitCode: 1, Stderr: "queue is locked\n"}, want: "Flush: exit 1: queue is locked"},
		"stdout": {res: execx.Result{ExitCode: 1, Stdout: "queue is locked\n"}, want: "Flush: exit 1: queue is locked"},
		"silent": {res: execx.Result{ExitCode: 1}, want: "Flush: exit 1"},
	} {
		t.Run(name, func(t *testing.T) {
			var events []Event
			b := &WebBackend{
				entries:    map[string]*webEntry{"mail": {buttons: []serviceButton{{name: "flush", label: "Flush", command: []string{"/usr/sbin/exim", "-qff"}}}}},
				execRunner: execxtest.Fixed(tc.res, nil),
				emit:       func(e Event) { events = append(events, e) },
			}
			got := b.ServiceButton(t.Context(), "mail", "flush")
			if got.OK || got.Message != tc.want {
				t.Fatalf("result = %+v, want %q", got, tc.want)
			}
			if len(events) != 1 || events[0].Kind != eventKindError || events[0].Message != tc.want {
				t.Fatalf("events = %+v, want one error with the same reason", events)
			}
		})
	}
}
