package checks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
	"sermo/internal/severity"
)

func TestLVMCheckHealthTransition(t *testing.T) {
	healthy := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","lv_health_status":"healthy","vg_free":"100","vg_size":"1000"}]}]}`
	partial := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a---p-","lv_health_status":"healthy","vg_free":"100","vg_size":"1000"}]}]}`
	runner := execxtest.Outputs(healthy, partial, healthy)
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: runner, volumeGroup: "vg0", logicalVolume: "root"}
	if result := check.Run(context.Background()); !result.OK {
		t.Fatalf("healthy result = %+v", result)
	}
	failed := check.Run(context.Background())
	if failed.OK || failed.Data[DataKeyHealth] != LVMHealthError {
		t.Fatalf("partial result = %+v", failed)
	}
	transition, ok := LVMTransitionFromResult(failed)
	if !ok || transition.OldState != LVMHealthOK || transition.NewState != LVMHealthError || transition.Reasons != "partial" {
		t.Fatalf("failure transition = %+v ok=%v", transition, ok)
	}
	recovered := check.Run(context.Background())
	transition, ok = LVMTransitionFromResult(recovered)
	if !recovered.OK || !ok || transition.OldState != LVMHealthError || transition.NewState != LVMHealthOK || transition.PreviousReasons != "partial" {
		t.Fatalf("recovery = %+v transition=%+v ok=%v", recovered, transition, ok)
	}
}

func TestLVMDeviceState(t *testing.T) {
	runDeviceStateCases(t, lvmDeviceState, []deviceStateCase[lvmRow]{
		{name: "idle", in: lvmRow{LVAttr: "-wi-a-----"}},
		{name: "raid check", in: lvmRow{RaidSyncAction: "check", SyncPercent: "12.5"}, wantState: DeviceStateTesting, wantPct: 12.5, wantActive: true},
		{name: "raid recovery", in: lvmRow{RaidSyncAction: "recover", SyncPercent: "50"}, wantState: DeviceStateRecovering, wantPct: 50, wantActive: true},
		{name: "pvmove", in: lvmRow{LVAttr: "pwi-a-----", CopyPercent: "24"}, wantState: DeviceStateMoving, wantPct: 24, wantActive: true},
		{name: "snapshot merge", in: lvmRow{LVAttr: "Swi-a-----"}, wantState: DeviceStateMerging},
		{name: "raid reshape", in: lvmRow{LVAttr: "rwi-a---s-"}, wantState: DeviceStateRebuilding},
		// M and R mean "created without initial sync" (man lvs), a permanent
		// property of the LV, not a running rebuild.
		{name: "raid created without initial sync", in: lvmRow{LVAttr: "Rwi-a-r---", RaidSyncAction: "idle", SyncPercent: "100.00"}},
		{name: "mirror created without initial sync", in: lvmRow{LVAttr: "Mwi-a-m---", CopyPercent: "100.00"}},
		{name: "nosync raid resyncing", in: lvmRow{LVAttr: "Rwi-a-r---", RaidSyncAction: "resync", SyncPercent: "40"}, wantState: DeviceStateRecovering, wantPct: 40, wantActive: true},
	})
}

