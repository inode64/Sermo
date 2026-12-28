package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/lexer"
	"github.com/goccy/go-yaml/token"

	"sermo/internal/cfgval"
	"sermo/internal/hostfs"
	"sermo/internal/process"
)

// DefaultGlobalPath is the standard location of the global configuration.
const DefaultGlobalPath = "/etc/sermo/sermo.yml"

var defaultCatalogDir = "/usr/share/sermo/catalog"

const (
	yamlFileExt     = ".yml"
	yamlLongFileExt = ".yaml"
)

const (
	pathsLabelApps      = SectionPaths + "." + pathKeyApps
	pathsLabelNotifiers = SectionPaths + "." + pathKeyNotifiers
	pathsLabelServices  = SectionPaths + "." + pathKeyServices
	pathsLabelWatches   = SectionPaths + "." + pathKeyWatches
)

var defaultServiceDirs = []string{pathKeyServices}
var defaultAppDirs = []string{pathKeyApps}

// Option customizes Load.
type Option func(*loadOptions)

type loadOptions struct {
	catalogDirs  []string
	pathDirs     map[string][]string
	serviceUnits map[string][]string
	loadCtx      context.Context //nolint:containedctx // optional daemon-lifetime cancel for lazy catalog I/O; absent means Background.
}

// WithCatalogDirs overrides the compiled catalog search directory. Production
// always uses defaultCatalogDir; this option is the inject seam for tests and
// staged packaging checks (not exposed in YAML or daemon flags).
func WithCatalogDirs(dirs ...string) Option {
	return func(o *loadOptions) { o.catalogDirs = dirs }
}

// WithLoadContext binds service-unit discovery during lazy catalog resolution to
// the caller's context. Production callers pass the daemon lifetime context.
func WithLoadContext(ctx context.Context) Option {
	return func(o *loadOptions) { o.loadCtx = ctx } //nolint:fatcontext // option copies the caller's lifetime context onto loadOptions; not a nested request context.
}

// Load reads the global configuration at globalPath and every catalog service and
// service document reachable from its `paths`. Parsing/IO failures abort; the
// returned Config carries documents in raw, unexpanded form for resolution.
func Load(globalPath string, opts ...Option) (*Config, error) {
	var o loadOptions
	for _, opt := range opts {
		opt(&o)
	}
	// The CLIs resolve --config before calling; a library caller passing a
	// relative path gets it resolved once here, so every later read receives
	// the absolute, clean path hostfs requires.
	if abs, err := filepath.Abs(globalPath); err == nil {
		globalPath = abs
	}

	global, globalIssues, err := loadGlobal(globalPath)
	if err != nil {
		return nil, err
	}
	applyPathDirOverride(&global, o.pathDirs)

	catalogPaths := pathSpecsFromPaths([]string{defaultCatalogDir})
	if len(o.catalogDirs) > 0 {
		catalogPaths = pathSpecsFromPaths(absOverrideDirs(o.catalogDirs))
	}
	_, servicePathsOverridden := o.pathDirs[pathKeyServices]
	servicePaths := global.ServicePaths
	if len(servicePaths) == 0 && !servicePathsOverridden {
		servicePaths = pathSpecsFromPaths(defaultConfigDirs(globalPath, defaultServiceDirs))
		global.ServicePaths = servicePaths
	}
	_, appPathsOverridden := o.pathDirs[pathKeyApps]
	appPaths := global.AppPaths
	if len(appPaths) == 0 && !appPathsOverridden {
		appPaths = pathSpecsFromPaths(defaultConfigDirs(globalPath, defaultAppDirs))
		global.AppPaths = appPaths
	}
	notifierPaths := global.NotifierPaths
	watchPaths := global.WatchPaths

	loadCtx := o.loadCtx
	if loadCtx == nil {
		loadCtx = context.Background()
	}
	cfg := &Config{
		Global:          global,
		CatalogServices: map[string]*Document{},
		Apps:            map[string]*Document{},
		Libraries:       map[string]*Document{},
		Patterns:        map[string]*Document{},
		Services:        map[string]*Document{},
		serviceUnits:    cloneServiceUnits(o.serviceUnits),

		validationIssues: globalIssues,
	}

	for _, spec := range uniquePathSpecs(catalogPaths) {
		if err := cfg.loadCategoryDir(spec.Path, "", spec.Recursive); err != nil {
			return nil, err
		}
	}
	for _, spec := range uniquePathSpecs(servicePaths) {
		if err := cfg.loadServiceDir(spec.Path, spec.Recursive); err != nil {
			return nil, err
		}
	}
	for _, spec := range uniquePathSpecs(appPaths) {
		if err := cfg.loadAppDir(spec.Path, spec.Recursive); err != nil {
			return nil, err
		}
	}
	for _, spec := range uniquePathSpecs(notifierPaths) {
		if err := cfg.loadNotifierDir(spec.Path, spec.Recursive); err != nil {
			return nil, err
		}
	}
	for _, spec := range uniquePathSpecs(watchPaths) {
		if err := cfg.loadWatchDir(spec.Path, spec.Recursive); err != nil {
			return nil, err
		}
	}
	if err := cfg.applyOSSelectors(); err != nil {
		return nil, err
	}
	cfg.bakeBuiltins()
	cfg.expandBindir()
	// Before materialization, so a `uses:` a host override sets or changes
	// still demands its catalog template instance.
	if err := cfg.applyServiceLocalOverrides(servicePaths); err != nil {
		return nil, err
	}
	cfg.materializeVersionTemplates(loadCtx)
	// Last, so an override wins over a collapsed `os:` branch and targets the
	// materialized version instance rather than the template it came from.
	if err := cfg.applyLocalOverrides(appPaths, notifierPaths, watchPaths); err != nil {
		return nil, err
	}
	return cfg, nil
}

