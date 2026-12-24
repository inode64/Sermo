package rules

import (
	"slices"
	"testing"
)

func TestWalkConditionLeaves(t *testing.T) {
	node := map[string]any{ConditionAnd: []any{
		map[string]any{ConditionFailed: map[string]any{FieldCheck: "http"}},
		map[string]any{ConditionNot: map[string]any{
			ConditionOr: []any{
				map[string]any{ConditionMetric: map[string]any{FieldName: "memory"}},
				map[string]any{ConditionChanged: map[string]any{FieldPath: "/etc/app.conf"}},
			},
		}},
		"malformed child",
	}}

	var operators []string
	stopped := WalkConditionLeaves(node, func(operator string, _ any) bool {
		operators = append(operators, operator)
		return false
	})
	if stopped {
		t.Fatal("complete walk reported an early stop")
	}
	if want := []string{ConditionFailed, ConditionMetric, ConditionChanged}; !slices.Equal(operators, want) {
		t.Fatalf("operators = %v, want %v", operators, want)
	}
}

func TestWalkConditionLeavesStopsEarly(t *testing.T) {
	node := map[string]any{ConditionOr: []any{
		map[string]any{ConditionFailed: map[string]any{FieldCheck: "http"}},
		map[string]any{ConditionActive: map[string]any{FieldCheck: "backup"}},
	}}

	visits := 0
	stopped := WalkConditionLeaves(node, func(_ string, _ any) bool {
		visits++
		return true
	})
	if !stopped || visits != 1 {
		t.Fatalf("stopped = %v, visits = %d, want true, 1", stopped, visits)
	}
}

func TestWalkConditionLeavesVisitsEveryRootLeaf(t *testing.T) {
	// Runtime safety discovery must inspect all recognized leaves even when a
	// hand-built condition bypasses validation and contains multiple operators.
	node := map[string]any{
		ConditionMetric:  map[string]any{FieldName: "memory"},
		ConditionChanged: map[string]any{FieldPath: "/etc/app.conf"},
	}
	seen := map[string]bool{}
	WalkConditionLeaves(node, func(operator string, _ any) bool {
		seen[operator] = true
		return false
	})
	if !seen[ConditionMetric] || !seen[ConditionChanged] {
		t.Fatalf("visited operators = %v, want metric and changed", seen)
	}
}

func TestRenewsOnFailed(t *testing.T) {
	failed := map[string]any{ConditionFailed: map[string]any{FieldCheck: "stale-binary"}}
	restart := []Action{{Type: ActionAlert}, {Type: ActionRestart}}
	for name, tc := range map[string]struct {
		rule Rule
		want bool
	}{
		"restart":          {Rule{If: failed, Actions: restart}, true},
		"reload":           {Rule{If: failed, Actions: []Action{{Type: ActionReload}}}, true},
		"nested condition": {Rule{If: map[string]any{ConditionOr: []any{map[string]any{ConditionFailed: map[string]any{FieldCheck: "http"}}, failed}}, Actions: restart}, true},
		"alert only":       {Rule{If: failed, Actions: []Action{{Type: ActionAlert}}}, false},
		"stop":             {Rule{If: failed, Actions: []Action{{Type: ActionStop}}}, false},
		"other check":      {Rule{If: map[string]any{ConditionFailed: map[string]any{FieldCheck: "http"}}, Actions: restart}, false},
		"passing check":    {Rule{If: map[string]any{ConditionActive: map[string]any{FieldCheck: "stale-binary"}}, Actions: restart}, false},
	} {
		if got := tc.rule.RenewsOnFailed("stale-binary"); got != tc.want {
			t.Errorf("%s: renews = %v, want %v", name, got, tc.want)
		}
	}
}
