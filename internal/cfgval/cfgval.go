// Package cfgval coerces the loosely-typed values produced by decoding YAML into
// map[string]any trees into the concrete Go types the rest of Sermo
// needs. Every package decoded config values the same way before; centralizing
// the coercion here keeps one definition per concept so the variants cannot
// drift apart.
package cfgval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"sermo/internal/units"
)

const (
	maxInt = int(^uint(0) >> 1)
	minInt = -maxInt - 1
)

const (
	floatFormatFixed   = 'f'
	floatPrecisionAuto = -1
	numericBaseDecimal = 10
	numericBits64      = 64
)

const (
	// PercentSuffix is the canonical suffix for percentage config thresholds.
	PercentSuffix = "%"

	percentMin = 0
	percentMax = 100
)

const entryKeyEnabled = "enabled"

// TCP port bounds shared by configuration, CLI parsing and network clients.
const (
	// MinTCPPort is the lowest valid TCP/UDP port number operators can configure.
	MinTCPPort = 1
	// MaxTCPPort is the highest valid TCP/UDP port number operators can configure.
	MaxTCPPort = 65535
)

// TCPPortRange describes the accepted TCP/UDP port range for diagnostics.
func TCPPortRange() string {
	return strconv.Itoa(MinTCPPort) + ".." + strconv.Itoa(MaxTCPPort)
}

// PercentRange describes the accepted percentage range for diagnostics.
func PercentRange() string {
	return strconv.Itoa(percentMin) + ".." + strconv.Itoa(percentMax)
}

// Comparison/assertion operator vocabulary shared by configuration validation
// and runtime checks.
const (
	CompareOpGreaterEqual = ">="
	CompareOpGreater      = ">"
	CompareOpLessEqual    = "<="
	CompareOpLess         = "<"
	CompareOpEqual        = "=="
	CompareOpNotEqual     = "!="
	AssertOpContains      = "contains"
	AssertOpRegex         = "=~"

	CompareOpSummary = ">=, >, <=, <, ==, !="
	AssertOpSummary  = "==, !=, >, >=, <, <=, contains, =~"
)

// AsString returns v when it is a string, or "" otherwise. Use it for fields
// that must already be strings; a non-string value is ignored (typically caught
// as a validation error elsewhere). To coerce any scalar to its string form,
// use String instead.
func AsString(v any) string {
	s, _ := v.(string)
	return s
}

// String coerces any scalar — string, bool, integer or float — to its string
// form, returning "" for nil and the fmt %v form for anything else.
func String(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, numericBaseDecimal)
	case uint64:
		return strconv.FormatUint(t, numericBaseDecimal)
	case float64:
		return strconv.FormatFloat(t, floatFormatFixed, floatPrecisionAuto, numericBits64)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

// StringList coerces a scalar-or-list field into a slice of non-empty
// strings: a []any yields its string elements, a []string (a live check result
// before JSON hydration) its non-empty entries, and a bare string a
// single-element slice. Non-string elements and empty strings are skipped.
func StringList(v any) []string {
	switch t := v.(type) {
	case []any:
		return nonEmptyStrings(t)
	case []string:
		out := make([]string, 0, len(t))
		for _, s := range t {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if t != "" {
			return []string{t}
		}
	}
	return nil
}

// StrictStringList reads a scalar-or-list YAML field as non-empty strings and
// reports an error when the field is neither a string nor a string list.
func StrictStringList(v any) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case string:
		if t == "" {
			return nil, nil
		}
		return []string{t}, nil
	case []any:
		return strictStrings(t, false)
	case []string:
		return StringList(t), nil
	default:
		return nil, errors.New("unsupported")
	}
}

// StrictStringArray reads a YAML list as strings, preserving empty strings and
// reporting an error for non-list values or non-string list items.
func StrictStringArray(v any) ([]string, error) {
	switch t := v.(type) {
	case []any:
		return strictStrings(t, true)
	case []string:
		return append([]string(nil), t...), nil
	default:
		return nil, errors.New("unsupported")
	}
}

func strictStrings(list []any, keepEmpty bool) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, errors.New("non-string item")
		}
		if s != "" || keepEmpty {
			out = append(out, s)
		}
	}
	return out, nil
}