// IsInvalid reports whether a Load error is a fault in the configuration, which
// the operator fixes by editing it: Load read a file and rejected it. A file or
// directory it could not read is an I/O failure instead.
func IsInvalid(err error) bool {
	if err == nil {
		return false
	}
	_, unreadable := errors.AsType[*fs.PathError](err)
	return !unreadable
}

func loadGlobal(path string) (Global, []Issue, error) {
	data, err := hostfs.ReadFile(path)
	if err != nil {
		return Global{}, nil, fmt.Errorf("read global config %s: %w", path, err)
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return Global{}, nil, parseGlobalConfigError(path, withoutSource(err))
	}
	if err := singleDocument(data); err != nil {
		return Global{}, nil, parseGlobalConfigError(path, err)
	}
	if raw == nil {
		raw = map[string]any{}
	}
	// Resolve ${env:...} across the global config so secrets (notifier DSNs/
	// webhooks, web passwords, …) come from the environment, never the file.
	// Watches keep theirs for resolveWatches: expanding them here as well would
	// expand a ${...} inside an environment value a second time.
	for key, value := range raw {
		switch key {
		case sectionWatches:
		case sectionDefaults:
			expandDefaultsEnv(value)
		default:
			raw[key] = expandEnvTree(value)
		}
	}
	issues := unselectedWebCredentialIssues(raw)
	// Before anything is derived: the fields below and the dashboard credentials
	// must read the tree validation reads, or a selected value is validated and
	// never applied.
	doc := &Document{Path: path, Body: raw}
	if err := collapseDocumentOS(doc); err != nil {
		return Global{}, nil, err
	}
	raw = bindTokensMap(doc.Body, builtinReplacer())

	g := Global{Path: path, Raw: raw}
	if paths, ok := raw[sectionPaths].(map[string]any); ok {
		if g.ServicePaths, err = pathSpecList(paths[pathKeyServices], pathsLabelServices); err != nil {
			return Global{}, nil, parseGlobalConfigError(path, err)
		}
		if g.AppPaths, err = pathSpecList(paths[pathKeyApps], pathsLabelApps); err != nil {
			return Global{}, nil, parseGlobalConfigError(path, err)
		}
		if g.NotifierPaths, err = pathSpecList(paths[pathKeyNotifiers], pathsLabelNotifiers); err != nil {
			return Global{}, nil, parseGlobalConfigError(path, err)
		}
		if g.WatchPaths, err = pathSpecList(paths[pathKeyWatches], pathsLabelWatches); err != nil {
			return Global{}, nil, parseGlobalConfigError(path, err)
		}
		g.Templates = cfgval.String(paths[pathKeyTemplates])
	}
	if engine, ok := raw[SectionEngine].(map[string]any); ok {
		g.Runtime = cfgval.String(engine[EngineKeyRuntime])
		g.State = cfgval.String(engine[EngineKeyState])
	}
	resolveConfigPaths(path, &g)
	issues = append(issues, resolveWebCredentials(&g)...)
	return g, issues, nil
}

