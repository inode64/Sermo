package app

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/conn"
	"sermo/internal/metrics"
	"sermo/internal/pkgdb"
	"sermo/internal/units"
	"sermo/internal/web"
)

const (
	watchReadingClockDecimals          = 3
	watchReadingClockPrecisionDecimals = 6
	// watchReadingWholeDecimals renders a reading that has no useful fraction.
	watchReadingWholeDecimals         = 0
	watchReadingDefaultMetricDecimals = 2
	watchReadingProgressDecimals      = 1

	watchReadingLabelLoadedLibraries          = "Loaded libraries"
	watchReadingLabelAddresses                = "Addresses"
	watchReadingLabelAddressCount             = "Address count"
	watchReadingLabelAge                      = "Age"
	watchReadingLabelArrays                   = "Arrays"
	watchReadingLabelAddress                  = "Address"
	watchReadingLabelAttached                 = "Attached"
	watchReadingLabelAvailable                = "Available"
	watchReadingLabelBackend                  = "Backend"
	watchReadingLabelBaselineCount            = "Baseline count"
	watchReadingLabelBusID                    = "Bus ID"
	watchReadingLabelBusName                  = "Bus name"
	watchReadingLabelDBusInterface            = "D-Bus interface"
	watchReadingLabelDBusProbe                = "D-Bus probe"
	watchReadingLabelDBusActivatable          = "Activatable"
	watchReadingLabelChipFilter               = "Chip filter"
	watchReadingLabelCount                    = "Count"
	watchReadingLabelConnections              = "Connections"
	watchReadingLabelCPUTicks                 = "CPU ticks"
	watchReadingLabelCapacity                 = "Capacity"
	watchReadingLabelCurrentSize              = "Current size"
	watchReadingLabelDaysLeft                 = "Days left"
	watchReadingLabelDegraded                 = "Degraded"
	watchReadingLabelDetached                 = "Detached"
	watchReadingLabelDegradedArrays           = "Degraded arrays"
	watchReadingLabelDevice                   = "Device"
	watchReadingLabelDNSNames                 = "DNS names"
	watchReadingLabelEntries                  = "Entries"
	watchReadingLabelError                    = "Error"
	watchReadingLabelErrorsTotal              = "Errors total"
	watchReadingLabelWarning                  = "Warning"
	watchReadingLabelReadTotal                = "Read total"
	watchReadingLabelWriteTotal               = "Written total"
	watchReadingLabelBus                      = "Bus"
	watchReadingLabelExpires                  = "Expires"
	watchReadingLabelFamily                   = "Family"
	watchReadingLabelFirmware                 = "Firmware"
	watchReadingLabelFreeBytes                = "Free bytes"
	watchReadingLabelFullAvg10                = "Full avg10"
	watchReadingLabelFullAvg60                = "Full avg60"
	watchReadingLabelFullAvg300               = "Full avg300"
	watchReadingLabelGateway                  = "Gateway"
	watchReadingLabelGlusterBricksExpected    = "Gluster bricks expected"
	watchReadingLabelGlusterBricksOnline      = "Gluster bricks online"
	watchReadingLabelGlusterHealEntries       = "Gluster heal backlog"
	watchReadingLabelGlusterIssues            = "Gluster issues"
	watchReadingLabelGlusterPeersConnected    = "Gluster peers connected"
	watchReadingLabelGlusterPeersDisconnected = "Gluster peers disconnected"
	watchReadingLabelGlusterPeersExpected     = "Gluster peers expected"
	watchReadingLabelGlusterSelfHealOnline    = "Gluster self-heal online"
	watchReadingLabelGlusterSelfHealTotal     = "Gluster self-heal total"
	watchReadingLabelGlusterSplitBrainEntries = "Gluster split-brain entries"
	watchReadingLabelGlusterVolumesExpected   = "Gluster volumes expected"
	watchReadingLabelGlusterVolumesStarted    = "Gluster volumes started"
	watchReadingLabelGrowth                   = "Growth"
	watchReadingLabelFiles                    = "Files"
	watchReadingLabelMax                      = "Max"
	watchReadingLabelHealth                   = "Health"
	watchReadingLabelHost                     = "Host"
	watchReadingLabelInputs                   = "Inputs"
	watchReadingLabelInterface                = "Interface"
	watchReadingLabelIO                       = "IO total"
	watchReadingLabelIssuer                   = "Issuer"
	watchReadingLabelKeyBits                  = "Key bits"
	watchReadingLabelKeyType                  = "Key type"
	watchReadingLabelKind                     = "Kind"
	watchReadingLabelMAC                      = "MAC"
	watchReadingLabelDriver                   = "Driver"
	watchReadingLabelMTU                      = "MTU"
	watchReadingLabelDuplex                   = "Duplex"
	watchReadingLabelLinkChanges              = "Link changes"
	watchReadingLabelLabelFilter              = "Label filter"
	watchReadingLabelLatency                  = "Latency"
	watchReadingLabelLoad                     = "Load"
	watchReadingLabelLogicalVolume            = "LV"
	watchReadingLabelMatches                  = "Matches"
	watchReadingLabelModifiedAt               = "Modified at"
	watchReadingLabelMinRules                 = "Min rules"
	watchReadingLabelMode                     = "Mode"
	watchReadingLabelModel                    = "Model"
	watchReadingLabelObjectPath               = "Object path"
	watchReadingLabelOldestIdle               = "Oldest idle"
	watchReadingLabelEngine                   = "Engine"
	watchReadingLabelRunningStatements        = "Running statements"
	watchReadingLabelLongRunning              = "Long-running"
	watchReadingLabelMatchingStatements       = "Matching statements"
	watchReadingLabelUnknownResources         = "Unknown resource readings"
	watchReadingLabelOldestStatement          = "Oldest statement"
	watchReadingLabelOf                       = "Of"
	watchReadingLabelOwner                    = "Owner"
	watchReadingLabelPath                     = "Path"
	watchReadingLabelPIDs                     = "PIDs"
	watchReadingLabelPort                     = "Port"
	watchReadingLabelPowerCycles              = "Power cycles"
	watchReadingLabelProgress                 = "Progress"
	watchReadingLabelProcess                  = "Process"
	watchReadingLabelProcesses                = "Active processes"
	watchReadingLabelProperty                 = "Property"
	watchReadingLabelProtocol                 = "Protocol"
	watchReadingLabelRecovering               = "Recovering"
	watchReadingLabelResource                 = "Resource"
	watchReadingLabelResult                   = "Result"
	watchReadingLabelReasons                  = "Reasons"
	watchReadingLabelRSS                      = "RSS total"
	watchReadingLabelRotation                 = "Medium"
	watchReadingLabelRules                    = "Rules"
	watchReadingLabelSample                   = "Sample"
	watchReadingLabelSelfTest                 = "Last self-test"
	watchReadingLabelSerialNumber             = "Serial"
	watchReadingLabelLastSeen                 = "Last seen"
	watchReadingLabelFailedUnits              = "Failed units"
	watchReadingLabelStaleMounts              = "Stale mounts"
	watchReadingLabelUsersWithoutLinger       = "Users without linger"
	watchReadingLabelSeatedSessions           = "Seated sessions"
	watchReadingLabelInstances                = "Instances"
	watchReadingLabelInstancesMax             = "Instances limit"
	watchReadingLabelInstancesUser            = "Instances user"
	watchReadingLabelWatches                  = "Watches"
	watchReadingLabelWatchesMax               = "Watches limit"
	watchReadingLabelWatchesUser              = "Watches user"
	watchReadingLabelHolders                  = "Top holders"
	watchReadingLabelServer                   = "Server"
	watchReadingLabelSize                     = "Size"
	watchReadingLabelIOThread                 = "IO thread"
	watchReadingLabelSQLThread                = "SQL thread"
	watchReadingLabelBehind                   = "Behind"
	watchReadingLabelPending                  = "Pending"
	watchReadingLabelPendingUnknown           = "Pending unknown"
	watchReadingLabelNotReceived              = "Not received"
	watchReadingLabelNotApplied               = "Not applied"
	watchReadingLabelSocket                   = "Socket"
	watchReadingLabelSomeAvg10                = "Some avg10"
	watchReadingLabelSomeAvg60                = "Some avg60"
	watchReadingLabelSomeAvg300               = "Some avg300"
	watchReadingLabelSource                   = "Source"
	watchReadingLabelSpeed                    = "Speed"
	watchReadingLabelState                    = "State"
	watchReadingLabelStatus                   = "Status"
	watchReadingLabelStratum                  = "Stratum"
	watchReadingLabelUSBConnected             = "Connected instead"
	watchReadingLabelUSBDevices               = "USB devices"
	watchReadingLabelUSBPort                  = "USB port"
	watchReadingLabelUsed                     = "Used"
	watchReadingLabelUsedBytes                = "Used bytes"
	watchReadingLabelUniqueName               = "Unique name"
	watchReadingLabelUser                     = "User"
	watchReadingLabelValue                    = "Value"
	watchReadingLabelVersion                  = "Reported version"
	watchReadingLabelViolationCount           = "Policy violations"
	watchReadingLabelScanned                  = "Scanned processes"
	watchReadingLabelUnowned                  = "Unowned processes"
	watchReadingLabelPackageDB                = "Package database"
	watchReadingLabelUnitAttribution          = "Unit attribution"
	watchReadingLabelViolations               = "Violations"
	watchReadingLabelVGFree                   = "VG free"
	watchReadingLabelVGFreePct                = "VG free %"
	watchReadingLabelVGSize                   = "VG size"
	watchReadingLabelVGUsed                   = "VG used"
	watchReadingLabelVolumeGroup              = "VG"
	watchReadingLabelWWN                      = "WWN"
	watchReadingLabelWindow                   = "Window"
	watchReadingLabelLeap                     = "Leap"
	watchReadingLabelOffset                   = "Offset"
	watchReadingLabelOffsetAbs                = "Offset abs"
	watchReadingLabelPrecision                = "Precision"
	watchReadingLabelReferenceID              = "Reference ID"
	watchReadingLabelRootDelay                = "Root delay"
	watchReadingLabelRootDispersion           = "Root dispersion"
	// Reported by a clock check reading a local chronyd (source: chrony).
	watchReadingLabelFrequency         = "Frequency"
	watchReadingLabelReferenceAge      = "Reference age"
	watchReadingLabelSkew              = "Skew"
	watchReadingLabelSourcesOnline     = "Sources online"
	watchReadingLabelSourcesUnresolved = "Sources unresolved"
	watchReadingLabelSynchronized      = "Synchronized"
)

