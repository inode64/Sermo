package assist

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

// serviceAssistant enables a catalog service as a monitored service. It detects
// the active init system (systemd/openrc) and each candidate's resolved unit,
// default port (and whether it is listening) and config locations, then writes a
// `kind: service` file that `uses:` the catalog service.
type serviceAssistant struct{}

const serviceConfigWatchInterval = "60m"
const serviceConfigWatchName = "config-files"
const serviceStatusWatchName = AssistantNameService

type pendingService struct {
	name string
	body map[string]any
}

func (serviceAssistant) Name() string { return AssistantNameService }
func (serviceAssistant) Title() string {
	return "Monitor a system service (apache, nginx, mysql, …)"
}

func (serviceAssistant) Run(p *Prompt, env Env) (res Result, err error) {
	// Translate an input-closed re-prompt abort into ErrInputClosed even when
	// Run is driven directly (the CLI also recovers at its own boundary).
	defer Recover(&err)
	cands, err := detectCandidates(env.CatalogServices, "service detection is unavailable", "detect installed services")
	if err != nil {
		return Result{}, err
	}
	if env.Backend != "" {
		p.printf("Detected init system: %s\n\n", env.Backend)
	}
	activeCatalog, generic := splitServiceCandidates(cands, env.ServiceNames)
	if len(activeCatalog) == 0 && len(generic) == 0 {
		return Result{}, errors.New("no active services were detected on this host")
	}

	services := map[string]any{}

	if len(activeCatalog) > 0 {
		addServiceGroup(p, env, services, activeCatalog, "Which active catalog services do you want to monitor?", false)
	} else {
		p.printf("No active catalog services were detected.\n\n")
	}
	if len(generic) > 0 && p.Confirm("Review active services without catalog profiles?", false) {
		addServiceGroup(p, env, services, generic, "Which uncataloged active services do you want to monitor?", true)
	}
	return controlledResult(services), nil
}

// addServiceGroup gathers the per-service properties before asking about shared
// monitoring settings, so services already present in the configuration are
// skipped without consuming further wizard answers.
func addServiceGroup(p *Prompt, env Env, services map[string]any, cands []ServiceCandidate, question string, allowNone bool) {
	selected := chooseServices(p, question, cands, allowNone)
	items := pendingServiceItems(p, env, selected)
	applyPendingServiceSettings(p, items, services)
}

func pendingServiceItems(p *Prompt, env Env, selected []ServiceCandidate) []pendingService {
	if len(selected) == 0 {
		return nil
	}
	reviewPorts := len(selected) == 1
	if len(selected) > 1 && groupHasPortDefaults(selected) {
		reviewPorts = p.Confirm("Review per-service port overrides?", false)
	}
	items := make([]pendingService, 0, len(selected))
	for _, candidate := range selected {
		name, body := askServiceProps(p, env, candidate, reviewPorts)
		if name != "" {
			items = append(items, pendingService{name, body})
		}
	}
	return items
}

func applyPendingServiceSettings(p *Prompt, items []pendingService, services map[string]any) {
	applyServiceSettings(p, items, func(item pendingService) string { return item.name }, func(item pendingService, settings serviceSettings) {
		settings.apply(item.body)
		services[item.name] = item.body
	})
}

type serviceSettings struct {
	Monitoring
	DryRun bool
}

func applyServiceSettings[T any](p *Prompt, items []T, label func(T) string, apply func(T, serviceSettings)) {
	if len(items) == 0 {
		return
	}
	shared := sharedSettingsFor(p, items, "Apply the same monitor state, interval and dry-run mode to all selected services?",
		"all selected services", func(label string) serviceSettings { return askServiceSettings(p, label) })
	forEachWithSettings(items, shared,
		func(item T) serviceSettings { return askServiceSettings(p, label(item)) },
		apply)
}

func askServiceSettings(p *Prompt, label string) serviceSettings {
	return serviceSettings{
		Monitoring: p.AskMonitoring(label),
		DryRun:     p.Confirm("Dry-run "+label+" automatic actions (evaluate but skip service actions and non-console notifications)?", false),
	}
}

func (s serviceSettings) apply(body map[string]any) {
	applyMonitoredSettings(body, s.Monitoring, s.DryRun)
}