func TestLVMReasons(t *testing.T) {
	tests := []struct{ name, attr, health, want string }{
		{name: "healthy", attr: "-wi-ao----"},
		{name: "partial in both fields", attr: "-wi-ao--p-", health: "partial", want: "partial"},
		{name: "suspended", attr: "-wi-s-----", want: "suspended"},
		{name: "overflowed snapshot", attr: "swi-I-s---", want: "invalid snapshot"},
		{name: "overflowed and suspended snapshot", attr: "swi-S-s---", want: "invalid snapshot,suspended"},
		{name: "snapshot that failed to merge", attr: "Swi-m-s---", want: "snapshot merge failed"},
		{name: "suspended snapshot that failed to merge", attr: "Swi-M-s---", want: "snapshot merge failed,suspended"},
		{name: "suspended pool that needs a check", attr: "twi-C-tz--", want: "suspended"},
		{name: "thin volume of a failed pool", attr: "Vwi-aotzF-", want: "failed"},
		{name: "failed pool", attr: "twi-aotzF-", health: "failed", want: "failed"},
		{name: "RAID1 leg set to serve reads last", attr: "iwi-aor-w-", health: "writemostly"},
		{name: "RAID leg to refresh", attr: "iwi-aor-r-", health: "refresh needed", want: "refresh needed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(lvmReasons(lvmRow{LVAttr: tt.attr, LVHealth: tt.health}), ","); got != tt.want {
				t.Fatalf("reasons = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLVMCheckCapacityPredicate(t *testing.T) {
	data := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","lv_health_status":"healthy","vg_free":"50","vg_size":"1000","data_percent":"85.5","metadata_percent":"81"}]}]}`
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0", logicalVolume: "root", preds: []levelPred{{field: DataKeyLVMFreePct, op: "<", value: 10}}}
	result := check.Run(context.Background())
	if result.OK || result.Data[DataKeyHealth] != LVMHealthWarning || result.Severity != severity.Warning {
		t.Fatalf("capacity result = %+v", result)
	}
	if got := result.Data[DataKeyVolumeGroup]; got != "vg0" {
		t.Fatalf("volume group = %v, want vg0", got)
	}
	if got := result.Data[DataKeyLogicalVolume]; got != "root" {
		t.Fatalf("logical volume = %v, want root", got)
	}
	if want := "lvm vg0/root health=warning"; result.Message != want {
		t.Fatalf("message = %q, want %q", result.Message, want)
	}
	if got := result.Data[DataKeyLVMFreeBytes]; got != float64(50) {
		t.Fatalf("free bytes = %v, want 50", got)
	}
	if got := result.Data[DataKeyLVMSizeBytes]; got != float64(1000) {
		t.Fatalf("size bytes = %v, want 1000", got)
	}
	if got := result.Data[DataKeyLVMUsedBytes]; got != float64(950) {
		t.Fatalf("used bytes = %v, want 950", got)
	}
}

func TestLVMVolumeGroupCapacityWatchKeepsLogicalVolumeEmpty(t *testing.T) {
	data := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","lv_health_status":"healthy","vg_free":"50","vg_size":"1000"}]}]}`
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0"}
	result := check.Run(context.Background())
	if !result.OK {
		t.Fatalf("result = %+v", result)
	}
	if got := result.Data[DataKeyVolumeGroup]; got != "vg0" {
		t.Fatalf("volume group = %v, want vg0", got)
	}
	if got := result.Data[DataKeyLogicalVolume]; got != "" {
		t.Fatalf("logical volume = %v, want empty for VG capacity watch", got)
	}
	if want := "lvm vg0 health=ok"; result.Message != want {
		t.Fatalf("message = %q, want %q (a VG watch must not name one member LV)", result.Message, want)
	}
}

func TestLVMCapacitySeverity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attr     string
		field    string
		severity severity.Level
		absent   bool
		mixed    bool
		want     string
		warning  bool
	}{
		{name: "zero VG free", attr: "-wi-a-----", field: DataKeyLVMFreePct, want: LVMHealthWarning, warning: true},
		{name: "explicit error", attr: "-wi-a-----", field: DataKeyLVMFreePct, severity: severity.Error, want: LVMHealthWarning},
		{name: "partial outranks headroom", attr: "-wi-a---p-", field: DataKeyLVMFreePct, want: LVMHealthError},
		{name: "suspended outranks headroom", attr: "-wi-s-----", field: DataKeyLVMFreePct, want: LVMHealthError},
		{name: "missing volume", absent: true, field: DataKeyLVMFreePct, want: LVMHealthError},
		{name: "mixed capacity stays error", attr: "twi-a-tz--", field: DataKeyLVMFreePct, mixed: true, want: LVMHealthError},
		{name: "thin data stays error", attr: "twi-a-tz--", field: DataKeyLVMThinDataPct, want: LVMHealthError},
		{name: "thin metadata stays error", attr: "twi-a-tz--", field: DataKeyLVMThinMetadataPct, want: LVMHealthError},
		{name: "explicit warning", attr: "twi-a-tz--", field: DataKeyLVMThinDataPct, severity: severity.Warning, want: LVMHealthError, warning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":%q,"vg_free":"0","vg_size":"1000","data_percent":"90","metadata_percent":"90"}]}]}`, tc.attr)
			if tc.absent {
				data = `{"report":[{"lv":[]}]}`
			}
			predicate := levelPred{field: tc.field, op: ">", value: 80}
			if tc.field == DataKeyLVMFreePct {
				predicate.op, predicate.value = "<", 5
			}
			check := &lvmCheck{
				name: "lvm", timeout: time.Second, severity: tc.severity,
				runner: execxtest.Outputs(data), volumeGroup: "vg0", logicalVolume: "root", preds: []levelPred{predicate},
			}
			if tc.mixed {
				check.preds = append(check.preds, levelPred{field: DataKeyLVMThinDataPct, op: ">", value: 80})
			}
			result := check.Run(t.Context())
			if result.OK || result.Data[DataKeyHealth] != tc.want || result.Advisory() != tc.warning {
				t.Fatalf("result = %+v, want health=%s warning=%v and failed raw verdict", result, tc.want, tc.warning)
			}
		})
	}
}

