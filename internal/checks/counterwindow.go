package checks

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"sermo/internal/cfgval"
)

// growthWindow is the sliding sample window behind every "did this value grow?"
// check — an integer counter (strays, files, connection stats) or a byte size.
// It answers growth over wall-clock time rather than since the previous cycle,
// which is what makes such a check composable: a per-cycle delta is true for
// exactly one cycle, so a rule's `for:` window would suppress it forever, and a
// per-check `interval:` would smear it across the reused results of the skipped
// cycles.
//
// It is held by pointer from the built check because a worker builds its checks
// once and ticks them sequentially — the same reason the oom counter keeps its
// previous sample in the instance. It is not persisted, so a config reload or a
// daemon restart re-baselines, exactly as those checks already do.
type growthWindow[T ~int | ~int64] struct {
	samples []growthSample[T]
}

type growthSample[T ~int | ~int64] struct {
	at    time.Time
	value T
}

// counterWindow tracks an integer count; byteWindow tracks a byte total.
type (
	counterWindow = growthWindow[int]
	byteWindow    = growthWindow[int64]
)

// advance records one sample and reports the rise since the window start, plus
// the span that covers. The baseline is the stored sample nearest to
// now - window: the newest one at or before it, unless the oldest one after it
// is at least as near. The growth is raw: a value that fell yields a negative
// number, and each caller decides what that means — a directory that shrank is
// not growth, and a stray count that fell was cleaned up.
//
// A first sample reports zero growth over a zero span: there is nothing to compare
// against yet, so the cycle is a baseline rather than a verdict.
//
// Taking the nearest sample, rather than the oldest one inside the window, is
// what makes ticks that land a few ms late harmless: the sample taken one window
// ago stays the baseline instead of sliding out and shortening the measured span
// by a whole interval. It also never stretches the span by more than half an
// interval, so a window close to the interval does not double-count growth. A
// window no longer than the sampling interval (within: 30s on the default 30s
// tick) baselines on the previous sample instead of the current one, which would
// report +0 forever.
func (w *growthWindow[T]) advance(now time.Time, value T, window time.Duration) (growth T, span time.Duration) {
	cutoff := now.Add(-window)
	// Samples are appended in time order; before is the newest at or before cutoff.
	before := -1
	for i, s := range w.samples {
		if s.at.After(cutoff) {
			break
		}
		before = i
	}
	if next := before + 1; before >= 0 && next < len(w.samples) &&
		w.samples[next].at.Sub(cutoff) <= cutoff.Sub(w.samples[before].at) {
		before = next
	}
	w.samples = slices.Delete(w.samples, 0, max(before, 0))
	w.samples = append(w.samples, growthSample[T]{at: now, value: value})
	baseline := w.samples[0]
	return value - baseline.value, now.Sub(baseline.at)
}

// windowClock resolves an injectable clock, so a growth check can be tested
// without sleeping. Nil means the real one.
func windowClock(clock func() time.Time) func() time.Time {
	if clock == nil {
		return time.Now
	}
	return clock
}

// fieldIncrease is one max_increase bound: the value of field may rise by at most
// limit within the check's window. path is field compiled for a JSON document (a
// command check's stdout); a connection check reads field from its flat probe
// result and leaves it nil. state holds the sliding samples; being a pointer, it
// survives across cycles and re-baselines when the check is rebuilt.
type fieldIncrease struct {
	field string
	path  []string
	limit float64
	state *counterWindow
}

// fieldGrowth is one field's reading for a cycle: its current value and the rise
// since the oldest sample still inside the window.
type fieldGrowth struct {
	field   string
	limit   float64
	current int
	growth  int
	span    time.Duration
	missing bool
}

// ValidateMaxIncrease applies the builder's grammar of max_increase and within to
// a connection or command check. compile is as in parseFieldIncreases.
func ValidateMaxIncrease(entry map[string]any, compile func(string) ([]string, error)) error {
	_, _, err := parseFieldIncreases(entry, compile)
	return err
}

