package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
	"sermo/internal/output"
	"sermo/internal/severity"
)

const (
	hardwareRAIDHealthOK         = "ok"
	hardwareRAIDHealthWarning    = "warning"
	hardwareRAIDHealthError      = "error"
	hardwareRAIDOperationRebuild = "rebuild"
	hardwareRAIDDetailDrive      = "drive"
	hardwareRAIDDetailVolume     = "volume"
	hardwareRAIDIssueLimit       = 3
	regexpCaptureMatchLen        = 2
	hardwareRAIDSizeFieldParts   = 2

	storCLIControllerArgs = "/call show all J"
	storCLIDrivesArgs     = "/call/eall/sall show all J"
	storCLIRebuildArgs    = "/call/eall/sall show rebuild J"
	storCLIVolumesArgs    = "/call/vall show all J"

	ssaCLIConfigDetailArgs = "ctrl all show config detail"
)

var (
	temperatureCPattern = regexp.MustCompile(`(?i)(-?\d+(?:\.\d+)?)\s*C(?:\b|\s|\()`)
	percentagePattern   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*%`)
	// ssaCLIControllerPattern is a controller header ("<model> in Slot <n>",
	// optionally followed by "(Embedded)" or a mode). Matching the shape rather
	// than "Smart Array" keeps HBAs and controllers named otherwise.
	ssaCLIControllerPattern = regexp.MustCompile(`^(.+?)\s+in Slot\s+(\S+)`)
)

// HardwareRAIDControllerStatus is one controller returned by StorCLI or SSA
// CLI. MemoryBytes is the controller's on-board RAM; CacheBytes is the portion
// currently assigned to firmware/cache operation when the utility reports it.
type HardwareRAIDControllerStatus struct {
	ID           string
	Model        string
	SerialNumber string
	Firmware     string
	Interface    string
	Driver       string
	State        string
	MemoryBytes  uint64
	CacheBytes   uint64
	Temperature  float64
}

// HardwareRAIDCacheStatus is one controller cache or cache-protection module.
type HardwareRAIDCacheStatus struct {
	ID             string
	Controller     string
	Model          string
	State          string
	Protection     string
	SizeBytes      uint64
	AvailableBytes uint64
	Temperature    float64
}

// HardwareRAIDVolumeStatus is one hardware virtual/logical drive.
type HardwareRAIDVolumeStatus struct {
	ID          string
	Controller  string
	Array       string
	Name        string
	State       string
	RAIDLevel   string
	Access      string
	CachePolicy string
	OSDevice    string
	SizeBytes   uint64
	Operation   string
	ProgressPct float64
	HasProgress bool
}

// HardwareRAIDDriveStatus is one physical drive as observed by its controller.
// SMARTAlert is the controller passthrough verdict, not smartctl run against a
// virtual volume exposed to Linux.
type HardwareRAIDDriveStatus struct {
	ID                 string
	Controller         string
	State              string
	MediaType          string
	Interface          string
	Model              string
	SerialNumber       string
	Firmware           string
	SizeBytes          uint64
	Temperature        float64
	MediaErrors        int
	OtherErrors        int
	PredictiveFailures int
	SMARTAlert         bool
	Operation          string
	ProgressPct        float64
	HasProgress        bool
}

// hardwareRAIDCheck runs one vendor CLI in its read-only reporting mode. It
// represents controller hardware as a host watch: neither utility is a daemon,
// and no command in this check changes controller configuration or state.
//
// Findings come in two grades. A state finding — a degraded controller, cache,
// battery, volume or drive, an inaccessible or inconsistent volume, unfinished
// parity or rebuild work, a drive's own SMART alert — is an outage. A counter
// finding — media, other or predictive error counts, unrecoverable media
// errors on a volume whose status is still OK, the operator's temperature
// predicate — is an advisory: the array still serves, a member is wearing.
// Advisories alone read health "warning" and grade the result a warning unless
// the check declares `severity:`; any outage reads "error".
type hardwareRAIDCheck struct {
	base
	runner execx.Runner
	binary string
	tool   string
	preds  []levelPred
}

type hardwareRAIDObservation struct {
	Enclosures int
	Batteries  int

	MediaErrors         int
	OtherErrors         int
	PredictiveFailures  int
	SMARTAlerts         int
	CorrectableErrors   int
	UncorrectableErrors int
	MaxTemperature      float64
	// HasTemperature tells a real 0 °C reading apart from a tool that reported
	// no temperature at all.
	HasTemperature bool
	Operation      string
	ProgressPct    float64
	HasProgress    bool

	ControllerDetails []HardwareRAIDControllerStatus
	CacheDetails      []HardwareRAIDCacheStatus
	VolumeDetails     []HardwareRAIDVolumeStatus
	DriveDetails      []HardwareRAIDDriveStatus

	Issues     []string // every finding, outages first come as they were parsed
	Advisories []string // the subset of Issues that are counters, not states
	seen       map[string]struct{}
}

func (c hardwareRAIDCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()

	var observation hardwareRAIDObservation
	var err error
	switch c.tool {
	case CheckTypeStorCLI:
		observation, err = c.runStorCLI(ctx)
	case CheckTypeSSACLI:
		observation, err = c.runSSACLI(ctx)
	}
	if err != nil {
		return c.unavailableResult(c.tool+": "+err.Error(), run.start)
	}
	if len(observation.ControllerDetails) == 0 {
		observation.addIssue("no controller found")
	}
	// A controller that reports no temperature has no reading to judge: the
	// predicate sees an unknown value and does not hold.
	temperatures := map[string]float64{}
	if observation.HasTemperature {
		temperatures[fieldTemperature] = observation.MaxTemperature
	}
	if len(c.preds) > 0 && levelPredsHold(c.preds, temperatures) {
		observation.addAdvisory(fmt.Sprintf("maximum temperature %s exceeds configured threshold", formatCelsius(observation.MaxTemperature)))
	}

	health := observation.health()
	message := observation.message(c.tool, health)
	result := c.result(health == hardwareRAIDHealthOK, message, run.start)
	if c.severity == "" && health == hardwareRAIDHealthWarning {
		result.Severity = severity.Warning
	}
	result.Data = observation.data(health)
	return result
}

func (c hardwareRAIDCheck) runStorCLI(ctx context.Context) (hardwareRAIDObservation, error) {
	controller, err := runReadOnlyCommand(ctx, c.runner, c.binary, 0, "", strings.Fields(storCLIControllerArgs)...)
	if err != nil {
		return hardwareRAIDObservation{}, fmt.Errorf("controller report: %w", err)
	}
	drives, err := runReadOnlyCommand(ctx, c.runner, c.binary, 0, "", strings.Fields(storCLIDrivesArgs)...)
	if err != nil {
		return hardwareRAIDObservation{}, fmt.Errorf("drive report: %w", err)
	}
	// Older StorCLI variants return a failing command status when no drive is
	// rebuilding. Rebuild progress enriches the observation but must not make an
	// otherwise valid controller unavailable, so this fourth read-only report is
	// deliberately optional.
	rebuild, _ := runReadOnlyCommand(ctx, c.runner, c.binary, 0, "", strings.Fields(storCLIRebuildArgs)...)
	volumes, err := runReadOnlyCommand(ctx, c.runner, c.binary, 0, "", strings.Fields(storCLIVolumesArgs)...)
	if err != nil {
		return hardwareRAIDObservation{}, fmt.Errorf("volume report: %w", err)
	}
	return parseStorCLIReports(controller, drives, volumes, rebuild)
}

func (c hardwareRAIDCheck) runSSACLI(ctx context.Context) (hardwareRAIDObservation, error) {
	stdout, err := runReadOnlyCommand(ctx, c.runner, c.binary, 0, "", strings.Fields(ssaCLIConfigDetailArgs)...)
	if err != nil {
		return hardwareRAIDObservation{}, fmt.Errorf("configuration detail: %w", err)
	}
	return parseSSACLIReport(stdout)
}

// runReadOnlyCommand runs a status command and normalizes its execution
// failure without interpreting the tool's successful output. exitPrefix keeps
// callers that name their subcommand in exit diagnostics compatible.
func runReadOnlyCommand(ctx context.Context, runner execx.Runner, binary string, timeout time.Duration, exitPrefix string, args ...string) (string, error) {
	result, runErr := runner.Run(ctx, binary, args...)
	if result.ExitCode == execx.ExitCodeRunFailure {
		return "", errors.New(execx.OperatorFailureOr(runErr, result, timeout, execx.CommandDidNotStart))
	}
	if result.ExitCode != execx.ExitCodeSuccess {
		detail := output.FirstNonEmptyLine(result.Stderr)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		if detail == "" {
			detail = "no diagnostic output"
		}
		if exitPrefix != "" {
			return "", fmt.Errorf("%s: exit %d: %s", exitPrefix, result.ExitCode, detail)
		}
		return "", fmt.Errorf("exit %d: %s", result.ExitCode, detail)
	}
	return result.Stdout, nil
}

// addIssue records an outage finding: a component whose state is not OK.
func (o *hardwareRAIDObservation) addIssue(issue string) { o.note(issue) }

// addAdvisory records a counter finding on a component whose state is still
// OK. It is listed among the issues, so the message and the issues reading stay
// complete, and remembered as an advisory so it grades the sample a warning.
func (o *hardwareRAIDObservation) addAdvisory(issue string) {
	if o.note(issue) {
		o.Advisories = append(o.Advisories, strings.TrimSpace(issue))
	}
}

// note appends one deduplicated finding and reports whether it was new.
func (o *hardwareRAIDObservation) note(issue string) bool {
	issue = strings.TrimSpace(issue)
	if issue == "" {
		return false
	}
	if o.seen == nil {
		o.seen = make(map[string]struct{})
	}
	if _, exists := o.seen[issue]; exists {
		return false
	}
	o.seen[issue] = struct{}{}
	o.Issues = append(o.Issues, issue)
	return true
}

// health folds the findings: any outage is an error, advisories alone are a
// warning, and nothing at all is ok.
func (o *hardwareRAIDObservation) health() string {
	switch {
	case len(o.Issues) > len(o.Advisories):
		return hardwareRAIDHealthError
	case len(o.Advisories) > 0:
		return hardwareRAIDHealthWarning
	default:
		return hardwareRAIDHealthOK
	}
}

func (o *hardwareRAIDObservation) addTemperature(value any) (float64, bool) {
	temperature, ok := hardwareRAIDNumber(value)
	if !ok {
		return 0, false
	}
	if !o.HasTemperature || temperature > o.MaxTemperature {
		o.MaxTemperature, o.HasTemperature = temperature, true
	}
	return temperature, true
}

func (o *hardwareRAIDObservation) noteOperation(operation string, progress float64, hasProgress bool) {
	operation = normalizedRAIDOperation(operation)
	if operation == "" {
		return
	}
	if o.Operation == "" {
		o.Operation = operation
	}
	if hasProgress && (!o.HasProgress || progress < o.ProgressPct) {
		o.ProgressPct = progress
		o.HasProgress = true
	}
}

func (o *hardwareRAIDObservation) message(tool, health string) string {
	var maxTemperature string
	if o.HasTemperature {
		maxTemperature = formatCelsius(o.MaxTemperature)
	}
	message := fmt.Sprintf("%s: health=%s controllers=%d volumes=%d drives=%d caches=%d batteries=%d max_temperature=%s",
		tool, health, len(o.ControllerDetails), len(o.VolumeDetails), len(o.DriveDetails), len(o.CacheDetails), o.Batteries, orUnknown(maxTemperature))
	if len(o.Issues) > 0 {
		issues := slices.Clone(o.Issues)
		slices.Sort(issues)
		message += "; " + strings.Join(issues[:min(len(issues), hardwareRAIDIssueLimit)], "; ")
		if len(issues) > hardwareRAIDIssueLimit {
			message += fmt.Sprintf("; and %d more", len(issues)-hardwareRAIDIssueLimit)
		}
	}
	return message
}

func (o *hardwareRAIDObservation) data(health string) map[string]any {
	data := map[string]any{
		DataKeyHealth:                          health,
		DataKeyHardwareRAIDControllers:         len(o.ControllerDetails),
		DataKeyHardwareRAIDVolumes:             len(o.VolumeDetails),
		DataKeyHardwareRAIDDrives:              len(o.DriveDetails),
		DataKeyHardwareRAIDEnclosures:          o.Enclosures,
		DataKeyHardwareRAIDCaches:              len(o.CacheDetails),
		DataKeyHardwareRAIDBatteries:           o.Batteries,
		DataKeyHardwareRAIDMediaErrors:         o.MediaErrors,
		DataKeyHardwareRAIDOtherErrors:         o.OtherErrors,
		DataKeyHardwareRAIDPredictiveFailures:  o.PredictiveFailures,
		DataKeyHardwareRAIDSMARTAlerts:         o.SMARTAlerts,
		DataKeyHardwareRAIDCorrectableErrors:   o.CorrectableErrors,
		DataKeyHardwareRAIDUncorrectableErrors: o.UncorrectableErrors,
		DataKeyHardwareRAIDIssues:              o.Issues,
		DataKeyHardwareRAIDAdvisories:          o.Advisories,
		DataKeyHardwareRAIDControllerDetails:   o.ControllerDetails,
		DataKeyHardwareRAIDCacheDetails:        o.CacheDetails,
		DataKeyHardwareRAIDVolumeDetails:       o.VolumeDetails,
		DataKeyHardwareRAIDDriveDetails:        o.DriveDetails,
	}
	if o.Operation != "" {
		data[DataKeyRaidOperation] = o.Operation
	}
	if o.HasProgress {
		data[DataKeyRaidProgressPct] = o.ProgressPct
	}
	if o.HasTemperature {
		data[SmartFieldTemperature] = o.MaxTemperature
	}
	return data
}

func formatCelsius(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64) + "C"
}

type storCLIEnvelope struct {
	Controllers []storCLIController
}

type storCLIController struct {
	CommandStatus storCLICommandStatus
	ResponseData  map[string]json.RawMessage
	ResponseRows  []map[string]any
}

type storCLICommandStatus struct {
	Controller  int
	Status      string
	Description string
}

func parseStorCLIReports(controllerJSON, drivesJSON, volumesJSON, rebuildJSON string) (hardwareRAIDObservation, error) {
	controller, err := parseStorCLIEnvelope("controller", controllerJSON)
	if err != nil {
		return hardwareRAIDObservation{}, err
	}
	drives, err := parseStorCLIEnvelope("drive", drivesJSON)
	if err != nil {
		return hardwareRAIDObservation{}, err
	}
	volumes, err := parseStorCLIEnvelope("volume", volumesJSON)
	if err != nil {
		return hardwareRAIDObservation{}, err
	}

	var observation hardwareRAIDObservation
	parseStorCLIControllers(controller, &observation)
	parseStorCLIDrives(drives, &observation)
	parseStorCLIVolumes(volumes, &observation)
	if strings.TrimSpace(rebuildJSON) != "" {
		if rebuild, parseErr := parseStorCLIEnvelope("rebuild", rebuildJSON); parseErr == nil {
			parseStorCLIRebuild(rebuild, &observation)
		}
	}
	return observation, nil
}

func parseStorCLIEnvelope(label, raw string) (storCLIEnvelope, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		return storCLIEnvelope{}, fmt.Errorf("parse %s JSON: %w", label, err)
	}
	var controllers []map[string]json.RawMessage
	if value := document["Controllers"]; value != nil {
		if err := json.Unmarshal(value, &controllers); err != nil {
			return storCLIEnvelope{}, fmt.Errorf("parse %s controllers: %w", label, err)
		}
	}
	envelope := storCLIEnvelope{Controllers: make([]storCLIController, 0, len(controllers))}
	for _, rawController := range controllers {
		var command map[string]any
		if value := rawController["Command Status"]; value != nil {
			if err := json.Unmarshal(value, &command); err != nil {
				return storCLIEnvelope{}, fmt.Errorf("parse %s command status: %w", label, err)
			}
		}
		var responseData map[string]json.RawMessage
		var responseRows []map[string]any
		if value := rawController["Response Data"]; value != nil {
			if err := json.Unmarshal(value, &responseData); err != nil {
				if rowsErr := json.Unmarshal(value, &responseRows); rowsErr != nil {
					return storCLIEnvelope{}, fmt.Errorf("parse %s response data: %w", label, err)
				}
			}
		}
		envelope.Controllers = append(envelope.Controllers, storCLIController{
			CommandStatus: storCLICommandStatus{
				Controller:  integerValue(command["Controller"]),
				Status:      stringValue(command["Status"]),
				Description: stringValue(command["Description"]),
			},
			ResponseData: responseData,
			ResponseRows: responseRows,
		})
	}
	return envelope, nil
}

func parseStorCLIControllers(envelope storCLIEnvelope, observation *hardwareRAIDObservation) {
	for _, controller := range envelope.Controllers {
		id := fmt.Sprintf("c%d", controller.CommandStatus.Controller)
		checkStorCLICommandStatus(id, controller.CommandStatus.Status, controller.CommandStatus.Description, observation)

		status := storCLIMap(controller.ResponseData["Status"])
		state := stringValue(status["Controller Status"])
		if !hardwareRAIDStateOK(state, "optimal", "ok") {
			observation.addIssue(fmt.Sprintf("controller %s state %s", id, orUnknown(state)))
		}
		correctable := integerValue(status["Memory Correctable Errors"])
		uncorrectable := integerValue(status["Memory Uncorrectable Errors"])
		observation.CorrectableErrors += correctable
		observation.UncorrectableErrors += uncorrectable
		if correctable > 0 {
			observation.addIssue(fmt.Sprintf("controller %s correctable memory errors %d", id, correctable))
		}
		if uncorrectable > 0 {
			observation.addIssue(fmt.Sprintf("controller %s uncorrectable memory errors %d", id, uncorrectable))
		}
		for _, finding := range []struct{ key, message string }{
			{"Any Offline VD Cache Preserved", "has offline virtual-drive cache preserved"},
			{"Controller has booted into safe mode", "booted into safe mode"},
			{"Controller shutdown required", "requires shutdown"},
		} {
			if yesValue(status[finding.key]) {
				observation.addIssue("controller " + id + " " + finding.message)
			}
		}

		basics := storCLIMap(controller.ResponseData["Basics"])
		version := storCLIMap(controller.ResponseData["Version"])
		hardware := storCLIMap(controller.ResponseData["HwCfg"])
		detail := HardwareRAIDControllerStatus{
			ID:           id,
			Model:        stringValue(basics["Model"]),
			SerialNumber: stringValue(basics["Serial Number"]),
			Firmware:     firstHardwareRAIDValue(version, "Firmware Version", "Firmware Package Build"),
			Interface:    firstHardwareRAIDValue(basics, "PCI Address", "Bus Interface"),
			Driver:       stringValue(version["Driver Name"]),
			State:        state,
			MemoryBytes:  hardwareRAIDBytes(hardware["On Board Memory Size"]),
			CacheBytes:   hardwareRAIDBytesWithUnit(hardware["Current Size of FW Cache (MB)"], "MB"),
		}
		for key, value := range hardware {
			if strings.Contains(strings.ToLower(key), "temperature") {
				if temperature, ok := observation.addTemperature(value); ok && temperature > detail.Temperature {
					detail.Temperature = temperature
				}
			}
		}
		observation.ControllerDetails = append(observation.ControllerDetails, detail)
		if detail.CacheBytes > 0 {
			observation.CacheDetails = append(observation.CacheDetails, HardwareRAIDCacheStatus{
				ID:         id + "/firmware",
				Controller: id,
				State:      state,
				SizeBytes:  detail.CacheBytes,
			})
		}
		parseStorCLIStateList(id, "enclosure", controller.ResponseData["Enclosure LIST"], []string{"ok", "optimal"}, &observation.Enclosures, observation)
		parseStorCLIEnergyStores(id, "cache", controller.ResponseData["Cachevault_Info"], observation)
		parseStorCLIEnergyStores(id, "battery", controller.ResponseData["BBU_Info"], observation)
	}
}

func parseStorCLIDrives(envelope storCLIEnvelope, observation *hardwareRAIDObservation) {
	for _, controller := range envelope.Controllers {
		id := fmt.Sprintf("c%d", controller.CommandStatus.Controller)
		checkStorCLICommandStatus(id, controller.CommandStatus.Status, controller.CommandStatus.Description, observation)
		for _, key := range slices.Sorted(maps.Keys(controller.ResponseData)) {
			raw := controller.ResponseData[key]
			if !strings.HasPrefix(key, "Drive /") || strings.HasSuffix(key, " - Detailed Information") {
				continue
			}
			var rows []map[string]any
			if json.Unmarshal(raw, &rows) != nil {
				continue
			}
			for _, row := range rows {
				parseStorCLIDriveRow(id, strings.TrimPrefix(key, "Drive /"), row, observation)
			}
		}
		// Detailed attributes deliberately run after the summary table. Both are
		// JSON object members and therefore unordered; the detail section may omit
		// media type while still supplying the more precise raw capacity.
		for _, key := range slices.Sorted(maps.Keys(controller.ResponseData)) {
			raw := controller.ResponseData[key]
			if strings.HasSuffix(key, " - Detailed Information") {
				parseStorCLIDriveDetail(raw, observation)
			}
		}
	}
}

func parseStorCLIDriveRow(controller, drive string, row map[string]any, observation *hardwareRAIDObservation) {
	state := stringValue(row["State"])
	if !hardwareRAIDStateOK(state, "onln", "ugood", "ghs", "dhs", "jbod") {
		observation.addIssue(fmt.Sprintf("drive %s state %s", drive, orUnknown(state)))
	}
	detail := observation.storCLIDrive(controller, drive)
	detail.State = state
	detail.MediaType = firstHardwareRAIDValue(row, "Med", "Media Type")
	detail.Interface = firstHardwareRAIDValue(row, "Intf", "Interface")
	detail.Model = stringValue(row["Model"])
	detail.SizeBytes = hardwareRAIDBytes(firstHardwareRAIDAny(row, "Size", "Raw size"))
}

func parseStorCLIDriveDetail(raw json.RawMessage, observation *hardwareRAIDObservation) {
	var sections map[string]json.RawMessage
	if json.Unmarshal(raw, &sections) != nil {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(sections)) {
		sectionRaw := sections[key]
		suffix, supported := storCLIDriveSectionSuffix(key)
		if !supported {
			continue
		}
		driveID := strings.TrimSuffix(strings.TrimPrefix(key, "Drive /"), suffix)
		detail := observation.storCLIDrive(hardwareRAIDParentID(driveID), driveID)
		section := storCLIMap(sectionRaw)
		if suffix == " Device attributes" {
			detail.SerialNumber = firstHardwareRAIDValue(section, "SN", "Serial Number")
			detail.Model = firstHardwareRAIDValue(section, "Model Number", "Model")
			detail.Firmware = firstHardwareRAIDValue(section, "Firmware Revision", "Firmware")
			if mediaType := firstHardwareRAIDValue(section, "Media Type", "Med"); mediaType != "" {
				detail.MediaType = mediaType
			}
			if detail.Interface == "" {
				detail.Interface = firstHardwareRAIDValue(section, "Interface Type", "Device Speed")
			}
			detail.SizeBytes = hardwareRAIDBytes(firstHardwareRAIDAny(section, "Raw size", "Coerced size"))
			continue
		}
		mediaErrors := integerValue(section["Media Error Count"])
		otherErrors := integerValue(section["Other Error Count"])
		predictiveFailures := integerValue(section["Predictive Failure Count"])
		detail.MediaErrors = mediaErrors
		detail.OtherErrors = otherErrors
		detail.PredictiveFailures = predictiveFailures
		observation.MediaErrors += mediaErrors
		observation.OtherErrors += otherErrors
		observation.PredictiveFailures += predictiveFailures
		if mediaErrors > 0 {
			observation.addAdvisory(fmt.Sprintf("drive %s media errors %d", driveID, mediaErrors))
		}
		if otherErrors > 0 {
			observation.addAdvisory(fmt.Sprintf("drive %s other errors %d", driveID, otherErrors))
		}
		if predictiveFailures > 0 {
			observation.addAdvisory(fmt.Sprintf("drive %s predictive failures %d", driveID, predictiveFailures))
		}
		detail.SMARTAlert = yesValue(section["S.M.A.R.T alert flagged by drive"])
		if detail.SMARTAlert {
			observation.SMARTAlerts++
			observation.addIssue("drive " + driveID + " SMART alert")
		}
		if temperature, ok := observation.addTemperature(section["Drive Temperature"]); ok {
			detail.Temperature = temperature
		}
	}
}

func parseStorCLIVolumes(envelope storCLIEnvelope, observation *hardwareRAIDObservation) {
	for _, controller := range envelope.Controllers {
		id := fmt.Sprintf("c%d", controller.CommandStatus.Controller)
		checkStorCLICommandStatus(id, controller.CommandStatus.Status, controller.CommandStatus.Description, observation)
		parseStorCLIControllerVolumes(id, controller.ResponseData, observation)
	}
}

func parseStorCLIControllerVolumes(controller string, response map[string]json.RawMessage, observation *hardwareRAIDObservation) {
	for _, key := range slices.Sorted(maps.Keys(response)) {
		raw := response[key]
		if strings.HasPrefix(key, "/"+controller+"/v") {
			parseStorCLIVolumeRows(controller, key, raw, observation)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(response)) {
		raw := response[key]
		if strings.HasPrefix(key, "VD") && strings.HasSuffix(key, " Properties") {
			parseStorCLIVolumeProperties(controller, key, raw, observation)
		}
	}
}

func parseStorCLIVolumeRows(controller, key string, raw json.RawMessage, observation *hardwareRAIDObservation) {
	var rows []map[string]any
	if json.Unmarshal(raw, &rows) != nil {
		return
	}
	for _, row := range rows {
		volumeID := strings.TrimPrefix(key, "/")
		state := stringValue(row["State"])
		access := stringValue(row["Access"])
		consistent := stringValue(row["Consist"])
		checkStorCLIVolumeState(volumeID, state, access, consistent, observation)
		array, _, _ := strings.Cut(stringValue(row["DG/VD"]), "/")
		detail := observation.storCLIVolume(controller, volumeID)
		detail.Array = array
		detail.Name = stringValue(row["Name"])
		detail.State = state
		detail.RAIDLevel = firstHardwareRAIDValue(row, "TYPE", "Type")
		detail.Access = access
		detail.CachePolicy = firstHardwareRAIDValue(row, "Cache", "Cac")
		detail.SizeBytes = hardwareRAIDBytes(row["Size"])
	}
}

func checkStorCLIVolumeState(volume, state, access, consistent string, observation *hardwareRAIDObservation) {
	if !hardwareRAIDStateOK(state, "optl", "optimal", "ok") {
		observation.addIssue(fmt.Sprintf("volume %s state %s", volume, orUnknown(state)))
	}
	if access != "" && !hardwareRAIDStateOK(access, "rw") {
		observation.addIssue(fmt.Sprintf("volume %s access %s", volume, access))
	}
	if consistent != "" && !hardwareRAIDStateOK(consistent, "yes", "na", "n/a") {
		observation.addIssue(fmt.Sprintf("volume %s consistency %s", volume, consistent))
	}
}

func parseStorCLIVolumeProperties(controller, key string, raw json.RawMessage, observation *hardwareRAIDObservation) {
	volumeNumber := strings.TrimSuffix(strings.TrimPrefix(key, "VD"), " Properties")
	detail := observation.storCLIVolume(controller, controller+"/v"+volumeNumber)
	properties := storCLIMap(raw)
	detail.OSDevice = stringValue(properties["OS Drive Name"])
	if cache := firstHardwareRAIDValue(properties, "Write Cache(initial setting)", "Disk Cache Policy"); cache != "" {
		detail.CachePolicy = cache
	}
	operation := stringValue(properties["Active Operations"])
	if hardwareRAIDStateOK(operation, "", "none", "n/a") {
		return
	}
	detail.Operation = normalizedRAIDOperation(operation)
	if progress, ok := hardwareRAIDPercentage(firstHardwareRAIDAny(properties, "Progress", "Progress%", "Percentage")); ok {
		detail.ProgressPct, detail.HasProgress = progress, true
	}
	observation.noteOperation(detail.Operation, detail.ProgressPct, detail.HasProgress)
}

func parseStorCLIRebuild(envelope storCLIEnvelope, observation *hardwareRAIDObservation) {
	for _, controller := range envelope.Controllers {
		parseStorCLIRebuildRows(controller, controller.ResponseRows, observation)
		for _, key := range slices.Sorted(maps.Keys(controller.ResponseData)) {
			raw := controller.ResponseData[key]
			if !strings.Contains(strings.ToLower(key), "rebuild") {
				continue
			}
			var rows []map[string]any
			if json.Unmarshal(raw, &rows) != nil {
				continue
			}
			parseStorCLIRebuildRows(controller, rows, observation)
		}
	}
}

func parseStorCLIRebuildRows(controller storCLIController, rows []map[string]any, observation *hardwareRAIDObservation) {
	for _, row := range rows {
		driveID := strings.TrimPrefix(firstHardwareRAIDValue(row, "Drive-ID", "Drive", "EID:Slt"), "/")
		if driveID == "" {
			continue
		}
		if !strings.HasPrefix(driveID, "c") {
			driveID = fmt.Sprintf("c%d/e%s", controller.CommandStatus.Controller, driveID)
		}
		progress, hasProgress := hardwareRAIDPercentage(firstHardwareRAIDAny(row, "Progress%", "Progress", "Percentage"))
		status := firstHardwareRAIDValue(row, "Status", "State")
		if hardwareRAIDStateOK(status, "", "not in progress", "none", "n/a") && !hasProgress {
			continue
		}
		detail := observation.storCLIDrive(hardwareRAIDParentID(driveID), driveID)
		detail.Operation = hardwareRAIDOperationRebuild
		detail.ProgressPct, detail.HasProgress = progress, hasProgress
		observation.noteOperation(detail.Operation, progress, hasProgress)
		issue := "drive " + driveID + " rebuild in progress"
		if hasProgress {
			issue += fmt.Sprintf(" %.1f%%", progress)
		}
		observation.addIssue(issue)
	}
}

func checkStorCLICommandStatus(controller, state, description string, observation *hardwareRAIDObservation) {
	if hardwareRAIDStateOK(state, "success") {
		return
	}
	issue := fmt.Sprintf("controller %s command state %s", controller, orUnknown(state))
	if description != "" && !strings.EqualFold(description, "none") {
		issue += ": " + description
	}
	observation.addIssue(issue)
}

func parseStorCLIStateList(controller, kind string, raw json.RawMessage, healthy []string, count *int, observation *hardwareRAIDObservation) {
	var rows []map[string]any
	if json.Unmarshal(raw, &rows) != nil {
		return
	}
	for index, row := range rows {
		(*count)++
		label := stringValue(row["EID"])
		if label == "" {
			label = strconv.Itoa(index)
		}
		state := stringValue(row["State"])
		if !hardwareRAIDStateOK(state, healthy...) {
			observation.addIssue(fmt.Sprintf("%s %s/%s state %s", kind, controller, label, orUnknown(state)))
		}
	}
}

func parseStorCLIEnergyStores(controller, kind string, raw json.RawMessage, observation *hardwareRAIDObservation) {
	var rows []map[string]any
	if json.Unmarshal(raw, &rows) != nil {
		return
	}
	for index, row := range rows {
		// Both CacheVault and a BBU are cache-protection energy stores.
		observation.Batteries++
		label := stringValue(row["Model"])
		if label == "" {
			label = strconv.Itoa(index)
		}
		state := stringValue(row["State"])
		if state == "" {
			state = stringValue(row["Battery State"])
		}
		if !hardwareRAIDStateOK(state, "optimal", "ok", "ready", "operational") {
			observation.addIssue(fmt.Sprintf("%s %s/%s state %s", kind, controller, label, orUnknown(state)))
		}
		cache := observation.ensureStorCLICache(controller)
		if cache == nil {
			continue
		}
		cache.Model = label
		cache.Protection = kind
		cache.State = state
		for key, value := range row {
			if strings.Contains(strings.ToLower(key), "temp") {
				if temperature, ok := observation.addTemperature(value); ok && temperature > cache.Temperature {
					cache.Temperature = temperature
				}
			}
		}
	}
}

func storCLIMap(raw json.RawMessage) map[string]any {
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	return value
}

type ssaCLIParser struct {
	observation     hardwareRAIDObservation
	controller      string
	array           string
	volume          string
	drive           string
	controllerIndex int
	cacheIndex      int
	volumeIndex     int
	driveIndex      int
	// otherSection is set inside a block the parser does not model (an
	// enclosure SEP, an expander, the unassigned list's header). Its model,
	// firmware and other identity fields describe that device, not the last
	// drive, logical drive or controller printed before it.
	otherSection bool
}

func parseSSACLIReport(raw string) (hardwareRAIDObservation, error) {
	if strings.TrimSpace(raw) == "" {
		return hardwareRAIDObservation{}, errors.New("empty output")
	}
	parser := ssaCLIParser{controllerIndex: -1, cacheIndex: -1, volumeIndex: -1, driveIndex: -1}
	for line := range strings.SplitSeq(raw, "\n") {
		parser.parseLine(strings.TrimSpace(line))
	}
	if len(parser.observation.ControllerDetails) == 0 {
		return parser.observation, errors.New("no controller header (\"<model> in Slot <n>\") in output")
	}
	return parser.observation, nil
}

func (p *ssaCLIParser) parseLine(line string) {
	if line == "" {
		return
	}
	lower := strings.ToLower(line)
	if match := ssaCLIControllerPattern.FindStringSubmatch(line); match != nil && !strings.Contains(line, ":") {
		p.controller = "slot " + strings.Trim(match[2], "()")
		p.observation.ControllerDetails = append(p.observation.ControllerDetails, HardwareRAIDControllerStatus{ID: p.controller, Model: match[1]})
		p.controllerIndex = len(p.observation.ControllerDetails) - 1
		p.array, p.volume, p.drive = "", "", ""
		p.cacheIndex, p.volumeIndex, p.driveIndex = -1, -1, -1
		p.otherSection = false
		return
	}
	if value, ok := afterPrefixFold(line, "Array:"); ok {
		p.openArray(value)
		return
	}
	if value, ok := afterPrefixFold(line, "HPE SmartCache Array:"); ok {
		p.openArray(value)
		return
	}
	if value, ok := afterPrefixFold(line, "Logical Drive:"); ok {
		p.volume, p.drive = value, ""
		p.otherSection = false
		p.observation.VolumeDetails = append(p.observation.VolumeDetails, HardwareRAIDVolumeStatus{
			ID: value, Controller: p.controller, Array: p.array,
		})
		p.volumeIndex = len(p.observation.VolumeDetails) - 1
		p.driveIndex = -1
		return
	}
	if strings.HasPrefix(lower, "physicaldrive ") && !strings.Contains(line, "(") {
		p.drive = strings.TrimSpace(line[len("physicaldrive "):])
		p.observation.DriveDetails = append(p.observation.DriveDetails, HardwareRAIDDriveStatus{
			ID: p.drive, Controller: p.controller,
		})
		p.driveIndex = len(p.observation.DriveDetails) - 1
		p.otherSection = false
		return
	}
	key, value, found := strings.Cut(line, ":")
	if !found {
		// Any other colon-less line heads a section the parser does not model
		// (SEP, Expander, Unassigned): the drive and logical drive before it
		// are closed.
		p.volume, p.drive = "", ""
		p.volumeIndex, p.driveIndex = -1, -1
		p.otherSection = true
		return
	}
	p.parseField(strings.TrimSpace(key), strings.TrimSpace(value))
}

// openArray starts an array block. The array's own Status and Interface Type
// lines must not land on the last drive or logical drive of the previous array.
func (p *ssaCLIParser) openArray(name string) {
	p.array, p.volume, p.drive = name, "", ""
	p.volumeIndex, p.driveIndex = -1, -1
	p.otherSection = false
}

func (p *ssaCLIParser) parseField(key, value string) {
	lowerKey := strings.ToLower(key)
	if !p.parseControllerField(lowerKey, value) && (p.otherSection || !p.parseIdentityField(lowerKey, value)) {
		p.parseHealthField(lowerKey, key, value)
	}
	p.parseTemperature(key, value)
}

func (p *ssaCLIParser) parseControllerField(key, value string) bool {
	switch key {
	case "bus interface":
		if controller := p.currentController(); controller != nil {
			controller.Interface = value
		}
	case "driver name":
		if controller := p.currentController(); controller != nil {
			controller.Driver = value
		}
	case "controller status":
		if controller := p.currentController(); controller != nil {
			controller.State = value
		}
		if !hardwareRAIDStateOK(value, "ok", "optimal") {
			p.observation.addIssue(fmt.Sprintf("controller %s state %s", orUnknown(p.controller), orUnknown(value)))
		}
	case "cache status":
		cache := p.ensureSSACache()
		if cache != nil {
			cache.State = value
		}
		if !hardwareRAIDStateOK(value, "ok", "optimal", "not configured", "not present") {
			p.observation.addIssue(fmt.Sprintf("cache %s state %s", orUnknown(p.controller), orUnknown(value)))
		}
	case "battery/capacitor status":
		p.observation.Batteries++
		if cache := p.currentCache(); cache != nil {
			cache.Protection = "battery/capacitor " + value
		}
		if !hardwareRAIDStateOK(value, "ok", "optimal", "not configured", "not present") {
			p.observation.addIssue(fmt.Sprintf("battery %s state %s", orUnknown(p.controller), orUnknown(value)))
		}
	case "total cache size":
		size := hardwareRAIDBytesWithUnit(value, "GB")
		if controller := p.currentController(); controller != nil {
			controller.MemoryBytes = size
			controller.CacheBytes = size
		}
		if cache := p.currentCache(); cache != nil {
			cache.SizeBytes = size
		}
	case "total cache memory available":
		if cache := p.currentCache(); cache != nil {
			cache.AvailableBytes = hardwareRAIDBytesWithUnit(value, "GB")
		}
	default:
		return false
	}
	return true
}

func (p *ssaCLIParser) parseIdentityField(key, value string) bool {
	switch key {
	case "firmware version", "firmware revision":
		if drive := p.currentDrive(); drive != nil {
			drive.Firmware = value
		} else if controller := p.currentController(); controller != nil {
			controller.Firmware = value
		}
	case "serial number":
		if drive := p.currentDrive(); drive != nil {
			drive.SerialNumber = value
		} else if controller := p.currentController(); controller != nil {
			controller.SerialNumber = value
		}
	case "size":
		if drive := p.currentDrive(); drive != nil {
			drive.SizeBytes = hardwareRAIDBytes(value)
		} else if volume := p.currentVolume(); volume != nil {
			volume.SizeBytes = hardwareRAIDBytes(value)
		}
	case "fault tolerance":
		if volume := p.currentVolume(); volume != nil {
			volume.RAIDLevel = "RAID" + strings.TrimSpace(value)
		}
	case "disk name":
		if volume := p.currentVolume(); volume != nil {
			volume.OSDevice = value
		}
	case "logical drive label":
		if volume := p.currentVolume(); volume != nil {
			volume.Name = value
		}
	case "caching", "cache write policy":
		if volume := p.currentVolume(); volume != nil {
			volume.CachePolicy = value
		}
	case "drive type":
		p.parseDriveType(value)
	case "rotational speed":
		p.parseDriveRotation(value)
	case "interface type":
		p.parseDriveInterface(value)
	case "model":
		if drive := p.currentDrive(); drive != nil {
			drive.Model = strings.Join(strings.Fields(value), " ")
		}
	default:
		return false
	}
	return true
}

func (p *ssaCLIParser) parseDriveType(value string) {
	drive := p.currentDrive()
	if drive == nil {
		return
	}
	lowerValue := strings.ToLower(value)
	if strings.Contains(lowerValue, "ssd") || strings.Contains(lowerValue, "solid state") {
		drive.MediaType = "SSD"
	} else if strings.Contains(lowerValue, "hdd") {
		drive.MediaType = "HDD"
	}
}

func (p *ssaCLIParser) parseDriveRotation(value string) {
	if drive := p.currentDrive(); drive != nil && integerValue(value) > 0 {
		drive.MediaType = "HDD"
	}
}

func (p *ssaCLIParser) parseDriveInterface(value string) {
	drive := p.currentDrive()
	if drive == nil {
		return
	}
	drive.Interface = value
	if strings.Contains(strings.ToLower(value), "solid state") {
		drive.MediaType = "SSD"
	}
}

func (p *ssaCLIParser) parseHealthField(key, originalKey, value string) {
	switch key {
	case "status":
		p.parseStatus(value)
	case "unrecoverable media errors":
		if !hardwareRAIDStateOK(value, "none", "no", "0") {
			p.observation.MediaErrors++
			p.observation.addAdvisory(fmt.Sprintf("volume %s has unrecoverable media errors: %s", orUnknown(p.volume), value))
		}
	case "ssd smart trip wearout":
		smartAlert := yesValue(value)
		if drive := p.currentDrive(); drive != nil {
			drive.SMARTAlert = smartAlert
		}
		if smartAlert {
			p.observation.SMARTAlerts++
			p.observation.addIssue("drive " + orUnknown(p.drive) + " SMART wearout")
		}
	case "drive authentication status":
		if !hardwareRAIDStateOK(value, "ok", "not supported") {
			p.observation.addIssue(fmt.Sprintf("drive %s authentication state %s", orUnknown(p.drive), orUnknown(value)))
		}
	case "cache write policy status", "lu cache state":
		if !hardwareRAIDStateOK(value, "ok", "good", "not configured", "not supported") {
			p.observation.addIssue(fmt.Sprintf("volume %s %s %s", orUnknown(p.volume), key, value))
		}
	case "parity initialization status", "rebuild status", "transform status":
		p.parseOperation(originalKey, value)
		if !hardwareRAIDStateOK(value, "initialization completed", "completed", "none", "not required") {
			kind, id := "volume", orUnknown(p.volume)
			if p.currentDrive() != nil {
				kind, id = "drive", orUnknown(p.drive)
			}
			p.observation.addIssue(fmt.Sprintf("%s %s %s %s", kind, id, key, value))
		}
	}
}

func (p *ssaCLIParser) ensureSSACache() *HardwareRAIDCacheStatus {
	if cache := p.currentCache(); cache != nil {
		return cache
	}
	p.observation.CacheDetails = append(p.observation.CacheDetails, HardwareRAIDCacheStatus{
		ID: p.controller + "/cache", Controller: p.controller,
	})
	p.cacheIndex = len(p.observation.CacheDetails) - 1
	return p.currentCache()
}

func (p *ssaCLIParser) parseStatus(value string) {
	if drive := p.currentDrive(); drive != nil {
		drive.State = value
	} else if volume := p.currentVolume(); volume != nil {
		volume.State = value
	}
	// A logical drive under rebuild reads "Recovering, 54.28% complete".
	lower := strings.ToLower(value)
	rebuilding := strings.Contains(lower, "rebuild") || strings.Contains(lower, "recover")
	if progress, ok := hardwareRAIDPercentage(value); ok && rebuilding {
		if drive := p.currentDrive(); drive != nil {
			drive.Operation, drive.ProgressPct, drive.HasProgress = hardwareRAIDOperationRebuild, progress, true
			p.observation.noteOperation(hardwareRAIDOperationRebuild, progress, true)
		} else if volume := p.currentVolume(); volume != nil {
			volume.Operation, volume.ProgressPct, volume.HasProgress = hardwareRAIDOperationRebuild, progress, true
			p.observation.noteOperation(hardwareRAIDOperationRebuild, progress, true)
		}
	}
	if hardwareRAIDStateOK(value, "ok", "optimal") {
		return
	}
	switch {
	case p.drive != "":
		p.observation.addIssue(fmt.Sprintf("drive %s state %s", p.drive, orUnknown(value)))
	case p.volume != "":
		p.observation.addIssue(fmt.Sprintf("volume %s state %s", p.volume, orUnknown(value)))
	case p.array != "":
		p.observation.addIssue(fmt.Sprintf("array %s state %s", p.array, orUnknown(value)))
	}
}

func (p *ssaCLIParser) parseTemperature(key, value string) {
	lower := strings.ToLower(key)
	if (strings.Contains(lower, "temperature") && strings.Contains(lower, "current")) ||
		strings.Contains(lower, "controller temperature") ||
		strings.Contains(lower, "cache module temperature") ||
		strings.Contains(lower, "capacitor temperature") {
		temperature, ok := p.observation.addTemperature(value)
		if !ok {
			return
		}
		switch {
		case strings.Contains(lower, "controller temperature"):
			if controller := p.currentController(); controller != nil && temperature > controller.Temperature {
				controller.Temperature = temperature
			}
		case strings.Contains(lower, "cache module temperature"), strings.Contains(lower, "capacitor temperature"):
			if cache := p.currentCache(); cache != nil && temperature > cache.Temperature {
				cache.Temperature = temperature
			}
		default:
			if drive := p.currentDrive(); drive != nil && temperature > drive.Temperature {
				drive.Temperature = temperature
			}
		}
	}
}

func (p *ssaCLIParser) parseOperation(key, value string) {
	if hardwareRAIDStateOK(value, "initialization completed", "completed", "none", "not required") {
		return
	}
	operation := normalizedRAIDOperation(strings.TrimSuffix(strings.ToLower(key), " status"))
	progress, hasProgress := hardwareRAIDPercentage(value)
	if drive := p.currentDrive(); drive != nil {
		drive.Operation = operation
		drive.ProgressPct, drive.HasProgress = progress, hasProgress
	} else if volume := p.currentVolume(); volume != nil {
		volume.Operation = operation
		volume.ProgressPct, volume.HasProgress = progress, hasProgress
	} else {
		return
	}
	p.observation.noteOperation(operation, progress, hasProgress)
}

// elementAt returns a pointer into items at index, or nil when the parser has
// not opened that section yet or the index ran past it.
func elementAt[T any](items []T, index int) *T {
	if index < 0 || index >= len(items) {
		return nil
	}
	return &items[index]
}

func (p *ssaCLIParser) currentController() *HardwareRAIDControllerStatus {
	return elementAt(p.observation.ControllerDetails, p.controllerIndex)
}

func (p *ssaCLIParser) currentCache() *HardwareRAIDCacheStatus {
	return elementAt(p.observation.CacheDetails, p.cacheIndex)
}

func (p *ssaCLIParser) currentVolume() *HardwareRAIDVolumeStatus {
	return elementAt(p.observation.VolumeDetails, p.volumeIndex)
}

func (p *ssaCLIParser) currentDrive() *HardwareRAIDDriveStatus {
	return elementAt(p.observation.DriveDetails, p.driveIndex)
}

func afterPrefixFold(value, prefix string) (string, bool) {
	if len(value) < len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(value[len(prefix):]), true
}

func storCLIDriveSectionSuffix(key string) (string, bool) {
	for _, suffix := range []string{" State", " Device attributes"} {
		if strings.HasSuffix(key, suffix) {
			return suffix, true
		}
	}
	return "", false
}

func (o *hardwareRAIDObservation) storCLIDrive(controller, id string) *HardwareRAIDDriveStatus {
	index := o.ensureStorCLIDetail(hardwareRAIDDetailDrive, controller, id)
	return &o.DriveDetails[index]
}

func (o *hardwareRAIDObservation) storCLIVolume(controller, id string) *HardwareRAIDVolumeStatus {
	index := o.ensureStorCLIDetail(hardwareRAIDDetailVolume, controller, id)
	return &o.VolumeDetails[index]
}

func (o *hardwareRAIDObservation) ensureStorCLIDetail(kind, controller, id string) int {
	id = strings.TrimPrefix(strings.TrimSpace(id), "/")
	if kind == hardwareRAIDDetailDrive {
		for index := range o.DriveDetails {
			if o.DriveDetails[index].ID == id {
				return index
			}
		}
		o.DriveDetails = append(o.DriveDetails, HardwareRAIDDriveStatus{ID: id, Controller: controller})
		return len(o.DriveDetails) - 1
	}
	for index := range o.VolumeDetails {
		if o.VolumeDetails[index].ID == id {
			return index
		}
	}
	o.VolumeDetails = append(o.VolumeDetails, HardwareRAIDVolumeStatus{ID: id, Controller: controller})
	return len(o.VolumeDetails) - 1
}

func hardwareRAIDParentID(id string) string {
	parent, _, _ := strings.Cut(id, "/")
	return parent
}

func (o *hardwareRAIDObservation) ensureStorCLICache(controller string) *HardwareRAIDCacheStatus {
	for index := range o.CacheDetails {
		if o.CacheDetails[index].Controller == controller {
			return &o.CacheDetails[index]
		}
	}
	o.CacheDetails = append(o.CacheDetails, HardwareRAIDCacheStatus{
		ID: controller + "/firmware", Controller: controller,
	})
	return &o.CacheDetails[len(o.CacheDetails)-1]
}

func firstHardwareRAIDAny(values map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, exists := values[key]; exists && stringValue(value) != "" {
			return value
		}
	}
	return nil
}

func firstHardwareRAIDValue(values map[string]any, keys ...string) string {
	return stringValue(firstHardwareRAIDAny(values, keys...))
}

func hardwareRAIDBytes(value any) uint64 {
	text := stringValue(value)
	if before, _, found := strings.Cut(text, "["); found {
		text = before
	}
	fields := strings.Fields(text)
	if len(fields) >= hardwareRAIDSizeFieldParts {
		text = fields[0] + fields[1]
	}
	bytes, ok := cfgval.ByteSize(text)
	if !ok {
		return 0
	}
	return bytes
}

func hardwareRAIDBytesWithUnit(value any, unit string) uint64 {
	text := stringValue(value)
	if text == "" {
		return 0
	}
	if _, ok := cfgval.ByteSize(text); !ok {
		text += unit
	}
	return hardwareRAIDBytes(text)
}

func hardwareRAIDPercentage(value any) (float64, bool) {
	if typed, ok := value.(float64); ok {
		return typed, typed >= 0 && typed <= 100
	}
	match := percentagePattern.FindStringSubmatch(stringValue(value))
	if len(match) != regexpCaptureMatchLen {
		return 0, false
	}
	percentage, err := strconv.ParseFloat(match[1], 64)
	return percentage, err == nil && percentage >= 0 && percentage <= 100
}

func normalizedRAIDOperation(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch {
	case normalized == "", normalized == "none", normalized == "n/a":
		return ""
	case strings.Contains(normalized, hardwareRAIDOperationRebuild):
		return hardwareRAIDOperationRebuild
	case strings.Contains(normalized, "reconstruct"):
		return "reconstruct"
	case strings.Contains(normalized, "parity") && strings.Contains(normalized, "initial"):
		return "parity_initialization"
	case strings.Contains(normalized, "transform"):
		return "transform"
	default:
		return strings.Join(strings.Fields(normalized), "_")
	}
}

func hardwareRAIDStateOK(state string, healthy ...string) bool {
	state = strings.TrimSpace(state)
	return slices.ContainsFunc(healthy, func(candidate string) bool { return strings.EqualFold(state, candidate) })
}

func orUnknown(value string) string {
	if strings.TrimSpace(value) == "" {
		return smartHealthUnknown
	}
	return strings.TrimSpace(value)
}

// stringValue reads a scalar the RAID tools emit (a string, a JSON number or
// a decoded float) as trimmed text; anything else is absent.
func stringValue(value any) string {
	switch value.(type) {
	case string, float64, json.Number:
		return strings.TrimSpace(cfgval.String(value))
	default:
		return ""
	}
}

// hardwareRAIDNumber reads a numeric tool value, accepting the "62C"
// temperature form on top of the scalars cfgval.Float understands.
func hardwareRAIDNumber(value any) (float64, bool) {
	if text, ok := value.(string); ok {
		if match := temperatureCPattern.FindStringSubmatch(strings.TrimSpace(text)); len(match) == regexpCaptureMatchLen {
			number, err := strconv.ParseFloat(match[1], 64)
			return number, err == nil
		}
	}
	return cfgval.Float(value)
}

func integerValue(value any) int {
	number, ok := hardwareRAIDNumber(value)
	if !ok {
		return 0
	}
	return int(number)
}

func yesValue(value any) bool {
	text := stringValue(value)
	return strings.EqualFold(text, "yes") || strings.EqualFold(text, "true") || strings.EqualFold(text, "on")
}
