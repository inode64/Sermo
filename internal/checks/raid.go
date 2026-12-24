package checks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sermo/internal/hostfs"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RaidMemberStatus is one md member's kernel-reported integrity state.
type RaidMemberStatus struct {
	Name      string
	State     string
	Errors    string
	BadBlocks string
}

// RaidArrayStatus is one Linux software-RAID array observation.
type RaidArrayStatus struct {
	Name          string
	SizeBytes     uint64
	Degraded      bool
	Inactive      bool
	Recovering    bool
	Operation     string
	SyncAction    string
	ProgressPct   float64
	HasProgress   bool
	MismatchCount string
	Members       []RaidMemberStatus
}

// RaidStatus summarizes the Linux software-RAID (md) state.
type RaidStatus struct {
	Arrays        int
	Degraded      int
	Recovering    int
	DegradedNames []string
	Details       []RaidArrayStatus
}

// RaidTransition is one observed RAID lifecycle or sysfs change. It is exposed
// through Result.Data for the host-watch notification dispatcher.
type RaidTransition struct {
	Event       string
	Array       string
	Member      string
	Field       string
	Old         string
	New         string
	Operation   string
	Progress    float64
	HasProgress bool
}

// RAID notification event names. They are configuration values under
// then.notify_on for raid watches.
const (
	RaidNotifyOnDegraded    = "on_degraded"
	RaidNotifyOnRecovering  = "on_recovering"
	RaidNotifyOnGood        = "on_good"
	RaidNotifyOnArrayChange = "on_array_change"
)

// RaidNotifyEvents is the allowed `then.notify_on` vocabulary for raid watches.
var RaidNotifyEvents = []string{RaidNotifyOnDegraded, RaidNotifyOnRecovering, RaidNotifyOnGood, RaidNotifyOnArrayChange}

// RaidSamplerFunc reads the current md RAID status. Injected for tests; the
// default parses /proc/mdstat and the related read-only sysfs attributes.
type RaidSamplerFunc func() (RaidStatus, error)

// raidCheck reports the health of Linux md software-RAID arrays. With no predicate
// it is a condition check that alerts when any array is degraded; predicates on
// `degraded`/`recovering`/`arrays` override that. An optional `array` selector
// evaluates one named md device. (A host with no md arrays never alerts.)
type raidCheck struct {
	base
	sampler      RaidSamplerFunc
	preds        []levelPred
	array        string
	sysfsChanges bool
	previous     map[string]RaidArrayStatus
}

func (c *raidCheck) Run(_ context.Context) Result {
	start := time.Now()
	sampler := samplerOr(c.sampler, defaultRaidSampler)
	st, err := sampler()
	if err != nil {
		return c.unavailableResult("raid: "+err.Error(), start)
	}

	detail, present := raidArray(st, c.array)
	values := map[string]float64{
		fieldDegraded:   float64(st.Degraded),
		fieldRecovering: float64(st.Recovering),
		fieldArrays:     float64(st.Arrays),
	}
	if c.array != "" && present {
		values[fieldDegraded] = boolFloat(detail.Degraded)
		values[fieldRecovering] = boolFloat(detail.Recovering)
		values[fieldArrays] = 1
	}
	ok := st.Degraded > 0 // default alert condition
	if c.array != "" {
		ok = !present || detail.Degraded
	}
	if len(c.preds) > 0 {
		ok = !present || levelPredsHold(c.preds, values)
	}

	msg := raidMessage(st, c.array, detail, present)
	r := c.grade(c.result(ok, msg, start), values)
	r.Data = raidResultData(st, c.array, detail, present)
	if c.previous == nil {
		c.previous = map[string]RaidArrayStatus{}
	} else {
		transitions := raidTransitions(c.previous, st.Details, c.array, c.sysfsChanges)
		if len(transitions) > 0 {
			r.Data[DataKeyRaidTransitions] = transitions
		}
	}
	c.previous = raidDetailsByName(st.Details)
	return r
}