const (
	watchReadingUnitMegabitsPerSecond = metrics.MetricUnitMegabitsPerSecond
	watchReadingUnitSeconds           = "s"
	// watchReadingUnitPPM is the frequency-error unit chrony reports its
	// oscillator correction and skew in.
	watchReadingUnitPPM     = "ppm"
	maxWatchReadingDuration = time.Duration(math.MaxInt64)

	// watchReadingLastSuffix marks a row as the newest value the device answered
	// with rather than a current measurement. A dead disk's last temperature is
	// worth showing; showing it as *the* temperature would not be.
	watchReadingLastSuffix = " (last)"
)

// readingBuilder accumulates the WatchReading list a *CheckReadings builder
// derives from one check's persisted data map, collapsing the repeated
// "read key, skip when absent, format, append" steps.
type readingBuilder struct {
	data map[string]any
	out  []web.WatchReading
}

func readingsFrom(data map[string]any) *readingBuilder {
	return &readingBuilder{data: data}
}

// addWarning appends a reading whose value is itself the advisory: the row
// shows it and paints it as a warning.
func (rb *readingBuilder) addWarning(field, label, value string) *readingBuilder {
	if value != "" {
		rb.out = append(rb.out, web.WatchReading{Field: field, Label: label, Value: value, Warning: value})
	}
	return rb
}

// add appends a reading with an already-formatted value; empty values are skipped.
func (rb *readingBuilder) add(field, label, value string) *readingBuilder {
	if value != "" {
		rb.out = append(rb.out, web.WatchReading{Field: field, Label: label, Value: value})
	}
	return rb
}

// addNumber appends a formatted reading that also carries its number, the
// value a table sorts by. A non-finite number is left out: JSON cannot encode
// it, and the formatted text still shows what the check reported.
func (rb *readingBuilder) addNumber(field, label, value string, number float64) {
	if value == "" {
		return
	}
	reading := web.WatchReading{Field: field, Label: label, Value: value}
	if !math.IsNaN(number) && !math.IsInf(number, 0) {
		reading.Number = &number
	}
	rb.out = append(rb.out, reading)
}

// addString appends the field's string value when present.
func (rb *readingBuilder) addString(field, label string) *readingBuilder {
	return rb.add(field, label, cfgval.String(rb.data[field]))
}

// addGood appends an explicitly healthy state reading, rendered green.
func (rb *readingBuilder) addGood(field, label, value string) *readingBuilder {
	if value != "" {
		rb.out = append(rb.out, web.WatchReading{Field: field, Label: label, Value: value, Good: true})
	}
	return rb
}

// addState renders a boolean state field as words instead of its number: the
// green okText at zero, otherwise badText through the severity the caller
// names — Error turns the row red, Warning keeps it amber.
func (rb *readingBuilder) addState(field, label, okText, badText string, warn bool) *readingBuilder {
	v, ok := cfgval.Float(rb.data[field])
	if !ok {
		return rb
	}
	if v == 0 {
		return rb.addGood(field, label, okText)
	}
	reading := web.WatchReading{Field: field, Label: label}
	if warn {
		reading.Warning = badText
	} else {
		reading.Error = badText
	}
	rb.out = append(rb.out, reading)
	return rb
}

// addInt appends the field's integer value when present.
func (rb *readingBuilder) addInt(field, label string) *readingBuilder {
	if v, ok := cfgval.Int(rb.data[field]); ok {
		rb.addNumber(field, label, strconv.Itoa(v), float64(v))
	}
	return rb
}

// addSignedInt appends the field's integer value with an explicit sign, the form a
// growth reading needs: "+5" says the count rose, where "5" reads as a total.
func (rb *readingBuilder) addSignedInt(field, label string) *readingBuilder {
	if v, ok := cfgval.Int(rb.data[field]); ok {
		rb.addNumber(field, label, fmt.Sprintf("%+d", v), float64(v))
	}
	return rb
}

// addGrowthWindow appends the trio every sliding-window growth check publishes:
// the baseline it grew from, the signed rise, and the span both cover. It is the
// reading-side counterpart of the checks package's counterWindow, so the two
// checks that measure growth render it identically.
func (rb *readingBuilder) addGrowthWindow() *readingBuilder {
	return rb.
		addInt(checks.DataKeyBaselineCount, watchReadingLabelBaselineCount).
		addSignedInt(checks.DataKeyGrowthCount, watchReadingLabelGrowth).
		addString(checks.DataKeyWindow, watchReadingLabelWindow)
}

// addIntMetric appends the field's integer value with a unit suffix.
func (rb *readingBuilder) addIntMetric(field, label, unit string) *readingBuilder {
	if v, ok := cfgval.Int(rb.data[field]); ok {
		rb.addNumber(field, label, checks.FormatDisplayValueWithUnit(checks.DataKeyValue, int64(v), unit), float64(v))
	}
	return rb
}

// addBytes appends the field's non-negative byte count through the canonical
// byte formatter, so meters and event messages render bytes identically.
func (rb *readingBuilder) addBytes(field, label string) *readingBuilder {
	if v, ok := cfgval.Uint(rb.data[field]); ok {
		rb.addNumber(field, label, checks.HumanizeSignedBytes(uintToInt64(v)), float64(v))
	}
	return rb
}

// addMetric appends the field's float value formatted with decimals and unit.
func (rb *readingBuilder) addMetric(field, label string, decimals int, unit string) *readingBuilder {
	if v, ok := cfgval.Float(rb.data[field]); ok {
		rb.addNumber(field, label, watchReadingMetricValue(v, decimals, unit), v)
	}
	return rb
}

