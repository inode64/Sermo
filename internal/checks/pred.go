package checks

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/metrics"
)

var (
	errThresholdNotNumeric = errors.New("must be numeric")
	errThresholdNotFinite  = errors.New("must be a finite number")
)

// levelPred is one {op, value} threshold predicate on a named field of a level
// check (storage, swap usage, fds, conntrack, load, sensors, hdparm, smart, raid,
// edac). Every level check shares this type and the parse grammar below.
type levelPred struct {
	field string
	op    string // >= > <= < == !=
	value float64
}

// Shared metric field names reused across level checks in both their predicate
// lists and their result data maps.
const (
	// fieldUsedPct is the "% used" field (storage, swap, memory, fds, pids, conntrack).
	fieldUsedPct = "used_pct"
	// fieldFreePct is the "% free" field (storage, swap).
	fieldFreePct = "free_pct"
	// fieldFreeBytes is the "free bytes" field (storage, swap).
	fieldFreeBytes = "free_bytes"
	// fieldFree is the "free slots" field of the count checks (fds, pids, conntrack).
	fieldFree = "free"

	// The inotify dimensions. Both kernel limits are charged per user, and level
	// predicates are ANDed, so `used_pct` is the worse of the two utilisations:
	// one predicate cannot then be blind to one limit.
	fieldInstances        = "instances"
	fieldInstancesUsedPct = "instances_used_pct"
	fieldInstancesFree    = "instances_free"
	fieldWatches          = "watches"
	fieldWatchesUsedPct   = "watches_used_pct"
	fieldWatchesFree      = "watches_free"
	// fieldAvailablePct is the "% available" field of a memory check.
	fieldAvailablePct = "available_pct"
	// fieldAvailableBytes is the "available bytes" field of a memory check.
	fieldAvailableBytes = "available_bytes"
	// fieldLoad1, fieldLoad5 and fieldLoad15 are the load-average fields of a load check.
	fieldLoad1  = "load1"
	fieldLoad5  = "load5"
	fieldLoad15 = "load15"
	// diskio per-cycle rate fields.
	fieldUtilPct    = "util_pct"
	fieldReadBytes  = "read_bytes"
	fieldWriteBytes = "write_bytes"
	fieldAwaitMs    = "await_ms"
	// pressure (PSI) stall-percentage fields for the some/full lines.
	fieldSomeAvg10  = "some_avg10"
	fieldSomeAvg60  = "some_avg60"
	fieldSomeAvg300 = "some_avg300"
	fieldFullAvg10  = "full_avg10"
	fieldFullAvg60  = "full_avg60"
	fieldFullAvg300 = "full_avg300"
	// storage space/inode fields.
	fieldUsedBytes     = "used_bytes"
	fieldInodesUsedPct = "inodes_used_pct"
	fieldInodesFreePct = "inodes_free_pct"
	fieldInodesFree    = "inodes_free"
	// fieldTotalBytes is the total-size field shared by storage, memory and swap.
	fieldTotalBytes = "total_bytes"
	// raid array-health fields.
	fieldDegraded   = "degraded"
	fieldRecovering = "recovering"
	fieldArrays     = "arrays"
	// smart attribute fields. Pending sectors are the ones the drive could not
	// read and has not managed to reallocate yet — the count that rises before
	// reallocated does — and CRC errors count corrupted transfers on the link,
	// which blames the cable rather than the media. media_errors is the NVMe
	// counterpart of reallocated: NVMe drives publish no attribute table.
	fieldTemperature          = "temperature"
	fieldReallocated          = "reallocated"
	fieldPendingSectors       = "pending_sectors"
	fieldOfflineUncorrectable = "offline_uncorrectable"
	fieldCRCErrors            = "crc_errors"
	fieldMediaErrors          = "media_errors"
	fieldWear                 = "wear"
	fieldPowerOnHours         = "power_on_hours"
	fieldPowerCycles          = "power_cycles"
	// edac ECC error-count fields (correctable / uncorrectable).
	fieldCE = "ce"
	fieldUE = "ue"
	// hdparm timing fields (buffered disk read / cached read).
	fieldRead   = "read"
	fieldCached = "cached"
	// fieldOld and fieldNew are the before/after values a change-detection check
	// (net/icmp state/speed/address, command on_change) reports in its data map.
	fieldOld = "old"
	fieldNew = "new"
	// fieldMetric is the result data-map key naming the sub-metric a multi-metric
	// check (net/icmp/swap) reported.
	fieldMetric = "metric"
	// fieldValue is the result data-map key holding the breaching number a hook
	// sees as SERMO_VALUE. Every level/stateful check publishes it. (This is the
	// output key; the config-input threshold is entry[CheckKeyValue], left as-is.)
	fieldValue = "value"
	// fieldHost and fieldPort are the target-identity result data-map keys of the
	// endpoint checks (icmp, ports, cert, connection-protocol probes).
	fieldHost = "host"
	fieldPort = "port"
	// fieldTotal is the result data-map key holding a cumulative counter total
	// (oom kills, net errors) or a target-set size (ports).
	fieldTotal = "total"
)

