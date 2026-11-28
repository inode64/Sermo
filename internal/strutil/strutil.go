// Package strutil provides small string-collection helpers shared across
// packages.
package strutil

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Set builds a membership set from values, trimming whitespace and skipping
// blank entries. It returns nil when values is empty.
func Set(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out[value] = struct{}{}
		}
	}
	return out
}

// SortedUnique returns the trimmed, non-empty values once in lexical order.
// An empty result is nil.
func SortedUnique(values []string) []string {
	return slices.Sorted(maps.Keys(Set(values)))
}

// Unique returns the non-empty values once, preserving first-seen order.
// Unlike SortedUnique it does not trim or sort. An empty result is nil.
func Unique(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	var out []string
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// listSeparator joins the items LimitedList shows.
const listSeparator = ", "

// LimitedList joins at most limit formatted items and makes the omitted count
// explicit ("a, b, +3 more"), so a busy host cannot inflate an event, an API
// response, a dashboard row or an alert message.
func LimitedList[T any](items []T, limit int, format func(T) string) string {
	parts := make([]string, 0, min(len(items), limit)+1)
	for i, item := range items {
		if i >= limit {
			break
		}
		parts = append(parts, format(item))
	}
	if extra := len(items) - limit; extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", extra))
	}
	return strings.Join(parts, listSeparator)
}

// CompareVersions orders two versions by their dot-separated segments and
// returns -1, 0 or +1. Each segment compares its leading digits as a number,
// so 8.3 < 8.11 < 10.0 rather than the lexicographic 10.0 < 8.11 < 8.3, and
// then the rest as a string, so 3.13 < 3.13t and 8.3-rc1 < 8.3-rc2; a segment
// without leading digits sorts before one with them. A longer version with an
// equal prefix is the newer one, the empty string sorts first, and two
// different strings never compare equal (3.3 < 3.03), so the order is total.
func CompareVersions(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return -1
	case b == "":
		return 1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		if c := compareVersionSegments(as[i], bs[i]); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(len(as), len(bs)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// compareVersionSegments compares the leading digit runs by value, without
// parsing them (a run may exceed int), then the remainders as strings.
func compareVersionSegments(a, b string) int {
	an, arest := splitLeadingDigits(a)
	bn, brest := splitLeadingDigits(b)
	switch {
	case an == "" && bn != "":
		return -1
	case an != "" && bn == "":
		return 1
	}
	an, bn = strings.TrimLeft(an, "0"), strings.TrimLeft(bn, "0")
	if c := cmp.Compare(len(an), len(bn)); c != 0 {
		return c
	}
	if c := strings.Compare(an, bn); c != 0 {
		return c
	}
	return strings.Compare(arest, brest)
}

func splitLeadingDigits(s string) (digits, rest string) {
	i := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' })
	if i < 0 {
		return s, ""
	}
	return s[:i], s[i:]
}
