package checks

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"sermo/internal/cfgval"
)

// ValidateLogCheck validates log fields through the same pure parser used by
// construction. It does not read files or allocate the runtime tail state.
func ValidateLogCheck(entry map[string]any) error {
	_, err := parseLogFields(entry)
	return err
}

func parseLogFields(entry map[string]any) (logCheck, error) {
	var c logCheck
	var errs []error
	var pathErr error
	c.path, pathErr = parsePatternPath(entry, CheckTypeLog)
	errs = append(errs, pathErr)
	pattern, scalarErr := scalarField(entry, CheckKeyRegex, CheckTypeLog)
	switch {
	case scalarErr != nil:
		errs = append(errs, scalarErr)
	case pattern == "":
		errs = append(errs, errors.New("log check requires a regex"))
	default:
		var err error
		c.regex, err = regexp.Compile(pattern)
		if err != nil {
			errs = append(errs, fmt.Errorf("log check regex is invalid: %w", err))
		}
	}
	if _, ok := entry[CheckKeyCount].(map[string]any); !ok {
		errs = append(errs, errors.New("log check requires a count {op, value}"))
	} else {
		var err error
		c.op, c.value, err = ParsePredicate(CheckKeyCount, entry[CheckKeyCount])
		errs = append(errs, err)
	}
	var err error
	c.window, err = parseWithin(entry, "for a log check (e.g. 5m)")
	errs = append(errs, err)
	return c, errors.Join(errs...)
}

// ValidateCountCheck validates both count modes without touching the directory
// or creating a counter window.
func ValidateCountCheck(entry map[string]any) error {
	_, err := parseCountFields(entry)
	return err
}

func parseCountFields(entry map[string]any) (countCheck, error) {
	c := countCheck{kind: cfgval.String(entry[CheckKeyOf])}
	var errs []error
	var pathErr, nameErr error
	c.path, pathErr = scalarField(entry, CheckKeyPath, CheckTypeCount)
	if c.path == "" && pathErr == nil {
		pathErr = errors.New("count check requires a path")
	}
	errs = append(errs, pathErr)
	if c.kind == "" {
		c.kind = CountKindAny
	} else if !validCountKind(c.kind) {
		errs = append(errs, fmt.Errorf("count `of` %q is not one of %s", c.kind, CountKindSummary))
	}
	c.namePattern, nameErr = parseCountName(entry)
	errs = append(errs, nameErr)
	var recursiveErr, hiddenErr error
	c.recursive, recursiveErr = parseStorageBool(entry, CheckKeyRecursive, CheckTypeCount)
	c.includeHidden, hiddenErr = parseStorageBool(entry, CheckKeyIncludeHidden, CheckTypeCount)
	errs = append(errs, recursiveErr, hiddenErr)
	// The threshold is count: {op, value}; a top-level op/value is rejected
	// rather than ignored, since other check types accept those keys.
	_, hasOp := entry[CheckKeyOp]
	_, hasValue := entry[CheckKeyValue]
	if hasOp || hasValue {
		errs = append(errs, errors.New("count check takes its threshold as count: {op, value}, not top-level op/value"))
	}
	if delta, present := entry[CheckKeyDelta]; present {
		errs = append(errs, parseCountDelta(&c, entry, delta))
	} else {
		errs = append(errs, parseCountThreshold(&c, entry))
	}
	return c, errors.Join(errs...)
}

func parseCountName(entry map[string]any) (string, error) {
	if _, present := entry[CheckKeyName]; !present {
		return "", nil
	}
	pattern, err := scalarField(entry, CheckKeyName, CheckTypeCount)
	if err != nil {
		return "", err
	}
	if pattern == "" {
		return "", errors.New("count name must be a non-empty file name pattern")
	}
	if _, err := filepath.Match(pattern, ""); err != nil {
		return "", fmt.Errorf("count name %q is not a valid file name pattern", pattern)
	}
	return pattern, nil
}

