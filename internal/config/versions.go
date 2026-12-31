package config

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/hostfs"
	"sermo/internal/servicemgr"
	"sermo/internal/strutil"
)

// tmplToken is a version-template placeholder. A catalog service name carrying one (e.g.
// `php-fpm%v`, `python%n`) is a template: it materializes into one concrete
// catalog service per discovered value. `placeholder` is replaced in the name; the body
// uses `${variable}`; `capture` is the regex that extracts a value from a globbed
// path, so different tokens accept different value shapes.
type tmplToken struct {
	placeholder string // in the name, e.g. "%v"
	variable    string // in the body, e.g. "version" → ${version}
	capture     string // regex for the value, e.g. "[0-9][^/]*"
	allowEmpty  bool   // whether the marker-less binary materializes an active-slot instance
}

func (t tmplToken) marker() string { return "${" + t.variable + "}" }

// tmplTokens are the supported placeholders. `%v` is a free-form version
// (`8.3`, `12.0.2`); `%n` is a plain integer (`2`, `3`). Discovered values must
// start with a digit, and `%n` rejects anything past the digits so `python%n`
// matches `python3` but not `python3.11`; `%v` and `%n` may additionally
// materialize one empty active-slot value when the marker-less binary exists.
var tmplTokens = []tmplToken{
	{placeholder: "%v", variable: varVersion, capture: "[0-9][^/]*", allowEmpty: true},
	{placeholder: "%n", variable: varN, capture: "[0-9]+", allowEmpty: true},
	{placeholder: "%s", variable: varSep, capture: "[-_]?"},
	{placeholder: "%i", variable: varInstance, capture: "(?:[A-Za-z0-9][A-Za-z0-9_.-]*)?"},
}

const (
	templateCurrentMarker       = "${current}"
	templateCurrentLabel        = "current"
	templateCaptureOffset       = 1
	templateReplacementPairSize = 2
	javaReleaseKeySeparator     = "="
	javaReleaseValueTrimSet     = `"`
	javaReleaseVersionKey       = "JAVA_VERSION"
	// keyVersions is the discovery-metadata map key holding the version instances
	// a service exposes; it is stripped from a concrete resolved definition.
	keyVersions            = "versions"
	keyVersionFrom         = "version_from"
	keyVersionsFrom        = "from"
	keyVersionsRequire     = "require"
	keyVersionsCurrentFrom = "current_from"
	keyVersionsUnversioned = "unversioned"
	keyVersionsSuffix      = "suffix"
	// Template token variable names: the ${...} body variable each placeholder
	// binds, and the key its captured value is stored under in a match.
	varVersion  = "version"
	varN        = "n"
	varSep      = "sep"
	varInstance = "instance"
)

// AppKeyVersionFrom is the app catalog field that delegates version discovery
// to another app document.
const AppKeyVersionFrom = keyVersionFrom

// hasTemplateToken reports whether a catalog name is a version template.
func hasTemplateToken(name string) bool {
	return slices.ContainsFunc(tmplTokens, func(t tmplToken) bool {
		return strings.Contains(name, t.placeholder)
	})
}