// splitServiceCandidates separates the active catalog candidates from the
// generic ones. Several profiles can name one init unit (mysql and mariadb
// both name mysql.service); only one is offered, so the unit is not monitored
// twice: the profile already configured, otherwise the first.
func splitServiceCandidates(cands []ServiceCandidate, configured map[string]struct{}) (activeCatalog, generic []ServiceCandidate) {
	offered := map[string]string{}
	for _, c := range cands {
		if _, exists := configured[c.Name]; exists && !c.Generic {
			offered[c.Unit] = c.Name
		}
	}
	for _, c := range cands {
		if !serviceCandidateActive(c) {
			continue
		}
		if c.Generic {
			generic = append(generic, c)
			continue
		}
		if profile, taken := offered[c.Unit]; taken && c.Unit != "" && profile != c.Name {
			continue
		}
		offered[c.Unit] = c.Name
		activeCatalog = append(activeCatalog, c)
	}
	return activeCatalog, generic
}

func serviceCandidateActive(c ServiceCandidate) bool {
	return c.Status == string(servicemgr.StatusActive)
}

func chooseServices(p *Prompt, question string, cands []ServiceCandidate, allowNone bool) []ServiceCandidate {
	if !allowNone {
		return chooseCandidates(p, question, cands, serviceLabel)
	}
	selected, keyword := chooseCandidatesKeyword(p, question, cands, serviceLabel, config.SelectionKeywordNone)
	if keyword == config.SelectionKeywordNone {
		return nil
	}
	return selected
}

func groupHasPortDefaults(cands []ServiceCandidate) bool {
	return slices.ContainsFunc(cands, func(c ServiceCandidate) bool { return c.Port > 0 })
}

// askServiceProps asks the per-service properties for one detected candidate,
// returning the service name (= the candidate name; the wizard never invents
// names) and its body, or "" to skip a name or unit already configured. Catalog
// services write only service-level overrides such as port; their PID/process
// selectors live in catalog/services. Generic services have no catalog owner, so
// their PID question is prefilled from the init-script analysis: a pidfile path
// writes `pidfile:`, and if there is none, an exe derived from the unit offers a
// `command_match` selector.
func askServiceProps(p *Prompt, env Env, c ServiceCandidate, reviewPort bool) (string, map[string]any) {
	_, configured := env.ServiceNames[c.Name]
	if _, watched := env.ServiceUnits[c.Unit]; configured || watched {
		p.printf("  %q is already configured; skipping.\n", c.Name)
		return "", nil
	}
	// A systemd unit name may hold the "\" and ":" a document name may not, and
	// sermod does not start on a configuration with such a document.
	if issue := config.DocumentNameIssue(c.Name); issue != "" {
		p.printf("  unit %q cannot be monitored under its own name: %s; skipping.\n", c.Unit, issue)
		return "", nil
	}
	body := map[string]any{config.EntryKeyEnabled: true}
	if c.Generic {
		unit := c.Unit
		if unit == "" {
			unit = c.Name
		}
		body[config.ServiceKeyService] = unit
		addCheckOnlyWatch(body, serviceStatusWatchName, map[string]any{
			checks.CheckKeyType:   checks.CheckTypeService,
			checks.CheckKeyExpect: string(servicemgr.StatusActive),
		})
	} else {
		body[config.ServiceKeyUses] = c.Name
	}
	mergeServiceVariables(body, c.Variables)
	if reviewPort && c.Port > 0 {
		if port := askServicePort(p, c); port != c.Port {
			mergeServiceVariables(body, map[string]any{config.VariableKeyPort: port})
		}
	}
	if len(c.ConfigPaths) > 0 && p.Confirm(configWatchQuestion(c), true) {
		addConfigWatch(body, c.ConfigPaths)
	}
	if c.Generic {
		if pidfile := askServicePidfile(p, c); pidfile != "" {
			body[process.ServiceKeyPidfile] = pidfile
		} else if selector, label := detectedProcessSelector(c); selector != nil && p.Confirm("No pidfile — match "+c.Name+" by "+label+"?", true) {
			body[process.SectionProcesses] = map[string]any{process.RoleMain: selector}
		}
	}
	return c.Name, body
}

