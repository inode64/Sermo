package checks

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
)

// buildCommandCheck builds a check that runs a command and asserts its exit code.
func buildCommandCheck(b base, entry map[string]any, runner execx.Runner) (Check, string) {
	argv := cfgval.StringArray(entry[CheckKeyCommand])
	if len(argv) == 0 {
		return nil, "command check requires a non-empty command array"
	}
	stdout, warn := ParseOutputMatcher(entry[CheckKeyExpectStdout])
	if warn != "" {
		return nil, "command check expect_stdout " + warn
	}
	stderr, warn := ParseOutputMatcher(entry[CheckKeyExpectStderr])
	if warn != "" {
		return nil, "command check expect_stderr " + warn
	}
	version, warn := ParseVersionMatcher(entry[CheckKeyVersionMatch])
	if warn != "" {
		return nil, "command check version_match " + warn
	}
	analyzer, warn := parseAnalyzer(entry)
	if warn != "" {
		return nil, "command check " + warn
	}
	exports, warn := parseCommandExports(b.name, entry)
	if warn != "" {
		return nil, "command check " + warn
	}
	expectJSON, warn := parseJSONAssertions(entry[CheckKeyExpectJSON])
	if warn != "" {
		return nil, "command check " + warn
	}
	increases, window, err := parseFieldIncreases(entry, ParseJSONPath)
	if err != nil {
		return nil, "command check " + err.Error()
	}
	ifExists, warn := parseIfExists(entry)
	if warn != "" {
		return nil, "command check " + warn
	}
	c := commandCheck{base: b, runner: runner, argv: argv, user: cfgval.String(entry[CheckKeyUser]), ifExists: ifExists, expectExit: parseExpectExit(entry), stdout: stdout, stdoutGrades: outputGrades(b.levels), stderr: stderr, version: version, exports: exports, analyzer: analyzer,
		numeric: cfgval.AsString(entry[CheckKeyUnit]) != "", expectJSON: expectJSON, increases: increases, window: window}
	if c.onChange = cfgval.Bool(entry[CheckKeyOnChange]); c.onChange {
		c.changeLevel, _ = cfgval.Int(entry[CheckKeyChangeLevel])
		c.state = &cmdState{}
	}
	return c, ""
}

func parseExpectExit(entry map[string]any) []int {
	if v, ok := cfgval.IntList(entry[CheckKeyExpectExit]); ok {
		return v
	}
	return []int{CommandDefaultExpectedExit}
}

// ValidateCommandIfExists uses the builder's parser without touching the host.
func ValidateCommandIfExists(entry map[string]any) error {
	if _, warning := parseIfExists(entry); warning != "" {
		return errors.New(warning)
	}
	return nil
}

func parseIfExists(entry map[string]any) (string, string) {
	raw, present := entry[CheckKeyIfExists]
	if !present {
		return "", ""
	}
	path := cfgval.String(raw)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Sprintf("%s %q must be an absolute, clean path", CheckKeyIfExists, path)
	}
	return path, ""
}

type commandExport struct {
	name         string
	from         string
	trim         bool
	defaultValue string
	regex        *regexp.Regexp
	shortVersion bool
}

// ValidateCommandExports uses the builder's parser without running a command or
// adding the implicit exports of reserved command names.
func ValidateCommandExports(entry map[string]any) error {
	_, warning := parseCommandExports("", entry)
	if warning != "" {
		return errors.New(warning)
	}
	return nil
}