// singleDocument rejects a second YAML document. A kind comes from the file's
// location, so a file cannot carry several, and yaml.Unmarshal stops at the first
// and would let the rest vanish without a word. It reads the tokens because the
// parser itself loses what follows two adjacent markers. A `---` after an
// opening `---` starts a second document even when the first holds nothing:
// yaml.Unmarshal returns that empty first one.
func singleDocument(data []byte) error {
	if !hasDocumentMarker(data) {
		return nil
	}
	content, opened, ended, marker, directiveLine := false, false, false, 0, 0
	for _, tok := range lexer.Tokenize(string(data)) {
		switch {
		case tok.Type == token.DirectiveType:
			directiveLine = tok.Position.Line
		case tok.Type == token.CommentType || tok.Position.Line == directiveLine:
		case tok.Type == token.DocumentHeaderType || tok.Type == token.DocumentEndType:
			if !ended && (content || opened) {
				ended, marker = true, tok.Position.Line
			}
			opened = opened || tok.Type == token.DocumentHeaderType
		case ended && !content:
			return fmt.Errorf("line %d: the document marker on line %d starts a second YAML document and leaves the first one empty; each file holds one document", tok.Position.Line, marker)
		case ended:
			return fmt.Errorf("line %d: a second YAML document; each file holds one document", tok.Position.Line)
		default:
			content = true
		}
	}
	return nil
}

// hasDocumentMarker spares singleDocument the token scan on nearly every file:
// tokenizing the whole catalog again costs each sermoctl a third more load time.
func hasDocumentMarker(data []byte) bool {
	for _, marker := range []string{"---", "..."} {
		if bytes.HasPrefix(data, []byte(marker)) || bytes.Contains(data, []byte("\n"+marker)) {
			return true
		}
	}
	return false
}

// expandDefaultsEnv resolves ${env:...} in the global defaults except where a
// later pass resolves it: variables (collectVariables) and stop_policy, which
// only reaches a service through its own expansion. Expanding those here too
// would expand a ${...} inside an environment value a second time, and could
// rewrite the selector that authorizes a kill.
func expandDefaultsEnv(value any) {
	defaults, ok := value.(map[string]any)
	if !ok {
		return
	}
	for key, v := range defaults {
		if key != sectionVariables && key != process.SectionStopPolicy {
			defaults[key] = expandEnvTree(v)
		}
	}
}

// withoutSource drops the excerpt goccy/go-yaml appends to a parse error. It
// quotes the lines around the fault, and those can hold a notifier webhook or
// a token, while a load error travels beyond the operator's terminal: the
// daemon log, the reload event every event_notify target receives, the
// dashboard and MCP clients. The line and column still place the fault.
func withoutSource(err error) error {
	if parseErr, ok := errors.AsType[yaml.Error](err); ok {
		return errors.New(parseErr.FormatError(false, false))
	}
	return err
}

func parseGlobalConfigError(path string, err error) error {
	return fmt.Errorf("parse global config %s: %w", path, err)
}