// LevelFieldUsedPct is the public `used_pct` predicate/data field.
const LevelFieldUsedPct = fieldUsedPct

// LevelFieldFreePct is the public `free_pct` predicate/data field.
const LevelFieldFreePct = fieldFreePct

// LevelFieldUsedBytes is the public `used_bytes` predicate/data field.
const LevelFieldUsedBytes = fieldUsedBytes

// DiskIOFieldReadTotalBytes and DiskIOFieldWriteTotalBytes are the cumulative
// bytes the kernel has counted for the device since boot. They are readings, not
// predicate fields: a rate window says what the disk is doing now, and these say
// whether it has ever been used at all — which is the difference between an idle
// disk and a disk nothing ever touches.
const (
	DiskIOFieldReadTotalBytes  = "read_total_bytes"
	DiskIOFieldWriteTotalBytes = "write_total_bytes"
)

// LevelFieldFreeBytes is the public `free_bytes` predicate/data field.
const LevelFieldFreeBytes = fieldFreeBytes

// PressureFieldSomeAvg10 is the public PSI `some avg10` predicate/data field.
const PressureFieldSomeAvg10 = fieldSomeAvg10

// PressureFieldSomeAvg60 is the public PSI `some avg60` predicate/data field.
const PressureFieldSomeAvg60 = fieldSomeAvg60

// PressureFieldSomeAvg300 is the public PSI `some avg300` predicate/data field.
const PressureFieldSomeAvg300 = fieldSomeAvg300

// PressureFieldFullAvg10 is the public PSI `full avg10` predicate/data field.
const PressureFieldFullAvg10 = fieldFullAvg10

// PressureFieldFullAvg60 is the public PSI `full avg60` predicate/data field.
const PressureFieldFullAvg60 = fieldFullAvg60

// PressureFieldFullAvg300 is the public PSI `full avg300` predicate/data field.
const PressureFieldFullAvg300 = fieldFullAvg300

// SmartFieldTemperature is the public SMART temperature predicate/data field.
const SmartFieldTemperature = fieldTemperature

