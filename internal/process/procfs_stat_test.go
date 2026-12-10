package process

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The comm field is operator-controlled text in parentheses and may itself
// contain ") ", so the fields start after the last parenthesis.
func TestStatFieldsAtSplitsAfterTheLastParen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stat string
		want       []string
		ok         bool
	}{
		{name: "plain", stat: "42 (sermod) S 1 42\n", want: []string{"S", "1", "42"}, ok: true},
		{name: "comm with parens", stat: "42 (a) Z 9 (b) R 1 42\n", want: []string{"R", "1", "42"}, ok: true},
		{name: "no paren", stat: "42 sermod S 1 42\n"},
		{name: "nothing after comm", stat: "42 (sermod)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "stat")
			if err := os.WriteFile(path, []byte(tc.stat), 0o600); err != nil {
				t.Fatal(err)
			}
			got, ok := statFieldsAt(path)
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Fatalf("statFieldsAt(%q) = %q, %v; want %q, %v", tc.stat, got, ok, tc.want, tc.ok)
			}
		})
	}
}
