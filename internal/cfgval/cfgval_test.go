package cfgval

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"
)

func TestAsString(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{"hello", "hello"},
		{"", ""},
		{nil, ""},
		{42, ""},      // non-string ignored
		{true, ""},    // non-string ignored
		{3.14, ""},    // non-string ignored
		{[]any{}, ""}, // non-string ignored
	}
	for _, c := range cases {
		if got := AsString(c.in); got != c.want {
			t.Errorf("AsString(%#v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestString(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{"hello", "hello"},
		{"", ""},
		{nil, ""},
		{42, "42"},
		{int64(-7), "-7"},
		{int64(10), "10"}, // FormatInt decimal base (mutant .8)
		{uint64(9), "9"},
		{uint64(10), "10"}, // FormatUint decimal base (mutant .13)
		{3.5, "3.5"},
		{1.234, "1.234"}, // FormatFloat minimum digits (mutant .14 pin)
		{1.0, "1"},       // trailing zeros trimmed by FormatFloat -1 precision
		{true, "true"},
		{false, "false"},
		{[]any{1, 2}, "[1 2]"},               // non-scalar falls back to %v
		{map[string]any{"a": 1}, "map[a:1]"}, // non-scalar falls back to %v
	}
	for _, c := range cases {
		if got := String(c.in); got != c.want {
			t.Errorf("String(%#v) = %q, want %q", c.in, got, c.want)
		}
	}
}

type stringListCase struct {
	name string
	in   any
	want []string
}

// runStringListCases exercises a lenient list accessor over the table.
func runStringListCases(t *testing.T, fnName string, fn func(any) []string, cases []stringListCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fn(c.in); !slices.Equal(got, c.want) {
				t.Errorf("%s(%#v) = %#v, want %#v", fnName, c.in, got, c.want)
			}
		})
	}
}

type strictStringCase struct {
	name    string
	in      any
	want    []string
	wantErr bool
}

// runStrictStringCases exercises a strict list accessor over the table,
// asserting the error verdict and the resulting slice.
func runStrictStringCases(t *testing.T, fnName string, fn func(any) ([]string, error), cases []strictStringCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fn(c.in)
			if (err != nil) != c.wantErr {
				t.Fatalf("%s(%#v) error = %v, wantErr %v", fnName, c.in, err, c.wantErr)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s(%#v) = %#v, want %#v", fnName, c.in, got, c.want)
			}
		})
	}
}

// assertStringSliceCopied asserts fn copies a native string slice instead of
// aliasing it.
func assertStringSliceCopied(t *testing.T, fnName string, fn func(any) ([]string, error)) {
	t.Helper()
	in := []string{"a"}
	got, err := fn(in)
	if err != nil {
		t.Fatal(err)
	}
	got[0] = "changed"
	if in[0] != "a" {
		t.Fatalf("%s reused input slice, got source %#v", fnName, in)
	}
}

type boolCase struct {
	name string
	in   any
	want bool
}

// runBoolCases exercises a shape predicate over the table.
func runBoolCases(t *testing.T, fnName string, fn func(any) bool, cases []boolCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fn(c.in); got != c.want {
				t.Errorf("%s(%#v) = %v, want %v", fnName, c.in, got, c.want)
			}
		})
	}
}

func TestStringList(t *testing.T) {
	runStringListCases(t, "StringList", StringList, []stringListCase{
		{"list of strings", []any{"a", "b"}, []string{"a", "b"}},
		{"skips non-strings and empties", []any{"a", "", 7, "b"}, []string{"a", "b"}},
		{"bare string becomes single element", "solo", []string{"solo"}},
		{"empty bare string is nil", "", nil},
		{"nil is nil", nil, nil},
		{"non-list non-string is nil", 42, nil},
		{"empty list is empty (non-nil)", []any{}, []string{}},
	})
}

func TestStrictStringList(t *testing.T) {
	runStrictStringCases(t, "StrictStringList", StrictStringList, []strictStringCase{
		{"list of strings", []any{"a", "b"}, []string{"a", "b"}, false},
		{"skips empties", []any{"a", "", "b"}, []string{"a", "b"}, false},
		{"bare string becomes single element", "solo", []string{"solo"}, false},
		{"empty bare string is nil", "", nil, false},
		{"nil is nil", nil, nil, false},
		{"native string slice skips empties", []string{"a", "", "b"}, []string{"a", "b"}, false},
		{"rejects non-string item", []any{"a", 7}, nil, true},
		{"rejects non-list non-string", 42, nil, true},
	})
}