func mergeServiceVariables(body, vars map[string]any) {
	if len(vars) == 0 {
		return
	}
	dst, _ := body[config.SectionVariables].(map[string]any)
	if dst == nil {
		dst = map[string]any{}
		body[config.SectionVariables] = dst
	}
	maps.Copy(dst, vars)
}

func configWatchQuestion(c ServiceCandidate) string {
	label := "detected configuration file"
	if len(c.ConfigPaths) != 1 {
		label = fmt.Sprintf("%d detected configuration files", len(c.ConfigPaths))
	}
	return fmt.Sprintf("Add configuration watch for %s (%s, every %s)?", c.Name, label, serviceConfigWatchInterval)
}

func addConfigWatch(body map[string]any, paths []string) {
	addCheckOnlyWatch(body, serviceConfigWatchName, map[string]any{
		checks.CheckKeyType:     checks.CheckTypeConfig,
		checks.CheckKeyPath:     stringsToAny(paths),
		checks.CheckKeyOnChange: true,
	}, map[string]any{config.EntryKeyInterval: serviceConfigWatchInterval})
}

func addCheckOnlyWatch(body map[string]any, name string, check map[string]any, fields ...map[string]any) {
	watches, _ := body[config.SectionWatches].(map[string]any)
	if watches == nil {
		watches = map[string]any{}
		body[config.SectionWatches] = watches
	}
	entry := map[string]any{config.WatchKeyCheck: check}
	for _, fieldSet := range fields {
		maps.Copy(entry, fieldSet)
	}
	watches[name] = entry
}

func stringsToAny(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func askServicePort(p *Prompt, c ServiceCandidate) int {
	for {
		if port := p.AskInt(fmt.Sprintf("Port for %s?", c.Name), c.Port); cfgval.ValidTCPPort(port) {
			return port
		}
		p.printf("  use a port in %s\n", cfgval.TCPPortRange())
	}
}

func askServicePidfile(p *Prompt, c ServiceCandidate) string {
	// A blank line accepts the detected path, so declining it takes a word.
	skip := "blank"
	if c.Pidfile != "" {
		skip = config.SelectionKeywordNone
	}
	for {
		pidfile := p.Ask("Pidfile path for "+c.Name+" ("+skip+" to skip)", c.Pidfile)
		if pidfile == config.SelectionKeywordNone {
			return ""
		}
		if pidfile == "" || filepath.IsAbs(pidfile) && filepath.Clean(pidfile) == pidfile {
			return pidfile
		}
		p.printf("  pidfile must be an absolute path without \"..\", \".\", repeated or trailing \"/\", or %s\n", skip)
	}
}

func detectedProcessSelector(c ServiceCandidate) (map[string]any, string) {
	selector := map[string]any{}
	var label string
	switch {
	case c.Cmd != "":
		selector[process.SelectorKeyCmd] = c.Cmd
		label = "command pattern " + c.Cmd
	case c.Exe != "":
		selector[process.SelectorKeyExe] = c.Exe
		label = "executable " + c.Exe
	default:
		return nil, ""
	}
	if c.User != "" {
		selector[process.SelectorKeyUser] = c.User
	}
	return selector, label
}

// serviceLabel renders the candidate's detected facts for the selection menu.
func serviceLabel(c ServiceCandidate) string {
	details := []string{labelField(labelFieldUnit, c.Unit), labelField(labelFieldStatus, c.Status)}
	if c.Generic {
		details = append(details, "not in catalog")
	}
	if c.Port > 0 {
		port := fmt.Sprintf("port %d", c.Port)
		if c.PortListening {
			port += " (listening)"
		}
		details = append(details, port)
	}
	if host, _ := c.Variables[config.VariableKeyHost].(string); host != "" {
		details = append(details, labelField(config.VariableKeyHost, host))
	}
	if len(c.ConfigPaths) > 0 {
		details = append(details, labelField(labelFieldConfig, c.ConfigPaths[0]))
	}
	switch {
	case c.Pidfile != "":
		details = append(details, labelField(process.ServiceKeyPidfile, c.Pidfile))
	case c.Cmd != "":
		details = append(details, "cmd match")
	case c.Exe != "":
		details = append(details, labelField(process.SelectorKeyExe, c.Exe))
	}
	if !c.UnitPresent {
		details = append(details, "unit not found")
	}
	return detailLabel(c.Title, details...)
}