// addMetrics appends one row per declared metric the data carries, formatted
// with that metric's own unit and precision. numericData (not a bare float64
// assertion) so integer-valued metrics still render — count checks such as
// users/process_count store their DataKeyCount as an int, the same coercion the
// graph recorder uses.
func (rb *readingBuilder) addMetrics(list []checks.GraphMetric) *readingBuilder {
	for _, m := range list {
		if v, ok := checks.NumericData(rb.data[m.Key]); ok {
			rb.addNumber(m.Key, watchReadingMetricLabel(m), watchReadingGraphMetricValue(m, v), v)
		}
	}
	return rb
}

// addDeviceIdentity appends what the kernel or the drive's own report says the
// device is. Identity outlives the sample — a disk that stops answering is still
// the disk whose serial number is printed on its label — so these rows are the
// ones that survive into a failed observation.
func (rb *readingBuilder) addDeviceIdentity() *readingBuilder {
	return rb.
		addString(checks.DataKeyModel, watchReadingLabelModel).
		addString(checks.DataKeySerialNumber, watchReadingLabelSerialNumber).
		addString(checks.DataKeyFirmware, watchReadingLabelFirmware).
		addString(checks.DataKeyWWN, watchReadingLabelWWN).
		addString(checks.DataKeyRotationRate, watchReadingLabelRotation).
		addBytes(checks.DataKeyCapacityBytes, watchReadingLabelCapacity)
}

// addDurationSeconds appends a finite, nonnegative duration in seconds.
func (rb *readingBuilder) addDurationSeconds(field, label string) *readingBuilder {
	if v, ok := cfgval.Float(rb.data[field]); ok {
		rb.addNumber(field, label, watchReadingDuration(v, time.Second), v)
	}
	return rb
}

func watchReadingDuration(v float64, unit time.Duration) string {
	if v >= 0 && v <= float64(maxWatchReadingDuration)/float64(unit) {
		return units.HumanizeDuration(time.Duration(v * float64(unit)))
	}
	return ""
}

// addLastKnown appends the readings a device answered with before it stopped
// answering, marked as historical and dated. The check publishes them under
// their own keys precisely so they can never be mistaken for a live sample.
func (rb *readingBuilder) addLastKnown(list []checks.GraphMetric) *readingBuilder {
	if v, ok := cfgval.Float(rb.data[checks.DataKeyLastSeenSeconds]); ok && v > 0 {
		rb.addNumber(checks.DataKeyLastSeenSeconds, watchReadingLabelLastSeen, watchReadingDuration(v, time.Second), v)
	}
	rb.add(checks.DataKeyLastHealth, watchReadingLabelHealth+watchReadingLastSuffix, cfgval.String(rb.data[checks.DataKeyLastHealth]))
	for _, m := range list {
		key := checks.LastSampleKey(m.Key)
		if v, ok := checks.NumericData(rb.data[key]); ok {
			rb.addNumber(key, watchReadingMetricLabel(m)+watchReadingLastSuffix, watchReadingGraphMetricValue(m, v), v)
		}
	}
	return rb
}

// watchReadingMetricLabel names a metric row, falling back to the data key.
func watchReadingMetricLabel(m checks.GraphMetric) string { return cmp.Or(m.Label, m.Key) }

// watchReadingGraphMetricValue renders one metric with its unit. An hour count
// reads as a duration ("2y 4mo") rather than as five digits of hours.
func watchReadingGraphMetricValue(m checks.GraphMetric, v float64) string {
	if m.Unit == metrics.MetricUnitHours {
		if value := watchReadingDuration(v, time.Hour); value != "" {
			return value
		}
	}
	return watchReadingMetricValue(v, m.Decimals, m.Unit)
}

// readings returns the accumulated list.
func (rb *readingBuilder) readings() []web.WatchReading { return rb.out }

// checkReadingsByType dispatches the readings builders that need nothing but the
// check's data. A table rather than a switch arm per type: the switch had grown
// to 29 arms and past the complexity budget, and a new check type now costs an
// entry instead of a branch. The builders that also need the check type itself,
// and the two data-shape fallbacks, stay in checkReadings below.
var checkReadingsByType = map[string]func(map[string]any) []web.WatchReading{
	checks.CheckTypeCert:               certCheckReadings,
	checks.CheckTypeClock:              clockCheckReadings,
	checks.CheckTypeCount:              countCheckReadings,
	checks.CheckTypeFirewallRules:      firewallCheckReadings,
	checks.CheckTypeFailedUnits:        failedUnitsCheckReadings,
	checks.CheckTypeInotify:            inotifyCheckReadings,
	checks.CheckTypeFile:               fileCheckReadings,
	checks.CheckTypeNFSdV3:             fileCheckReadings,
	checks.CheckTypeFileExists:         fileCheckReadings,
	checks.CheckTypeProcess:            processCheckReadings,
	checks.CheckTypeProcessPolicy:      processPolicyCheckReadings,
	checks.CheckTypeUnownedProcesses:   unownedProcessesCheckReadings,
	checks.CheckTypeDBQueries:          dbQueriesCheckReadings,
	checks.CheckTypeStaleBinary:        staleBinaryCheckReadings,
	checks.CheckTypeStaleLibraries:     staleBinaryCheckReadings,
	checks.CheckTypeStrays:             straysCheckReadings,
	checks.CheckTypeSize:               sizeCheckReadings,
	checks.CheckTypeTCP:                connCheckReadings,
	checks.CheckTypePorts:              connCheckReadings,
	conn.ProtocolNameDBus:              dbusCheckReadings,
	checks.CheckTypeTCPConnections:     tcpConnectionsCheckReadings,
	checks.CheckTypeSSHIdle:            sshIdleCheckReadings,
	checks.CheckTypeTerminalSessions:   terminalSessionsCheckReadings,
	checks.CheckTypeHTTP:               httpCheckReadings,
	checks.URLSchemeHTTPS:              httpCheckReadings,
	checks.CheckTypePressure:           pressureCheckReadings,
	checks.CheckTypeDiskIO:             diskioCheckReadings,
	checks.CheckTypeSmart:              smartCheckReadings,
	checks.CheckTypeStorCLI:            hardwareRAIDCheckReadings,
	checks.CheckTypeSSACLI:             hardwareRAIDCheckReadings,
	checks.CheckTypeRAID:               raidCheckReadings,
	checks.CheckTypeReplication:        replicationCheckReadings,
	checks.CheckTypeGlusterCluster:     glusterClusterCheckReadings,
	checks.CheckTypeLVM:                lvmCheckReadings,
	checks.CheckTypeNet:                netCheckReadings,
	checks.CheckTypeRoute:              routeCheckReadings,
	checks.CheckTypeSQL:                scalarQueryCheckReadings,
	checks.CheckTypeSensors:            sensorsCheckReadings,
	checks.CheckTypeUSB:                usbCheckReadings,
	checks.CheckTypeStaleMounts:        staleMountsCheckReadings,
	checks.CheckTypeUsersWithoutLinger: usersWithoutLingerCheckReadings,
	checks.CheckTypeSeatedSessions:     seatedSessionsCheckReadings,
	checks.CheckTypeMetric:             metricValueCheckReadings,
}

// gaugedCountSample reports whether this sample is one the panel draws as a
// gauge. When it is, the meter already states the count, the ceiling and the
// utilisation, so metric rows below would repeat it word for word — their graph
// metrics are for the history panel, not for a second reading of the current
// sample. When the kernel reports no usable ceiling the check publishes no
// percentage, there is no gauge, and the count has to read out as a value or it
// appears nowhere at all.
func gaugedCountSample(checkType string, data map[string]any) bool {
	if _, ok := checks.MeterCountKey(checkType); !ok {
		return false
	}
	_, gauged := data[checks.DataKeyUsedPct]
	return gauged
}

func checkReadings(checkType string, data map[string]any) []web.WatchReading {
	if len(data) == 0 {
		return nil
	}
	if build := checkReadingsByType[checkType]; build != nil {
		return build(data)
	}
	switch checkType {
	case checks.CheckTypeStorage, checks.CheckTypeSwap, checks.CheckTypeMemory, checks.CheckTypeLoad:
		return resourceCheckReadings(checkType, data)
	case checks.CheckTypeHdparm, checks.CheckTypeEDAC:
		return metricCheckReadings(checkType, data)
	}
	if _, ok := data[checks.DataKeyConnectedClients]; ok {
		return redisCheckReadings(data)
	}
	var out []web.WatchReading
	if cfgval.String(data[checks.DataKeyProtocol]) != "" {
		out = connCheckReadings(data)
	}
	if graphMetrics := checks.GraphMetrics(checkType); len(graphMetrics) > 0 && !gaugedCountSample(checkType, data) {
		out = append(out, metricCheckReadings(checkType, data)...)
	}
	return dedupeReadings(out)
}