// parseFieldIncreases parses max_increase (field -> non-negative integer; 0
// fails on any rise) and its within span. compile turns each field into its
// lookup path; nil keeps the field as a flat key.
func parseFieldIncreases(entry map[string]any, compile func(string) ([]string, error)) ([]fieldIncrease, time.Duration, error) {
	window, err := growthSpan(entry)
	raw, present := entry[CheckKeyMaxIncrease]
	if !present {
		return nil, 0, err
	}
	errs := []error{err}
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		errs = append(errs, errors.New(CheckKeyMaxIncrease+" must be a mapping of field -> non-negative integer"))
	}
	out := make([]fieldIncrease, 0, len(m))
	for _, field := range slices.Sorted(maps.Keys(m)) {
		n, ok := cfgval.Int(m[field])
		if !ok || n < 0 {
			errs = append(errs, fmt.Errorf("%s.%s must be a non-negative integer", CheckKeyMaxIncrease, field))
		}
		inc := fieldIncrease{field: field, limit: float64(n), state: &counterWindow{}}
		if compile != nil {
			inc.path, err = compile(field)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", CheckKeyMaxIncrease, err))
			}
		}
		out = append(out, inc)
	}
	return out, window, errors.Join(errs...)
}

// growthSpan reads the within span of a max_increase bound. Growth is measured
// over wall-clock time, not cycles, so each key requires the other.
func growthSpan(entry map[string]any) (time.Duration, error) {
	_, bounded := entry[CheckKeyMaxIncrease]
	raw, spanned := entry[CheckKeyWithin]
	window := cfgval.Duration(raw)
	switch {
	case spanned && !bounded:
		return 0, errors.New(CheckKeyWithin + " is only accepted with " + CheckKeyMaxIncrease)
	case bounded && !spanned:
		return 0, errors.New(CheckKeyMaxIncrease + " requires " + CheckKeyWithin + ", the wall-clock span the growth is measured over")
	case bounded && window <= 0:
		return 0, errors.New(CheckKeyWithin + " must be a valid positive duration")
	default:
		return window, nil
	}
}

// sampleFieldIncreases advances every max_increase window with this cycle's
// value, read by lookup. A field that is absent or has no integer reading is
// reported as missing and leaves its window untouched.
func sampleFieldIncreases(increases []fieldIncrease, window time.Duration, clock func() time.Time, lookup func(fieldIncrease) (any, bool)) []fieldGrowth {
	if len(increases) == 0 {
		return nil
	}
	now := windowClock(clock)()
	out := make([]fieldGrowth, 0, len(increases))
	for _, inc := range increases {
		g := fieldGrowth{field: inc.field, limit: inc.limit}
		current, ok := growthSampleValue(lookup(inc))
		if !ok {
			g.missing = true
			out = append(out, g)
			continue
		}
		g.current = current
		rise, span := inc.state.advance(now, current, window)
		// A value can legitimately fall — keys expire, a queue drains — so only a
		// rise is growth.
		g.growth, g.span = max(rise, 0), span
		out = append(out, g)
	}
	return out
}

// growthSampleValue reads a sampled value as the integer a window stores. NaN, an
// infinity or a magnitude past the int range has no such reading: converting it
// anyway yields an arbitrary integer that would read as a huge rise or fall.
func growthSampleValue(raw any, present bool) (int, bool) {
	if !present {
		return 0, false
	}
	value, ok := cfgval.Float(raw)
	if !ok {
		return 0, false
	}
	value = math.Round(value)
	if math.IsNaN(value) || value >= math.MaxInt || value < math.MinInt {
		return 0, false
	}
	return int(value), true
}

// increaseFailure returns the first max_increase bound that does not hold ("" when
// all do), plus whether it failed for lack of a usable value.
func increaseFailure(growths []fieldGrowth) (string, bool) {
	for _, g := range growths {
		if g.missing {
			return fmt.Sprintf("field %q not available as a number for %s", g.field, CheckKeyMaxIncrease), true
		}
		if float64(g.growth) > g.limit {
			return fmt.Sprintf("%s grew by %d in %s (%s %s): %d now", g.field, g.growth,
				g.span.Round(time.Second), CheckKeyMaxIncrease, formatThreshold(g.limit), g.current), false
		}
	}
	return "", false
}

// increaseData records each sampled field's rise as <field>_increase plus the
// window it is measured over, allocating data when the result carries none.
func increaseData(data map[string]any, growths []fieldGrowth, window time.Duration) map[string]any {
	if len(growths) == 0 {
		return data
	}
	if data == nil {
		data = map[string]any{}
	}
	for _, g := range growths {
		if !g.missing {
			data[g.field+DataKeyIncreaseSuffix] = g.growth
		}
	}
	data[DataKeyWindow] = window.String()
	return data
}