func TestStrictStringListStringSliceIsCopied(t *testing.T) {
	assertStringSliceCopied(t, "StrictStringList", StrictStringList)
}

func TestStrictStringArray(t *testing.T) {
	runStrictStringCases(t, "StrictStringArray", StrictStringArray, []strictStringCase{
		{"list of strings", []any{"a", "b"}, []string{"a", "b"}, false},
		{"preserves empties", []any{"a", "", "b"}, []string{"a", "", "b"}, false},
		{"native string slice is copied", []string{"a", "b"}, []string{"a", "b"}, false},
		{"rejects non-string item", []any{"a", 7}, nil, true},
		{"rejects bare string", "solo", nil, true},
		{"rejects nil", nil, nil, true},
	})
}

func TestStrictStringArrayStringSliceIsCopied(t *testing.T) {
	assertStringSliceCopied(t, "StrictStringArray", StrictStringArray)
}

func TestIsStringOrStringList(t *testing.T) {
	runBoolCases(t, "IsStringOrStringList", IsStringOrStringList, []boolCase{
		{"string", "solo", true},
		{"empty string", "", true},
		{"list of strings", []any{"a", ""}, true},
		{"empty list", []any{}, true},
		{"list with non-string", []any{"a", 1}, false},
		{"nil", nil, false},
		{"integer", 1, false},
		{"native string slice", []string{"a"}, false},
	})
}

func TestIsNonEmptyStringList(t *testing.T) {
	runBoolCases(t, "IsNonEmptyStringList", IsNonEmptyStringList, []boolCase{
		{"string", "solo", true},
		{"empty string", "", false},
		{"list of strings", []any{"a", ""}, true},
		{"empty list", []any{}, false},
		{"list with only empties", []any{"", ""}, false},
		{"list with non-string", []any{"a", 1}, false},
		{"nil", nil, false},
		{"integer", 1, false},
	})
}

func TestIsNonEmptyStringArray(t *testing.T) {
	runBoolCases(t, "IsNonEmptyStringArray", IsNonEmptyStringArray, []boolCase{
		{"list of strings", []any{"a", "b"}, true},
		{"list with empty string", []any{"a", ""}, false},
		{"list with only empty string", []any{""}, false},
		{"empty list", []any{}, false},
		{"list with non-string", []any{"a", 1}, false},
		{"string", "solo", false},
		{"nil", nil, false},
		{"native string slice", []string{"a"}, false},
	})
}

func TestStringArray(t *testing.T) {
	runStringListCases(t, "StringArray", StringArray, []stringListCase{
		{"list of strings", []any{"a", "b"}, []string{"a", "b"}},
		{"skips non-strings and empties", []any{"a", "", 7, "b"}, []string{"a", "b"}},
		{"bare string is NOT accepted", "solo", nil},
		{"nil is nil", nil, nil},
		{"empty list is empty (non-nil)", []any{}, []string{}},
	})
}

// TestStringArrayBareStringNil pins StringArray !ok -> nil (mutant .19).
func TestStringArrayBareStringNil(t *testing.T) {
	if got := StringArray("solo"); got != nil {
		t.Errorf("StringArray(bare string) = %#v, want nil", got)
	}
}

func TestStringMap(t *testing.T) {
	got := StringMap(map[string]any{"a": "x", "n": 5, "b": true})
	want := map[string]string{"a": "x", "n": "5", "b": "true"}
	if len(got) != len(want) {
		t.Fatalf("StringMap len = %d, want %d (%#v)", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("StringMap[%q] = %q, want %q", k, got[k], v)
		}
	}
	if StringMap(nil) != nil {
		t.Error("StringMap(nil) should be nil")
	}
	if StringMap(map[string]any{}) != nil {
		t.Error("StringMap(empty) should be nil")
	}
	if StringMap("not a map") != nil {
		t.Error("StringMap(non-map) should be nil")
	}
}

func TestMapAt(t *testing.T) {
	tests := []struct {
		name            string
		tree            map[string]any
		wantPresent, ok bool
	}{
		{name: "missing", tree: map[string]any{}},
		{name: "mapping", tree: map[string]any{"control": map[string]any{"type": "docker"}}, wantPresent: true, ok: true},
		{name: "scalar", tree: map[string]any{"control": "docker"}, wantPresent: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapping, present, ok := MapAt(test.tree, "control")
			if present != test.wantPresent || ok != test.ok {
				t.Fatalf("MapAt() = (%v, %v, %v), want present=%v ok=%v", mapping, present, ok, test.wantPresent, test.ok)
			}
		})
	}
}