// dedupeReadings combines shared fields from protocol/graph readings and from
// multi-metric watches. A field is one observation even when several builders
// include it, such as protocol latency or a net watch's interface identity.
//
// Only value rows collapse. An error or a warning row is a report about one
// metric, so two metrics failing at once are two distinct findings even though
// they share a field name, and collapsing them would hide one of them.
func dedupeReadings(readings []web.WatchReading) []web.WatchReading {
	seen := make(map[string]bool, len(readings))
	out := make([]web.WatchReading, 0, len(readings))
	for _, r := range readings {
		if r.Error != "" || r.Warning != "" {
			out = append(out, r)
			continue
		}
		if seen[r.Field] {
			continue
		}
		seen[r.Field] = true
		out = append(out, r)
	}
	return out
}

// routeCheckReadings shows what the route check actually matched: the address
// family, the egress interface and gateway of the matched default route, and
// how many routes the table held. Hop counts do not exist in a routing table,
// so the gateway is as far as "where does it go" can honestly reach.
func routeCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyFamily, watchReadingLabelFamily).
		addString(checks.DataKeyInterface, watchReadingLabelInterface).
		addString(checks.DataKeyGateway, watchReadingLabelGateway).
		addInt(checks.DataKeyRoutes, "Routes in table").
		addInt(checks.DataKeyValue, "Matched").
		readings()
}

// usbCheckReadings identifies the device the check found: which unit it is and
// which socket it sits in. When it found none, the devices connected instead
// say whether a different unit is plugged in or nothing is.
func usbCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyDevice, watchReadingLabelDevice).
		addDeviceIdentity().
		addString(checks.DataKeyBusPort, watchReadingLabelUSBPort).
		addInt(checks.DataKeyCount, watchReadingLabelUSBDevices).
		addString(checks.DataKeyConnected, watchReadingLabelUSBConnected).
		readings()
}

func glusterClusterCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data)
	for _, reading := range [...]struct{ field, label string }{
		{checks.DataKeyGlusterPeersConnected, watchReadingLabelGlusterPeersConnected},
		{checks.DataKeyGlusterPeersExpected, watchReadingLabelGlusterPeersExpected},
		{checks.DataKeyGlusterVolumesStarted, watchReadingLabelGlusterVolumesStarted},
		{checks.DataKeyGlusterVolumesExpected, watchReadingLabelGlusterVolumesExpected},
		{checks.DataKeyGlusterBricksOnline, watchReadingLabelGlusterBricksOnline},
		{checks.DataKeyGlusterBricksExpected, watchReadingLabelGlusterBricksExpected},
		{checks.DataKeyGlusterSelfHealOnline, watchReadingLabelGlusterSelfHealOnline},
		{checks.DataKeyGlusterSelfHealTotal, watchReadingLabelGlusterSelfHealTotal},
		{checks.DataKeyGlusterHealEntries, watchReadingLabelGlusterHealEntries},
		{checks.DataKeyGlusterSplitBrainEntries, watchReadingLabelGlusterSplitBrainEntries},
	} {
		rb.addInt(reading.field, reading.label)
	}
	if peers := cfgval.StringList(data[checks.DataKeyGlusterPeersDisconnected]); len(peers) > 0 {
		rb.add(checks.DataKeyGlusterPeersDisconnected, watchReadingLabelGlusterPeersDisconnected, strings.Join(peers, readingSummarySeparator))
	}
	if issues := cfgval.StringList(data[checks.DataKeyGlusterIssues]); len(issues) > 0 {
		rb.add(checks.DataKeyGlusterIssues, watchReadingLabelGlusterIssues, strings.Join(issues, readingSummarySeparator))
	}
	return rb.readings()
}

// netCheckReadings keeps the metric value that the net check compared visible
// after the daemon cycle, rather than requiring the dashboard to parse its
// human-oriented event message.
func netCheckReadings(data map[string]any) []web.WatchReading {
	var out []web.WatchReading
	if iface := cfgval.String(data[checks.DataKeyInterface]); iface != "" {
		out = append(out, web.WatchReading{Field: checks.DataKeyInterface, Label: watchReadingLabelInterface, Value: iface})
	}
	out = append(out, netIdentityReadings(data)...)
	if addresses := cfgval.StringList(data[checks.DataKeyAddresses]); len(addresses) > 0 {
		out = append(out, web.WatchReading{
			Field: checks.DataKeyAddresses,
			Label: watchReadingLabelAddresses,
			Value: strings.Join(addresses, displayListSeparator),
		})
	}
	metric := cfgval.String(data[checks.DataKeyMetric])
	value := cfgval.String(data[checks.DataKeyValue])
	switch metric {
	case checks.NetMetricState:
		if value != "" {
			out = append(out, web.WatchReading{Field: checks.NetMetricState, Label: watchReadingLabelState, Value: value})
		}
	case checks.NetMetricSpeed:
		if value != "" {
			out = append(out, web.WatchReading{Field: checks.NetMetricSpeed, Label: watchReadingLabelSpeed, Value: value + " " + watchReadingUnitMegabitsPerSecond})
		}
	case checks.NetMetricErrors:
		if value != "" {
			total := cfgval.String(data[checks.DataKeyTotal])
			if total != "" {
				value += " (total " + total + ")"
			}
			out = append(out, web.WatchReading{Field: checks.NetMetricErrors, Label: watchReadingLabelErrorsTotal, Value: value})
		}
	case checks.NetMetricAddress:
		if value != "" {
			out = append(out, web.WatchReading{Field: checks.NetMetricAddress, Label: watchReadingLabelAddressCount, Value: value})
		}
	}
	return out
}

// netIdentityReadings names the interface behind a net sample: which card, which
// driver, which slot. Identity outlives the sample — the port a cable is plugged
// into is the same port whether the link is up or the interface has vanished
// entirely — so these rows are the ones that survive into a failed observation,
// the same way a disk's serial number does.
func netIdentityReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyMAC, watchReadingLabelMAC).
		addString(checks.DataKeyDriver, watchReadingLabelDriver).
		addString(checks.DataKeyBus, watchReadingLabelBus).
		addString(checks.DataKeyKind, watchReadingLabelKind).
		addString(checks.DataKeyDuplex, watchReadingLabelDuplex).
		addInt(checks.DataKeyMTU, watchReadingLabelMTU).
		addInt(checks.DataKeyCarrierChanges, watchReadingLabelLinkChanges).
		readings()
}

// scalarQueryCheckReadings exposes the scalar observed by a query check and
// its effective comparison without exposing the configured query text.
func scalarQueryCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).addString(checks.DataKeyResult, watchReadingLabelValue)
	if op := cfgval.String(data[checks.DataKeyOp]); op != "" {
		if threshold := cfgval.String(data[checks.DataKeyThreshold]); threshold != "" {
			rb.add(checks.DataKeyThreshold, "Condition", op+" "+threshold)
		}
	}
	return rb.readings()
}

func tcpConnectionsCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addInt(checks.DataKeyPort, watchReadingLabelPort).
		addIntMetric(checks.DataKeyCount, watchReadingLabelConnections, metrics.MetricUnitConnections).
		addString(checks.DataKeySampleError, watchReadingLabelError).
		readings()
}

func terminalSessionsCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addIntMetric(checks.DataKeyCount, watchReadingLabelCount, metrics.MetricUnitSessions).
		addIntMetric(checks.DataKeyAttached, watchReadingLabelAttached, metrics.MetricUnitSessions).
		addIntMetric(checks.DataKeyDetached, watchReadingLabelDetached, metrics.MetricUnitSessions).
		addString(checks.DataKeySampleError, watchReadingLabelError).
		readings()
}