func applyPathDirOverride(g *Global, overrides map[string][]string) {
	if len(overrides) == 0 {
		return
	}
	apply := func(kind string, specs *[]PathSpec) {
		dirs, ok := overrides[kind]
		if !ok {
			return
		}
		*specs = pathSpecsFromPaths(absOverrideDirs(dirs))
	}
	apply(pathKeyServices, &g.ServicePaths)
	apply(pathKeyApps, &g.AppPaths)
	apply(pathKeyNotifiers, &g.NotifierPaths)
	apply(pathKeyWatches, &g.WatchPaths)
}

// absOverrideDirs cleans an override list, making relative entries absolute
// against the current working directory and dropping empty ones.
func absOverrideDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			out = append(out, abs)
			continue
		}
		out = append(out, filepath.Clean(d))
	}
	return out
}

// resolveConfigPaths makes services/apps/runtime/state/templates paths absolute.
// Relative entries are resolved against the global config file's directory so a
// tree like examples/sermo.yml with `services: [services]` loads
// examples/services when run from the repository.
func resolveConfigPaths(globalPath string, g *Global) {
	base := configBaseDir(globalPath)
	g.ServicePaths = resolvePathSpecs(base, g.ServicePaths)
	g.AppPaths = resolvePathSpecs(base, g.AppPaths)
	g.NotifierPaths = resolvePathSpecs(base, g.NotifierPaths)
	g.WatchPaths = resolvePathSpecs(base, g.WatchPaths)
	if g.Runtime != "" {
		g.Runtime = resolveConfigPath(base, g.Runtime)
	}
	if g.State != "" {
		g.State = resolveConfigPath(base, g.State)
	}
	if g.Templates != "" {
		g.Templates = resolveConfigPath(base, g.Templates)
	}
}

func resolvePathList(base string, dirs []string) []string {
	if len(dirs) == 0 {
		return dirs
	}
	out := make([]string, len(dirs))
	for i, dir := range dirs {
		out[i] = resolveConfigPath(base, dir)
	}
	return out
}

