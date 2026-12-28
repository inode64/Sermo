package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/execx"
	"sermo/internal/output"
	"sermo/internal/severity"
)

const (
	lvsCommand   = "lvs"
	lvsLocaleEnv = "LC_ALL=C"
	// LVMHealthOK is the normalised healthy state exposed by the LVM check.
	LVMHealthOK = "ok"
	// LVMHealthWarning reports low VG allocation headroom without an LV fault.
	LVMHealthWarning = "warning"
	// LVMHealthError is the normalised failing state exposed by the LVM check.
	LVMHealthError = "error"
	// LVMNotifyOnChange is the state-transition selector for LVM watches.
	LVMNotifyOnChange    = "on_change"
	lvmLVAttrTypeIndex   = 0
	lvmLVAttrStateIndex  = 4
	lvmLVAttrHealthIndex = 8
	lvmLVAttrThinPool    = 't'
	// lvmHealthWriteMostly is how lvs shows a RAID1 leg the operator set to
	// serve reads last. It is a setting, not a fault.
	lvmHealthWriteMostly = "writemostly"
)

// LVMTransition carries the effective health-state change for a LVM watch.
type LVMTransition struct{ OldState, NewState, PreviousReasons, Reasons string }

type lvmCheck struct {
	base
	runner                          execx.Runner
	volumeGroup, logicalVolume      string
	preds                           []levelPred
	primed                          bool
	previousHealth, previousReasons string
}

type lvmReport struct {
	Report []struct {
		LV []lvmRow `json:"lv"`
	} `json:"report"`
}
type lvmRow struct {
	VGName          string `json:"vg_name"`
	LVName          string `json:"lv_name"`
	LVAttr          string `json:"lv_attr"`
	LVHealth        string `json:"lv_health_status"`
	VGFree          string `json:"vg_free"`
	VGSize          string `json:"vg_size"`
	DataPercent     string `json:"data_percent"`
	MetadataPercent string `json:"metadata_percent"`
	RaidSyncAction  string `json:"raid_sync_action"`
	SyncPercent     string `json:"sync_percent"`
	CopyPercent     string `json:"copy_percent"`
}

func (c *lvmCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start
	// lvs prints percentages with the host's decimal separator, and a service
	// inherits the host LANG. A runner that cannot pin the locale fails closed.
	env := append(os.Environ(), lvsLocaleEnv)
	res, runErr := execx.RunEnv(ctx, c.runner, env, c.timeout, lvsCommand, "--reportformat", "json", "--units", "b", "--nosuffix", "-a", "-o", "vg_name,lv_name,lv_attr,lv_health_status,vg_free,vg_size,data_percent,metadata_percent,raid_sync_action,sync_percent,copy_percent")
	if res.ExitCode == execx.ExitCodeRunFailure || (runErr != nil && res.ExitCode == execx.ExitCodeSuccess) {
		msg := execx.OperatorFailureOr(runErr, res, c.timeout, execx.CommandDidNotStart)
		return c.unavailableResult("lvm: "+msg, start)
	}
	var report lvmReport
	if err := json.Unmarshal([]byte(res.Stdout), &report); err != nil {
		if line := output.FirstNonEmptyLine(res.Stderr); line != "" {
			return c.unavailableResult("lvm: "+line, start)
		}
		return c.unavailableResult("lvm: parse lvs JSON: "+err.Error(), start)
	}
	rows := c.selectRows(report)
	if len(rows) == 0 && res.ExitCode != execx.ExitCodeSuccess {
		// lvs still prints a report when it cannot read a volume group; a
		// target missing from it is unknown, not absent. Rows that were read
		// are judged even if another group failed.
		return c.incompleteReport(res, start)
	}
	if len(rows) == 0 {
		return c.finish(start, lvmRow{}, lvmRow{}, LVMHealthError, "absent", map[string]float64{}, "lvm target absent")
	}
	scan := c.scanRows(rows)
	health := LVMHealthOK
	if len(scan.reasons) > 0 {
		health = LVMHealthError
	}
	reasons := scan.reasons
	if scan.limits != LVMHealthOK {
		if health == LVMHealthOK {
			health = scan.limits
		}
		reasons = append(reasons, "capacity_threshold")
	}
	if health == LVMHealthOK && c.volumeGroup == "" && res.ExitCode != execx.ExitCodeSuccess {
		// Every group is in scope, so the one lvs could not read may hold the fault.
		return c.incompleteReport(res, start)
	}
	vg, lv := c.resultTarget(scan.target)
	message := fmt.Sprintf("lvm %s health=%s", lvmTargetLabel(vg, lv), health)
	return c.finish(start, scan.target, scan.state, health, strings.Join(reasons, ","), scan.values, message)
}