// Predicate field lists, one per level check. They are exported so config
// validation walks the same lists and both layers stay in step by construction.
var (
	// StoragePredFields are the space/inode predicates of a storage check.
	StoragePredFields = []string{fieldUsedPct, fieldFreePct, fieldUsedBytes, fieldFreeBytes, fieldInodesUsedPct, fieldInodesFreePct, fieldInodesFree}
	// SwapUsageFields are the predicates of a swap usage metric.
	SwapUsageFields = []string{fieldUsedPct, fieldFreePct, fieldFreeBytes}
	// MemoryPredFields are the predicates of a memory check.
	MemoryPredFields = []string{fieldUsedPct, fieldAvailablePct, fieldAvailableBytes}
	// PressurePredFields are the predicates of a pressure (PSI) check: the
	// rolling stall percentages of the some/full lines.
	PressurePredFields = []string{
		PressureFieldSomeAvg10,
		PressureFieldSomeAvg60,
		PressureFieldSomeAvg300,
		PressureFieldFullAvg10,
		PressureFieldFullAvg60,
		PressureFieldFullAvg300,
	}
	// DiskIOPredFields are the predicates of a diskio check: per-cycle rates
	// (read_bytes/write_bytes are bytes per second, so the size-suffix grammar
	// reads naturally, e.g. "50M").
	DiskIOPredFields = []string{fieldUtilPct, fieldReadBytes, fieldWriteBytes, fieldAwaitMs}
	// FdsPredFields are the predicates of an fds check.
	FdsPredFields = []string{fieldUsedPct, fieldFree, DataKeyAllocated}
	// PidsPredFields are the predicates of a pids check.
	PidsPredFields = []string{fieldUsedPct, fieldFree, DataKeyCount}
	// ConntrackPredFields are the predicates of a conntrack check.
	ConntrackPredFields = []string{fieldUsedPct, fieldFree, DataKeyCount}
	// LoadPredFields are the predicates of a load check.
	LoadPredFields = []string{fieldLoad1, fieldLoad5, fieldLoad15}
	// UsersPredFields is the single required predicate of a users check.
	UsersPredFields = []string{DataKeyCount}
	// SSHIdlePredFields are the predicates of an ssh_idle check. count excludes
	// configured protected sessions; protected_count is available to guards that
	// must keep a named user or long-running terminal process connected.
	SSHIdlePredFields = []string{DataKeyCount, DataKeyProtectedCount, DataKeyOldestIdleSeconds}
	// SMBSessionPredFields counts logical Samba sessions, including shared workers.
	SMBSessionPredFields = []string{DataKeyCount}
	// TerminalSessionPredFields are the predicates of a terminal_sessions
	// check. They count the sessions enumerated for its explicit user.
	TerminalSessionPredFields = []string{DataKeyCount, DataKeyAttached, DataKeyDetached}
	// ProcessCountPredFields is the single required predicate of a process_count check.
	ProcessCountPredFields = []string{DataKeyCount}
	// TCPConnectionsPredFields is the single required predicate of a tcp_connections check.
	TCPConnectionsPredFields = []string{DataKeyCount}
	// ProcessWatchPredFields are the resource predicates of the stateful host
	// process watch. Its builder lives in internal/app, but checks owns the
	// public predicate vocabulary shared with config validation and presentation.
	ProcessWatchPredFields = []string{metrics.MetricCPU, metrics.MetricMemory, metrics.MetricIO}
	// SensorPredFields are the predicates of a sensors check.
	SensorPredFields = []string{sensorTemp, sensorFan, sensorVoltage}
	// HdparmPredFields are the predicates of an hdparm check.
	HdparmPredFields = []string{fieldRead, fieldCached}
	// SmartPredFields are the optional attribute predicates of a smart check.
	SmartPredFields = []string{
		SmartFieldTemperature, fieldReallocated, fieldPendingSectors,
		fieldOfflineUncorrectable, fieldCRCErrors, fieldMediaErrors, fieldWear, fieldPowerOnHours,
	}
	// RaidPredFields are the optional predicates of a raid check.
	RaidPredFields = []string{fieldDegraded, fieldRecovering, fieldArrays}
	// HardwareRAIDPredFields are the optional controller/drive temperature
	// predicates shared by the StorCLI and SSA CLI checks.
	HardwareRAIDPredFields = []string{SmartFieldTemperature}
	// LVMPredFields are capacity predicates for an LVM logical volume or volume group.
	LVMPredFields = []string{DataKeyLVMFreePct, DataKeyLVMThinDataPct, DataKeyLVMThinMetadataPct}
	// EdacPredFields are the optional predicates of an edac check.
	EdacPredFields = []string{fieldCE, fieldUE}
	// ZombiePredFields is the single required predicate of a zombies check.
	ZombiePredFields = []string{DataKeyCount}
	// FailedUnitsPredFields is the single optional predicate of a failed_units
	// check; absent, it defaults to firing on any failed unit.
	FailedUnitsPredFields = []string{DataKeyCount}
	// StaleMountsPredFields is the single optional predicate of a stale_mounts
	// check; absent, it defaults to firing on any stale mount.
	StaleMountsPredFields = []string{DataKeyCount}
	// LogindNamesPredFields is the single optional predicate of the
	// seated_sessions and users_without_linger checks; absent, it defaults to
	// firing on any entry.
	LogindNamesPredFields = []string{DataKeyCount}
	// OOMPredFields is the optional OOM-kill delta predicate. Absent, the check
	// defaults to firing on any observed kill.
	OOMPredFields = []string{CheckKeyDelta}
	// CoredumpPredFields is the optional core-dump delta predicate. Absent, the
	// check defaults to firing on any new core dump.
	CoredumpPredFields = []string{CheckKeyDelta}
	// ReplicationPredFields are the optional bounds of a replication check: the
	// lag in seconds and the source binlog still pending, a size.
	ReplicationPredFields = []string{CheckKeyBehind, CheckKeyPendingBytes}
	// InotifyPredFields are the predicates of an inotify check: the headline
	// used_pct (the worse of both limits) plus each dimension on its own.
	InotifyPredFields = []string{
		fieldUsedPct,
		fieldInstances, fieldInstancesUsedPct, fieldInstancesFree,
		fieldWatches, fieldWatchesUsedPct, fieldWatchesFree,
	}
)