func boolFloat(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

func raidArray(st RaidStatus, name string) (RaidArrayStatus, bool) {
	if name == "" {
		return RaidArrayStatus{}, true
	}
	for _, detail := range st.Details {
		if detail.Name == name {
			return detail, true
		}
	}
	return RaidArrayStatus{}, false
}

func raidMessage(st RaidStatus, array string, detail RaidArrayStatus, present bool) string {
	if array != "" {
		if !present {
			return "raid " + array + ": array not found"
		}
		msg := fmt.Sprintf("raid %s: %s", array, raidArrayState(detail))
		if detail.Operation != "" {
			msg += " (" + detail.Operation
			if detail.HasProgress {
				msg += fmt.Sprintf(" %.1f%%", detail.ProgressPct)
			}
			msg += ")"
		}
		return msg
	}
	msg := fmt.Sprintf("raid: %d arrays, %d degraded, %d recovering", st.Arrays, st.Degraded, st.Recovering)
	if len(st.DegradedNames) > 0 {
		msg += " (" + strings.Join(st.DegradedNames, ", ") + ")"
	}
	return msg
}

func raidArrayState(detail RaidArrayStatus) string {
	if detail.Inactive {
		return mdArrayStateInactive
	}
	if detail.Degraded {
		return "degraded"
	}
	return "good"
}

func raidResultData(st RaidStatus, array string, detail RaidArrayStatus, present bool) map[string]any {
	data := map[string]any{
		DataKeyArrays: st.Arrays, DataKeyDegraded: st.Degraded, DataKeyRecovering: st.Recovering,
		DataKeyRaidMembers: st.Details,
	}
	if array == "" {
		data[DataKeyTotalBytes] = raidTotalBytes(st.Details)
		state, progress, hasProgress := raidDeviceState(st.Details)
		if state != "" {
			data[DataKeyDeviceState] = state
		}
		if hasProgress {
			data[DataKeyProgressPct] = progress
		}
	}
	if len(st.DegradedNames) > 0 {
		data[DataKeyDegradedArrays] = strings.Join(st.DegradedNames, ",")
	}
	if array == "" {
		return data
	}
	data[DataKeyArray] = array
	data[DataKeyPresent] = present
	if !present {
		return data
	}
	data[DataKeyDegraded] = boolFloat(detail.Degraded)
	data[DataKeyRecovering] = boolFloat(detail.Recovering)
	data[DataKeyRaidOperation] = detail.Operation
	// Numeric when the kernel reports a number, so the mismatch series can be
	// graphed; the raw string survives only when it is not a count at all.
	if n, err := strconv.ParseUint(detail.MismatchCount, 10, 64); err == nil {
		data[DataKeyRaidMismatchCount] = n
	} else {
		data[DataKeyRaidMismatchCount] = detail.MismatchCount
	}
	data[DataKeyTotalBytes] = detail.SizeBytes
	if detail.HasProgress {
		data[DataKeyRaidProgressPct] = detail.ProgressPct
		data[DataKeyProgressPct] = detail.ProgressPct
	}
	if state := raidArrayDeviceState(detail); state != "" {
		data[DataKeyDeviceState] = state
	}
	return data
}

// raidDeviceState returns the most urgent active operation. Array names are
// sorted by the sampler, making the selected same-priority operation stable.
func raidDeviceState(details []RaidArrayStatus) (string, float64, bool) {
	for _, detail := range details {
		if state := raidArrayDeviceState(detail); state != "" {
			return state, detail.ProgressPct, detail.HasProgress
		}
	}
	return "", 0, false
}

func raidArrayDeviceState(detail RaidArrayStatus) string {
	switch detail.Operation {
	case raidSyncActionCheck:
		return DeviceStateTesting
	case raidSyncActionRecovery:
		return DeviceStateRecovering
	case raidSyncActionResync, raidSyncActionReshape:
		return DeviceStateRebuilding
	default:
		return ""
	}
}

func raidTotalBytes(details []RaidArrayStatus) uint64 {
	var total uint64
	for _, detail := range details {
		if detail.SizeBytes > ^uint64(0)-total {
			return ^uint64(0)
		}
		total += detail.SizeBytes
	}
	return total
}

// RaidTransitions returns the typed transition list from a RAID check result.
func RaidTransitions(result Result) []RaidTransition {
	transitions, _ := result.Data[DataKeyRaidTransitions].([]RaidTransition)
	return transitions
}

// defaultRaidSampler reads mdstat, then enriches each discovered array with
// read-only sysfs member state. Missing sysfs data is normal on partial kernels.
func defaultRaidSampler() (RaidStatus, error) {
	b, err := hostfs.ReadFile(procMDStatPath)
	if err != nil {
		if os.IsNotExist(err) {
			return RaidStatus{}, nil
		}
		return RaidStatus{}, fmt.Errorf("read %s: %w", procMDStatPath, err)
	}
	st := parseMdstat(string(b))
	enrichRaidSysfs(&st, raidSysBlockPath)
	return st, nil
}

// mdArrayNamePattern admits the names mdadm gives an array ("md0", "md_d0",
// "md_web-data"). The name builds a sysfs path, so it holds no "/".
const mdArrayNamePattern = `md[[:alnum:]_][[:alnum:]_.-]*`

var (
	mdHeadRe      = regexp.MustCompile(`^(` + mdArrayNamePattern + `)\s*:`)
	mdRatioRe     = regexp.MustCompile(`\[(\d+)/(\d+)\]`)
	mdStatusRe    = regexp.MustCompile(`\[([U_]+)\]`)
	mdProgressRe  = regexp.MustCompile(`\b(recovery|resync|reshape|check)\s*=\s*([0-9]+(?:\.[0-9]+)?)%`)
	mdArrayNameRe = regexp.MustCompile(`^` + mdArrayNamePattern + `$`)
	// mdContainerRe matches the metadata of an external container. A volume
	// inside one names its container instead ("super external:/md127/0").
	mdContainerRe = regexp.MustCompile(`\bsuper external:[^/\s]+`)
)

const (
	mdArrayNameGroup     = 1
	mdRatioTotalGroup    = 1
	mdRatioActiveGroup   = 2
	mdStatusMapGroup     = 1
	mdOperationGroup     = 1
	mdProgressValueGroup = 2
	mdMemberPrefix       = "dev-"
	mdArrayStateInactive = "inactive"
	mdArrayStateBroken   = "broken"
	raidSysBlockPath     = "/sys/block"
	raidSectorBytes      = uint64(512)
	raidSyncActionFile   = "sync_action"
	raidSyncActionIdle   = "idle"
	raidSyncActionFrozen = "frozen"
	raidSyncActionResync = "resync"
	// The remaining md sync_action values; lvs raid_sync_action mirrors them,
	// so the lvm device-state mapping shares this vocabulary.
	raidSyncActionCheck    = "check"
	raidSyncActionRecovery = "recovery"
	raidSyncActionRecover  = "recover"
	raidSyncActionRepair   = "repair"
	raidSyncActionReshape  = "reshape"
)

// parseMdstat parses /proc/mdstat. An array is degraded when its active count
// is short, its [U_…] map has a down member, or it is inactive (assembled but
// not started, so its data is unavailable) or broken (a raid0 or linear array
// that lost a member). recovery/resync/reshape/check are reported as active
// operations; only the first three are reconstruction.
func parseMdstat(s string) RaidStatus {
	var st RaidStatus
	var cur RaidArrayStatus
	flush := func() {
		if cur.Name == "" {
			return
		}
		st.Arrays++
		if cur.Degraded {
			st.Degraded++
			st.DegradedNames = append(st.DegradedNames, cur.Name)
		}
		if cur.Recovering {
			st.Recovering++
		}
		st.Details = append(st.Details, cur)
		cur = RaidArrayStatus{}
	}
	for line := range strings.SplitSeq(s, checkLineSeparator) {
		trimmed := strings.TrimSpace(line)
		if h := mdHeadRe.FindStringSubmatch(trimmed); h != nil {
			flush()
			cur.Name = h[mdArrayNameGroup]
			// An inactive or broken array carries no [n/m] ratio or [U_] map, so
			// only the header state token can tell it apart from a healthy one.
			if state := strings.Fields(trimmed[len(h[0]):]); len(state) > 0 {
				cur.Inactive = state[0] == mdArrayStateInactive
				cur.Degraded = cur.Inactive || state[0] == mdArrayStateBroken
			}
			continue
		}
		if cur.Name == "" {
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "unused devices") {
			flush()
			continue
		}
		cur.readMdstatLine(line)
	}
	flush()
	return st
}

// readMdstatLine applies one of an array's lines after its header.
func (a *RaidArrayStatus) readMdstatLine(line string) {
	// An IMSM or DDF container stays inactive for life: it only groups the
	// member disks, and the volumes inside it report their own health.
	if a.Inactive && mdContainerRe.MatchString(line) {
		a.Degraded = false
	}
	if m := mdRatioRe.FindStringSubmatch(line); m != nil {
		total, _ := strconv.Atoi(m[mdRatioTotalGroup])
		active, _ := strconv.Atoi(m[mdRatioActiveGroup])
		if active < total {
			a.Degraded = true
		}
	}
	if m := mdStatusRe.FindStringSubmatch(line); len(m) > mdStatusMapGroup && strings.Contains(m[mdStatusMapGroup], "_") {
		a.Degraded = true
	}
	if m := mdProgressRe.FindStringSubmatch(line); m != nil {
		a.Operation = m[mdOperationGroup]
		a.Recovering = isRaidRebuild(a.Operation)
		a.ProgressPct, _ = strconv.ParseFloat(m[mdProgressValueGroup], 64)
		a.HasProgress = true
	}
}

func enrichRaidSysfs(st *RaidStatus, root string) {
	for i := range st.Details {
		detail := &st.Details[i]
		detail.SizeBytes = raidArraySizeBytes(filepath.Join(root, detail.Name, "size"))
		mdPath := filepath.Join(root, detail.Name, "md")
		detail.SyncAction = readTrim(filepath.Join(mdPath, raidSyncActionFile))
		detail.MismatchCount = readTrim(filepath.Join(mdPath, "mismatch_cnt"))
		entries, err := hostfs.ReadDir(mdPath)
		if err != nil {
			continue
		}
		for i := range entries {
			if !entries[i].IsDir() || !strings.HasPrefix(entries[i].Name(), mdMemberPrefix) {
				continue
			}
			memberPath := filepath.Join(mdPath, entries[i].Name())
			detail.Members = append(detail.Members, RaidMemberStatus{
				Name: strings.TrimPrefix(entries[i].Name(), mdMemberPrefix), State: readTrim(filepath.Join(memberPath, "state")),
				Errors: readTrim(filepath.Join(memberPath, "errors")), BadBlocks: readTrim(filepath.Join(memberPath, "bad_blocks")),
			})
		}
		slices.SortFunc(detail.Members, func(a, b RaidMemberStatus) int { return strings.Compare(a.Name, b.Name) })
	}
}

// raidArraySizeBytes reads the md device's sector count from sysfs. Linux
// reports this block-device value in 512-byte sectors, independently of the
// hardware's physical sector size.
func raidArraySizeBytes(path string) uint64 {
	sectors, err := readProcUint(path)
	if err != nil || sectors > ^uint64(0)/raidSectorBytes {
		return 0
	}
	return sectors * raidSectorBytes
}

// SetRaidRebuildState pauses or resumes a Linux md reconstruction through its
// sync_action sysfs attribute. It accepts only a discovered md array name and
// checks the live state before writing, so callers cannot turn an arbitrary
// sysfs path into a write target.
//
// Pause writes "frozen": "idle" only interrupts the running pass, and md
// relaunches the still-needed recovery or resync right away. Resume writes
// "idle", which clears the freeze and lets md restart whichever pass the array
// still needs, so it succeeds once the array is no longer frozen.
func SetRaidRebuildState(ctx context.Context, array string, resume bool) (RaidArrayStatus, error) {
	return setRaidRebuildState(ctx, array, resume, raidSysBlockPath, defaultRaidSampler)
}

func setRaidRebuildState(ctx context.Context, array string, resume bool, root string, sample RaidSamplerFunc) (RaidArrayStatus, error) {
	if !validRaidArrayName(array) {
		return RaidArrayStatus{}, fmt.Errorf("invalid RAID array %q", array)
	}
	if err := ctx.Err(); err != nil {
		return RaidArrayStatus{}, fmt.Errorf("set RAID rebuild: %w", err)
	}
	status, err := sample()
	if err != nil {
		return RaidArrayStatus{}, fmt.Errorf("sample RAID %s: %w", array, err)
	}
	detail, present := raidArray(status, array)
	if !present {
		return RaidArrayStatus{}, fmt.Errorf("RAID array %q was not found", array)
	}
	if resume {
		if detail.SyncAction != raidSyncActionFrozen {
			return RaidArrayStatus{}, fmt.Errorf("RAID array %q is not paused (sync_action=%q)", array, detail.SyncAction)
		}
	} else if !isRaidRebuild(detail.Operation) {
		return RaidArrayStatus{}, fmt.Errorf("RAID array %q is not reconstructing", array)
	}

	action := raidSyncActionFrozen
	if resume {
		action = raidSyncActionIdle
	}
	path := filepath.Join(root, array, "md", raidSyncActionFile)
	if err := os.WriteFile(path, []byte(action+"\n"), 0); err != nil {
		return RaidArrayStatus{}, fmt.Errorf("set RAID %s sync_action=%s: %w", array, action, err)
	}
	if err := ctx.Err(); err != nil {
		return RaidArrayStatus{}, fmt.Errorf("set RAID rebuild: %w", err)
	}
	verified, err := sample()
	if err != nil {
		return RaidArrayStatus{}, fmt.Errorf("verify RAID %s: %w", array, err)
	}
	detail, present = raidArray(verified, array)
	if !present {
		return RaidArrayStatus{}, fmt.Errorf("RAID array %q disappeared after setting sync_action", array)
	}
	if !resume && detail.SyncAction != raidSyncActionFrozen {
		return RaidArrayStatus{}, fmt.Errorf("RAID array %q did not pause (sync_action=%q)", array, detail.SyncAction)
	}
	if resume && detail.SyncAction == raidSyncActionFrozen {
		return RaidArrayStatus{}, fmt.Errorf("RAID array %q did not resume (sync_action=%q)", array, detail.SyncAction)
	}
	return detail, nil
}

func validRaidArrayName(array string) bool {
	return mdArrayNameRe.MatchString(array)
}

func raidDetailsByName(details []RaidArrayStatus) map[string]RaidArrayStatus {
	out := make(map[string]RaidArrayStatus, len(details))
	for _, detail := range details {
		out[detail.Name] = detail
	}
	return out
}

func raidTransitions(previous map[string]RaidArrayStatus, current []RaidArrayStatus, array string, sysfsChanges bool) []RaidTransition {
	currentByName := raidDetailsByName(current)
	names := make([]string, 0, len(currentByName))
	for name := range currentByName {
		if array == "" || array == name {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var out []RaidTransition
	for _, name := range names {
		cur := currentByName[name]
		prev, seen := previous[name]
		if !seen {
			continue
		}
		for _, event := range raidStateTransitions(prev, cur) {
			out = append(out, RaidTransition{Event: event, Array: name, Operation: cur.Operation, Progress: cur.ProgressPct, HasProgress: cur.HasProgress})
		}
		if sysfsChanges {
			out = append(out, raidSysfsTransitions(prev, cur)...)
		}
	}
	return out
}

func raidStateTransitions(previous, current RaidArrayStatus) []string {
	var out []string
	if !previous.Degraded && current.Degraded {
		out = append(out, RaidNotifyOnDegraded)
	}
	if !isRaidRebuild(previous.Operation) && isRaidRebuild(current.Operation) {
		out = append(out, RaidNotifyOnRecovering)
	}
	// A paused pass leaves mdstat, so only sync_action tells it from a finished one.
	if (previous.Degraded || isRaidRebuild(previous.Operation)) && !current.Degraded && !isRaidRebuild(current.Operation) && current.SyncAction != raidSyncActionFrozen {
		out = append(out, RaidNotifyOnGood)
	}
	return out
}

func isRaidRebuild(operation string) bool {
	switch operation {
	case raidSyncActionRecovery, raidSyncActionResync, raidSyncActionReshape:
		return true
	default:
		return false
	}
}

func raidSysfsTransitions(previous, current RaidArrayStatus) []RaidTransition {
	var out []RaidTransition
	if previous.MismatchCount != current.MismatchCount {
		out = append(out, RaidTransition{Event: RaidNotifyOnArrayChange, Array: current.Name, Field: DataKeyRaidMismatchCount, Old: previous.MismatchCount, New: current.MismatchCount})
	}
	prevMembers := raidMembersByName(previous.Members)
	for _, member := range current.Members {
		prev, seen := prevMembers[member.Name]
		if !seen {
			out = append(out, RaidTransition{Event: RaidNotifyOnArrayChange, Array: current.Name, Member: member.Name, Field: "member", Old: "absent", New: "present"})
			continue
		}
		out = append(out, raidMemberTransitions(current.Name, prev, member)...)
		delete(prevMembers, member.Name)
	}
	for name := range prevMembers {
		out = append(out, RaidTransition{Event: RaidNotifyOnArrayChange, Array: current.Name, Member: name, Field: "member", Old: "present", New: "absent"})
	}
	return out
}

func raidMembersByName(members []RaidMemberStatus) map[string]RaidMemberStatus {
	out := make(map[string]RaidMemberStatus, len(members))
	for _, member := range members {
		out[member.Name] = member
	}
	return out
}

func raidMemberTransitions(array string, previous, current RaidMemberStatus) []RaidTransition {
	fields := []struct{ name, old, new string }{
		{"state", previous.State, current.State}, {"errors", previous.Errors, current.Errors}, {"bad_blocks", previous.BadBlocks, current.BadBlocks},
	}
	var out []RaidTransition
	for _, field := range fields {
		if field.old != field.new {
			out = append(out, RaidTransition{Event: RaidNotifyOnArrayChange, Array: array, Member: current.Name, Field: field.name, Old: field.old, New: field.new})
		}
	}
	return out
}