// incompleteReport is the observation of a run in which lvs failed to read part
// of what the watch covers.
func (c *lvmCheck) incompleteReport(res execx.Result, start time.Time) Result {
	if line := output.FirstNonEmptyLine(res.Stderr); line != "" {
		return c.unavailableResult("lvm: "+line, start)
	}
	return c.unavailableResult(fmt.Sprintf("lvm: %s exited %d", lvsCommand, res.ExitCode), start)
}

// selectRows returns every `lvs -a` row in the watch's scope. A volume-group
// watch covers all its LVs: `lvs -a` lists hidden volumes such as
// [lvol0_pmspare] first, so judging the first row alone reported a VG with a
// partial member as healthy.
func (c *lvmCheck) selectRows(report lvmReport) []lvmRow {
	var rows []lvmRow
	for i := range report.Report {
		for _, row := range report.Report[i].LV {
			if c.volumeGroup != "" && row.VGName != c.volumeGroup {
				continue
			}
			if c.logicalVolume != "" && row.LVName != c.logicalVolume {
				continue
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// lvmScan is the verdict over every row in scope: the faults of each LV, the
// worst health the configured limits give, the readings to publish, the row that
// names the result (the first faulty or breaching one) and the first row with
// device activity.
type lvmScan struct {
	reasons       []string
	limits        string
	values        map[string]float64
	target, state lvmRow
}

func (c *lvmCheck) scanRows(rows []lvmRow) lvmScan {
	scan := lvmScan{limits: LVMHealthOK, values: c.scopedValues(rows[0]), target: rows[0]}
	named := len(rows) > 1
	targeted := false
	for _, row := range rows {
		values := c.scopedValues(row)
		faults := lvmReasons(row)
		scan.reasons = append(scan.reasons, lvmNamedReasons(row, faults, named)...)
		limits := c.limitsHealth(values)
		breach := limits != LVMHealthOK
		if breach && scan.limits == LVMHealthOK {
			// Publish the VG readings of the group that breached; the thin-pool
			// readings below keep the fullest pool of the scope.
			copyLVMReadings(scan.values, values, lvmVGReadingKeys)
		}
		if breach && scan.limits != LVMHealthError {
			scan.limits = limits
		}
		if (breach || len(faults) > 0) && !targeted {
			scan.target, targeted = row, true
		}
		if state, _, _ := lvmDeviceState(row); state != "" && scan.state.LVName == "" {
			scan.state = row
		}
		keepFullestThinPool(scan.values, values)
	}
	if scan.state.LVName == "" {
		scan.state = scan.target
	}
	return scan
}

// limitsHealth grades one row against the configured limits. Each counts on its
// own, as in SMART: a pool's metadata can fill up while its data does not. Free
// extents are allocation headroom, not filesystem free space, and a fully
// allocated VG can have healthy LVs, so breaching that limit alone only warns.
func (c *lvmCheck) limitsHealth(values map[string]float64) string {
	health := LVMHealthOK
	for i := range c.preds {
		if !levelPredsHold(c.preds[i:i+1], values) {
			continue
		}
		if c.preds[i].field != DataKeyLVMFreePct {
			return LVMHealthError
		}
		health = LVMHealthWarning
	}
	return health
}

var lvmVGReadingKeys = []string{DataKeyLVMFreeBytes, DataKeyLVMSizeBytes, DataKeyLVMUsedBytes, DataKeyLVMFreePct}

// lvmNamedReasons prefixes each fault with its LV when the watch spans several.
func lvmNamedReasons(row lvmRow, faults []string, named bool) []string {
	if !named {
		return faults
	}
	out := make([]string, 0, len(faults))
	for _, reason := range faults {
		out = append(out, row.LVName+":"+reason)
	}
	return out
}

func copyLVMReadings(dst, src map[string]float64, keys []string) {
	for _, key := range keys {
		if value, ok := src[key]; ok {
			dst[key] = value
		}
	}
}

// keepFullestThinPool publishes the highest thin-pool usage of the scope: the
// readings exist only on pool rows.
func keepFullestThinPool(dst, src map[string]float64) {
	for _, key := range []string{DataKeyLVMThinDataPct, DataKeyLVMThinMetadataPct} {
		value, ok := src[key]
		if prior, seen := dst[key]; ok && (!seen || value > prior) {
			dst[key] = value
		}
	}
}

func (c *lvmCheck) finish(start time.Time, row, stateRow lvmRow, health, reasons string, values map[string]float64, message string) Result {
	r := c.result(health == LVMHealthOK, message, start)
	if c.severity == "" && health == LVMHealthWarning {
		r.Severity = severity.Warning
	}
	vg, lv := c.resultTarget(row)
	r.Data = map[string]any{DataKeyHealth: health, DataKeyLVMReasons: reasons, DataKeyVolumeGroup: vg, DataKeyLogicalVolume: lv}
	if state, progress, hasProgress := lvmDeviceState(stateRow); state != "" {
		r.Data[DataKeyDeviceState] = state
		if hasProgress {
			r.Data[DataKeyProgressPct] = progress
		}
	}
	for key, value := range values {
		r.Data[key] = value
	}
	if c.primed && health != c.previousHealth {
		r.Data[DataKeyLVMTransition] = LVMTransition{OldState: c.previousHealth, NewState: health, PreviousReasons: c.previousReasons, Reasons: reasons}
	}
	c.primed, c.previousHealth, c.previousReasons = true, health, reasons
	return r
}

// lvmTargetLabel names what the watch actually covers: "vg/lv" for a volume
// scoped watch, plain "vg" for a volume-group scoped one. A group watch must not
// borrow the first matched row's LV name, which belongs to a different watch.
func lvmTargetLabel(vg, lv string) string {
	if lv == "" {
		return vg
	}
	return vg + "/" + lv
}

func (c *lvmCheck) resultTarget(row lvmRow) (string, string) {
	vg := c.volumeGroup
	if vg == "" {
		vg = row.VGName
	}
	lv := c.logicalVolume
	if row.LVName != "" && (c.logicalVolume != "" || c.volumeGroup == "") {
		lv = row.LVName
	}
	return vg, lv
}

// scopedValues is what this watch may judge of a row. lvs also fills
// data_percent for thin volumes, snapshots and cache volumes, where it says how
// full that LV is rather than its pool; only a watch naming the LV reads those.
func (c *lvmCheck) scopedValues(row lvmRow) map[string]float64 {
	values := lvmValues(row)
	if c.logicalVolume == "" && lvmAttributeAt(row.LVAttr, lvmLVAttrTypeIndex) != lvmLVAttrThinPool {
		delete(values, DataKeyLVMThinDataPct)
		delete(values, DataKeyLVMThinMetadataPct)
	}
	return values
}

func lvmValues(row lvmRow) map[string]float64 {
	values := map[string]float64{}
	if free, ok := parseLVMNumber(row.VGFree); ok {
		values[DataKeyLVMFreeBytes] = free
		if size, ok := parseLVMNumber(row.VGSize); ok && size > 0 {
			values[DataKeyLVMSizeBytes] = size
			if used := size - free; used >= 0 {
				values[DataKeyLVMUsedBytes] = used
			}
			values[DataKeyLVMFreePct] = free / size * percentScale
		}
	}
	if value, ok := parseLVMNumber(row.DataPercent); ok {
		values[DataKeyLVMThinDataPct] = value
	}
	if value, ok := parseLVMNumber(row.MetadataPercent); ok {
		values[DataKeyLVMThinMetadataPct] = value
	}
	return values
}

func parseLVMNumber(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" || value == "-" {
		return 0, false
	}
	number, err := strconv.ParseFloat(value, numericBits64)
	if err != nil {
		return 0, false
	}
	return number, true
}

// lvmReasons names the faults of one LV. lv_health_status leaves out a suspended
// LV, a snapshot that overflowed or failed to merge and a thin volume of a failed
// pool: only the attributes tell those.
func lvmReasons(row lvmRow) []string {
	var reasons []string
	switch lvmAttributeAt(row.LVAttr, lvmLVAttrHealthIndex) {
	case 'p':
		reasons = append(reasons, "partial")
	case 'F':
		reasons = append(reasons, "failed")
	}
	switch lvmAttributeAt(row.LVAttr, lvmLVAttrStateIndex) {
	case 's', 'C':
		reasons = append(reasons, "suspended")
	case 'I':
		reasons = append(reasons, "invalid snapshot")
	case 'S':
		reasons = append(reasons, "invalid snapshot", "suspended")
	case 'm':
		reasons = append(reasons, "snapshot merge failed")
	case 'M':
		reasons = append(reasons, "snapshot merge failed", "suspended")
	}
	switch status := strings.TrimSpace(row.LVHealth); {
	case status == "", status == "healthy", status == lvmHealthWriteMostly, slices.Contains(reasons, status):
	default:
		reasons = append(reasons, status)
	}
	return reasons
}

// lvmDeviceState maps documented lvs activity fields to one concise device
// state. It leaves ordinary healthy, idle volumes blank so their watch state
// remains the monitoring health state.
func lvmDeviceState(row lvmRow) (string, float64, bool) {
	switch strings.ToLower(strings.TrimSpace(row.RaidSyncAction)) {
	case raidSyncActionCheck:
		return lvmProgressState(DeviceStateTesting, row)
	case raidSyncActionRepair:
		return lvmProgressState(DeviceStateRepairing, row)
	case raidSyncActionRecover, raidSyncActionResync:
		return lvmProgressState(DeviceStateRecovering, row)
	case raidSyncActionReshape:
		return lvmProgressState(DeviceStateRebuilding, row)
	}

	switch lvmAttributeAt(row.LVAttr, lvmLVAttrTypeIndex) {
	case 'p':
		return lvmProgressState(DeviceStateMoving, row)
	case 'O', 'S':
		return lvmProgressState(DeviceStateMerging, row)
	}
	// The M and R types mean "created without initial sync" for the LV's whole
	// life; a running resync of such an LV shows in raid_sync_action above.
	if lvmAttributeAt(row.LVAttr, lvmLVAttrHealthIndex) == 's' {
		return lvmProgressState(DeviceStateRebuilding, row)
	}
	return "", 0, false
}

func lvmProgressState(state string, row lvmRow) (string, float64, bool) {
	for _, value := range []string{row.SyncPercent, row.CopyPercent} {
		if progress, ok := parseLVMNumber(value); ok {
			return state, progress, true
		}
	}
	return state, 0, false
}

func lvmAttributeAt(attr string, index int) byte {
	if index >= len(attr) {
		return 0
	}
	return attr[index]
}

// LVMTransitionFromResult returns the state change, when this sample crossed it.
func LVMTransitionFromResult(result Result) (LVMTransition, bool) {
	transition, ok := result.Data[DataKeyLVMTransition].(LVMTransition)
	return transition, ok
}