func lvmCheckReadings(data map[string]any) []web.WatchReading {
	rb := deviceProgressReadings(data).
		addString(checks.DataKeyHealth, watchReadingLabelHealth).
		addString(checks.DataKeyVolumeGroup, watchReadingLabelVolumeGroup).
		addString(checks.DataKeyLogicalVolume, watchReadingLabelLogicalVolume)
	if _, ok := data[checks.DataKeyLVMReasons]; ok {
		value := cfgval.String(data[checks.DataKeyLVMReasons])
		if value == "" {
			value = watchReadingValueNone
		}
		rb.add(checks.DataKeyLVMReasons, watchReadingLabelReasons, value)
	}
	return rb.
		addBytes(checks.DataKeyLVMFreeBytes, watchReadingLabelVGFree).
		addBytes(checks.DataKeyLVMSizeBytes, watchReadingLabelVGSize).
		addBytes(checks.DataKeyLVMUsedBytes, watchReadingLabelVGUsed).
		addMetric(checks.DataKeyLVMFreePct, watchReadingLabelVGFreePct, watchReadingProgressDecimals, metrics.MetricUnitPercent).
		addMetric(checks.DataKeyLVMThinDataPct, "Thin data", watchReadingProgressDecimals, metrics.MetricUnitPercent).
		addMetric(checks.DataKeyLVMThinMetadataPct, "Thin metadata", watchReadingProgressDecimals, metrics.MetricUnitPercent).
		readings()
}

// raidStateText words a raid count field: "degraded" for the single-array
// form's 0/1, "N degraded" for the host-wide count.
func raidStateText(data map[string]any, field, word string) string {
	if v, ok := cfgval.Float(data[field]); ok && v > 1 {
		return fmt.Sprintf("%d %s", int(v), word)
	}
	return word
}

// replicationCheckReadings shows what a DBA asks first: where the data comes
// from, whether both threads run (with the server's own last error when not),
// how far behind the replica is and, with a source account, how much source
// binlog it has still to receive and apply.
func replicationCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeySourceHost, watchReadingLabelSource).
		addString(checks.DataKeyConnections, watchReadingLabelConnections).
		addState(checks.DataKeyIOStopped, watchReadingLabelIOThread, "running",
			replicationStopText(data, checks.DataKeyLastIOError), false).
		addState(checks.DataKeySQLStopped, watchReadingLabelSQLThread, "running",
			replicationStopText(data, checks.DataKeyLastSQLError), false).
		addMetric(checks.DataKeyBehindSeconds, watchReadingLabelBehind, watchReadingWholeDecimals, metrics.MetricUnitSeconds).
		addBytes(checks.DataKeyPendingBytes, watchReadingLabelPending).
		addBytes(checks.DataKeyUnreceivedBytes, watchReadingLabelNotReceived).
		addBytes(checks.DataKeyUnappliedBytes, watchReadingLabelNotApplied).
		addString(checks.DataKeyPendingError, watchReadingLabelPendingUnknown).
		readings()
}

// replicationStopText is the red cell for a stopped thread: the word plus the
// server's last error, which is the actionable half.
func replicationStopText(data map[string]any, errKey string) string {
	text := "stopped"
	if errText := cfgval.String(data[errKey]); errText != "" {
		text += ": " + errText
	}
	return text
}

func raidCheckReadings(data map[string]any) []web.WatchReading {
	rb := deviceProgressReadings(data).
		addString(checks.DataKeyArrays, watchReadingLabelArrays).
		addState(checks.DataKeyDegraded, watchReadingLabelDegraded, "none", raidStateText(data, checks.DataKeyDegraded, "degraded"), false).
		addState(checks.DataKeyRecovering, watchReadingLabelRecovering, "idle", "recovering", true).
		addString(checks.DataKeyDegradedArrays, watchReadingLabelDegradedArrays).
		addString(checks.DataKeyArray, "Array").
		addString(checks.DataKeyRaidOperation, "Operation").
		addMetric(checks.DataKeyRaidProgressPct, "Rebuild progress", watchReadingProgressDecimals, metrics.MetricUnitPercent).
		addString(checks.DataKeyRaidMismatchCount, "Mismatch count")
	if size, ok := cfgval.Uint(data[checks.DataKeyTotalBytes]); ok && size > 0 {
		rb.addBytes(checks.DataKeyTotalBytes, watchReadingLabelSize)
	}
	for _, detail := range checks.DecodeDataSlice[checks.RaidArrayStatus](data[checks.DataKeyRaidMembers]) {
		rb.add(watchReadingFieldRAIDArrayPrefix+detail.Name, detail.Name, raidArrayReading(detail))
	}
	return rb.readings()
}

// deviceProgressReadings starts the readings shared by storage devices that
// expose their state and a generic operation-progress percentage.
func deviceProgressReadings(data map[string]any) *readingBuilder {
	return readingsFrom(data).
		addString(checks.DataKeyDeviceState, watchReadingLabelState).
		addMetric(checks.DataKeyProgressPct, watchReadingLabelProgress, watchReadingProgressDecimals, metrics.MetricUnitPercent)
}

func raidArrayReading(detail checks.RaidArrayStatus) string {
	state := "good"
	if detail.Degraded {
		state = "degraded"
	}
	if detail.Operation == "" {
		return state
	}
	if detail.HasProgress {
		return fmt.Sprintf("%s · %s %.1f%%", state, detail.Operation, detail.ProgressPct)
	}
	return state + readingSummarySeparator + detail.Operation
}

func certCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).
		addString(checks.DataKeySource, watchReadingLabelSource).
		addInt(checks.DataKeyDaysLeft, watchReadingLabelDaysLeft).
		addString(checks.DataKeyNotAfter, watchReadingLabelExpires).
		addString(checks.DataKeyPublicKeyAlgorithm, watchReadingLabelKeyType).
		addInt(checks.DataKeyKeyBits, watchReadingLabelKeyBits)
	if names := cfgval.StringList(data[checks.DataKeyDNSNames]); len(names) > 0 {
		rb.add(checks.DataKeyDNSNames, watchReadingLabelDNSNames, strings.Join(names, displayListSeparator))
	}
	return rb.addString(checks.DataKeyIssuer, watchReadingLabelIssuer).readings()
}

// straysCheckReadings shows how many processes the service cannot account for,
// which ones, and — when a growth bound is configured — how fast they arrived.
// The count is the reading that matters, so unlike stale_binary this cannot reuse
// the path/pids-only renderer: a bare list of executables hides whether one
// leftover is sitting there or fifty are piling up.
func straysCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addIntMetric(checks.DataKeyCount, watchReadingLabelCount, metrics.MetricUnitProcesses).
		addGrowthWindow().
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addString(checks.DataKeyPIDs, watchReadingLabelPIDs).
		readings()
}

func countCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addString(checks.DataKeyOf, watchReadingLabelOf).
		addInt(checks.DataKeyCount, watchReadingLabelCount).
		addGrowthWindow().
		readings()
}

// inotifyCheckReadings shows each limit with the uid that is closest to it, plus
// the processes holding the instances: on the host this check was written for,
// "dbus-daemon (1005)" is the whole diagnosis. Both limits are charged per user,
// so the uid is part of the reading, not decoration, and the two can differ.
func inotifyCheckReadings(data map[string]any) []web.WatchReading {
	instances := readingsFrom(data).
		addInt(checks.DataKeyInstances, watchReadingLabelInstances).
		addInt(checks.DataKeyInstancesMax, watchReadingLabelInstancesMax).
		addInt(checks.DataKeyInstancesUID, watchReadingLabelInstancesUser)
	return instances.
		addInt(checks.DataKeyWatches, watchReadingLabelWatches).
		addInt(checks.DataKeyWatchesMax, watchReadingLabelWatchesMax).
		addInt(checks.DataKeyWatchesUID, watchReadingLabelWatchesUser).
		addString(checks.DataKeyHolders, watchReadingLabelHolders).
		readings()
}

// failedUnitsCheckReadings shows the count with the unit names beside it: which
// unit failed is the actionable half, and a unit with no catalog profile appears
// nowhere else in the dashboard.
func failedUnitsCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyBackend, watchReadingLabelBackend).
		addInt(checks.DataKeyCount, watchReadingLabelCount).
		addString(checks.DataKeyUnits, watchReadingLabelFailedUnits).
		readings()
}