func parseCommandExports(checkName string, entry map[string]any) ([]commandExport, string) {
	exports := map[string]commandExport{}
	switch checkName {
	case DataKeyVersion:
		exports[DataKeyVersion] = defaultCommandExport(DataKeyVersion)
		short := defaultCommandExport(DataKeyVersionShort)
		short.shortVersion = true
		exports[DataKeyVersionShort] = short
	case DataKeyVersionShort:
		exports[checkName] = defaultCommandExport(checkName)
	}
	specs, present, ok := cfgval.MapAt(entry, CheckKeyExport)
	if !present {
		return sortedCommandExports(exports), ""
	}
	if !ok {
		return nil, CheckKeyExport + " must be a mapping of variable name -> export rule"
	}
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		if !validCommandExportName(name) {
			errs = append(errs, fmt.Sprintf("export variable %q must be a simple variable name", name))
		}
		spec, ok := specs[name].(map[string]any)
		if !ok {
			errs = append(errs, commandExportPath(name)+mustBeMappingSuffix)
			continue
		}
		e := defaultCommandExport(name)
		if from := cfgval.String(spec[CheckKeyFrom]); from != "" {
			e.from = from
		}
		switch e.from {
		case AnalyzeStreamStdout, AnalyzeStreamStderr:
		default:
			errs = append(errs, commandExportPath(name, CheckKeyFrom)+" must be "+AnalyzeExportStreamSummary)
		}
		if rawTrim, present := spec[CheckKeyTrim]; present {
			v, ok := rawTrim.(bool)
			if !ok {
				errs = append(errs, commandExportPath(name, CheckKeyTrim)+" must be a boolean")
			}
			e.trim = v
		}
		if rawDefault, present := spec[CheckKeyDefault]; present {
			e.defaultValue = cfgval.String(rawDefault)
		}
		if rawRegex, present := spec[CheckKeyRegex]; present {
			pattern := cfgval.String(rawRegex)
			if pattern == "" {
				errs = append(errs, commandExportPath(name, CheckKeyRegex)+" must be non-empty")
				continue
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				errs = append(errs, commandExportPath(name, CheckKeyRegex)+" is invalid: "+err.Error())
				continue
			}
			e.regex = re
		}
		exports[name] = e
	}
	if len(errs) > 0 {
		return nil, strings.Join(errs, "\n")
	}
	return sortedCommandExports(exports), ""
}

func validCommandExportName(name string) bool {
	if name == "" || strings.Contains(name, ".") {
		return false
	}
	for _, r := range name {
		if r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' {
			continue
		}
		return false
	}
	return true
}

func commandExportPath(name string, fields ...string) string {
	const commandExportPathPrefixParts = 2

	parts := make([]string, 0, len(fields)+commandExportPathPrefixParts)
	parts = append(parts, CheckKeyExport, name)
	parts = append(parts, fields...)
	return strings.Join(parts, ".")
}

func defaultCommandExport(name string) commandExport {
	return commandExport{name: name, from: AnalyzeStreamStdout, trim: true}
}

var commandShortVersionRE = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

const (
	commandRegexFullMatchGroup     = 0
	commandRegexFirstCaptureGroup  = 1
	commandRegexMinCapturedMatches = 2
)

func commandShortVersion(s string) string {
	if dotted := commandShortVersionRE.FindString(s); dotted != "" {
		return dotted
	}
	if match := shortIntegerVersionRE.FindStringSubmatch(s); len(match) >= commandRegexMinCapturedMatches {
		return match[commandRegexFirstCaptureGroup]
	}
	return ""
}

func sortedCommandExports(exports map[string]commandExport) []commandExport {
	if len(exports) == 0 {
		return nil
	}
	out := make([]commandExport, 0, len(exports))
	for _, name := range slices.Sorted(maps.Keys(exports)) {
		out = append(out, exports[name])
	}
	return out
}

func (e commandExport) value(stdout, stderr string) string {
	source := stdout
	if e.from == AnalyzeStreamStderr {
		source = stderr
	}
	value := source
	if e.regex != nil {
		match := e.regex.FindStringSubmatch(source)
		switch {
		case match == nil:
			value = e.defaultValue
		case len(match) >= commandRegexMinCapturedMatches:
			value = match[commandRegexFirstCaptureGroup]
		default:
			value = match[commandRegexFullMatchGroup]
		}
	} else if e.shortVersion {
		value = commandShortVersion(source)
		if value == "" {
			value = e.defaultValue
		}
	}
	if e.trim {
		value = strings.TrimSpace(value)
	}
	return value
}