// parseLevelPreds reads the {op, value} predicates present in entry among
// fields. Each value is parsed by its field's form — `*_bytes` requires a size
// suffix (K/M/G/T), `*_pct` accepts a number or a trailing % in 0..100, and
// anything else is plain numeric — so every level check shares one grammar.
// The result may be empty; checks that are meaningless without a threshold use
// requireLevelPreds instead.
func parseLevelPreds(entry map[string]any, fields []string) ([]levelPred, error) {
	var preds []levelPred
	for _, field := range fields {
		raw, ok := entry[field]
		if !ok {
			continue
		}
		op, val, err := ParsePredicate(field, raw)
		if err != nil {
			return nil, err
		}
		preds = append(preds, levelPred{field: field, op: op, value: val})
	}
	return preds, nil
}

// ParsePredicate parses a named {op, value} threshold without host I/O. The
// field selects the value grammar: *_bytes/memory, *_pct/cpu/cpu_thread,
// or a finite numeric value.
// Configuration validation and runtime builders use the same restrictions.
func ParsePredicate(field string, raw any) (op string, value float64, err error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return "", 0, fmt.Errorf("%s must be a mapping {op, value}", field)
	}
	op = cfgval.String(m[CheckKeyOp])
	var opErr error
	if !cfgval.IsCompareOp(op) {
		opErr = fmt.Errorf("%s has an invalid op %q", field, op)
	}
	value, valueErr := parseLevelPredValue(field, m[CheckKeyValue])
	return op, value, errors.Join(opErr, valueErr)
}

// requireLevelPreds is parseLevelPreds for the checks that require at least one
// predicate; it returns a builder-style error string naming the accepted fields
// when none is present.
func requireLevelPreds(entry map[string]any, fields []string, label string) ([]levelPred, string) {
	preds, err := parseLevelPreds(entry, fields)
	if err != nil {
		return nil, label + ": " + err.Error()
	}
	if len(preds) == 0 {
		return nil, label + ": requires at least one of " + strings.Join(fields, "/")
	}
	return preds, ""
}

// requireSingleLevelPred returns the only predicate of a check whose allowed
// field list contains exactly one entry.
func requireSingleLevelPred(entry map[string]any, fields []string, label string) (levelPred, string) {
	preds, errs := requireLevelPreds(entry, fields, label)
	if errs != "" {
		return levelPred{}, errs
	}
	if len(preds) == 0 {
		return levelPred{}, label + ": requires at least one of " + strings.Join(fields, "/")
	}
	return preds[0], ""
}

// optionalCountPred is the predicate of a check whose `count` may be omitted:
// declared, it is that predicate; absent, the check fires on any item at all
// (`> 0`).
func optionalCountPred(entry map[string]any, fields []string, label string) (op string, value float64, errs string) {
	if _, present := entry[CheckKeyCount]; !present {
		return cfgval.CompareOpGreater, 0, ""
	}
	pred, errs := requireSingleLevelPred(entry, fields, label)
	return pred.op, pred.value, errs
}