// tokensFor returns every template token a name carries, in left-to-right order
// of appearance (e.g. tomcat-%v%s%i → [%v, %s, %i]). A name may combine a
// version (%v/%n), an optional separator (%s) and an instance (%i) so that one
// template materializes a structured identity such as tomcat-8.5-main.
func tokensFor(name string) []tmplToken {
	var out []tmplToken
	for i := 0; i < len(name); {
		if name[i] == '%' {
			matched := false
			for _, t := range tmplTokens {
				if strings.HasPrefix(name[i:], t.placeholder) {
					out = append(out, t)
					i += len(t.placeholder)
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}
		i++
	}
	return out
}

// materializeVersionTemplates replaces every version-template document with one
// concrete document per installed value. Multiple versions of the same
// application can be installed at once, so a single `name: foo%v` (or `foo%n`)
// yields `foo1.2`, `foo3.4`, ... with the token's `${...}` wildcarded. Apps and
// libraries discover from their own `versions.from`/`binary`; catalog services first
// discover from token-bearing `service:` candidates matched against started init
// units, then from explicit `versions.from` or a linked app template
// (`apps: ["php-fpm${version}"]`). `%v` and `%n` may also register an empty
// active-slot value when the marker-less app binary exists (e.g. `php%v` ->
// `php`), and any template can declare `versions.current_from` to materialize
// that active-slot entry explicitly. The template itself is dropped; if nothing
// is installed, no active slot is declared and no document names an instance it
// yields nothing. A catalog service
// template may `uses` a base catalog service (e.g. php-fpm%v uses php-fpm) to inherit its
// checks, rules and processes.
func (c *Config) materializeVersionTemplates(ctx context.Context) {
	c.materializeRegistry(ctx, c.CatalogServiceNames, c.CatalogServices, kindService)
	c.materializeRegistry(ctx, c.AppNames, c.Apps, kindApp)
	c.materializeRegistry(ctx, c.LibraryNames, c.Libraries, kindLibrary)
}

// materializeRegistry materializes the version templates in one registry (the
// catalog service/app/lib map), tagging each concrete instance with that kind so it is
// indexed in the same registry as its template.
func (c *Config) materializeRegistry(ctx context.Context, names []string, reg map[string]*Document, kind string) {
	var templates []*Document
	for _, name := range names {
		if hasTemplateToken(name) {
			if doc, ok := reg[name]; ok {
				templates = append(templates, doc)
			}
		}
	}
	for _, tmpl := range templates {
		body := c.templateBody(tmpl, kind)
		if !c.validateTemplate(tmpl, body) {
			// Invalid discovery metadata must not turn a required path into
			// an unrestricted match, even for catalog readers before Validate.
			c.dropTemplate(tmpl.Name, reg, kind)
			continue
		}
		toks := tokensFor(tmpl.Name)
		instances := c.materializeTemplate(ctx, tmpl, body, toks, kind)
		for _, inst := range instances {
			if existing, ok := reg[inst.Name]; ok {
				c.recordMaterializedNameCollision(kind, tmpl, inst, existing)
				continue
			}
			inst.Category = tmpl.Category
			c.add(inst)
		}
		c.dropTemplate(tmpl.Name, reg, kind)
	}
}

func (c *Config) validateTemplate(tmpl *Document, body map[string]any) bool {
	valid := true
	scope := documentScope(tmpl)
	add := func(format string, args ...any) {
		valid = false
		c.validationIssues = append(c.validationIssues, Issue{Scope: scope, Msg: fmt.Sprintf(format, args...)})
	}
	// templateBody silently skips a base it cannot find, and folds a base
	// template's raw, unmaterialized body; both would drop the inheritance.
	if base := cfgval.String(tmpl.Body[ServiceKeyUses]); base != "" && tmpl.Kind == kindService {
		if _, ok := c.CatalogServices[base]; !ok || hasTemplateToken(base) {
			add("%s %q must name an existing catalog service that is not a template", ServiceKeyUses, base)
		}
	}
	validateVersions(body, add)
	return valid
}

func (c *Config) recordMaterializedNameCollision(kind string, tmpl, inst, existing *Document) {
	c.materializedNameCollisions = append(c.materializedNameCollisions, materializedNameCollision{
		Kind:         kind,
		Name:         inst.Name,
		TemplateName: tmpl.Name,
		TemplatePath: tmpl.Path,
		ExistingPath: existing.Path,
	})
}

// materializeTemplate materializes a template's tokens together from one
// discovery source. A one-token template deliberately uses the same pipeline as
// a composite name, so versions.from and optional-token edge cases cannot drift.
func (c *Config) materializeTemplate(ctx context.Context, tmpl *Document, body map[string]any, toks []tmplToken, kind string) []*Document {
	source := c.templateDiscoverySource(ctx, body, toks, kind)
	named := c.namedTemplateMatches(tmpl.Name, body, toks, kind)
	if len(source.paths) == 0 && len(source.matches) == 0 && len(named) == 0 && len(versionsCurrentFromCandidates(body)) == 0 {
		return nil
	}
	require := versionsRequire(body)
	var out []*Document
	matches := source.templateMatches(toks)
	matches = append(matches, named...)
	matches = dedupeTemplateMatches(matches, toks)
	if kind != kindService {
		matches = dedupeSameBinaryMatches(matches, toks)
	}
	sortTemplateMatches(matches)
	matches = c.withCurrentMatches(matches, tmpl.Name, toks, kind)
	for _, match := range matches {
		// An instance the operator names stays without its files, so that its own
		// preflight and checks report what is missing.
		if !requireSatisfied(require, match.values, toks) && !containsTuple(named, match, toks) {
			continue
		}
		out = append(out, instantiateMulti(body, tmpl.Name, match, toks, tmpl.Path, kind))
	}
	return out
}

func containsTuple(matches []templateMatch, match templateMatch, toks []tmplToken) bool {
	key := tupleKey(toks, match.values)
	return slices.ContainsFunc(matches, func(m templateMatch) bool { return tupleKey(toks, m.values) == key })
}

// versionsRequire returns the optional `versions.require` candidate paths. When
// set, a discovered instance materializes only if at least one of them exists on
// disk (with the captured tokens bound) — so stale service metadata whose
// runtime binary is not installed does not produce a catalog service that would dangle a
// link to an unmaterialized binary app.
func versionsRequire(body map[string]any) []string {
	return versionsStringList(body, keyVersionsRequire)
}

// versionsStringList reads one string-list key of a template's `versions:`
// block; an absent block or key is an empty list.
func versionsStringList(body map[string]any, key string) []string {
	v, ok := body[keyVersions].(map[string]any)
	if !ok {
		return nil
	}
	return cfgval.StringList(v[key])
}

func requireSatisfied(require []string, vals map[string]string, toks []tmplToken) bool {
	if len(require) == 0 {
		return true
	}
	pairs := make([]string, 0, len(toks)*templateReplacementPairSize)
	for _, t := range toks {
		pairs = append(pairs, t.marker(), vals[t.variable])
	}
	repl := strings.NewReplacer(pairs...)
	for _, cand := range require {
		if _, err := hostfs.StatTarget(repl.Replace(cand)); err == nil {
			return true
		}
	}
	return false
}

// templateDiscoverySource returns the started-unit matches or globs (carrying
// all markers) that enumerate a template's instances. Catalog services prefer
// token-bearing service candidates; apps and libraries can discover from
// versions.from or their own variables.binary candidates.
func (c *Config) templateDiscoverySource(ctx context.Context, body map[string]any, toks []tmplToken, kind string) versionDiscovery {
	if kind == kindService {
		if matches := c.serviceTemplateMatches(ctx, body, toks); len(matches) > 0 {
			return versionDiscovery{matches: matches, options: body}
		}
	}
	if paths := pathsContainingAllMarkers(c.versionsFromPaths(body), toks); len(paths) > 0 {
		return versionDiscovery{paths: paths, options: body}
	}
	if kind != kindService {
		return versionDiscovery{
			paths:   pathsContainingAllMarkers(documentBinaryCandidates(body), toks),
			options: body,
			binary:  true,
		}
	}
	for _, name := range cfgval.StringList(body[keyApps]) {
		doc, ok := c.Apps[linkedAppTemplateNameMulti(name, toks)]
		if !ok {
			continue
		}
		appBody := withoutMeta(doc.Body)
		if paths := pathsContainingAllMarkers(c.versionsFromPaths(appBody), toks); len(paths) > 0 {
			return versionDiscovery{paths: paths, options: appBody}
		}
		if paths := pathsContainingAllMarkers(documentBinaryCandidates(appBody), toks); len(paths) > 0 {
			return versionDiscovery{paths: paths, options: appBody, binary: true}
		}
	}
	return versionDiscovery{options: body}
}

func pathsContainingAllMarkers(paths []string, toks []tmplToken) []string {
	var out []string
	for _, path := range paths {
		if containsAllMarkers(path, toks) {
			out = append(out, path)
		}
	}
	return out
}

func containsAllMarkers(path string, toks []tmplToken) bool {
	if path == "" {
		return false
	}
	for _, t := range toks {
		if t.variable == varSep {
			continue
		}
		if !strings.Contains(path, t.marker()) {
			return false
		}
	}
	return true
}

func (c *Config) serviceTemplateMatches(ctx context.Context, body map[string]any, toks []tmplToken) []templateMatch {
	backend := effectiveBackend(c)
	if backend == "" || backend == string(servicemgr.BackendAuto) {
		return nil
	}
	units := c.startedServiceUnits(ctx, backend)
	if len(units) == 0 {
		return nil
	}
	candidates, _ := ServiceCandidates(body, backend, "")
	patterns := serviceUnitPatternsForBackend(backend, candidates, toks)
	if len(patterns) == 0 {
		return nil
	}
	return materializedServiceUnitMatches(patterns, units, toks)
}

func serviceUnitPatternsForBackend(backend string, candidates []string, toks []tmplToken) []string {
	var out []string
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || !containsServiceDiscoveryMarkers(candidate, toks) {
			continue
		}
		out = append(out, servicemgr.NormalizeUnit(servicemgr.Backend(backend), candidate))
	}
	return out
}

func containsServiceDiscoveryMarkers(candidate string, toks []tmplToken) bool {
	hasValueToken := false
	hasAnyMarker := false
	for _, tok := range toks {
		if strings.Contains(candidate, tok.marker()) {
			hasAnyMarker = true
		}
		switch tok.variable {
		case varSep:
			continue
		case varInstance:
			if hasNumericTemplateToken(toks) {
				continue
			}
		default:
			hasValueToken = true
		}
		if !strings.Contains(candidate, tok.marker()) {
			return false
		}
	}
	return hasAnyMarker && (hasValueToken || !hasNumericTemplateToken(toks))
}

func hasNumericTemplateToken(toks []tmplToken) bool {
	for _, tok := range toks {
		if tok.variable == varVersion || tok.variable == varN {
			return true
		}
	}
	return false
}

func materializedServiceUnitMatches(patterns, units []string, toks []tmplToken) []templateMatch {
	var out []templateMatch
	for _, pattern := range patterns {
		re, order := buildMultiRegex(pattern, toks)
		if re == nil {
			continue
		}
		for _, unit := range units {
			sub := re.FindStringSubmatch(unit)
			if sub == nil {
				continue
			}
			values := capturedTokenValues(sub, order, toks)
			normalizeOptionalTupleValues(values)
			out = append(out, templateMatch{
				values:      values,
				matchedPath: unit,
				realPath:    unit,
			})
		}
	}
	return out
}

// namedTemplateMatches materializes the template instances that other documents
// name: a deployed service its catalog service, and any document its apps. This
// keeps a configured instance resolvable after its init unit stops or its package
// is removed, so the daemon can report that state instead of rejecting its whole
// configuration. Discovery remains responsible for finding new instances.
func (c *Config) namedTemplateMatches(templateName string, body map[string]any, toks []tmplToken, kind string) []templateMatch {
	if c == nil || len(toks) == 0 {
		return nil
	}
	var names []string
	switch kind {
	case kindService:
		names = c.usedCatalogServices()
	case kindApp:
		names = c.linkedApps()
	}
	backend := effectiveBackend(c)
	if service, backendSpecific := body[ServiceKeyService].(map[string]any); backendSpecific &&
		backend != "" && backend != string(servicemgr.BackendAuto) {
		if _, supported := service[backend]; !supported {
			return nil
		}
	}
	pattern := templateName
	for _, tok := range toks {
		pattern = strings.ReplaceAll(pattern, tok.placeholder, tok.marker())
	}
	re, order := buildMultiRegex(pattern, toks)
	if re == nil {
		return nil
	}

	registry := c.catalogRegistry(catalogCategoryForKind(kind))
	matches := make([]templateMatch, 0, len(names))
	for _, name := range names {
		sub := re.FindStringSubmatch(name)
		// A document of that name is what the service asks for, even when a
		// template (`nebula-%i`) could also produce it (`nebula-agent`).
		if sub == nil || registry[name] != nil {
			continue
		}
		values := capturedTokenValues(sub, order, toks)
		normalizeOptionalTupleValues(values)
		matches = append(matches, templateMatch{values: values})
	}
	return matches
}

// usedCatalogServices lists the names in the `uses:` of the configured services.
func (c *Config) usedCatalogServices() []string {
	names := make([]string, 0, len(c.ServiceNames))
	for _, serviceName := range c.ServiceNames {
		if doc := c.Services[serviceName]; doc != nil {
			names = append(names, cfgval.String(doc.Body[ServiceKeyUses]))
		}
	}
	return names
}

// linkedApps lists the apps that any document links. Services are materialized
// before apps, so the list holds those of every instance.
func (c *Config) linkedApps() []string {
	names := make([]string, 0, len(c.docs))
	for _, doc := range c.docs {
		names = append(names, cfgval.StringList(doc.Body[keyApps])...)
	}
	return names
}

func linkedAppTemplateNameMulti(name string, toks []tmplToken) string {
	pairs := make([]string, 0, len(toks)*templateReplacementPairSize)
	for _, t := range toks {
		pairs = append(pairs, t.marker(), t.placeholder)
	}
	return strings.NewReplacer(pairs...).Replace(name)
}

// buildMultiRegex compiles an anchored regex matching the discovery path with one
// capture group per token, and returns the tokens in capture order. A non-final
// %v is bounded so it cannot swallow the separator before the instance.
func buildMultiRegex(path string, toks []tmplToken) (*regexp.Regexp, []tmplToken) {
	terminal := ""
	if len(toks) > 0 {
		terminal = toks[len(toks)-1].placeholder
	}
	var sb strings.Builder
	sb.WriteString("^")
	var order []tmplToken
	rest := path
	for rest != "" {
		idx, tk := earliestMarker(rest, toks)
		if tk == nil {
			sb.WriteString(regexp.QuoteMeta(rest))
			break
		}
		sb.WriteString(regexp.QuoteMeta(rest[:idx]))
		sb.WriteString("(" + captureFor(*tk, tk.placeholder == terminal) + ")")
		order = append(order, *tk)
		rest = rest[idx+len(tk.marker()):]
	}
	sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	if err != nil {
		return nil, nil
	}
	return re, order
}

// earliestMarker returns the index and token of the marker that appears first in
// s, or (-1, nil) when none is present.
func earliestMarker(s string, toks []tmplToken) (int, *tmplToken) {
	best := -1
	var bestTok *tmplToken
	for i := range toks {
		idx := strings.Index(s, toks[i].marker())
		if idx >= 0 && (best < 0 || idx < best) {
			best, bestTok = idx, &toks[i]
		}
	}
	return best, bestTok
}

// captureFor returns a token's capture regex. A non-terminal %v excludes the
// `-`/`_` separators so a structured name like tomcat-8.5-main splits cleanly.
func captureFor(tk tmplToken, terminal bool) string {
	if tk.placeholder == "%v" && !terminal {
		return "[0-9][^/_-]*"
	}
	return tk.capture
}

func tupleKey(toks []tmplToken, vals map[string]string) string {
	parts := make([]string, 0, len(toks))
	for _, t := range toks {
		parts = append(parts, vals[t.variable])
	}
	return strings.Join(parts, "\x00")
}

// instantiateMulti bakes one discovered tuple into a concrete document: each
// token placeholder in the name and each `${...}` marker in the body is bound to
// its captured value in a single pass.
func instantiateMulti(body map[string]any, templateName string, match templateMatch, toks []tmplToken, path, kind string) *Document {
	name := materializedTemplateName(templateName, match, toks)
	bodyPairs := make([]string, 0, (len(toks)+1)*templateReplacementPairSize)
	for _, t := range toks {
		v := match.values[t.variable]
		bodyPairs = append(bodyPairs, t.marker(), v)
	}
	bodyPairs = append(bodyPairs, templateCurrentMarker, templateCurrentValue(match.current))
	out := bindTokensMap(body, strings.NewReplacer(bodyPairs...))
	if templateMatchHasEmptyValue(match, toks) {
		applyUnversionedOverrides(out)
	}
	return finalizeMaterialized(out, body, name, path, kind, templateName, match)
}

// finalizeMaterialized bakes the shared tail of materialization: out is the
// already token-bound body, body the original template body (read for binary
// resolution and the current-label check). It injects the resolved binary,
// stamps name, strips discovery metadata and wraps the result in a concrete
// Document.
func finalizeMaterialized(out, body map[string]any, name, path, kind, templateName string, match templateMatch) *Document {
	injectMaterializedBinary(out, materializedBinaryFromMatch(body, kind, match))
	out[keyName] = name
	trimMaterializedMetadata(out)
	delete(out, keyVersions) // discovery metadata, not part of the concrete definition
	return &Document{
		Kind:                 kind,
		Name:                 name,
		Path:                 path,
		Body:                 out,
		TemplateBaseName:     templateBaseName(templateName),
		TemplateCurrentLabel: templateUsesCurrentLabel(body),
	}
}

type templateMatch struct {
	values        map[string]string
	matchedPath   string
	realPath      string
	currentPaths  []string
	matchedBinary bool
	current       bool
}

func materializedTemplateMatches(discoverPaths []string, matchedBinary bool, options map[string]any, toks []tmplToken) []templateMatch {
	matches := stripVersionSuffixes(discoverTokenMatches(discoverPaths, toks, matchedBinary), options)
	if tok, ok := unversionedTemplateToken(toks); ok && versionUnversionedEnabled(options, tok) {
		matches = append(matches, currentFromTemplateMatches(options, toks)...)
	}
	if len(toks) == 1 && versionUnversionedEnabled(options, toks[0]) {
		for _, discoverPath := range discoverPaths {
			if path, ok := unversionedVersionPath(discoverPath, toks[0]); ok {
				matches = append(matches, templateMatch{
					values:      map[string]string{toks[0].variable: ""},
					matchedPath: path,
					realPath:    realPathFor(path),
				})
			}
		}
	}
	return matches
}

// stripVersionSuffixes trims the `versions.suffix` globs from each discovered
// `${version}` value. A package that ships one binary per subcommand
// (Berkeley DB's db5.3_archive, db5.3_dump, ...) otherwise materializes one app
// per subcommand, because a trailing `%v` captures everything after the name.
// Declaring `suffix: "_*"` makes all of those collapse to version 5.3, which
// dedupeTemplateMatches then folds into a single instance.
//
// Trimming is best effort per value: a value that does not end in the suffix,
// or that the suffix would consume entirely, is kept whole. A version only ever
// gets shorter, so it stays digit-leading and can never grow into another one.
func stripVersionSuffixes(matches []templateMatch, options map[string]any) []templateMatch {
	globs := versionsSuffixGlobs(options)
	if len(globs) == 0 {
		return matches
	}
	for _, match := range matches {
		value, ok := match.values[varVersion]
		if !ok || value == "" {
			continue
		}
		if trimmed, ok := trimVersionSuffix(value, globs); ok {
			match.values[varVersion] = trimmed
		}
	}
	return matches
}

func versionsSuffixGlobs(body map[string]any) []string {
	return versionsStringList(body, keyVersionsSuffix)
}

// trimVersionSuffix removes the longest match of any suffix glob anchored at the
// end of value. Globs use the same `*` / `?` wildcards as a discovery path, but
// match a version value rather than a filesystem path.
func trimVersionSuffix(value string, globs []string) (string, bool) {
	best := value
	for _, glob := range globs {
		re := suffixGlobRegexp(glob)
		if re == nil {
			continue
		}
		loc := re.FindStringIndex(value)
		if loc == nil {
			continue
		}
		if candidate := value[:loc[0]]; len(candidate) < len(best) {
			best = candidate
		}
	}
	if best == value || best == "" {
		return value, false
	}
	return best, true
}

// suffixGlobRegexp compiles a suffix glob into a regex anchored at the end of the
// value. The leftmost match wins in FindStringIndex, so the longest suffix is
// what gets trimmed.
func suffixGlobRegexp(glob string) *regexp.Regexp {
	if glob == "" {
		return nil
	}
	var sb strings.Builder
	for _, r := range glob {
		switch r {
		case '*':
			sb.WriteString("[^/]*")
		case '?':
			sb.WriteString("[^/]")
		default:
			sb.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re, err := regexp.Compile(sb.String() + "$")
	if err != nil {
		return nil
	}
	return re
}

func unversionedTemplateToken(toks []tmplToken) (tmplToken, bool) {
	for _, tok := range toks {
		if tok.allowEmpty {
			return tok, true
		}
	}
	return tmplToken{}, false
}

func currentFromTemplateMatches(body map[string]any, toks []tmplToken) []templateMatch {
	paths := versionsCurrentFromCandidates(body)
	if len(paths) == 0 {
		return nil
	}
	values := make(map[string]string, len(toks))
	for _, tok := range toks {
		values[tok.variable] = ""
	}
	path := firstExistingStringPath(paths)
	if path == "" {
		return nil
	}
	return []templateMatch{{
		values:       values,
		matchedPath:  path,
		realPath:     realPathFor(path),
		currentPaths: paths,
	}}
}

// discoverTokenMatches globs each discovery path with every marker wildcarded
// and keeps the matched path alongside the captured token values. When the
// discovery source is variables.binary, the matched path is the concrete runtime
// binary and should be baked into the materialized app/library.
func discoverTokenMatches(paths []string, toks []tmplToken, matchedBinary bool) []templateMatch {
	var out []templateMatch
	for _, path := range paths {
		if !containsAllMarkers(path, toks) {
			continue
		}
		pairs := make([]string, 0, len(toks)*templateReplacementPairSize)
		for _, t := range toks {
			pairs = append(pairs, t.marker(), "*")
		}
		matches, err := filepath.Glob(strings.NewReplacer(pairs...).Replace(path))
		if err != nil {
			continue
		}
		re, order := buildMultiRegex(path, toks)
		if re == nil {
			continue
		}
		for _, matchPath := range matches {
			sub := re.FindStringSubmatch(matchPath)
			if sub == nil {
				continue
			}
			values := capturedTokenValues(sub, order, toks)
			realPath := realPathFor(matchPath)
			values = refineMatchValues(values, path, realPath, toks)
			normalizeOptionalTupleValues(values)
			out = append(out, templateMatch{
				values:        values,
				matchedPath:   matchPath,
				realPath:      realPath,
				matchedBinary: matchedBinary,
			})
		}
	}
	return out
}

func addImplicitTokenValues(values map[string]string, toks []tmplToken) {
	for _, tok := range toks {
		if _, ok := values[tok.variable]; ok {
			continue
		}
		if tok.variable == varSep || tok.variable == varInstance {
			values[tok.variable] = ""
		}
	}
}

func normalizeOptionalTupleValues(values map[string]string) {
	if values[varInstance] == "" {
		values[varSep] = ""
	}
}

func refineMatchValues(values map[string]string, pattern, realPath string, toks []tmplToken) map[string]string {
	refined := refineMatchValuesFromRealPath(values, pattern, realPath, toks)
	return refineJavaReleaseVersion(refined, realPath)
}

func refineMatchValuesFromRealPath(values map[string]string, pattern, realPath string, toks []tmplToken) map[string]string {
	if realPath == "" {
		return values
	}
	patternParts := splitCleanPath(pattern)
	realParts := splitCleanPath(realPath)
	limit := min(len(realParts), len(patternParts))
	for offset := range limit {
		patternPart := patternParts[len(patternParts)-1-offset]
		if !strings.Contains(patternPart, "${") {
			continue
		}
		realPart := realParts[len(realParts)-1-offset]
		re, order := buildMultiRegex(patternPart, toks)
		if re == nil {
			continue
		}
		sub := re.FindStringSubmatch(realPart)
		if sub == nil {
			continue
		}
		out := maps.Clone(values)
		for i, tk := range order {
			out[tk.variable] = sub[i+templateCaptureOffset]
		}
		normalizeOptionalTupleValues(out)
		return out
	}
	return values
}

func splitCleanPath(path string) []string {
	return strings.Split(filepath.Clean(path), string(os.PathSeparator))
}

func refineJavaReleaseVersion(values map[string]string, realPath string) map[string]string {
	current := values[varVersion]
	if current == "" || filepath.Base(realPath) != "java" || filepath.Base(filepath.Dir(realPath)) != "bin" {
		return values
	}
	releasePath := filepath.Join(filepath.Dir(filepath.Dir(realPath)), "release")
	data, err := hostfs.ReadFile(releasePath)
	if err != nil {
		return values
	}
	version := javaReleaseVersion(string(data))
	if !moreSpecificVersion(version, current) {
		return values
	}
	out := maps.Clone(values)
	out[varVersion] = version
	return out
}

func javaReleaseVersion(data string) string {
	for line := range strings.SplitSeq(data, configLineSeparator) {
		key, value, ok := strings.Cut(line, javaReleaseKeySeparator)
		if !ok || key != javaReleaseVersionKey {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), javaReleaseValueTrimSet)
	}
	return ""
}

func moreSpecificVersion(candidate, current string) bool {
	if candidate == "" || candidate == current {
		return false
	}
	return strings.HasPrefix(candidate, current+".") || strings.HasPrefix(candidate, current+"_")
}

func dedupeTemplateMatches(matches []templateMatch, toks []tmplToken) []templateMatch {
	seen := map[string]bool{}
	out := make([]templateMatch, 0, len(matches))
	for _, match := range matches {
		key := tupleKey(toks, match.values)
		if templateMatchHasEmptyValue(match, toks) {
			key = "unversioned:" + key
		}
		if key == "" {
			key = match.realPath
		}
		if key == "" {
			key = match.matchedPath
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, match)
	}
	return out
}

// dedupeSameBinaryMatches keeps one app or library instance per real binary and
// version. Overlapping `binary:` candidates can match one directory twice with
// different token values: Java's `${instance}-bin-${version}` reads
// `openjdk-bin-17` as instance "openjdk" and the later `${instance}-${version}`
// reads it as "openjdk-bin", so one JVM materialized as two apps and every
// sampling round started it twice. Candidates are listed most specific first
// and matches keep that order here, so the first identity wins.
//
// The version is part of the identity because a real path alone is not one:
// Gentoo links python2 and python3 to the same python-exec wrapper, and those
// are two installs.
//
// Catalog services are exempt: their instances are init units, and several of
// them (php-fpm pools, Tomcat instances) legitimately share one binary. The
// empty active-slot match is exempt too, since it names the current version
// alongside its own versioned instance by design.
func dedupeSameBinaryMatches(matches []templateMatch, toks []tmplToken) []templateMatch {
	seen := map[string]bool{}
	out := make([]templateMatch, 0, len(matches))
	for _, match := range matches {
		if match.matchedBinary && match.realPath != "" && !templateMatchHasEmptyValue(match, toks) {
			key := match.realPath + "\x00" + match.values[varVersion] + "\x00" + match.values[varN]
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, match)
	}
	return out
}

func sortTemplateMatches(matches []templateMatch) {
	slices.SortFunc(matches, func(a, b templateMatch) int {
		if c := strutil.CompareVersions(a.values[varVersion], b.values[varVersion]); c != 0 {
			return c
		}
		if c := strutil.CompareVersions(a.values[varN], b.values[varN]); c != 0 {
			return c
		}
		if c := strings.Compare(a.values[varInstance], b.values[varInstance]); c != 0 {
			return c
		}
		return strings.Compare(a.matchedPath, b.matchedPath)
	})
}

func realPathFor(path string) string {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return realPath
}

func (c *Config) withCurrentMatches(matches []templateMatch, templateName string, toks []tmplToken, kind string) []templateMatch {
	candidates := currentPathsFromUnversionedMatches(matches, toks)
	candidates = append(candidates, c.templateCurrentCandidatePaths(templateName, kind)...)
	if len(candidates) == 0 {
		return matches
	}
	for i := range matches {
		if templateMatchHasEmptyValue(matches[i], toks) {
			continue
		}
		if templateMatchMatchesAnyPath(matches[i], candidates) {
			matches[i].current = true
		}
	}
	return matches
}

func currentPathsFromUnversionedMatches(matches []templateMatch, toks []tmplToken) []string {
	var paths []string
	for _, match := range matches {
		if !templateMatchHasEmptyValue(match, toks) || match.matchedPath == "" {
			continue
		}
		if len(match.currentPaths) > 0 {
			paths = append(paths, match.currentPaths...)
			continue
		}
		paths = append(paths, match.matchedPath)
	}
	return paths
}

func templateMatchHasEmptyValue(match templateMatch, toks []tmplToken) bool {
	for _, tok := range toks {
		if (tok.variable == varVersion || tok.variable == varN) && match.values[tok.variable] == "" {
			return true
		}
	}
	return false
}

func (c *Config) templateCurrentCandidatePaths(templateName, kind string) []string {
	baseName := templateBaseName(templateName)
	if baseName == "" {
		return nil
	}
	_, registry := c.catalogSet(catalogCategoryForKind(kind))
	doc := registry[baseName]
	if doc == nil || doc.Name == templateName {
		return nil
	}
	path := DocumentBinary(doc.Body)
	if path == "" {
		return nil
	}
	return []string{path}
}

func templateBaseName(templateName string) string {
	first := len(templateName)
	for _, tok := range tmplTokens {
		if idx := strings.Index(templateName, tok.placeholder); idx >= 0 && idx < first {
			first = idx
		}
	}
	if first == len(templateName) {
		return ""
	}
	return strings.TrimRight(templateName[:first], "-_.")
}

func templateMatchMatchesAnyPath(match templateMatch, paths []string) bool {
	for _, path := range paths {
		if sameFile(path, match.matchedPath) || sameFile(path, match.realPath) {
			return true
		}
	}
	return false
}

func sameFile(a, b string) bool {
	ainfo, err := hostfs.StatTarget(a)
	if err != nil {
		return false
	}
	binfo, err := hostfs.StatTarget(b)
	if err != nil {
		return false
	}
	return os.SameFile(ainfo, binfo)
}

type versionDiscovery struct {
	paths   []string
	matches []templateMatch
	options map[string]any
	binary  bool
}

func (d versionDiscovery) templateMatches(toks []tmplToken) []templateMatch {
	if len(d.matches) > 0 {
		return d.matches
	}
	return materializedTemplateMatches(d.paths, d.binary, d.options, toks)
}

// versionsFromPaths returns the explicit `versions.from` discovery globs for the
// configured init backend. A plain string/list is backend-neutral. A map selects
// only the active backend branch (`systemd` or `openrc`) so stray unit files from
// the inactive init system do not materialize catalog services.
func (c *Config) versionsFromPaths(body map[string]any) []string {
	return versionsFromPathsForBackend(body, effectiveBackend(c))
}

func versionsFromPathsForBackend(body map[string]any, backend string) []string {
	if v, ok := body[keyVersions].(map[string]any); ok {
		return versionFromPaths(v[keyVersionsFrom], backend)
	}
	return nil
}

func versionFromPaths(raw any, backend string) []string {
	if m, ok := raw.(map[string]any); ok {
		return cfgval.StringList(m[backend])
	}
	return cfgval.StringList(raw)
}

func versionsCurrentFromCandidates(body map[string]any) []string {
	return versionsStringList(body, keyVersionsCurrentFrom)
}

func versionUnversionedEnabled(body map[string]any, tok tmplToken) bool {
	versions, ok := body[keyVersions].(map[string]any)
	if !ok {
		return tok.allowEmpty
	}
	raw, present := versions[keyVersionsUnversioned]
	if !present {
		return tok.allowEmpty
	}
	if b, ok := raw.(bool); ok {
		return b
	}
	opts, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	if enabled, present := opts[keyEnabled]; present {
		return cfgval.Bool(enabled)
	}
	return true
}

func unversionedVersionPath(discoverPath string, tok tmplToken) (string, bool) {
	marker := tok.marker()
	if !strings.Contains(discoverPath, marker) {
		return "", false
	}
	path := strings.ReplaceAll(discoverPath, marker, "")
	_, err := hostfs.StatTarget(path)
	return path, err == nil
}

// templateBody returns the template's body folded onto its `uses` base (if any),
// with the resolution-control keys stripped. The `${...}` references are left
// intact for instantiateMulti to bind.
func (c *Config) templateBody(tmpl *Document, kind string) map[string]any {
	body := withoutMeta(tmpl.Body)
	if base := cfgval.String(tmpl.Body[ServiceKeyUses]); base != "" {
		if src, ok := c.CatalogServices[base]; ok {
			body = mergeDocument(withoutMeta(src.Body), body)
		}
	}
	body[keyKind] = kind
	return body
}

func templateUsesCurrentLabel(body map[string]any) bool {
	for _, key := range []string{keyDisplayName, keyDescription} {
		if strings.Contains(cfgval.String(body[key]), templateCurrentMarker) {
			return true
		}
	}
	return false
}

func materializedTemplateName(templateName string, match templateMatch, toks []tmplToken) string {
	if templateMatchHasEmptyValue(match, toks) {
		if base := templateBaseName(templateName); base != "" {
			return base
		}
	}
	name := templateName
	for _, tok := range toks {
		name = strings.ReplaceAll(name, tok.placeholder, match.values[tok.variable])
	}
	return strings.TrimSpace(name)
}

func templateCurrentValue(current bool) string {
	if current {
		return templateCurrentLabel
	}
	return ""
}

func materializedBinaryFromMatch(body map[string]any, kind string, match templateMatch) string {
	if kind != kindApp && kind != kindLibrary {
		return ""
	}
	if len(match.currentPaths) > 0 {
		return match.matchedPath
	}
	if match.matchedPath == "" {
		return ""
	}
	if match.matchedBinary {
		return match.matchedPath
	}
	if len(documentBinaryCandidates(body)) > 0 {
		return ""
	}
	return match.matchedPath
}

func injectMaterializedBinary(out map[string]any, binary string) {
	if binary == "" {
		return
	}
	vars, _ := out[sectionVariables].(map[string]any)
	if vars == nil {
		vars = map[string]any{}
		out[sectionVariables] = vars
	}
	vars[VariableKeyBinary] = binary
}

func trimMaterializedMetadata(out map[string]any) {
	for _, key := range []string{keyName, keyDisplayName, keyDescription} {
		if value, ok := out[key].(string); ok {
			out[key] = strings.TrimSpace(value)
		}
	}
}

func applyUnversionedOverrides(out map[string]any) {
	versions, ok := out[keyVersions].(map[string]any)
	if !ok {
		return
	}
	overrides, ok := versions[keyVersionsUnversioned].(map[string]any)
	if !ok {
		return
	}
	for key, value := range overrides {
		if key == keyEnabled {
			continue
		}
		out[key] = value
	}
}

// bindTokens applies a Replacer to every string of the tree in one pass,
// cloning maps/lists as it goes — so multiple built-in tokens (arch, os) cost
// one tree walk instead of one per token.
func bindTokens(v any, repl *strings.Replacer) any {
	switch t := v.(type) {
	case string:
		return repl.Replace(t)
	case map[string]any:
		return bindTokensMap(t, repl)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = bindTokens(e, repl)
		}
		return out
	default:
		return t
	}
}

func bindTokensMap(tree map[string]any, repl *strings.Replacer) map[string]any {
	out := make(map[string]any, len(tree))
	for key, value := range tree {
		out[key] = bindTokens(value, repl)
	}
	return out
}

// dropTemplate removes a version template (and its document) from its registry
// once its concrete instances are registered.
func (c *Config) dropTemplate(name string, reg map[string]*Document, kind string) {
	delete(reg, name)
	names, _ := c.catalogSet(catalogCategoryForKind(kind))
	*names = slices.DeleteFunc(*names, func(candidate string) bool { return candidate == name })
	docs := make([]*Document, 0, len(c.docs))
	for _, d := range c.docs {
		if d.Kind == kind && d.Name == name {
			continue
		}
		docs = append(docs, d)
	}
	c.docs = docs
}

func capturedTokenValues(sub []string, order, tokens []tmplToken) map[string]string {
	values := make(map[string]string, len(order))
	for i, token := range order {
		values[token.variable] = sub[i+templateCaptureOffset]
	}
	addImplicitTokenValues(values, tokens)
	return values
}