// IsStringOrStringList reports whether v is a YAML string or a YAML list whose
// items are all strings.
func IsStringOrStringList(v any) bool {
	if _, ok := v.(string); ok {
		return true
	}
	list, ok := v.([]any)
	return ok && hasOnlyStrings(list)
}

// IsNonEmptyStringList reports whether v is a YAML string or string list with
// at least one non-empty string and no non-string list items.
func IsNonEmptyStringList(v any) bool {
	list, err := StrictStringList(v)
	return err == nil && len(list) > 0
}

// IsNonEmptyStringArray reports whether v is a non-empty YAML list whose items
// are all non-empty strings.
func IsNonEmptyStringArray(v any) bool {
	list, ok := v.([]any)
	return ok && len(nonEmptyStrings(list)) == len(list) && len(list) > 0
}

func hasOnlyStrings(list []any) bool {
	for _, item := range list {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

// StringArray coerces a list YAML field into a slice of non-empty strings.
// Unlike StringList it does not accept a bare string, so it suits fields that
// must be a list (a command's argv, a check's metric counters).
func StringArray(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	return nonEmptyStrings(list)
}

// nonEmptyStrings returns the non-empty string elements of a decoded YAML list,
// dropping non-strings and blanks — the shared body of StringList/StringArray.
func nonEmptyStrings(list []any) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// StringMap coerces a YAML mapping into a map[string]string, coercing each value
// with String. It returns nil for a non-mapping or an empty mapping.
func StringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		out[k] = String(val)
	}
	return out
}

// MapAt reads an optional mapping at key. present distinguishes a missing key
// from a present value that is not a mapping.
func MapAt(tree map[string]any, key string) (mapping map[string]any, present, ok bool) {
	value, present := tree[key]
	if !present {
		return nil, false, false
	}
	mapping, ok = value.(map[string]any)
	return mapping, true, ok
}

// MappingSection reads an optional mapping section: absent is (nil, false, nil),
// a present value that is not a mapping is the standard error.
func MappingSection(tree map[string]any, key string) (mapping map[string]any, present bool, err error) {
	mapping, present, ok := MapAt(tree, key)
	if present && !ok {
		return nil, true, fmt.Errorf("%s must be a mapping", key)
	}
	return mapping, present, nil
}

// Int coerces a scalar — integer, float or decimal string — to an int, reporting
// whether the coercion succeeded. Surrounding whitespace in a string is ignored.
func Int(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int64Value(t)
	case uint64:
		return uint64Value(t)
	case float64:
		return float64Int(t)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		return n, err == nil
	default:
		return 0, false
	}
}

// ValidTCPPort reports whether n is inside the user-configurable TCP/UDP port
// range.
func ValidTCPPort(n int) bool {
	return n >= MinTCPPort && n <= MaxTCPPort
}