func TestInt(t *testing.T) {
	cases := []struct {
		in   any
		want int
		ok   bool
	}{
		{5, 5, true},
		{int64(6), 6, true},
		{int64(maxInt), maxInt, true}, // int64Value max boundary (mutant .51)
		{int64(minInt), minInt, true}, // int64Value min boundary (mutant .50)
		{uint64(7), 7, true},
		{uint64(maxInt), maxInt, true}, // largest uint64 that still fits int (boundary)
		{uint64(maxInt) + 1, 0, false},
		{8.9, 8, true}, // float truncates
		{10.0, 10, true},
		{-8.9, -8, true},
		{math.NaN(), 0, false},
		{math.Inf(1), 0, false},
		{math.Inf(-1), 0, false},
		{float64(minInt), minInt, true},
		{-float64(minInt), maxInt, false},
		{math.Floor(math.Nextafter(float64(minInt), math.Inf(-1))), minInt, false},
		{math.MaxFloat64, maxInt, false},
		{-math.MaxFloat64, minInt, false},
		{"10", 10, true},
		{"  12  ", 12, true}, // whitespace trimmed
		{"nope", 0, false},
		{"", 0, false},
		{nil, 0, false},
		{true, 0, false},
	}
	for _, c := range cases {
		got, ok := Int(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("Int(%#v) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// A size to act on or a limit must be above zero and fit an int64: from 2^63
// bytes (8388608T) the cast to a signed count would wrap.
func TestPositiveByteSize(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int64
		ok   bool
	}{
		{in: "10G", want: 10 << 30, ok: true},
		{in: "8388607T", want: 8388607 << 40, ok: true},
		{in: "0G"},
		{in: "8388608T"},
		{in: "1024"},
		{in: nil},
	} {
		if got, ok := PositiveByteSize(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("PositiveByteSize(%v) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestByteSize(t *testing.T) {
	cases := []struct {
		in   any
		want uint64
		ok   bool
	}{
		{"1024", 0, false},
		{1024, 0, false},
		{"1K", 1 << 10, true},
		{"1KB", 1 << 10, true},
		{"1KiB", 1 << 10, true},
		{"1MiB", 1 << 20, true},
		{"1MB", 1 << 20, true},
		{"1M", 1 << 20, true},
		{"1B", 1, true},
		{"1.5G", 1536 << 20, true},
		{"1GB", 1 << 30, true},
		{"2T", 2 << 40, true},
		{"1TB", 1 << 40, true},
		{"1TiB", 1 << 40, true}, // TiB suffix (mutant .107)
		{"1GiB", 1 << 30, true}, // GiB suffix (mutant .113)
		{"1 GiB", 1 << 30, true},
		{"0", 0, false},
		{"0G", 0, true},
		{"", 0, false},
		{"-1G", 0, false},
		{"NaN", 0, false},
		{"10P", 0, false},
		{"16777215T", 16777215 << 40, true}, // (2^24-1) TiB: largest that still fits uint64
		{"16777216T", 0, false},             // 2^24 TiB == 2^64: must not overflow to a small value
		{"99999999T", 0, false},             // far over 2^64
		{true, 0, false},
	}
	for _, c := range cases {
		got, ok := ByteSize(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ByteSize(%#v) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestPercent(t *testing.T) {
	cases := []struct {
		in   any
		want float64
		ok   bool
	}{
		{"0", 0, true},
		{"100", 100, true},
		{" 10% ", 10, true},
		{"12.5%", 12.5, true},
		{75, 75, true},
		{-1, 0, false},
		{"101", 0, false},
		{"NaN", 0, false},
		{"bad", 0, false},
		{"%", 0, false},
	}
	for _, c := range cases {
		got, ok := Percent(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("Percent(%#v) = (%v, %v), want (%v, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestBool(t *testing.T) {
	if !Bool(true) {
		t.Error("Bool(true) = false")
	}
	for _, in := range []any{false, nil, "true", 1, 0} {
		if Bool(in) {
			t.Errorf("Bool(%#v) = true, want false", in)
		}
	}
}

func TestIntList(t *testing.T) {
	cases := []struct {
		name   string
		in     any
		want   []int
		wantOK bool
	}{
		{"single int", 1, []int{1}, true},
		{"single string int", "2", []int{2}, true},
		{"list of ints", []any{0, 1}, []int{0, 1}, true},
		{"list of string ints", []any{"0", "1"}, []int{0, 1}, true},
		{"empty list invalid", []any{}, nil, false},
		{"bad scalar invalid", "bad", nil, false},
		{"mixed list invalid", []any{0, "bad"}, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := IntList(c.in)
			if ok != c.wantOK {
				t.Fatalf("IntList(%#v) ok = %v, want %v", c.in, ok, c.wantOK)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("IntList(%#v) = %#v, want %#v", c.in, got, c.want)
			}
		})
	}
}

func TestDuration(t *testing.T) {
	cases := []struct {
		in   any
		want time.Duration
	}{
		{"30s", 30 * time.Second},
		{"1h30m", 90 * time.Minute},
		{"0s", 0},
		{"bad", 0},
		{"", 0},
		{nil, 0},
		{42, 0}, // non-string
	}
	for _, c := range cases {
		if got := Duration(c.in); got != c.want {
			t.Errorf("Duration(%#v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseDurationReportsValidity(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want time.Duration
		ok   bool
	}{
		{name: "positive", in: "30s", want: 30 * time.Second, ok: true},
		{name: "zero is valid", in: "0s", ok: true},
		{name: "negative is valid syntax", in: "-1s", want: -time.Second, ok: true},
		{name: "invalid", in: "bad"},
		{name: "empty", in: ""},
		{name: "non string", in: 30},
		{name: "absent", in: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseDuration(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ParseDuration(%#v) = %v, %t; want %v, %t", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestDurationOr(t *testing.T) {
	fb := 5 * time.Second
	cases := []struct {
		in   any
		want time.Duration
	}{
		{"30s", 30 * time.Second},
		{"0s", 0},
		{"", fb},
		{nil, fb},
		{"bad", fb},
		{42, fb}, // non-string -> AsString "" -> fallback
	}
	for _, c := range cases {
		if got := DurationOr(c.in, fb); got != c.want {
			t.Errorf("DurationOr(%#v) = %v, want %v", c.in, got, fb)
		}
	}
}

func TestIsGlobPattern(t *testing.T) {
	for path, want := range map[string]bool{
		"/var/lib/mysql/mariadb-bin.000001": false,
		"/var/lib/mysql/*bin*.[0-9]*":       true,
		"/var/log/app?.log":                 true,
		"/srv/[ab]/data":                    true,
		"":                                  false,
	} {
		if got := IsGlobPattern(path); got != want {
			t.Errorf("IsGlobPattern(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestCompareFloatCoversCompareOps locks the two halves of the operator
// vocabulary together: every op IsCompareOp accepts must be implemented by
// CompareFloat (an accepted-but-unimplemented op would silently never fire),
// and an unknown op must neither validate nor hold.
func TestCompareFloatCoversCompareOps(t *testing.T) {
	for _, op := range []string{">=", ">", "<=", "<", "==", "!="} {
		if !IsCompareOp(op) {
			t.Fatalf("IsCompareOp(%q) = false", op)
		}
		// 2 op 1 and 1 op 2 cannot both be false for an implemented operator.
		if !CompareFloat(2, op, 1) && !CompareFloat(1, op, 2) && !CompareFloat(1, op, 1) {
			t.Fatalf("CompareFloat does not implement %q", op)
		}
	}
	if IsCompareOp("=~") || CompareFloat(1, "=~", 1) {
		t.Fatal("=~ is assertion-only: not a compare op and never holds numerically")
	}
	if CompareFloat(1, "nope", 1) {
		t.Fatal("an unknown op must never hold")
	}
}

// TestCompareFloatExact pins the exact truth value of every operator at the
// three relations (a<b, a==b, a>b). The "covers" test above only proves each op
// fires somewhere; this one nails the boundary (a==b) and polarity of each, so a
// drifted operator (e.g. ">=" weakened to ">", or "==" flipped to "!=") fails.
func TestCompareFloatExact(t *testing.T) {
	cases := []struct {
		a    float64
		op   string
		b    float64
		want bool
	}{
		{1, ">=", 2, false}, {2, ">=", 2, true}, {3, ">=", 2, true},
		{1, ">", 2, false}, {2, ">", 2, false}, {3, ">", 2, true},
		{1, "<=", 2, true}, {2, "<=", 2, true}, {3, "<=", 2, false},
		{1, "<", 2, true}, {2, "<", 2, false}, {3, "<", 2, false},
		{2, "==", 2, true}, {2, "==", 3, false},
		{2, "!=", 2, false}, {2, "!=", 3, true},
		{2, "??", 2, false}, // unknown op never holds
	}
	for _, c := range cases {
		if got := CompareFloat(c.a, c.op, c.b); got != c.want {
			t.Errorf("CompareFloat(%v, %q, %v) = %v, want %v", c.a, c.op, c.b, got, c.want)
		}
	}
}

func TestFloat(t *testing.T) {
	cases := []struct {
		in   any
		want float64
		ok   bool
	}{
		{5, 5, true}, {int64(5), 5, true}, {uint64(5), 5, true}, {2.5, 2.5, true},
		{"3.5", 3.5, true}, {"  7 ", 7, true},
		{"x", 0, false}, {nil, 0, false}, {true, 0, false},
	}
	for _, c := range cases {
		if got, ok := Float(c.in); got != c.want || ok != c.ok {
			t.Errorf("Float(%#v) = %v,%v want %v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestIsAssertOp(t *testing.T) {
	for _, op := range []string{">=", ">", "<=", "<", "==", "!=", "contains", "=~"} {
		if !IsAssertOp(op) {
			t.Errorf("IsAssertOp(%q) = false, want true", op)
		}
	}
	for _, op := range []string{"", "~", "in", "matches"} {
		if IsAssertOp(op) {
			t.Errorf("IsAssertOp(%q) = true, want false", op)
		}
	}
}

func TestDisabled(t *testing.T) {
	if !Disabled(map[string]any{"enabled": false}) {
		t.Error("enabled:false must read as disabled")
	}
	for _, entry := range []map[string]any{
		{"enabled": true}, {}, {"enabled": "false"}, // non-bool enabled is NOT an opt-out
	} {
		if Disabled(entry) {
			t.Errorf("%v must read as enabled", entry)
		}
	}
}

// TestInvertCompareOp pins that inversion is exact negation over the whole
// comparison vocabulary: for every op and any pair of values, a op b and
// a inverted(op) b disagree. A state band derives its OK-predicate from a
// check's firing predicate through this, so a drift here would make a band
// call the same moment both fine and failing.
func TestInvertCompareOp(t *testing.T) {
	ops := []string{
		CompareOpGreaterEqual, CompareOpGreater, CompareOpLessEqual,
		CompareOpLess, CompareOpEqual, CompareOpNotEqual,
	}
	pairs := [][2]float64{{0, 0}, {1, 0}, {0, 1}, {-3, 2.5}, {2.5, 2.5}}
	for _, op := range ops {
		inverted := InvertCompareOp(op)
		if !IsCompareOp(inverted) {
			t.Fatalf("InvertCompareOp(%q) = %q, not a comparison operator", op, inverted)
		}
		if InvertCompareOp(inverted) != op {
			t.Fatalf("inversion of %q is not an involution: got %q back", op, InvertCompareOp(inverted))
		}
		for _, pair := range pairs {
			if CompareFloat(pair[0], op, pair[1]) == CompareFloat(pair[0], inverted, pair[1]) {
				t.Fatalf("%v %s %v and its inversion %q agree; they must always disagree", pair[0], op, pair[1], inverted)
			}
		}
	}
	if got := InvertCompareOp("~~"); got != "" {
		t.Fatalf("InvertCompareOp(unknown) = %q, want empty", got)
	}
}

func TestStringListAcceptsLiveStringSlice(t *testing.T) {
	got := StringList([]string{"a", "", "b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("StringList([]string) = %v, want [a b]", got)
	}
	if got := StringList([]string{}); len(got) != 0 {
		t.Fatalf("StringList(empty []string) = %v, want empty", got)
	}
}

func TestUintAndFloatAcceptEveryNumericShape(t *testing.T) {
	uints := map[string]any{"uint64": uint64(7), "uint32": uint32(7), "int": 7, "int64": int64(7), "float64": 7.0, "string": " 7 ", "json": json.Number("7")}
	for name, v := range uints {
		if got, ok := Uint(v); !ok || got != 7 {
			t.Errorf("Uint(%s %v) = %d/%v, want 7", name, v, got, ok)
		}
	}
	for name, v := range map[string]any{"negative int": -1, "negative float": -0.5, "text": "seven", "nil": nil, "bool": true, "2^64 float": math.Exp2(64)} {
		if _, ok := Uint(v); ok {
			t.Errorf("Uint(%s) must fail", name)
		}
	}
	for name, v := range map[string]any{"int8": int8(3), "uint16": uint16(3), "float32": float32(3), "json": json.Number("3")} {
		if got, ok := Float(v); !ok || got != 3 {
			t.Errorf("Float(%s) = %v/%v, want 3", name, got, ok)
		}
	}
	if got := String(json.Number("1.5")); got != "1.5" {
		t.Fatalf("String(json.Number) = %q", got)
	}
}