// scalarField reads a path or a pattern. The text of a list, "[*.log *.gz]",
// would be a character class that matches other names or lines without an error.
func scalarField(entry map[string]any, key, checkType string) (string, error) {
	switch raw := entry[key].(type) {
	case []any, map[string]any:
		return "", fmt.Errorf("%s %s must be one string, not a list or a mapping", checkType, key)
	default:
		return cfgval.String(raw), nil
	}
}

func parseCountDelta(c *countCheck, entry map[string]any, delta any) error {
	var errs []error
	if _, hasCount := entry[CheckKeyCount]; hasCount {
		errs = append(errs, errors.New("count check must not mix a count threshold with delta"))
	}
	var predicateErr, windowErr error
	c.deltaOp, c.deltaValue, predicateErr = ParsePredicate(CheckKeyDelta, delta)
	c.window, windowErr = parseWithin(entry, "when count delta is set (e.g. 2m)")
	return errors.Join(append(errs, predicateErr, windowErr)...)
}

func parseCountThreshold(c *countCheck, entry map[string]any) error {
	var errs []error
	if cfgval.String(entry[CheckKeyWithin]) != "" {
		errs = append(errs, errors.New("within requires delta {op, value}"))
	}
	var err error
	c.op, c.value, err = ParsePredicate("count check", entry[CheckKeyCount])
	return errors.Join(append(errs, err)...)
}

// ValidateSizeCheck validates path growth fields without sampling the path.
func ValidateSizeCheck(entry map[string]any) error {
	_, err := parseSizeFields(entry)
	return err
}

func parseSizeFields(entry map[string]any) (sizeCheck, error) {
	var c sizeCheck
	var errs []error
	var err error
	c.path, err = parsePatternPath(entry, CheckTypeSize)
	errs = append(errs, err)
	c.includeHidden, err = parseStorageBool(entry, CheckKeyIncludeHidden, CheckTypeSize)
	errs = append(errs, err)
	// An empty value counts as absent, so a catalog variable set to "" switches
	// that half of the check off instead of failing validation.
	maxRaw := cfgval.String(entry[CheckKeyMax])
	if maxRaw != "" {
		if c.max, err = parseSize(maxRaw); err != nil {
			errs = append(errs, fmt.Errorf("max %q must be a positive size with a K/M/G/T suffix (e.g. 20G)", maxRaw))
		}
	}
	growBy := cfgval.String(entry[CheckKeyGrowBy])
	within := cfgval.String(entry[CheckKeyWithin])
	switch {
	case growBy == "" && within == "" && maxRaw == "":
		errs = append(errs, errors.New("a size check needs max (e.g. 20G), or grow_by with within (e.g. 1G within 1h)"))
	case growBy == "" && within != "":
		errs = append(errs, errors.New("grow_by is required with within for a size check (e.g. 1G)"))
	case growBy != "":
		if c.growBy, err = parseSize(growBy); err != nil {
			errs = append(errs, fmt.Errorf("grow_by %q must be a positive size with a K/M/G/T suffix (e.g. 1G, 500M)", growBy))
		}
		c.window, err = parseWithin(entry, "with grow_by for a size check (e.g. 1h)")
		errs = append(errs, err)
	}
	return c, errors.Join(errs...)
}

func parseStorageBool(entry map[string]any, key, checkType string) (bool, error) {
	raw, present := entry[key]
	if !present {
		return false, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("%s %s must be a boolean", checkType, key)
	}
	return value, nil
}

func parseWithin(entry map[string]any, requirement string) (time.Duration, error) {
	raw := cfgval.String(entry[CheckKeyWithin])
	if raw == "" {
		return 0, fmt.Errorf("within is required %s", requirement)
	}
	window := cfgval.Duration(entry[CheckKeyWithin])
	if window <= 0 {
		return 0, fmt.Errorf("within %q must be a valid positive duration", raw)
	}
	return window, nil
}