func TestLVMWarningEscalatesAndRecovers(t *testing.T) {
	low := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","vg_free":"0","vg_size":"1000"}]}]}`
	partial := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a---p-","vg_free":"0","vg_size":"1000"}]}]}`
	healthy := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","vg_free":"100","vg_size":"1000"}]}]}`
	check := &lvmCheck{
		name: "lvm", timeout: time.Second, runner: execxtest.Outputs(low, partial, low, healthy),
		volumeGroup: "vg0", preds: []levelPred{{field: DataKeyLVMFreePct, op: "<", value: 5}},
	}
	if result := check.Run(t.Context()); !result.Advisory() {
		t.Fatalf("initial low headroom = %+v", result)
	}
	for _, tc := range []struct{ old, next string }{
		{LVMHealthWarning, LVMHealthError}, {LVMHealthError, LVMHealthWarning}, {LVMHealthWarning, LVMHealthOK},
	} {
		result := check.Run(t.Context())
		transition, ok := LVMTransitionFromResult(result)
		if !ok || transition.OldState != tc.old || transition.NewState != tc.next {
			t.Fatalf("transition = %+v, want %s -> %s", transition, tc.old, tc.next)
		}
	}
}

// TestLVMVolumeGroupWatchEvaluatesEveryVolume pins that a VG-scoped watch sees a
// fault on any member LV. `lvs -a` lists hidden volumes such as
// [lvol0_pmspare] first, and taking only the first row reported a VG with a
// partial LV as healthy.
func TestLVMVolumeGroupWatchEvaluatesEveryVolume(t *testing.T) {
	data := `{"report":[{"lv":[
		{"vg_name":"vg0","lv_name":"[lvol0_pmspare]","lv_attr":"ewi-------","vg_free":"100","vg_size":"1000"},
		{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","lv_health_status":"healthy","vg_free":"100","vg_size":"1000"},
		{"vg_name":"vg0","lv_name":"data","lv_attr":"rwi-a-r-p-","lv_health_status":"partial","vg_free":"100","vg_size":"1000"}
	]}]}`
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0"}
	result := check.Run(t.Context())
	if result.OK || result.Data[DataKeyHealth] != LVMHealthError {
		t.Fatalf("result = %+v, want error for the partial member LV", result)
	}
	if got := result.Data[DataKeyLVMReasons]; got != "data:partial" {
		t.Fatalf("reasons = %v, want the faulty LV named", got)
	}
	if want := "lvm vg0 health=error"; result.Message != want {
		t.Fatalf("message = %q, want %q", result.Message, want)
	}
}