// resolveConfigPath resolves p against base and cleans it, absolute or not, so
// every configured path reaches hostfs in the clean form it requires.
func resolveConfigPath(base, p string) string {
	if p == "" {
		return p
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

func defaultConfigDirs(globalPath string, dirs []string) []string {
	return resolvePathList(configBaseDir(globalPath), dirs)
}

func configBaseDir(globalPath string) string {
	base := filepath.Dir(filepath.Clean(globalPath))
	if abs, err := filepath.Abs(base); err == nil {
		return abs
	}
	return base
}

func pathSpecList(v any, field string) ([]PathSpec, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case string:
		if t == "" {
			return nil, nil
		}
		return []PathSpec{{Path: t}}, nil
	case map[string]any:
		spec, err := pathSpecFromMap(t, field)
		if err != nil {
			return nil, err
		}
		return []PathSpec{spec}, nil
	case []any:
		out := make([]PathSpec, 0, len(t))
		for i, item := range t {
			spec, ok, err := pathSpecFromListItem(item, fmt.Sprintf(validationListIndexFormat, field, i))
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, spec)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s must be a path string, {path, recursive} mapping, or list of those", field)
	}
}

func pathSpecFromListItem(v any, field string) (PathSpec, bool, error) {
	switch t := v.(type) {
	case string:
		if t == "" {
			return PathSpec{}, false, nil
		}
		return PathSpec{Path: t}, true, nil
	case map[string]any:
		spec, err := pathSpecFromMap(t, field)
		return spec, err == nil, err
	default:
		return PathSpec{}, false, fmt.Errorf("%s must be a path string or {path, recursive} mapping", field)
	}
}

func pathSpecFromMap(m map[string]any, field string) (PathSpec, error) {
	for key := range unknownBlockKeys(m, pathSpecKeys) {
		return PathSpec{}, fmt.Errorf("%s.%s is not supported; use path and recursive", field, key)
	}
	path, ok := m[keyPath].(string)
	if !ok || path == "" {
		return PathSpec{}, fmt.Errorf("%s.path must be a non-empty string", field)
	}
	var recursive bool
	if raw, present := m[keyRecursive]; present {
		recursive, ok = raw.(bool)
		if !ok {
			return PathSpec{}, fmt.Errorf(validationBooleanFormat, field+"."+keyRecursive)
		}
	}
	return PathSpec{Path: path, Recursive: recursive}, nil
}

func pathSpecsFromPaths(paths []string) []PathSpec {
	out := make([]PathSpec, 0, len(paths))
	for _, path := range paths {
		if path != "" {
			out = append(out, PathSpec{Path: path})
		}
	}
	return out
}

func resolvePathSpecs(base string, specs []PathSpec) []PathSpec {
	if len(specs) == 0 {
		return specs
	}
	out := make([]PathSpec, len(specs))
	for i, spec := range specs {
		out[i] = spec
		out[i].Path = resolveConfigPath(base, spec.Path)
	}
	return out
}

func uniquePathSpecs(specs []PathSpec) []PathSpec {
	seen := map[string]int{}
	out := make([]PathSpec, 0, len(specs))
	for _, spec := range specs {
		if spec.Path == "" {
			continue
		}
		if idx, ok := seen[spec.Path]; ok {
			out[idx].Recursive = out[idx].Recursive || spec.Recursive
			continue
		}
		seen[spec.Path] = len(out)
		out = append(out, spec)
	}
	return out
}

func (c *Config) loadServiceDir(dir string, recursive bool) error {
	return c.loadKindDirEntries(dir, kindService, recursive)
}

func (c *Config) loadAppDir(dir string, recursive bool) error {
	return c.loadKindDirEntries(dir, kindApp, recursive)
}

func (c *Config) loadNotifierDir(dir string, recursive bool) error {
	return loadDocumentTree(dir, pathKeyNotifiers, recursive, func(doc *Document) error {
		handled, err := c.mergeNotifierFragment(doc)
		if err != nil {
			return err
		}
		if !handled {
			return fmt.Errorf("%s: %s config directories only support top-level %s", doc.Path, pathKeyNotifiers, pathKeyNotifiers)
		}
		return nil
	})
}

func (c *Config) loadWatchDir(dir string, recursive bool) error {
	return loadDocumentTree(dir, pathKeyWatches, recursive, c.mergeWatchDocument)
}

func (c *Config) loadKindDirEntries(dir, kind string, recursive bool) error {
	return loadDocumentTree(dir, kind, recursive, func(doc *Document) error {
		if err := assignKind(doc, kind); err != nil {
			return err
		}
		c.add(doc)
		return nil
	})
}

// loadDocumentTree reads YAML documents from dir, optionally descending into
// its subdirectories. consume owns the kind-specific merge or registration.
func loadDocumentTree(dir, label string, recursive bool, consume func(*Document) error) error {
	names, subdirs, err := configDirEntries(dir, label)
	if err != nil {
		return err
	}
	for _, name := range names {
		doc, err := loadDocument(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if err := consume(doc); err != nil {
			return err
		}
	}
	if !recursive {
		return nil
	}
	for _, name := range subdirs {
		if err := loadDocumentTree(filepath.Join(dir, name), label, recursive, consume); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) loadCategoryDir(dir, category string, recursive bool) error {
	names, subdirs, err := configDirEntries(dir, "")
	if err != nil {
		return err
	}

	if category == "" && len(names) > 0 {
		return fmt.Errorf("%s: catalog documents must live under services, apps, libs, or patterns", filepath.Join(dir, names[0]))
	}
	for _, name := range names {
		doc, err := loadDocument(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		doc.Category = category
		// Catalog definitions take their kind from the subdirectory
		// (service/app/lib/patterns), so each lives in its own registry; any
		// `kind:` in the file is redundant and ignored.
		doc.Kind = kindForCategory(doc.Category)
		c.add(doc)
	}
	for _, name := range subdirs {
		sub := category
		if sub == "" {
			sub = categoryFromDir(name)
			if sub == "" {
				continue
			}
		} else if !recursive {
			continue
		}
		if err := c.loadCategoryDir(filepath.Join(dir, name), sub, recursive); err != nil {
			return err
		}
	}
	return nil
}

func configDirEntries(dir, label string) (names, subdirs []string, err error) {
	entries, err := hostfs.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		if label == "" {
			return nil, nil, fmt.Errorf("read config dir %s: %w", dir, err)
		}
		return nil, nil, fmt.Errorf("read %s config dir %s: %w", label, dir, err)
	}

	names = make([]string, 0, len(entries))
	for _, e := range entries {
		// Editors and deployment tools keep locks and partial copies under hidden
		// names (`.#web.yml` is a dangling symlink), which must not stop a load.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.IsDir() {
			subdirs = append(subdirs, e.Name())
			continue
		}
		if isYAML(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	slices.Sort(subdirs)
	return names, subdirs, nil
}

// watchEntryFromDocument validates a watch document's shape and returns the
// entry that belongs under Global.Raw["watches"]. It is shared by the base pass,
// which refuses a duplicate name, and by the local-override pass, which merges
// onto an existing entry instead. Both callers transfer ownership of doc.Body.
func watchEntryFromDocument(doc *Document) (map[string]any, error) {
	if _, present := doc.Body[pathKeyWatches]; present {
		return nil, fmt.Errorf("%s: watch documents use top-level name/check fields, not a watches map", doc.Path)
	}
	if declared := cfgval.String(doc.Body[keyKind]); declared != "" && declared != kindWatch {
		return nil, fmt.Errorf("%s: located under a watches directory but declares kind: %s", doc.Path, declared)
	}
	if doc.Name == "" {
		return nil, fmt.Errorf("%s: watch documents must define name", doc.Path)
	}
	if !validDocumentName(doc.Name) {
		return nil, fmt.Errorf("%s: watch name %q must be a simple name without path separators", doc.Path, doc.Name)
	}
	entry := doc.Body
	delete(entry, keyKind)
	delete(entry, keyName)
	return entry, nil
}

// registry returns the mutable map at key under Global.Raw, creating it on first
// use. Watch documents and notifier fragments share this storage contract while
// retaining their own validation and merge rules.
func (c *Config) registry(key string) map[string]any {
	dst, _ := c.Global.Raw[key].(map[string]any)
	if dst == nil {
		dst = map[string]any{}
		c.Global.Raw[key] = dst
	}
	return dst
}

func (c *Config) mergeWatchDocument(doc *Document) error {
	entry, err := watchEntryFromDocument(doc)
	if err != nil {
		return err
	}
	// applyOSSelectors reads an `os:` key of the watches map as a selector and
	// would drop the watch.
	if doc.Name == keyOS {
		return fmt.Errorf("%s: watch name %q is reserved for the os: selector; rename the watch", doc.Path, doc.Name)
	}
	dst := c.registry(pathKeyWatches)
	if _, exists := dst[doc.Name]; exists {
		return fmt.Errorf("%s: watch %q is already defined", doc.Path, doc.Name)
	}
	dst[doc.Name] = entry
	return nil
}

func (c *Config) mergeNotifierFragment(doc *Document) (bool, error) {
	if _, present := doc.Body[pathKeyNotifiers]; !present {
		return false, nil
	}
	name, entry, err := notifierEntryFromDocument(doc)
	if err != nil {
		return true, err
	}
	dst := c.registry(pathKeyNotifiers)
	if _, exists := dst[name]; exists {
		return true, fmt.Errorf("%s: notifier %q is already defined", doc.Path, name)
	}
	dst[name] = entry
	return true, nil
}

// notifierEntryFromDocument validates and expands the single notifier entry
// shape shared by base fragments and per-host overrides. Callers retain
// ownership of duplicate handling and merge precedence.
func notifierEntryFromDocument(doc *Document) (string, any, error) {
	for key := range doc.Body {
		if key != pathKeyNotifiers {
			return "", nil, fmt.Errorf("%s: %s fragments only support top-level %s, got %q", doc.Path, pathKeyNotifiers, pathKeyNotifiers, key)
		}
	}
	raw := expandEnvTree(doc.Body[pathKeyNotifiers])
	entries, ok := raw.(map[string]any)
	if !ok {
		return "", nil, fmt.Errorf("%s: %s must be a mapping", doc.Path, pathKeyNotifiers)
	}
	if len(entries) != 1 {
		return "", nil, fmt.Errorf("%s: %s fragments must contain exactly one entry", doc.Path, pathKeyNotifiers)
	}
	var name string
	var entry any
	for name, entry = range entries {
		break
	}
	return name, entry, nil
}

func loadDocument(path string) (*Document, error) {
	data, err := hostfs.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var body map[string]any
	if err := yaml.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, withoutSource(err))
	}
	if err := singleDocument(data); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if body == nil {
		body = map[string]any{}
	}
	// Kind is derived from the document's location by the caller (assignKind);
	// any `kind:` still present in the body is honored there only as an optional
	// consistency check, so loadDocument leaves Document.Kind unset.
	return &Document{
		Name: cfgval.String(body[keyName]),
		Path: path,
		Body: body,
	}, nil
}

// assignKind sets a document's kind from the location it was read from. The
// `kind:` key is redundant — the directory already determines the kind — so it
// may be omitted. When still present it must match, which catches a file dropped
// into the wrong directory (e.g. a mount under services/).
func assignKind(doc *Document, expected string) error {
	if declared := cfgval.String(doc.Body[keyKind]); declared != "" && declared != expected {
		return fmt.Errorf("%s: located under a %s directory but declares kind: %s", doc.Path, expected, declared)
	}
	doc.Kind = expected
	return nil
}

// add indexes a document by name. The first document under each name wins for
// indexing; duplicate-name detection is reported by validation, which sees the
// later document's path.
func (c *Config) add(doc *Document) {
	// Route by registry namespace, not kind: catalog services and configured
	// services share kind `service` but live in separate registries, keyed by
	// catalog category vs configured location.
	if doc.registryKey() == kindService {
		indexDocument(c.Services, &c.ServiceNames, doc)
	} else {
		names, registry := c.catalogSet(catalogCategoryForKind(doc.Kind))
		indexDocument(registry, names, doc)
	}
	c.docs = append(c.docs, doc)
}

func indexDocument(reg map[string]*Document, names *[]string, doc *Document) {
	*names = append(*names, doc.Name)
	if doc.Name == "" {
		return
	}
	if _, exists := reg[doc.Name]; !exists {
		reg[doc.Name] = doc
	}
}

// CatalogNamesInCategory returns the names of catalog definitions in a category
// (service | app | library), sorted, for category-scoped listings such as
// `apps` and `libs`.
func (c *Config) CatalogNamesInCategory(category string) []string {
	names, _ := c.catalogSet(category)
	namesCopy := append([]string(nil), (*names)...)
	slices.Sort(namesCopy)
	return slices.Compact(namesCopy)
}

// DisplayName returns the human-friendly `display_name` from a document body
// (e.g. "MariaDB"), falling back to fallback — typically the document's own
// `name` — when the field is absent or blank.
func DisplayName(body map[string]any, fallback string) string {
	return bodyString(body, keyDisplayName, fallback, false)
}

// CategoryLabel returns the optional UI grouping category from a document body,
// falling back to fallback when the field is absent or blank.
func CategoryLabel(body map[string]any, fallback string) string {
	return bodyString(body, keyCategory, fallback, true)
}

// bodyString reads a non-blank string field from a document body, optionally
// trimming the returned value, and falls back when absent or blank.
func bodyString(body map[string]any, key, fallback string, trim bool) string {
	if s, ok := body[key].(string); ok && strings.TrimSpace(s) != "" {
		if trim {
			return strings.TrimSpace(s)
		}
		return s
	}
	return fallback
}

func isYAML(name string) bool {
	ext := filepath.Ext(name)
	return ext == yamlFileExt || ext == yamlLongFileExt
}

var pathSpecKeys = set(keyPath, keyRecursive)