// parseDeltaThreshold parses a `delta` {op, value} mapping — the per-cycle
// counter threshold shared by net errors, swap io and oom. It returns a
// builder-style error string when the shape, op or value is invalid.
func parseDeltaThreshold(raw any, label string) (op string, value float64, errs string) {
	op, value, err := ParsePredicate(CheckKeyDelta, raw)
	if err != nil {
		return "", 0, label + " " + err.Error()
	}
	return op, value, ""
}

// parseFiniteThreshold is the numeric grammar shared by plain scalar
// thresholds. NaN and infinities parse as float64 values, but are not usable
// thresholds and must be rejected before a check reaches runtime comparison.
func parseFiniteThreshold(raw any) (float64, error) {
	value, ok := cfgval.Float(raw)
	if !ok {
		return 0, errThresholdNotNumeric
	}
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return 0, errThresholdNotFinite
	}
	return value, nil
}

// levelPredsHold reports whether every predicate holds against values — the
// level-check AND. A field absent from values can never hold (how storage treats
// inode predicates on an inode-less filesystem, and fds/pids treat an unknown
// kernel limit).
func levelPredsHold(preds []levelPred, values map[string]float64) bool {
	for _, p := range preds {
		v, known := values[p.field]
		if !known || !cfgval.CompareFloat(v, p.op, p.value) {
			return false
		}
	}
	return true
}

// holdingLevelPreds names every known reading that satisfies its predicate, as
// "field value op threshold". SMART ORs its predicates because each
// drive-health indicator is an independent early-warning signal (an ATA drive
// publishes no NVMe media_errors field and must still alert on pending
// sectors), so a firing result has to say which indicator tripped: a bare
// "health=PASSED" sends the operator back to smartctl to find out.
func holdingLevelPreds(preds []levelPred, values map[string]float64) []string {
	var held []string
	for _, p := range preds {
		if v, known := values[p.field]; known && cfgval.CompareFloat(v, p.op, p.value) {
			held = append(held, p.field+" "+formatThreshold(v)+" "+p.op+" "+formatThreshold(p.value))
		}
	}
	return held
}

// anyPredRead reports whether values holds the reading of at least one predicate.
// Without any, a check that ORs its predicates has judged nothing.
func anyPredRead(preds []levelPred, values map[string]float64) bool {
	return slices.ContainsFunc(preds, func(p levelPred) bool {
		_, known := values[p.field]
		return known
	})
}

// firstPredValue returns the first predicate's reading — the breaching number a
// hook sees as SERMO_VALUE — or fallback when no predicate (or no reading)
// applies.
func firstPredValue(preds []levelPred, values map[string]float64, fallback float64) float64 {
	if len(preds) > 0 {
		if v, ok := values[preds[0].field]; ok {
			return v
		}
	}
	return fallback
}

// deltaOrZero is the shared counter-delta clamp every stateful check uses: a
// cumulative counter that went backwards (reset, device re-plug, module
// reload) yields a zero delta instead of a giant unsigned wraparound.
func deltaOrZero(cur, prev uint64) uint64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

// parseLevelPredValue parses one predicate value by its field's form.
func parseLevelPredValue(field string, raw any) (float64, error) {
	value := cfgval.String(raw)
	if strings.HasSuffix(field, LevelFieldSuffixBytes) || field == metrics.MetricMemory {
		n, ok := cfgval.ByteSize(raw)
		if !ok {
			return 0, fmt.Errorf("%s value %q must include a size suffix (K, M, G or T; e.g. 10G)", field, value)
		}
		return float64(n), nil
	}
	if strings.HasSuffix(field, LevelFieldSuffixPct) || field == metrics.MetricCPU || field == metrics.MetricCPUThread {
		val, ok := cfgval.Percent(raw)
		if !ok {
			return 0, fmt.Errorf("%s value %q must be a percentage in %s (e.g. 90 or 90%%)", field, value, cfgval.PercentRange())
		}
		return val, nil
	}
	val, err := parseFiniteThreshold(raw)
	if err != nil {
		return 0, fmt.Errorf("%s value %q %w", field, value, err)
	}
	return val, nil
}