// lvs fills data_percent for thin volumes and snapshots too, where it says how
// full that LV is. A group watch judges pools, so a full thin volume in a pool
// with room must not read as a full pool; a watch naming the LV still reads it.
func TestLVMThinPredicateJudgesOnlyPoolsInAGroupWatch(t *testing.T) {
	data := `{"report":[{"lv":[
		{"vg_name":"vg0","lv_name":"thin1","lv_attr":"Vwi-aotz--","vg_free":"100","vg_size":"1000","data_percent":"85.0"},
		{"vg_name":"vg0","lv_name":"snap1","lv_attr":"swi-a-s---","vg_free":"100","vg_size":"1000","data_percent":"90.0"},
		{"vg_name":"vg0","lv_name":"pool","lv_attr":"twi-aotz--","vg_free":"100","vg_size":"1000","data_percent":"40.0","metadata_percent":"10"}
	]}]}`
	preds := []levelPred{{field: DataKeyLVMThinDataPct, op: ">=", value: 80}}
	group := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0", preds: preds}
	result := group.Run(t.Context())
	if !result.OK || result.Data[DataKeyHealth] != LVMHealthOK {
		t.Fatalf("result = %+v, want a healthy pool to keep the group healthy", result)
	}
	if got := result.Data[DataKeyLVMThinDataPct]; got != 40.0 {
		t.Fatalf("thin data pct = %v, want the pool's 40", got)
	}

	named := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0", logicalVolume: "thin1", preds: preds}
	if result := named.Run(t.Context()); result.OK || result.Data[DataKeyLVMThinDataPct] != 85.0 {
		t.Fatalf("named thin volume = %+v, want its own 85 judged", result)
	}
}

// TestLVMThinPredicateEvaluatesEveryPool pins that thin-pool thresholds reach
// the pool row even when it is not the first LV of the VG.
func TestLVMThinPredicateEvaluatesEveryPool(t *testing.T) {
	data := `{"report":[{"lv":[
		{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","vg_free":"100","vg_size":"1000"},
		{"vg_name":"vg0","lv_name":"pool","lv_attr":"twi-a-tz--","vg_free":"100","vg_size":"1000","data_percent":"92.5","metadata_percent":"10"}
	]}]}`
	check := &lvmCheck{
		name: "lvm", timeout: time.Second, runner: execxtest.Outputs(data), volumeGroup: "vg0",
		preds: []levelPred{{field: DataKeyLVMThinDataPct, op: ">", value: 80}},
	}
	result := check.Run(t.Context())
	if result.OK || result.Data[DataKeyHealth] != LVMHealthError {
		t.Fatalf("result = %+v, want the pool threshold to fire", result)
	}
	if got := result.Data[DataKeyLVMThinDataPct]; got != 92.5 {
		t.Fatalf("thin data pct = %v, want the pool's 92.5", got)
	}
}

// Each configured limit counts on its own: a pool whose metadata alone is full
// stops accepting writes just the same.
func TestLVMJudgesEachLimitOnItsOwn(t *testing.T) {
	limits := []levelPred{
		{field: DataKeyLVMThinDataPct, op: ">=", value: 80},
		{field: DataKeyLVMThinMetadataPct, op: ">=", value: 80},
		{field: DataKeyLVMFreePct, op: "<", value: 5},
	}
	for _, tc := range []struct {
		name, free, data, metadata, want string
	}{
		{name: "within every limit", free: "100", data: "10", metadata: "10", want: LVMHealthOK},
		{name: "metadata alone", free: "100", data: "10", metadata: "97", want: LVMHealthError},
		{name: "data alone", free: "100", data: "97", metadata: "10", want: LVMHealthError},
		{name: "headroom alone", free: "0", data: "10", metadata: "10", want: LVMHealthWarning},
		{name: "headroom and metadata", free: "0", data: "10", metadata: "97", want: LVMHealthError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := fmt.Sprintf(`{"report":[{"lv":[
				{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","vg_free":%[1]q,"vg_size":"1000"},
				{"vg_name":"vg0","lv_name":"pool","lv_attr":"twi-a-tz--","vg_free":%[1]q,"vg_size":"1000","data_percent":%[2]q,"metadata_percent":%[3]q}
			]}]}`, tc.free, tc.data, tc.metadata)
			check := &lvmCheck{name: "lvm", timeout: time.Second, runner: execxtest.Outputs(report), volumeGroup: "vg0", preds: limits}
			if result := check.Run(t.Context()); result.Data[DataKeyHealth] != tc.want || result.OK != (tc.want == LVMHealthOK) {
				t.Fatalf("result = %+v, want health %s", result, tc.want)
			}
		})
	}
}