// staleMountsCheckReadings shows the count with the mounts beside it: which
// mount point lost its disk, and which device it was, is what the operator acts on.
func staleMountsCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addInt(checks.DataKeyCount, watchReadingLabelCount).
		addString(checks.DataKeyMounts, watchReadingLabelStaleMounts).
		readings()
}

func usersWithoutLingerCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addInt(checks.DataKeyCount, watchReadingLabelCount).
		addString(checks.DataKeyUsers, watchReadingLabelUsersWithoutLinger).
		readings()
}

func seatedSessionsCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addInt(checks.DataKeyCount, watchReadingLabelCount).
		addString(checks.DataKeySessions, watchReadingLabelSeatedSessions).
		readings()
}

func firewallCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyBackend, watchReadingLabelBackend).
		addInt(checks.DataKeyRules, watchReadingLabelRules).
		addInt(checks.DataKeyMinRules, watchReadingLabelMinRules).
		readings()
}

func fileCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addString(checks.DataKeyKind, watchReadingLabelKind).
		addBytes(checks.DataKeySize, watchReadingLabelSize).
		addString(checks.DataKeyMode, watchReadingLabelMode).
		addString(checks.DataKeyModifiedAt, watchReadingLabelModifiedAt).
		addString(checks.DataKeyAge, watchReadingLabelAge).
		addString(checks.CheckKeyOwner, watchReadingLabelOwner).
		addInt(watchReadingFieldEntries, watchReadingLabelEntries).
		readings()
}

func processCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(watchReadingFieldProcess, watchReadingLabelProcess).
		addString(watchReadingFieldUser, watchReadingLabelUser).
		addInt(watchReadingFieldMatches, watchReadingLabelMatches).
		addString(checks.DataKeyPIDs, watchReadingLabelPIDs).
		addIntMetric(watchReadingFieldRSS, watchReadingLabelRSS, metrics.MetricUnitBytes).
		addInt(watchReadingFieldCPUTicks, watchReadingLabelCPUTicks).
		addIntMetric(metrics.MetricIO, watchReadingLabelIO, metrics.MetricUnitBytes).
		readings()
}

func processPolicyCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(watchReadingFieldUser, watchReadingLabelUser).
		addInt(watchReadingFieldMatches, watchReadingLabelProcesses).
		addInt(checks.DataKeyViolationCount, watchReadingLabelViolationCount).
		addString(checks.DataKeyPIDs, watchReadingLabelPIDs).
		addString(checks.DataKeyViolations, watchReadingLabelViolations).
		readings()
}

// unownedProcessesCheckReadings summarises an unowned_processes sample: the
// counts and the two attribution sources. The processes themselves are the
// watch's own table, so neither their PIDs nor the findings are repeated here,
// and the count carries the verdict instead of a copy of the result message.
func unownedProcessesCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).addInt(checks.DataKeyScanned, watchReadingLabelScanned)
	if unowned, _ := cfgval.Int(data[checks.DataKeyViolationCount]); unowned > 0 {
		rb = rb.addWarning(checks.DataKeyViolationCount, watchReadingLabelUnowned, fmt.Sprintf("%d unowned", unowned))
	} else {
		rb = rb.addInt(checks.DataKeyViolationCount, watchReadingLabelUnowned)
	}
	// The two attribution sources read as a warning when absent: the watch is
	// then blind on that criterion, which the row should say before its count.
	for _, source := range []struct{ field, label, blind string }{
		{checks.DataKeyPackageDB, watchReadingLabelPackageDB, string(pkgdb.BackendNone)},
		{checks.DataKeyUnitAttribution, watchReadingLabelUnitAttribution, unownedAttributionUnavailable},
	} {
		value := cfgval.String(data[source.field])
		if value == source.blind {
			rb = rb.addWarning(source.field, source.label, value)
			continue
		}
		rb = rb.add(source.field, source.label, value)
	}
	return rb.readings()
}

// dbQueriesCheckReadings summarises a db_queries sample; the statements
// themselves are listed in the Sessions panel.
func dbQueriesCheckReadings(data map[string]any) []web.WatchReading {
	countKey, countLabel := checks.DataKeyLongCount, watchReadingLabelLongRunning
	if _, present := data[checks.DataKeyMatchedCount]; present {
		countKey, countLabel = checks.DataKeyMatchedCount, watchReadingLabelMatchingStatements
	}
	return readingsFrom(data).
		addString(checks.DataKeyEngine, watchReadingLabelEngine).
		addInt(checks.DataKeyCount, watchReadingLabelRunningStatements).
		addInt(countKey, countLabel).
		addInt(checks.DataKeyUnknownCount, watchReadingLabelUnknownResources).
		addDurationSeconds(checks.DataKeyOldestSeconds, watchReadingLabelOldestStatement).
		readings()
}

// staleBinaryCheckReadings surfaces which binaries were replaced and which
// processes still run them. Without this the check computes both and the
// dashboard drops them, leaving the operator with only a count.
//
// The `strays` check shares it: both report a set of this service's processes by
// executable and PID, and both are useless as a bare count — the operator needs
// to know *what* is there.
func staleBinaryCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addString(checks.DataKeyPIDs, watchReadingLabelPIDs).
		add(checks.DataKeyDependencies, watchReadingLabelLoadedLibraries, strings.Join(cfgval.StringList(data[checks.DataKeyDependencies]), displayListSeparator)).
		readings()
}

func sizeCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addBytes(checks.DataKeyCurrentBytes, watchReadingLabelCurrentSize).
		addInt(checks.DataKeyFiles, watchReadingLabelFiles).
		addBytes(checks.DataKeyMaxBytes, watchReadingLabelMax)
	if v, ok := cfgval.Int(data[checks.DataKeyGrowthBytes]); ok {
		rb.add(checks.DataKeyGrowthBytes, watchReadingLabelGrowth, checks.HumanizeSignedBytes(int64(v)))
	}
	return rb.readings()
}

// clockCheckReadings renders a clock check's row. The trailing fields come from
// a local chronyd (source: chrony) and are simply absent for an ntp sample,
// which the add* helpers skip.
func clockCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyServer, watchReadingLabelServer).
		addString(checks.DataKeySocket, watchReadingLabelSocket).
		addInt(checks.DataKeyPort, watchReadingLabelPort).
		addMetric(checks.DataKeyOffsetSeconds, watchReadingLabelOffset, watchReadingClockDecimals, watchReadingUnitSeconds).
		addMetric(checks.DataKeyOffsetAbsSeconds, watchReadingLabelOffsetAbs, watchReadingClockDecimals, watchReadingUnitSeconds).
		addInt(checks.DataKeyStratum, watchReadingLabelStratum).
		addString(checks.DataKeyLeap, watchReadingLabelLeap).
		addMetric(checks.DataKeyPrecisionSeconds, watchReadingLabelPrecision, watchReadingClockPrecisionDecimals, watchReadingUnitSeconds).
		addMetric(checks.DataKeyRootDelayMS, watchReadingLabelRootDelay, watchReadingClockDecimals, metrics.MetricUnitMilliseconds).
		addMetric(checks.DataKeyRootDispersionMS, watchReadingLabelRootDispersion, watchReadingClockDecimals, metrics.MetricUnitMilliseconds).
		addString(checks.DataKeyReferenceID, watchReadingLabelReferenceID).
		addString(checks.DataKeySynchronized, watchReadingLabelSynchronized).
		addMetric(checks.DataKeySkewPPM, watchReadingLabelSkew, watchReadingClockDecimals, watchReadingUnitPPM).
		addMetric(checks.DataKeyFrequencyPPM, watchReadingLabelFrequency, watchReadingClockDecimals, watchReadingUnitPPM).
		addInt(checks.DataKeySourcesOnline, watchReadingLabelSourcesOnline).
		addInt(checks.DataKeySourcesUnresolved, watchReadingLabelSourcesUnresolved).
		addMetric(checks.DataKeyReferenceAgeSecs, watchReadingLabelReferenceAge, watchReadingWholeDecimals, watchReadingUnitSeconds).
		readings()
}