// IntList coerces a scalar-or-list YAML field into one or more ints. A scalar
// integer form returns a single-element list; a YAML list must contain at least
// one integer-like scalar and every element must parse.
func IntList(v any) ([]int, bool) {
	if n, ok := Int(v); ok {
		return []int{n}, true
	}
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	out := make([]int, 0, len(list))
	for _, item := range list {
		n, ok := Int(item)
		if !ok {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func int64Value(n int64) (int, bool) {
	if n < int64(minInt) || n > int64(maxInt) {
		return 0, false
	}
	return int(n), true
}

func uint64Value(n uint64) (int, bool) {
	if n > uint64(maxInt) {
		return 0, false
	}
	return int(n), true
}

func float64Int(n float64) (int, bool) {
	n = math.Trunc(n)
	switch {
	case math.IsNaN(n) || math.IsInf(n, 0):
		return 0, false
	case n < float64(minInt):
		return minInt, false
	case n >= -float64(minInt):
		// The exclusive upper bound is exact even when maxInt rounds up in float64.
		return maxInt, false
	default:
		return int(n), true
	}
}

type byteSizeSuffix struct {
	text string
	mult float64
}

var byteSizeSuffixes = [...]byteSizeSuffix{
	{"TIB", units.BytesPerTiB}, {"TB", units.BytesPerTiB}, {"T", units.BytesPerTiB},
	{"GIB", units.BytesPerGiB}, {"GB", units.BytesPerGiB}, {"G", units.BytesPerGiB},
	{"MIB", units.BytesPerMiB}, {"MB", units.BytesPerMiB}, {"M", units.BytesPerMiB},
	{"KIB", units.BytesPerKiB}, {"KB", units.BytesPerKiB}, {"K", units.BytesPerKiB},
	{"B", 1},
}

// ByteSize parses a scalar byte size. It requires an explicit suffix using
// binary units: K/M/G/T, with optional trailing B or iB ("5G", "5GB", "5GiB").
// Unitless values are rejected so storage thresholds cannot be confused with
// percentage thresholds.
func ByteSize(v any) (uint64, bool) {
	s := strings.TrimSpace(String(v))
	if s == "" {
		return 0, false
	}
	upper := strings.ToUpper(s)
	unit := float64(1)
	hasUnit := false
	for _, suffix := range byteSizeSuffixes {
		if strings.HasSuffix(upper, suffix.text) {
			unit = suffix.mult
			hasUnit = true
			s = strings.TrimSpace(s[:len(s)-len(suffix.text)])
			break
		}
	}
	if !hasUnit {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, numericBits64)
	bytes := n * unit
	// Reject anything that does not fit a uint64. float64(^uint64(0)) rounds up to
	// 2^64, so a strict `>` would let values in [2^64-1024, 2^64) through and the
	// uint64(bytes) conversion of a float at/above 2^63 is undefined in Go; use
	// `>=` against 2^64 so only representable values convert.
	if err != nil || n < 0 || math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes >= math.Exp2(numericBits64) {
		return 0, false
	}
	return uint64(bytes), true
}

// PositiveByteSize parses a ByteSize above zero that fits an int64: the form
// every count of bytes to act on and every size limit takes.
func PositiveByteSize(v any) (int64, bool) {
	n, ok := ByteSize(v)
	if !ok || n == 0 || n > math.MaxInt64 {
		return 0, false
	}
	return int64(n), true
}

// Percent parses a percentage in the accepted Sermo config form: either a
// number or the same number with a trailing percent suffix, bounded to 0..100.
func Percent(v any) (float64, bool) {
	s := strings.TrimSpace(String(v))
	if s == "" {
		return 0, false
	}
	raw := strings.TrimSpace(strings.TrimSuffix(s, PercentSuffix))
	n, ok := Float(raw)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < percentMin || n > percentMax {
		return 0, false
	}
	return n, true
}

// Float reads a numeric value that may arrive as any Go integer or float type
// (YAML decoding, a live check result, a JSON number) or as a decimal string,
// reporting whether it parsed.
func Float(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int8:
		return float64(t), true
	case int16:
		return float64(t), true
	case int32:
		return float64(t), true
	case int64:
		return float64(t), true
	case uint:
		return float64(t), true
	case uint8:
		return float64(t), true
	case uint16:
		return float64(t), true
	case uint32:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float32:
		return float64(t), true
	case float64:
		return t, true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), numericBits64)
		return f, err == nil
	default:
		return 0, false
	}
}

// Uint reads a non-negative count that may arrive as any Go integer or float
// type (persisted check data round-trips through several) or as a decimal
// string. A negative value reports false; a float loses its fraction.
func Uint(v any) (uint64, bool) {
	switch t := v.(type) {
	case uint64:
		return t, true
	case uint:
		return uint64(t), true
	case uint8:
		return uint64(t), true
	case uint16:
		return uint64(t), true
	case uint32:
		return uint64(t), true
	case string:
		n, err := strconv.ParseUint(strings.TrimSpace(t), numericBaseDecimal, numericBits64)
		return n, err == nil
	}
	f, ok := Float(v)
	// float64(math.MaxUint64) rounds up to 2^64, so `>` would let 2^64 through
	// to an implementation-defined conversion; see ByteSize.
	if !ok || f < 0 || f >= math.Exp2(numericBits64) {
		return 0, false
	}
	return uint64(f), true
}

