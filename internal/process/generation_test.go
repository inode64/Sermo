package process

import (
	"os"
	"syscall"
	"testing"
)

func TestGenerationExited(t *testing.T) {
	for _, tc := range []struct {
		name          string
		id            Identity
		known         bool
		readErr       error
		gone, wantErr bool
		ending        bool // the answer of GenerationEnding, when it is not gone
	}{
		{name: "live", id: Identity{StartTicks: 100, StartTicksOK: true}, known: true},
		{name: "reused", id: Identity{StartTicks: 101, StartTicksOK: true}, known: true, gone: true},
		{name: "zombie", id: Identity{StartTicks: 100, StartTicksOK: true, State: ProcStateZombie}, known: true, gone: true},
		{name: "releasing its memory", id: Identity{StartTicks: 100, StartTicksOK: true, State: "R", Exiting: true}, known: true, ending: true},
		{name: "absent", readErr: os.ErrNotExist, gone: true},
		{name: "exited between open and read", readErr: &os.PathError{Op: "read", Path: "/proc/96/stat", Err: syscall.ESRCH}, gone: true},
		{name: "permission", readErr: os.ErrPermission, wantErr: true},
		{name: "malformed", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := func(int) (Identity, bool) { return tc.id, tc.known }
			readFile := func(string) ([]byte, error) { return nil, tc.readErr }
			gone, err := generationOver(96, 100, Identity.exited, identity, readFile)
			if gone != tc.gone || (err != nil) != tc.wantErr {
				t.Fatalf("exited: gone=%v err=%v", gone, err)
			}
			ending, err := generationOver(96, 100, Identity.Ending, identity, readFile)
			if ending != (tc.gone || tc.ending) || (err != nil) != tc.wantErr {
				t.Fatalf("ending: gone=%v err=%v", ending, err)
			}
		})
	}
}

func TestSameGenerationNeedsPIDAndStartTicks(t *testing.T) {
	daemon := Process{PID: 100, StartTicks: 10, Exe: "/usr/sbin/sshd"}
	for _, tc := range []struct {
		name  string
		other Process
		want  bool
	}{
		{name: "same generation, other fields differ", other: Process{PID: 100, StartTicks: 10, Exe: "/usr/bin/other"}, want: true},
		{name: "recycled pid", other: Process{PID: 100, StartTicks: 11}},
		{name: "other pid", other: Process{PID: 101, StartTicks: 10}},
		{name: "other start tick unknown", other: Process{PID: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := daemon.SameGeneration(tc.other); got != tc.want {
				t.Fatalf("SameGeneration = %v, want %v", got, tc.want)
			}
			if got := ContainsGeneration([]Process{{PID: 7, StartTicks: 1}, tc.other}, daemon); got != tc.want {
				t.Fatalf("ContainsGeneration = %v, want %v", got, tc.want)
			}
		})
	}
}

// An unknown start tick proves no generation: two snapshots of a PID whose
// start time could not be read are never treated as the same process.
func TestSameGenerationRejectsUnknownStartTicks(t *testing.T) {
	unknown := Process{PID: 100}
	if unknown.SameGeneration(Process{PID: 100}) {
		t.Fatal("two unknown start ticks matched")
	}
	if unknown.SameGeneration(Process{PID: 100, StartTicks: 10}) {
		t.Fatal("unknown start tick matched a known one")
	}
	if ContainsGeneration([]Process{{PID: 100}}, unknown) {
		t.Fatal("ContainsGeneration held a generation with unknown start tick")
	}
}