func connCheckReadings(data map[string]any) []web.WatchReading {
	return readingsFrom(data).
		addString(checks.DataKeyHost, watchReadingLabelHost).
		addInt(checks.DataKeyPort, watchReadingLabelPort).
		addString(checks.DataKeySocket, watchReadingLabelSocket).
		addString(checks.DataKeyProtocol, watchReadingLabelProtocol).
		addString(checks.DataKeyVersion, watchReadingLabelVersion).
		addIntMetric(checks.DataKeyLatencyMS, watchReadingLabelLatency, metrics.MetricUnitMilliseconds).
		readings()
}

func dbusCheckReadings(data map[string]any) []web.WatchReading {
	out := connCheckReadings(data)
	return append(out, readingsFrom(data).
		addString(checks.DataKeyDBusAddress, watchReadingLabelAddress).
		addString(checks.DataKeyDBusBusID, watchReadingLabelBusID).
		addString(checks.DataKeyDBusUniqueName, watchReadingLabelUniqueName).
		addString(checks.DataKeyDBusBusName, watchReadingLabelBusName).
		addString(checks.DataKeyDBusObjectPath, watchReadingLabelObjectPath).
		addString(checks.DataKeyDBusOwner, watchReadingLabelOwner).
		addString(checks.DataKeyDBusActivatable, watchReadingLabelDBusActivatable).
		addString(checks.DataKeyDBusProbe, watchReadingLabelDBusProbe).
		addString(checks.DataKeyDBusInterface, watchReadingLabelDBusInterface).
		addString(checks.DataKeyDBusProperty, watchReadingLabelProperty).
		addString(checks.DataKeyDBusPropertyValue, watchReadingLabelValue).
		readings()...)
}

func redisCheckReadings(data map[string]any) []web.WatchReading {
	out := connCheckReadings(data)
	return append(out, readingsFrom(data).
		addIntMetric(checks.DataKeyConnectedClients, watchReadingLabelConnections, metrics.MetricUnitConnections).
		readings()...)
}

func sshIdleCheckReadings(data map[string]any) []web.WatchReading {
	out := metricCheckReadings(checks.CheckTypeSSHIdle, data)
	return append(out, readingsFrom(data).addDurationSeconds(checks.DataKeyOldestIdleSeconds, watchReadingLabelOldestIdle).readings()...)
}

func httpCheckReadings(data map[string]any) []web.WatchReading {
	out := connCheckReadings(data)
	if v, ok := cfgval.Int(data[checks.DataKeyStatus]); ok {
		out = append(out, web.WatchReading{Field: checks.DataKeyStatus, Label: watchReadingLabelStatus, Value: strconv.Itoa(v)})
	}
	return out
}

func resourceCheckReadings(checkType string, data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).
		addString(checks.DataKeyPath, watchReadingLabelPath).
		addMetric(checks.DataKeyUsedPct, watchReadingLabelUsed, watchReadingDefaultMetricDecimals, metrics.MetricUnitPercent).
		addBytes(checks.DataKeyUsedBytes, watchReadingLabelUsedBytes).
		addBytes(checks.DataKeyFreeBytes, watchReadingLabelFreeBytes).
		addBytes(checks.DataKeyAvailableBytes, watchReadingLabelAvailable)
	if checkType == checks.CheckTypeLoad {
		rb.addMetric(checks.DataKeyValue, watchReadingLabelLoad, watchReadingDefaultMetricDecimals, "")
	}
	return rb.readings()
}

// pressureFieldLabels maps PSI data fields to their dashboard labels.
var pressureFieldLabels = map[string]string{
	checks.PressureFieldSomeAvg10:  watchReadingLabelSomeAvg10,
	checks.PressureFieldSomeAvg60:  watchReadingLabelSomeAvg60,
	checks.PressureFieldSomeAvg300: watchReadingLabelSomeAvg300,
	checks.PressureFieldFullAvg10:  watchReadingLabelFullAvg10,
	checks.PressureFieldFullAvg60:  watchReadingLabelFullAvg60,
	checks.PressureFieldFullAvg300: watchReadingLabelFullAvg300,
}

func pressureCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).addString(checks.DataKeyResource, watchReadingLabelResource)
	for _, field := range checks.PressurePredFields {
		label := pressureFieldLabels[field]
		rb.addMetric(field, label, watchReadingDefaultMetricDecimals, metrics.MetricUnitPercent)
	}
	return rb.addMetric(checks.DataKeyValue, watchReadingLabelValue, watchReadingDefaultMetricDecimals, metrics.MetricUnitPercent).readings()
}

// diskioCheckReadings formats rates with the same precision as the check's own
// summary message: whole bytes per second, tenths of a millisecond for await.
func diskioCheckReadings(data map[string]any) []web.WatchReading {
	// The device state carries the "missing" marker a dead disk publishes in
	// place of its rates, so it must survive into the readings the dashboard
	// reads for its state column.
	return readingsFrom(data).
		addString(checks.DataKeyDevice, watchReadingLabelDevice).
		addString(checks.DataKeyBus, watchReadingLabelBus).
		addString(checks.DataKeyDeviceState, watchReadingLabelState).
		addDeviceIdentity().
		addMetrics(diskIOReadingMetrics).
		addLastKnown(diskIOReadingMetrics).
		readings()
}

// diskIOReadingMetrics are the rows a disk I/O sample renders: the graph
// catalog's own rate metrics (one label and precision per metric, wherever it
// is shown) plus the cumulative totals, which close the question a window of
// zeroes leaves open: whether the device is merely idle or has never been used.
var diskIOReadingMetrics = append(checks.GraphMetrics(checks.CheckTypeDiskIO),
	checks.GraphMetric{Key: checks.DiskIOFieldReadTotalBytes, Label: watchReadingLabelReadTotal, Unit: metrics.MetricUnitBytes},
	checks.GraphMetric{Key: checks.DiskIOFieldWriteTotalBytes, Label: watchReadingLabelWriteTotal, Unit: metrics.MetricUnitBytes},
)

// sensorsCheckReadings prepends the matching-input count and the configured
// chip/label filters to the graphable sensor aggregates.
func sensorsCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).
		addInt(checks.DataKeyInputs, watchReadingLabelInputs).
		addString(checks.DataKeyChip, watchReadingLabelChipFilter).
		addString(checks.DataKeyLabel, watchReadingLabelLabelFilter)
	return append(rb.readings(), metricCheckReadings(checks.CheckTypeSensors, data)...)
}

func metricCheckReadings(checkType string, data map[string]any) []web.WatchReading {
	graphMetrics := checks.GraphMetrics(checkType)
	return readingsFrom(data).
		addString(checks.DataKeyDevice, watchReadingLabelDevice).
		addString(checks.DataKeyBus, watchReadingLabelBus).
		addString(checks.DataKeyResult, watchReadingLabelResult).
		addString(checks.DataKeyDeviceState, watchReadingLabelState).
		addString(checks.DataKeyHealth, watchReadingLabelHealth).
		addDeviceIdentity().
		addMetrics(graphMetrics).
		addLastKnown(graphMetrics).
		readings()
}