// CompareFloat evaluates one `a op b` comparison using the IsCompareOp
// vocabulary; an unknown op never holds. Checks, watches and rules all
// evaluate thresholds through this one definition.
func CompareFloat(a float64, op string, b float64) bool {
	switch op {
	case CompareOpGreaterEqual:
		return a >= b
	case CompareOpGreater:
		return a > b
	case CompareOpLessEqual:
		return a <= b
	case CompareOpLess:
		return a < b
	case CompareOpEqual:
		return a == b
	case CompareOpNotEqual:
		return a != b
	default:
		return false
	}
}

// InvertCompareOp returns the operator whose truth is the exact negation of
// op's: `a op b` is false precisely when `a InvertCompareOp(op) b` is true.
// It turns a firing predicate into its OK-predicate — the shape a state band
// needs when a check declares when to fire and the band needs when it is fine.
// An unknown op inverts to "", which IsCompareOp rejects.
func InvertCompareOp(op string) string {
	switch op {
	case CompareOpGreaterEqual:
		return CompareOpLess
	case CompareOpGreater:
		return CompareOpLessEqual
	case CompareOpLessEqual:
		return CompareOpGreater
	case CompareOpLess:
		return CompareOpGreaterEqual
	case CompareOpEqual:
		return CompareOpNotEqual
	case CompareOpNotEqual:
		return CompareOpEqual
	default:
		return ""
	}
}

// IsCompareOp reports whether op is one of the comparison operators every
// {op, value} threshold accepts (>= > <= < == !=). Shared by config validation
// and the runtime check builders so the threshold grammar cannot drift between
// the two layers. The =~/contains extensions used by response assertions are a
// separate, wider set (see internal/checks compareValue).
func IsCompareOp(op string) bool {
	switch op {
	case CompareOpGreaterEqual, CompareOpGreater, CompareOpLessEqual, CompareOpLess, CompareOpEqual, CompareOpNotEqual:
		return true
	default:
		return false
	}
}

// IsAssertOp reports whether op is one of the response-assertion operators:
// the IsCompareOp set plus `contains` (substring) and `=~` (RE2 regexp).
// Shared by the expect/expect_json/sql-style validations and the runtime
// matchers so the assertion vocabulary cannot drift.
func IsAssertOp(op string) bool {
	switch op {
	case AssertOpContains, AssertOpRegex:
		return true
	default:
		return IsCompareOp(op)
	}
}

// globMetaChars are the filepath.Match metacharacters that make a configured
// path a pattern rather than a literal path.
const globMetaChars = "*?["

// IsGlobPattern reports whether a configured path is a filepath.Match pattern
// rather than a literal path. Shared by the checks that measure or tail every
// match (log, size), candidate path resolution and stop-policy validation, so
// the pattern grammar cannot drift between them.
func IsGlobPattern(path string) bool {
	return strings.ContainsAny(path, globMetaChars)
}

// Disabled reports whether a config entry opts out via `enabled: false`. An
// absent or non-boolean `enabled` means enabled — the shared reading across
// checks, rules, watches, services and diagnostics.
func Disabled(entry map[string]any) bool {
	b, ok := entry[entryKeyEnabled].(bool)
	return ok && !b
}

// Bool returns v when it is a bool, or false otherwise.
func Bool(v any) bool {
	b, _ := v.(bool)
	return b
}

// ParseDuration parses a Go duration string and reports whether v was a
// non-empty, valid duration. It preserves the distinction between an invalid
// value and a valid zero duration for callers that validate bounds.
func ParseDuration(v any) (time.Duration, bool) {
	s := AsString(v)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

// Duration parses a Go duration string (e.g. "30s"), returning 0 when v is not a
// string or not a valid duration. For a non-zero fallback, use DurationOr.
func Duration(v any) time.Duration {
	d, _ := ParseDuration(v)
	return d
}

// DurationOr parses a Go duration string, returning fallback when v is absent,
// not a string, or not a valid duration.
func DurationOr(v any, fallback time.Duration) time.Duration {
	d, ok := ParseDuration(v)
	if !ok {
		return fallback
	}
	return d
}