// lvs prints an empty JSON report and exits non-zero when it cannot read a
// volume group: that is not evidence the target is gone.
func TestLVMCommandFailureIsUnavailableNotAbsent(t *testing.T) {
	empty := `{"report":[{"lv":[]}]}`
	cases := []struct {
		name, stderr, want string
	}{
		{name: "stderr reason", stderr: "  WARNING: lock timeout\n  Cannot process volume group vg0\n", want: "lvm: WARNING: lock timeout"},
		{name: "no stderr", want: "lvm: lvs exited 5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := execxtest.Queued(execx.Result{Stdout: empty, Stderr: tc.stderr, ExitCode: 5})
			check := &lvmCheck{name: "lvm", timeout: time.Second, runner: runner, volumeGroup: "vg0"}
			result := check.Run(t.Context())
			if result.OK || !result.Unavailable || result.Message != tc.want {
				t.Fatalf("result = %+v, want unavailable %q", result, tc.want)
			}
		})
	}
	// Another VG failing must not blind a watch whose own rows were read.
	other := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":"-wi-a-----","lv_health_status":"","vg_free":"100","vg_size":"1000"}]}]}`
	runner := execxtest.Queued(execx.Result{Stdout: other, Stderr: "  Cannot process volume group vg1\n", ExitCode: 5})
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: runner, volumeGroup: "vg0"}
	if result := check.Run(t.Context()); !result.OK {
		t.Fatalf("rows of the watched VG must still be judged: %+v", result)
	}
}

// A watch of every volume group cannot call the host healthy while lvs failed to
// read one of them, but a fault in the rows it did read is still a fault.
func TestLVMWatchOfEveryGroupNeedsACompleteReport(t *testing.T) {
	for _, tc := range []struct {
		name, attr      string
		wantUnavailable bool
	}{
		{name: "healthy rows", attr: "-wi-a-----", wantUnavailable: true},
		{name: "partial volume", attr: "-wi-a---p-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"vg0","lv_name":"root","lv_attr":%q,"vg_free":"100","vg_size":"1000"}]}]}`, tc.attr)
			runner := execxtest.Queued(execx.Result{Stdout: report, Stderr: "  Cannot process volume group vg1\n", ExitCode: 5})
			check := &lvmCheck{name: "lvm", timeout: time.Second, runner: runner}
			if result := check.Run(t.Context()); result.OK || result.Unavailable != tc.wantUnavailable {
				t.Fatalf("result = %+v, want a failure with unavailable = %v", result, tc.wantUnavailable)
			}
		})
	}
}

// lvs formats percentages with the host locale; the check pins the C locale and
// never reads "85,50" as 85.
func TestLVMPinsTheCLocaleAndRejectsPartialNumbers(t *testing.T) {
	data := `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"pool","lv_attr":"twi-aotz--","lv_health_status":"","vg_free":"100","vg_size":"1000","data_percent":"85.50"}]}]}`
	runner := execxtest.Outputs(data)
	check := &lvmCheck{name: "lvm", timeout: time.Second, runner: runner, volumeGroup: "vg0", logicalVolume: "pool"}
	result := check.Run(t.Context())
	if got := result.Data[DataKeyLVMThinDataPct]; got != 85.5 {
		t.Fatalf("thin data pct = %v, want 85.5", got)
	}
	calls := runner.Calls()
	if len(calls) != 1 || !slices.Contains(calls[0].Env, "LC_ALL=C") {
		t.Fatalf("lvs calls = %+v, want LC_ALL=C in the environment", calls)
	}
	for _, raw := range []string{"85,50", "85.5x", "1e", " "} {
		if value, ok := parseLVMNumber(raw); ok {
			t.Errorf("parseLVMNumber(%q) = %v, want no reading", raw, value)
		}
	}
}