func hardwareRAIDCheckReadings(data map[string]any) []web.WatchReading {
	rb := readingsFrom(data).
		addString(checks.DataKeyHealth, watchReadingLabelHealth).
		addInt(checks.DataKeyHardwareRAIDControllers, "Controllers").
		addInt(checks.DataKeyHardwareRAIDVolumes, "Volumes").
		addInt(checks.DataKeyHardwareRAIDDrives, "Drives").
		addInt(checks.DataKeyHardwareRAIDEnclosures, "Enclosures").
		addInt(checks.DataKeyHardwareRAIDCaches, "Caches").
		addInt(checks.DataKeyHardwareRAIDBatteries, "Batteries/capacitors").
		addMetric(checks.SmartFieldTemperature, "Maximum temperature", watchReadingDefaultMetricDecimals, metrics.MetricUnitCelsius).
		addInt(checks.DataKeyHardwareRAIDMediaErrors, "Media errors").
		addInt(checks.DataKeyHardwareRAIDOtherErrors, "Other errors").
		addInt(checks.DataKeyHardwareRAIDPredictiveFailures, "Predictive failures").
		addInt(checks.DataKeyHardwareRAIDSMARTAlerts, "SMART alerts").
		addInt(checks.DataKeyHardwareRAIDCorrectableErrors, "Correctable errors").
		addInt(checks.DataKeyHardwareRAIDUncorrectableErrors, "Uncorrectable errors")
	if operation := cfgval.String(data[checks.DataKeyRaidOperation]); operation != "" {
		rb.add(checks.DataKeyRaidOperation, "RAID operation", operation)
	}
	rb.addMetric(checks.DataKeyRaidProgressPct, "RAID progress", watchReadingProgressDecimals, metrics.MetricUnitPercent)
	if issues := cfgval.StringList(data[checks.DataKeyHardwareRAIDIssues]); len(issues) > 0 {
		rb.add(checks.DataKeyHardwareRAIDIssues, "Issues", strings.Join(issues, readingSummarySeparator))
	}
	if advisories := cfgval.StringList(data[checks.DataKeyHardwareRAIDAdvisories]); len(advisories) > 0 {
		rb.add(checks.DataKeyHardwareRAIDAdvisories, "Advisories", strings.Join(advisories, readingSummarySeparator))
	}
	readings := rb.readings()
	readings = appendHardwareRAIDDetails(readings, data[checks.DataKeyHardwareRAIDControllerDetails], "controller", "Controller ", hardwareRAIDControllerReading)
	readings = appendHardwareRAIDDetails(readings, data[checks.DataKeyHardwareRAIDCacheDetails], "cache", "Cache ", hardwareRAIDCacheReading)
	readings = appendHardwareRAIDDetails(readings, data[checks.DataKeyHardwareRAIDVolumeDetails], "volume", "Volume ", hardwareRAIDVolumeReading)
	readings = appendHardwareRAIDDetails(readings, data[checks.DataKeyHardwareRAIDDriveDetails], "drive", "Drive ", hardwareRAIDDriveReading)
	return readings
}

func appendHardwareRAIDDetails[T any](out []web.WatchReading, raw any, kind, label string, render func(T) (string, string)) []web.WatchReading {
	for _, detail := range checks.DecodeDataSlice[T](raw) {
		id, value := render(detail)
		out = append(out, web.WatchReading{Field: hardwareRAIDReadingField(kind, id), Label: label + id, Value: value})
	}
	return out
}

func hardwareRAIDControllerReading(detail checks.HardwareRAIDControllerStatus) (string, string) {
	return detail.ID, hardwareRAIDReadingParts(
		detail.State, detail.Model,
		hardwareRAIDBytesPart("memory", detail.MemoryBytes),
		hardwareRAIDBytesPart("cache", detail.CacheBytes),
		hardwareRAIDTextPart("firmware", detail.Firmware),
		hardwareRAIDTextPart("serial", detail.SerialNumber),
		detail.Interface, detail.Driver,
		hardwareRAIDTemperaturePart(detail.Temperature),
	)
}

func hardwareRAIDCacheReading(detail checks.HardwareRAIDCacheStatus) (string, string) {
	return detail.ID, hardwareRAIDReadingParts(
		detail.State, detail.Model,
		hardwareRAIDBytesPart("size", detail.SizeBytes),
		hardwareRAIDBytesPart("available", detail.AvailableBytes),
		detail.Protection,
		hardwareRAIDTemperaturePart(detail.Temperature),
	)
}

func hardwareRAIDVolumeReading(detail checks.HardwareRAIDVolumeStatus) (string, string) {
	operation := detail.Operation
	if detail.HasProgress {
		operation = fmt.Sprintf("%s %.1f%%", operation, detail.ProgressPct)
	}
	return detail.ID, hardwareRAIDReadingParts(
		detail.State, detail.RAIDLevel,
		hardwareRAIDBytesPart("size", detail.SizeBytes),
		hardwareRAIDTextPart("device", detail.OSDevice),
		hardwareRAIDTextPart("name", detail.Name),
		hardwareRAIDTextPart("access", detail.Access),
		hardwareRAIDTextPart("cache", detail.CachePolicy),
		operation,
	)
}

func hardwareRAIDDriveReading(detail checks.HardwareRAIDDriveStatus) (string, string) {
	smart := "controller SMART OK"
	if detail.SMARTAlert {
		smart = "controller SMART alert"
	}
	operation := detail.Operation
	if detail.HasProgress {
		operation = fmt.Sprintf("%s %.1f%%", operation, detail.ProgressPct)
	}
	return detail.ID, hardwareRAIDReadingParts(
		detail.State, detail.MediaType, detail.Interface,
		hardwareRAIDBytesPart("size", detail.SizeBytes),
		detail.Model,
		hardwareRAIDTextPart("serial", detail.SerialNumber),
		hardwareRAIDTextPart("firmware", detail.Firmware),
		hardwareRAIDTemperaturePart(detail.Temperature), smart,
		fmt.Sprintf("media errors %d", detail.MediaErrors),
		fmt.Sprintf("other errors %d", detail.OtherErrors),
		fmt.Sprintf("predictive failures %d", detail.PredictiveFailures),
		operation,
	)
}

func hardwareRAIDReadingParts(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, readingSummarySeparator)
}

func hardwareRAIDBytesPart(label string, value uint64) string {
	if value == 0 {
		return ""
	}
	return label + " " + checks.HumanizeSignedBytes(uintToInt64(value))
}

func hardwareRAIDTextPart(label, value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return label + " " + strings.TrimSpace(value)
}

func hardwareRAIDTemperaturePart(value float64) string {
	if value == 0 {
		return ""
	}
	return watchReadingMetricValue(value, watchReadingDefaultMetricDecimals, metrics.MetricUnitCelsius)
}

func hardwareRAIDReadingField(kind, id string) string {
	var field strings.Builder
	field.WriteString("raid_")
	field.WriteString(kind)
	field.WriteByte('_')
	previousUnderscore := false
	for _, char := range strings.ToLower(id) {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			field.WriteRune(char)
			previousUnderscore = false
		} else if !previousUnderscore {
			field.WriteByte('_')
			previousUnderscore = true
		}
	}
	return strings.TrimSuffix(field.String(), "_")
}

// smartCheckReadings renders one drive's SMART report: what the disk is, what
// its health verdict and attributes say, and — when smartctl could not reach it
// — what it last said before it went quiet. Identity comes first among the
// static rows because a failed drive's first question is which one to pull.
func smartCheckReadings(data map[string]any) []web.WatchReading {
	graphMetrics := checks.GraphMetrics(checks.CheckTypeSmart)
	return readingsFrom(data).
		addString(checks.DataKeyDevice, watchReadingLabelDevice).
		addString(checks.DataKeyBus, watchReadingLabelBus).
		// A manual probe starts a self-test rather than sampling one, and says so
		// through DataKeyResult; the scheduled cycle never sets it.
		addString(checks.DataKeyResult, watchReadingLabelResult).
		addString(checks.DataKeyDeviceState, watchReadingLabelState).
		addMetric(checks.DataKeyProgressPct, watchReadingLabelProgress, watchReadingProgressDecimals, metrics.MetricUnitPercent).
		addString(checks.DataKeyHealth, watchReadingLabelHealth).
		addDeviceIdentity().
		addMetrics(graphMetrics).
		addInt(checks.DataKeyPowerCycles, watchReadingLabelPowerCycles).
		addString(checks.DataKeySelfTest, watchReadingLabelSelfTest).
		addLastKnown(graphMetrics).
		readings()
}

// metricValueCheckReadings surfaces the value a `metric` check observed and
// compared, labelled by the metric name, so a metric watch/check shows its
// measured reading (e.g. "cpu 82%") instead of only its event message. The
// value/unit are present only when the source reading resolved a numeric value,
// so a metric that was unavailable yields no reading row.
func metricValueCheckReadings(data map[string]any) []web.WatchReading {
	label := cfgval.String(data[checks.DataKeyMetric])
	if label == "" {
		label = watchReadingLabelValue
	}
	unit := cfgval.String(data[checks.DataKeyUnit])
	return readingsFrom(data).
		addMetric(checks.DataKeyValue, label, watchReadingDefaultMetricDecimals, unit).
		readings()
}
